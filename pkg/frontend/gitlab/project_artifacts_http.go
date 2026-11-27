package gitlab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/workflow"
)

const projectArtifactPageSize = 100
const projectArtifactPages = 10

// ProjectArtifacts downloads named job artifacts from the configured GitLab
// instance. Each instance pins the first resolved job ID for a project, ref,
// and job name. Construct a new instance for each workflow invocation.
type ProjectArtifacts struct {
	resolver       *HTTPSourceResolver
	downloadClient *http.Client
	limits         artifact.Limits
	mu             sync.Mutex
	jobs           map[workflow.ProjectArtifact]*projectArtifactLookup
	dotenvSupport  atomic.Uint32
}

type projectArtifactLookup struct {
	done chan struct{}
	job  projectArtifactJob
	err  error
}

// NewProjectArtifacts enables artifact downloads under the resolver's existing
// endpoint, host trust, credentials, and lookup timeout. It does not contact
// GitLab. Archive downloads use the overall restore deadline.
func (resolver *HTTPSourceResolver) NewProjectArtifacts(limits artifact.Limits) (*ProjectArtifacts, error) {
	if resolver.options.Offline {
		return nil, errors.New("GitLab project artifacts cannot be downloaded in offline mode")
	}
	if !resolver.trusted[resolver.endpoint.Host] {
		return nil, errors.New("GitLab project artifact host is not explicitly trusted")
	}
	if resolver.tokens[resolver.endpoint.Host] == "" {
		return nil, errors.New("GitLab project artifact lookup requires a GitLab API access token")
	}
	if err := limits.Validate(); err != nil {
		return nil, err
	}
	return &ProjectArtifacts{
		resolver: resolver, limits: limits, jobs: make(map[workflow.ProjectArtifact]*projectArtifactLookup),
		downloadClient: &http.Client{Transport: resolver.client.Transport, CheckRedirect: resolver.client.CheckRedirect},
	}, nil
}

func (provider *ProjectArtifacts) RestoreProjectArtifacts(ctx context.Context, source workflow.ProjectArtifact, root string) error {
	_, err := provider.restoreProjectArtifacts(ctx, source, root, false)
	return err
}

func (provider *ProjectArtifacts) RestoreProjectArtifactsWithVariables(ctx context.Context, source workflow.ProjectArtifact, root string) (map[string]string, error) {
	return provider.restoreProjectArtifacts(ctx, source, root, true)
}

func (provider *ProjectArtifacts) restoreProjectArtifacts(ctx context.Context, source workflow.ProjectArtifact, root string, includeVariables bool) (map[string]string, error) {
	if err := validateProjectArtifact(source); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	base := strings.TrimSuffix(provider.resolver.endpoint.String(), "/") + "/api/v4/projects/" + url.PathEscape(source.Project) + "/jobs"
	job, err := provider.job(ctx, source, base)
	if err != nil {
		return nil, err
	}
	hasArchive := job.Artifacts == nil || job.hasArtifact("archive")
	address := base + "/" + strconv.FormatInt(job.ID, 10) + "/artifacts"
	if !includeVariables {
		return nil, provider.restoreArchive(ctx, address, root)
	}
	var variables map[string]string
	if job.hasArtifact("dotenv") {
		available, err := provider.supportsDotenvReports(ctx)
		if err != nil {
			return nil, err
		}
		if available {
			variables, err = provider.getDotenvReport(ctx, address)
			if err != nil {
				return nil, err
			}
		} else if !hasArchive {
			return nil, errors.New("restoring a GitLab dotenv-only job requires GitLab 19.4 or newer")
		}
	}
	if hasArchive {
		if err := provider.restoreArchive(ctx, address, root); err != nil {
			return nil, err
		}
	} else if variables == nil {
		return nil, errors.New("the GitLab job did not publish an archive or dotenv report")
	}
	return variables, nil
}

