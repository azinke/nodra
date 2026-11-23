package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/frontend/gitlab"
	"github.com/spf13/cobra"
)

type gitLabProjectCheckout interface {
	CheckoutProject(context.Context, string, string, string) (gitlab.ProjectWorkspace, error)
}

type remoteProjectWorkspaces struct {
	provider   gitLabProjectCheckout
	allow      map[string]bool
	workspaces map[string]gitlab.ProjectWorkspace
	selected   map[[2]string]string
	temporary  string
	noContext  bool
}

var remoteProjectPath = regexp.MustCompile(`^[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)+$`)

func remoteProjects(cmd *cobra.Command, s settings.Settings, provider engine.ProjectArtifactRestorer) (*remoteProjectWorkspaces, error) {
	values, _ := cmd.Flags().GetStringArray("remote-project")
	if len(values) == 0 {
		return nil, nil
	}
	if s.Frontend != "gitlab" {
		return nil, errors.New("--remote-project requires the GitLab frontend")
	}
	checkout, ok := provider.(gitLabProjectCheckout)
	if !ok || s.Offline {
		return nil, errors.New("--remote-project requires an online GitLab artifact source")
	}
	projects := &remoteProjectWorkspaces{
		provider: checkout, allow: make(map[string]bool, len(values)), selected: make(map[[2]string]string),
		workspaces: make(map[string]gitlab.ProjectWorkspace), noContext: s.NoGitContext,
	}
	for _, project := range values {
		if len(project) > 1024 || !remoteProjectPath.MatchString(project) {
			return nil, fmt.Errorf("invalid --remote-project path %q; use GROUP/PROJECT", project)
		}
		for part := range strings.SplitSeq(project, "/") {
			if part == "." || part == ".." {
				return nil, fmt.Errorf("invalid --remote-project path %q", project)
			}
		}
		projects.allow[project] = true
	}
	return projects, nil
}

func (projects *remoteProjectWorkspaces) checkout(ctx context.Context, name, branch string) (string, gitlab.ProjectWorkspace, error) {
	if !projects.allow[name] {
		return "", gitlab.ProjectWorkspace{}, fmt.Errorf("trigger project %q requires --project-workspace or explicit authorization with --remote-project", name)
	}
	selector := [2]string{name, strings.TrimPrefix(branch, "refs/heads/")}
	if key, exists := projects.selected[selector]; exists {
		return key, projects.workspaces[key], nil
	}
	var err error
	if projects.temporary == "" {
		projects.temporary, err = os.MkdirTemp("", "nod-project-checkouts-*")
		if err != nil {
			return "", gitlab.ProjectWorkspace{}, err
		}
	}
	dir, err := os.MkdirTemp(projects.temporary, "project-*")
	if err != nil {
		return "", gitlab.ProjectWorkspace{}, err
	}
	project, err := projects.provider.CheckoutProject(ctx, name, branch, dir)
	if err != nil {
		return "", gitlab.ProjectWorkspace{}, fmt.Errorf("snapshot trigger project %q: %w", name, err)
	}
	sum := sha256.Sum256([]byte(project.Origin + "\x00" + project.Ref + "\x00" + project.Commit))
	key := "project-checkout:" + hex.EncodeToString(sum[:])
	projects.selected[selector] = key
	if existing, found := projects.workspaces[key]; found {
		return key, existing, os.RemoveAll(dir)
	}
	if projects.noContext {
		for key := range project.Predefined {
			if strings.HasPrefix(key, "CI_COMMIT_") || key == "CI_DEFAULT_BRANCH" {
				delete(project.Predefined, key)
			}
		}
	}
	projects.workspaces[key] = project
	return key, project, nil
}

func (projects *remoteProjectWorkspaces) close() error {
	if projects.temporary == "" {
		return nil
	}
	return os.RemoveAll(projects.temporary)
}

func (projects *remoteProjectWorkspaces) bind(mapped map[string]gitlab.ProjectWorkspace, loaded *engine.LoadResult) {
	identity := func(file string) string {
		for _, project := range projects.workspaces {
			relative, err := filepath.Rel(project.Directory, file)
			if err == nil && filepath.IsLocal(relative) {
				return project.Origin + "@" + project.Commit + "/" + filepath.ToSlash(relative)
			}
		}
		return file
	}
	for key, checkout := range projects.workspaces {
		mapped[key] = checkout
	}
	for index := range loaded.Sources {
		loaded.Sources[index].Identity = identity(loaded.Sources[index].Identity)
	}
	for index := range loaded.Diagnostics {
		loaded.Diagnostics[index].Source = identity(loaded.Diagnostics[index].Source)
	}
	for index := range loaded.Explanations {
		loaded.Explanations[index].Source = identity(loaded.Explanations[index].Source)
	}
}
