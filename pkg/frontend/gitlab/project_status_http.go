package gitlab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

const maxProjectInformationBytes = 64 << 10

func (provider *ProjectArtifacts) projectAPI(project string) string {
	return strings.TrimSuffix(provider.resolver.endpoint.String(), "/") + "/api/v4/projects/" + url.PathEscape(project)
}

func (provider *ProjectArtifacts) projectJSON(ctx context.Context, address string, result any) error {
	response, err := provider.get(ctx, address, false)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.ContentLength > maxProjectInformationBytes {
		return errors.New("GitLab project response exceeds its size limit")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxProjectInformationBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("could not read GitLab project response")
	}
	if len(data) > maxProjectInformationBytes {
		return errors.New("GitLab project response exceeds its size limit")
	}
	if err := json.Unmarshal(data, result); err != nil {
		return errors.New("GitLab returned an invalid project response")
	}
	return nil
}

type gitLabProject struct {
	DefaultBranch string `json:"default_branch"`
	ConfigPath    string `json:"ci_config_path"`
}

func (provider *ProjectArtifacts) projectInfo(ctx context.Context, base string) (gitLabProject, error) {
	var project gitLabProject
	if err := provider.projectJSON(ctx, base, &project); err != nil {
		return gitLabProject{}, fmt.Errorf("read GitLab project details: %w", err)
	}
	if !validProjectRef(project.DefaultBranch) {
		return gitLabProject{}, errors.New("GitLab project has no valid default branch")
	}
	return project, nil
}

func validProjectRef(ref string) bool {
	return strings.TrimSpace(ref) == ref && ref != "" && len(ref) <= 1024 && !strings.ContainsAny(ref, "\x00\r\n\t")
}

type gitLabPipeline struct {
	Status string `json:"status"`
	Ref    string `json:"ref"`
	ID     int64  `json:"id"`
}

// ResolvePipelineStatus reads the latest default-branch pipeline and continues
// following that specific pipeline while it is running. It only uses GETs.
func (provider *ProjectArtifacts) ResolvePipelineStatus(ctx context.Context, source workflow.PipelineStatus) (engine.JobStatus, error) {
	if !validProjectPath(source.Project) {
		return "", errors.New("GitLab pipeline status requires a full project path")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	base := provider.projectAPI(source.Project)
	project, err := provider.projectInfo(ctx, base)
	if err != nil {
		return "", err
	}
	query := url.Values{"ref": {project.DefaultBranch}, "order_by": {"id"}, "sort": {"desc"}, "per_page": {"1"}}
	var pipelines []gitLabPipeline
	if err := provider.projectJSON(ctx, base+"/pipelines?"+query.Encode(), &pipelines); err != nil {
		return "", fmt.Errorf("read latest GitLab pipeline: %w", err)
	}
	if len(pipelines) != 1 || pipelines[0].Ref != project.DefaultBranch || pipelines[0].ID <= 0 {
		return "", errors.New("GitLab project has no eligible default-branch pipeline")
	}
	pipeline := pipelines[0]
	statusURL := base + "/pipelines/" + strconv.FormatInt(pipeline.ID, 10)
	for {
		switch pipeline.Status {
		case "success":
			return engine.StatusSuccess, nil
		case "failed":
			return engine.StatusFailed, nil
		case "skipped":
			return engine.StatusSkipped, nil
		case "canceled":
			return engine.StatusCanceled, nil
		case "manual":
			return engine.StatusManual, nil
		case "created", "waiting_for_resource", "preparing", "pending", "running", "scheduled":
		default:
			return "", errors.New("GitLab reported an unknown pipeline status")
		}
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
		var current gitLabPipeline
		if err := provider.projectJSON(ctx, statusURL, &current); err != nil {
			return "", fmt.Errorf("refresh GitLab pipeline status: %w", err)
		}
		if current.ID != pipeline.ID || current.Ref != pipeline.Ref {
			return "", errors.New("GitLab project pipeline identity changed")
		}
		pipeline = current
	}
}