func (provider *ProjectArtifacts) restoreArchive(ctx context.Context, address, root string) error {
	response, err := provider.get(ctx, address, true)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	limit := provider.limits.TotalBytes + artifact.MaxZIPDirectoryBytes
	if response.ContentLength > limit {
		return errors.New("GitLab artifact ZIP exceeds download size limit")
	}
	file, err := os.CreateTemp("", "nod-gitlab-artifact-*.zip")
	if err != nil {
		return fmt.Errorf("create temporary GitLab artifact file: %w", err)
	}
	defer os.Remove(file.Name())
	defer file.Close()
	size, err := io.Copy(file, io.LimitReader(response.Body, limit+1))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("could not read GitLab artifact ZIP")
	}
	if size > limit {
		return errors.New("GitLab artifact ZIP exceeds download size limit")
	}
	return artifact.MaterializeZIP(ctx, file, size, root, provider.limits)
}

func (provider *ProjectArtifacts) job(ctx context.Context, source workflow.ProjectArtifact, base string) (projectArtifactJob, error) {
	for {
		if err := ctx.Err(); err != nil {
			return projectArtifactJob{}, err
		}
		provider.mu.Lock()
		if lookup := provider.jobs[source]; lookup != nil {
			provider.mu.Unlock()
			select {
			case <-lookup.done:
				// A canceled owner evicts the lookup. Another consumer can
				// resolve it using its own, still-active context.
				if errors.Is(lookup.err, context.Canceled) || errors.Is(lookup.err, context.DeadlineExceeded) {
					continue
				}
				return lookup.job, lookup.err
			case <-ctx.Done():
				return projectArtifactJob{}, ctx.Err()
			}
		}
		lookup := &projectArtifactLookup{done: make(chan struct{})}
		provider.jobs[source] = lookup
		provider.mu.Unlock()
		lookup.job, lookup.err = provider.findJob(ctx, source, base)
		provider.mu.Lock()
		if lookup.err != nil {
			delete(provider.jobs, source)
		}
		close(lookup.done)
		provider.mu.Unlock()
		return lookup.job, lookup.err
	}
}

type projectArtifactJob struct {
	ID        int64                 `json:"id"`
	Name      string                `json:"name"`
	Ref       string                `json:"ref"`
	Status    string                `json:"status"`
	Tag       bool                  `json:"tag"`
	Artifacts []projectArtifactFile `json:"artifacts,omitempty"`
}

type projectArtifactFile struct {
	FileType string `json:"file_type"`
}

func (job projectArtifactJob) hasArtifact(kind string) bool {
	for _, file := range job.Artifacts {
		if file.FileType == kind {
			return true
		}
	}
	return false
}

func (provider *ProjectArtifacts) findJob(ctx context.Context, source workflow.ProjectArtifact, base string) (projectArtifactJob, error) {
	query := url.Values{
		"scope": {"success"}, "pagination": {"keyset"}, "order_by": {"id"}, "sort": {"desc"},
		"per_page": {strconv.Itoa(projectArtifactPageSize)}, "ref": {projectArtifactRef(source.Ref)},
	}
	address := base + "?" + query.Encode()
	var before int64
	for range projectArtifactPages {
		response, err := provider.get(ctx, address, false)
		if err != nil {
			return projectArtifactJob{}, err
		}
		const limit = 8 << 20
		body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
		response.Body.Close()
		if ctx.Err() != nil {
			return projectArtifactJob{}, ctx.Err()
		}
		var jobs []projectArtifactJob
		if err != nil || len(body) > limit || json.Unmarshal(body, &jobs) != nil || jobs == nil || len(jobs) > projectArtifactPageSize {
			return projectArtifactJob{}, errors.New("invalid or oversized GitLab project jobs response")
		}
		for _, job := range jobs {
			if job.ID <= 0 || before != 0 && job.ID >= before {
				return projectArtifactJob{}, errors.New("GitLab project jobs are not in descending ID order")
			}
			before = job.ID
			if job.Status == "success" && job.Name == source.JobID && job.matchesRef(source.Ref) {
				return job, nil
			}
		}
		address, err = nextProjectJobsPage(response)
		if err != nil {
			return projectArtifactJob{}, err
		}
		if address == "" {
			return projectArtifactJob{}, errors.New("GitLab has no successful job with that name and ref")
		}
	}
	return projectArtifactJob{}, fmt.Errorf("no matching job in the newest %d successful GitLab jobs returned for this ref", projectArtifactPages*projectArtifactPageSize)
}

