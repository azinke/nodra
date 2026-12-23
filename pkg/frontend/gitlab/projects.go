package gitlab

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ProjectWorkspace describes an explicitly trusted checkout. A source
// provider can also name an immutable remote Origin and Commit.
type ProjectWorkspace struct {
	Directory  string
	Ref        string
	Predefined map[string]string
	Origin     string
	Commit     string
	Config     string
}

// ConfigPath returns the trusted repository-relative CI configuration path.
func (project ProjectWorkspace) ConfigPath() string {
	if project.Config != "" {
		return project.Config
	}
	return ".gitlab-ci.yml"
}

// ProjectCheckout resolves a project without a mapped local checkout.
// The returned binding names an engine child workspace provided by the caller.
type ProjectCheckout func(context.Context, string, string) (binding string, project ProjectWorkspace, err error)

func (compiler *pipelineCompiler) useProject(name, branch string) (string, ProjectWorkspace, func(), error) {
	project, exists := compiler.projects[name]
	binding := name
	if !exists {
		if compiler.checkoutProject == nil {
			return "", ProjectWorkspace{}, nil, fmt.Errorf("trigger project %q requires an explicitly trusted project workspace", name)
		}
		if compiler.loader.offline {
			return "", ProjectWorkspace{}, nil, errors.New("remote project checkout is unavailable in offline mode")
		}
		var err error
		binding, project, err = compiler.checkoutProject(compiler.loader.ctx, name, branch)
		if err != nil {
			return "", ProjectWorkspace{}, nil, err
		}
		if binding == "" {
			return "", ProjectWorkspace{}, nil, errors.New("remote project checkout must provide a workspace binding")
		}
	}
	if branch != "" && strings.TrimPrefix(branch, "refs/heads/") != project.Ref {
		return "", ProjectWorkspace{}, nil, fmt.Errorf("trigger branch %q does not match project %q checkout %q; switch that trusted checkout explicitly", branch, name, project.Ref)
	}
	if !validRepositoryPath(project.ConfigPath()) {
		return "", ProjectWorkspace{}, nil, errors.New("project CI configuration must use a local repository path")
	}
	if !filepath.IsAbs(project.Directory) {
		return "", ProjectWorkspace{}, nil, errors.New("trusted project workspace must be absolute")
	}
	root, err := os.OpenRoot(project.Directory)
	if err != nil {
		return "", ProjectWorkspace{}, nil, err
	}
	oldRoot, oldFiles, oldPredefined := compiler.root, compiler.files, compiler.predefined
	wasRemote := compiler.remoteWorkspace
	oldLoaderRoot, oldRootFS, oldIndex := compiler.loader.root, compiler.loader.rootFS, compiler.loader.index
	compiler.root, compiler.files, compiler.predefined = project.Directory, root.FS(), project.Predefined
	compiler.predefined = cloneStringMap(project.Predefined)
	for _, name := range serverVariableNames {
		if _, exists := compiler.predefined[name]; !exists {
			if value, defined := oldPredefined[name]; defined {
				compiler.predefined[name] = value
			}
		}
	}
	if _, exists := compiler.predefined["CI_CONFIG_PATH"]; !exists {
		compiler.predefined["CI_CONFIG_PATH"] = project.ConfigPath()
	}
	if compiler.localPublish != "" {
		projectID := sha256.Sum256([]byte(name))
		compiler.predefined["CI_PROJECT_ID"] = fmt.Sprintf("local-%x", projectID[:8])
		compiler.predefined["CI_API_V4_URL"] = compiler.localPublish
	}
	compiler.remoteWorkspace = project.Origin != ""
	if compiler.history != nil && !compiler.remoteWorkspace {
		compiler.files = historyFileSystem{FS: compiler.files, ctx: compiler.loader.ctx, root: project.Directory, history: compiler.history}
	}
	compiler.loader.root, compiler.loader.rootFS, compiler.loader.index = project.Directory, root, nil
	restore := func() {
		compiler.root, compiler.files, compiler.predefined = oldRoot, oldFiles, oldPredefined
		compiler.remoteWorkspace = wasRemote
		compiler.loader.root, compiler.loader.rootFS, compiler.loader.index = oldLoaderRoot, oldRootFS, oldIndex
		root.Close()
	}
	return binding, project, restore, nil
}
