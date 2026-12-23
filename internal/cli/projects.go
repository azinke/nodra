package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/frontend/gitlab"
	"github.com/azinke/nodra/pkg/storage"
	"github.com/azinke/nodra/pkg/transfer"
	"github.com/azinke/nodra/pkg/workflow"
	"github.com/spf13/cobra"
)

func projectWorkspaces(cmd *cobra.Command, s settings.Settings) (map[string]gitlab.ProjectWorkspace, error) {
	values, err := cmd.Flags().GetStringArray("project-workspace")
	if err != nil {
		return nil, err
	}
	if len(values) > 0 && s.Frontend != "gitlab" {
		return nil, errors.New("project-workspace requires the GitLab frontend")
	}
	result := make(map[string]gitlab.ProjectWorkspace, len(values))
	for _, value := range values {
		project, directory, ok := strings.Cut(value, "=")
		if !ok || project == "" || directory == "" || strings.ContainsRune(project, 0) || len(project) > 4096 {
			return nil, fmt.Errorf("project workspace %q must be PROJECT=PATH", value)
		}
		if _, duplicate := result[project]; duplicate {
			return nil, fmt.Errorf("project workspace %q was provided more than once", project)
		}
		if !filepath.IsAbs(directory) {
			directory = filepath.Join(s.Workspace, directory)
		}
		directory, err = filepath.EvalSymlinks(directory)
		if err != nil {
			return nil, fmt.Errorf("resolve project workspace %q: %w", project, err)
		}
		info, err := os.Stat(directory)
		if err != nil || !info.IsDir() {
			return nil, fmt.Errorf("project workspace %q must be an existing directory: %w", project, errors.Join(err, errors.New(directory)))
		}
		checkout := gitContextVariables(cmd.Context(), gitContextRequest{dir: directory, project: project, projectKnown: true})
		predefined := make(map[string]string)
		if !s.NoGitContext {
			predefined = checkout
		}
		for key, value := range projectVariables(project) {
			predefined[key] = value
		}
		predefined["CI_PROJECT_PATH"] = project
		if index := strings.LastIndex(project, "/"); index >= 0 {
			predefined["CI_PROJECT_NAMESPACE"], predefined["CI_PROJECT_NAME"] = project[:index], project[index+1:]
		} else {
			predefined["CI_PROJECT_NAME"] = project
		}
		result[project] = gitlab.ProjectWorkspace{Directory: directory, Ref: checkout["CI_COMMIT_REF_NAME"], Predefined: predefined}
	}
	return result, nil
}

func childWorkspaceBindings(ctx context.Context, s settings.Settings, projects map[string]gitlab.ProjectWorkspace, hasOCI bool, poolRoot string, store storage.ExpiringStore, containerGitSeed bool) (map[string]engine.ChildWorkspace, error) {
	bindings := make(map[string]engine.ChildWorkspace, len(projects))
	for name, project := range projects {
		childSettings := s
		childSettings.Workspace = project.Directory
		if project.Origin != "" && childSettings.WorkspaceSeed == "git" {
			childSettings.WorkspaceSeed = "copy"
		}
		workspaces, err := workspaceProvider(childSettings, workflow.Workflow{}, hasOCI || s.Frontend == "gitlab", poolRoot, containerGitSeed && childSettings.WorkspaceSeed == "copy")
		if err != nil {
			return nil, err
		}
		binding := engine.ChildWorkspace{
			Identity: filepath.Join(project.Directory, filepath.FromSlash(project.ConfigPath())), Scope: storeScope(childSettings), Workspaces: workspaces,
		}
		if project.Origin == "" {
			binding.CoordinationScope, binding.Supersession, err = localProjectCoordination(ctx, project.Directory, engine.SupersessionContext{})
			if err != nil {
				return nil, err
			}
		} else {
			hash := sha256.Sum256([]byte(project.Origin))
			binding.Identity = project.Origin + "/" + project.ConfigPath()
			binding.Scope = "remote-project:" + hex.EncodeToString(hash[:])
			binding.CoordinationScope = binding.Scope
			binding.Supersession.Ref = project.Ref
			binding.Supersession.Commit = project.Commit
		}
		binding.Supersession.NewCommit = binding.Supersession.Ref != "" && binding.Supersession.Commit != ""
		if sources, ok := workspaces.(engine.SourcePreparer); ok && s.WorkspaceSeed != "empty" {
			binding.Sources = sources
		}
		if store != nil {
			binding.Files, err = transfer.NewWithLimits(store, binding.Scope, artifact.Limits{Files: s.ArtifactMaxFiles, FileBytes: s.ArtifactMaxFileSize, TotalBytes: s.ArtifactMaxTotalSize}, s.PagesMaxSiteSize, s.CacheMaxSize)
			if err != nil {
				return nil, err
			}
		}
		bindings[name] = binding
	}
	return bindings, nil
}
