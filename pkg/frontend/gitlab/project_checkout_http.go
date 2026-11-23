package gitlab

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// CheckoutProject snapshots an explicitly authorized project's branch into an
// empty private destination. GitLab is queried for the branch's immutable
// commit before downloading repository files. The caller owns the directory.
func (provider *ProjectArtifacts) CheckoutProject(ctx context.Context, project, branch, destination string) (ProjectWorkspace, error) {
	if !validProjectPath(project) {
		return ProjectWorkspace{}, errors.New("GitLab project checkout requires a full project path")
	}
	branch = strings.TrimPrefix(branch, "refs/heads/")
	if branch != "" && !validProjectRef(branch) {
		return ProjectWorkspace{}, errors.New("GitLab project checkout requires a valid branch")
	}
	if !filepath.IsAbs(destination) {
		return ProjectWorkspace{}, errors.New("GitLab project checkout destination must be absolute")
	}
	entries, err := os.ReadDir(destination)
	if err != nil || len(entries) != 0 {
		return ProjectWorkspace{}, errors.New("GitLab project checkout destination must be an empty directory")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	base := provider.projectAPI(project)
	info, err := provider.projectInfo(ctx, base)
	if err != nil {
		return ProjectWorkspace{}, err
	}
	if info.ConfigPath != "" && (!validRepositoryPath(info.ConfigPath) || strings.ContainsAny(info.ConfigPath, "@:")) {
		return ProjectWorkspace{}, errors.New("GitLab project CI configuration must use a local repository path")
	}
	if branch == "" {
		branch = info.DefaultBranch
	}
	var head struct {
		Name   string `json:"name"`
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	if err := provider.projectJSON(ctx, base+"/repository/branches/"+url.PathEscape(branch), &head); err != nil {
		return ProjectWorkspace{}, fmt.Errorf("read GitLab project branch: %w", err)
	}
	if head.Name != branch || !commitSHA.MatchString(head.Commit.ID) {
		return ProjectWorkspace{}, errors.New("GitLab returned an invalid branch commit")
	}
	query := url.Values{"sha": {head.Commit.ID}, "include_lfs_blobs": {"false"}}
	if err := provider.restoreArchive(ctx, base+"/repository/archive.zip?"+query.Encode(), destination); err != nil {
		return ProjectWorkspace{}, fmt.Errorf("read pinned GitLab project archive: %w", err)
	}
	entries, err = os.ReadDir(destination)
	if err != nil || len(entries) != 1 || !entries[0].IsDir() {
		return ProjectWorkspace{}, errors.New("GitLab repository archive must have one root directory")
	}
	host := strings.TrimSuffix(provider.resolver.endpoint.String(), "/")
	return ProjectWorkspace{
		Directory: filepath.Join(destination, entries[0].Name()),
		Ref:       branch, Origin: host + "/" + project, Commit: head.Commit.ID, Config: info.ConfigPath,
		Predefined: map[string]string{
			"CI_PROJECT_PATH": project, "CI_PROJECT_NAMESPACE": path.Dir(project), "CI_PROJECT_NAME": path.Base(project),
			"CI_COMMIT_SHA": head.Commit.ID, "CI_COMMIT_SHORT_SHA": head.Commit.ID[:8],
			"CI_COMMIT_REF_NAME": branch, "CI_COMMIT_BRANCH": branch, "CI_DEFAULT_BRANCH": info.DefaultBranch,
			"CI_COMMIT_REF_SLUG": slugify(branch), "CI_PROJECT_PATH_SLUG": slugify(project),
		},
	}, nil
}