func projectArtifactRef(ref string) string {
	for _, prefix := range []string{"refs/heads/", "refs/tags/"} {
		if name, ok := strings.CutPrefix(ref, prefix); ok {
			return name
		}
	}
	return ref
}

func nextProjectJobsPage(response *http.Response) (string, error) {
	origin := response.Request.URL
	if cursor := response.Header.Get("X-NEXT-CURSOR"); cursor != "" {
		query := origin.Query()
		if len(cursor) > 4096 || cursor == query.Get("cursor") {
			return "", errors.New("GitLab returned an invalid project jobs cursor")
		}
		query.Set("cursor", cursor)
		next := *origin
		next.RawQuery = query.Encode()
		return next.String(), nil
	}
	for _, value := range response.Header.Values("Link") {
		for link := range strings.SplitSeq(value, ",") {
			address, attributes, ok := strings.Cut(strings.TrimSpace(link), ">")
			if !ok || !strings.HasPrefix(address, "<") || !strings.Contains(attributes, `rel="next"`) {
				continue
			}
			next, err := origin.Parse(address[1:])
			if err != nil || next.Scheme != origin.Scheme || !strings.EqualFold(next.Host, origin.Host) || next.Path != origin.Path ||
				next.User != nil || next.Fragment != "" || next.RawQuery == origin.RawQuery {
				return "", errors.New("GitLab returned an invalid project jobs pagination link")
			}
			return next.String(), nil
		}
	}
	return "", nil
}

func (job projectArtifactJob) matchesRef(ref string) bool {
	if job.Ref == ref {
		return true
	}
	if tag, ok := strings.CutPrefix(ref, "refs/tags/"); ok {
		return job.Tag && job.Ref == tag
	}
	if branch, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
		return !job.Tag && job.Ref == branch
	}
	return false
}

func (provider *ProjectArtifacts) get(ctx context.Context, address string, download bool) (*http.Response, error) {
	resolver := provider.resolver
	client := resolver.client
	if download {
		client = provider.downloadClient
	}
	for redirects := 0; redirects < 4; redirects++ {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil {
			return nil, errors.New("invalid GitLab artifact request")
		}
		if !resolver.trusted[strings.ToLower(request.URL.Host)] || request.URL.User != nil || request.URL.Fragment != "" ||
			(request.URL.Scheme != "https" && !(resolver.options.AllowHTTPForTests && request.URL.Scheme == "http")) {
			return nil, errors.New("GitLab artifact request must use an explicitly trusted HTTPS host")
		}
		if token := resolver.tokens[resolver.endpoint.Host]; redirects == 0 && token != "" && strings.EqualFold(request.URL.Host, resolver.endpoint.Host) {
			request.Header.Set("PRIVATE-TOKEN", token)
		}
		response, err := client.Do(request)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errors.New("GitLab artifact HTTP request failed")
		}
		if response.StatusCode == http.StatusOK {
			return response, nil
		}
		response.Body.Close()
		switch response.StatusCode {
		case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			if download {
				location, err := response.Location()
				if err != nil {
					return nil, errors.New("invalid GitLab artifact redirect")
				}
				address = location.String()
				continue
			}
		}
		return nil, fmt.Errorf("GitLab artifact HTTP status %d", response.StatusCode)
	}
	return nil, errors.New("GitLab artifact download exceeded its redirect limit")
}
