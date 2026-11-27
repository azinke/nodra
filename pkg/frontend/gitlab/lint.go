package gitlab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/azinke/nodra/pkg/engine"
)

// LintResult is bounded validation evidence from the explicitly selected server.
// It does not establish equivalence between hosted and local execution.
type LintResult struct {
	Valid    bool     `json:"valid"`
	Errors   []string `json:"errors"`
	Warnings []string `json:"warnings"`
	Jobs     []string `json:"jobs"`
}

// LintComparison contains the hosted and local results for one root source.
// LocalError is set when local loading fails after a successful server response.
type LintComparison struct {
	Server     LintResult
	Local      engine.LoadResult
	LocalError error
}

// CompareLint reads the root source within the workspace and uses the same
// bytes for hosted lint and local loading. Local configuration errors after
// the upload are returned alongside the server's response.
func (resolver *HTTPSourceResolver) CompareLint(ctx context.Context, project string, frontend Frontend, request engine.LoadRequest) (LintComparison, error) {
	if request.Offline {
		return LintComparison{}, errors.New("GitLab server lint is unavailable offline")
	}
	frontend.Resolver = resolver
	var comparison LintComparison
	var serverResponded bool
	comparison.Local, comparison.LocalError = frontend.load(ctx, request, func(content []byte) error {
		server, err := resolver.Lint(ctx, project, content, request.Context.Ref)
		comparison.Server, serverResponded = server, err == nil
		return err
	})
	if serverResponded {
		return comparison, nil
	}
	if comparison.LocalError != nil {
		return LintComparison{}, comparison.LocalError
	}
	if len(comparison.Local.Diagnostics) > 0 {
		return LintComparison{}, errors.New(comparison.Local.Diagnostics[0].Message)
	}
	return LintComparison{}, errors.New("GitLab workflow could not be read for hosted lint")
}

// Lint uploads only content to the project's CI Lint API and requests a pipeline
// creation simulation. The server resolves includes using its own project data.
// No jobs are executed. Trust, token scope, redirects, timeout and offline policy
// are identical to configuration source transport.
func (resolver *HTTPSourceResolver) Lint(ctx context.Context, project string, content []byte, ref string) (LintResult, error) {
	result := LintResult{}
	if resolver.options.Offline {
		return result, errors.New("GitLab server lint is unavailable offline")
	}
	if !resolver.trusted[resolver.endpoint.Host] {
		return result, errors.New("GitLab server lint requires a trusted GitLab instance")
	}
	if project == "" || strings.ContainsAny(project, "?#\\\x00\r\n") || strings.HasPrefix(project, "/") || strings.HasSuffix(project, "/") {
		return result, errors.New("GitLab lint requires a project ID or namespace/project path")
	}
	for _, segment := range strings.Split(project, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return result, errors.New("GitLab lint project path contains an invalid segment")
		}
	}
	if len(content) == 0 || len(content) > MaxSourceBytes {
		return result, errors.New("GitLab lint content must be nonempty and within the source size budget")
	}
	data, err := json.Marshal(struct {
		Content     string `json:"content"`
		DryRun      bool   `json:"dry_run"`
		IncludeJobs bool   `json:"include_jobs"`
		Ref         string `json:"ref,omitempty"`
	}{string(content), true, true, ref})
	if err != nil {
		return result, errors.New("encode GitLab lint request failed")
	}
	if len(data) > MaxSourceBytes {
		return result, errors.New("GitLab lint request exceeds source size budget")
	}
	address := resolver.endpoint.Scheme + "://" + resolver.endpoint.Host + "/api/v4/projects/" + url.PathEscape(project) + "/ci/lint"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(data))
	if err != nil {
		return result, errors.New("invalid GitLab lint request")
	}
	request.Header.Set("Content-Type", "application/json")
	token, err := resolver.apiToken(ctx, resolver.endpoint.Host)
	if err != nil {
		return result, err
	}
	if token != "" {
		request.Header.Set("PRIVATE-TOKEN", token)
	}
	response, err := resolver.client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, errors.New("GitLab lint HTTP request failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return result, fmt.Errorf("GitLab lint HTTP status %d (redirects are not followed)", response.StatusCode)
	}
	if response.ContentLength > MaxSourceBytes {
		return result, errors.New("GitLab lint response exceeds source size budget")
	}
	data, err = io.ReadAll(io.LimitReader(response.Body, MaxSourceBytes+1))
	if err != nil {
		return result, errors.New("read GitLab lint response failed")
	}
	if len(data) > MaxSourceBytes {
		return result, errors.New("GitLab lint response exceeds source size budget")
	}
	var raw struct {
		Valid    *bool    `json:"valid"`
		Errors   []string `json:"errors"`
		Warnings []string `json:"warnings"`
		Jobs     []struct {
			Name string `json:"name"`
		} `json:"jobs"`
	}
	if err := json.Unmarshal(data, &raw); err != nil || raw.Valid == nil {
		return result, errors.New("invalid GitLab lint response")
	}
	redact := func(value string) string {
		for _, secret := range append(slices.Collect(maps.Values(resolver.tokens)), token) {
			if secret != "" {
				value = strings.ReplaceAll(value, secret, "[REDACTED]")
			}
		}
		return value
	}
	result.Valid, result.Errors, result.Warnings = *raw.Valid, []string{}, []string{}
	for _, value := range raw.Errors {
		result.Errors = append(result.Errors, redact(value))
	}
	for _, value := range raw.Warnings {
		result.Warnings = append(result.Warnings, redact(value))
	}
	if raw.Jobs == nil && result.Valid {
		return result, errors.New("GitLab lint response omitted requested jobs")
	}
	result.Jobs = []string{}
	for _, job := range raw.Jobs {
		if job.Name == "" {
			return LintResult{}, errors.New("GitLab lint response contains an unnamed job")
		}
		result.Jobs = append(result.Jobs, redact(job.Name))
	}
	slices.Sort(result.Jobs)
	result.Jobs = slices.Compact(result.Jobs)
	return result, nil
}
