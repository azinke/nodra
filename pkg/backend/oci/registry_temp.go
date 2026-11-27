package oci

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

type registryWorkspaceKey struct{}

func (backend *Backend) registryTempRoot(ctx context.Context) (string, error) {
	unsafe := func() (string, error) {
		return "", registryTempError{errors.New("OCI registry authentication requires a secure absolute operator temporary directory outside all workspaces and bind-mount sources; configure TMPDIR or XDG_RUNTIME_DIR")}
	}
	root := ""
	for _, name := range []string{"TMPDIR", "XDG_RUNTIME_DIR"} {
		value, found := lookupEnvironment(backend.runtimeEnv, name)
		if !found {
			value, _ = lookupEnvironment(backend.environment, name)
		}
		if value != "" {
			root = value
			break
		}
	}
	if root == "" {
		root = os.TempDir()
	}
	if !filepath.IsAbs(root) {
		return unsafe()
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return unsafe()
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0022 != 0 && info.Mode()&os.ModeSticky == 0 {
		return unsafe()
	}
	exposed := []string{backend.workspace}
	exposed = append(exposed, backend.registryWorkspaceRoots...)
	if workspace, ok := ctx.Value(registryWorkspaceKey{}).(string); ok {
		exposed = append(exposed, workspace)
	}
	for _, mount := range backend.mounts {
		exposed = append(exposed, mount.Source)
	}
	for _, source := range exposed {
		source, err := resolveRegistryExclusion(source)
		if err != nil {
			return "", registryTempError{errors.New("resolve OCI registry workspace or bind-mount exclusion path")}
		}
		relative, err := filepath.Rel(source, root)
		if err != nil || relative == "." || relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return unsafe()
		}
	}
	return root, nil
}

// Future workspace roots may not exist during Prefetch. Resolve their existing
// ancestors (including dangling symlink targets), then retain the missing suffix.
func resolveRegistryExclusion(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return resolveRegistryExclusionPath(path, 0)
}

func resolveRegistryExclusionPath(path string, symlinks int) (string, error) {
	if symlinks > 255 {
		return "", errors.New("too many registry exclusion symlinks")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		return resolved, err
	}
	info, statErr := os.Lstat(path)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return "", statErr
	}
	if statErr == nil && info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(path)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(path), target)
		}
		return resolveRegistryExclusionPath(filepath.Clean(target), symlinks+1)
	}
	parent := filepath.Dir(path)
	if parent == path {
		return "", err
	}
	resolved, err = resolveRegistryExclusionPath(parent, symlinks)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolved, filepath.Base(path)), nil
}
