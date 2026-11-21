package gitlab

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ProjectWorkspace is an explicitly trusted local checkout. Ref describes
// the checkout; the frontend never fetches or switches branches.
type ProjectWorkspace struct {
	Directory  string
	Ref        string
	Predefined map[string]string
}

func (compiler *pipelineCompiler) useProject(name, branch string) (ProjectWorkspace, func(), error) {
	project, exists := compiler.projects[name]
	if !exists {
		return ProjectWorkspace{}, nil, fmt.Errorf("trigger project %q requires an explicitly trusted project workspace", name)
	}
	if branch != "" && strings.TrimPrefix(branch, "refs/heads/") != project.Ref {
		return ProjectWorkspace{}, nil, fmt.Errorf("trigger branch %q does not match project %q checkout %q; switch that trusted checkout explicitly", branch, name, project.Ref)
	}
	if !filepath.IsAbs(project.Directory) {
		return ProjectWorkspace{}, nil, errors.New("trusted project workspace must be absolute")
	}
	root, err := os.OpenRoot(project.Directory)
	if err != nil {
		return ProjectWorkspace{}, nil, err
	}
	oldRoot, oldFiles, oldPredefined := compiler.root, compiler.files, compiler.predefined
	oldLoaderRoot, oldRootFS, oldIndex := compiler.loader.root, compiler.loader.rootFS, compiler.loader.index
	compiler.root, compiler.files, compiler.predefined = project.Directory, root.FS(), project.Predefined
	if compiler.history != nil {
		compiler.files = historyFileSystem{FS: compiler.files, ctx: compiler.loader.ctx, root: project.Directory, history: compiler.history}
	}
	compiler.loader.root, compiler.loader.rootFS, compiler.loader.index = project.Directory, root, nil
	restore := func() {
		compiler.root, compiler.files, compiler.predefined = oldRoot, oldFiles, oldPredefined
		compiler.loader.root, compiler.loader.rootFS, compiler.loader.index = oldLoaderRoot, oldRootFS, oldIndex
		root.Close()
	}
	return project, restore, nil
}
