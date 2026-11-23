package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// copyTree copies the contents of src into the existing directory dst without
// following symlinks. Paths in exclude are skipped, and include, when set,
// selects entries by their path relative to src. Sockets, devices and pipes
// are skipped.
func copyTree(ctx context.Context, src, dst string, exclude map[string]struct{}, include func(rel string, dir bool) bool) error {
	type directory struct {
		path  string
		mode  fs.FileMode
		mtime time.Time
	}
	var directories []directory
	err := filepath.WalkDir(src, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if path == src {
			return nil
		}
		skip := func() error {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if _, ok := exclude[path]; ok {
			return skip()
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if include != nil && !include(rel, entry.IsDir()) {
			return skip()
		}
		target := filepath.Join(dst, rel)
		switch kind := entry.Type(); {
		case kind.IsDir():
			info, err := entry.Info()
			if err != nil {
				return err
			}
			// Keep the copy writable until its contents are in place.
			if err := os.Mkdir(target, 0700); err != nil {
				return err
			}
			directories = append(directories, directory{target, info.Mode().Perm(), info.ModTime()})
		case kind&fs.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case kind.IsRegular():
			return copyFile(ctx, path, target)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i := len(directories) - 1; i >= 0; i-- {
		directory := directories[i]
		if err := os.Chmod(directory.path, directory.mode); err != nil {
			return err
		}
		if err := os.Chtimes(directory.path, directory.mtime, directory.mtime); err != nil {
			return err
		}
	}
	return nil
}

// copyFile copies a regular file with its permission bits and modification
// time. Copying between *os.File values lets the kernel clone or offload data.
func copyFile(ctx context.Context, src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	err = errors.Join(copyChunks(ctx, out, in), out.Chmod(info.Mode().Perm()), out.Close())
	if err != nil {
		return err
	}
	return os.Chtimes(dst, info.ModTime(), info.ModTime())
}

// copyChunks copies in bounded chunks, checking cancellation between them.
// io.CopyN keeps the *os.File fast paths (copy_file_range, sendfile).
func copyChunks(ctx context.Context, out, in *os.File) error {
	const chunk = 8 << 20
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := io.CopyN(out, in, chunk); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// removeAll removes path, granting the owner access to read-only directories
// when a first attempt is denied.
func removeAll(path string) error {
	err := os.RemoveAll(path)
	if err == nil || !errors.Is(err, fs.ErrPermission) {
		return err
	}
	_ = filepath.WalkDir(path, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			_ = os.Chmod(path, 0700)
		}
		return nil
	})
	return os.RemoveAll(path)
}

// gitFiles selects tracked and untracked, non-ignored files, including those
// of initialized submodules. Untracked nested repositories are skipped.
func gitFiles(ctx context.Context, source string) (func(string, bool) bool, error) {
	files, directories := map[string]bool{}, map[string]bool{}
	count := 0
	if err := listGitFiles(ctx, source, "", 0, &count, files, directories); err != nil {
		return nil, err
	}
	return func(rel string, dir bool) bool {
		if dir {
			return directories[rel]
		}
		return files[rel]
	}, nil
}

// CopyGitTree copies selected working tree files into a new target directory.
// The target's parent must already exist. Repository metadata is excluded.
func CopyGitTree(ctx context.Context, source, target string) error {
	include, err := gitFiles(ctx, source)
	if err != nil {
		return err
	}
	return copyNewTree(ctx, source, target, include)
}

// CopySourceTree copies a prepared source tree into a new target directory.
func CopySourceTree(ctx context.Context, source, target string) error {
	return copyNewTree(ctx, source, target, nil)
}

func copyNewTree(ctx context.Context, source, target string, include func(string, bool) bool) (err error) {
	if err := os.Mkdir(target, 0700); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(target))
		}
	}()
	return copyTree(ctx, source, target, nil, include)
}

func gitFileList(ctx context.Context, source string, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	command := exec.CommandContext(ctx, "git", append([]string{"-C", source, "-c", "core.fsmonitor=false", "ls-files", "-z"}, args...)...)
	// Source selection belongs to source, including when the caller is a hook
	// with a temporary index or repository environment. The staged-input adapter
	// has already frozen that explicit index into its own checkout.
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE", "GIT_PREFIX":
		default:
			command.Env = append(command.Env, entry)
		}
	}
	command.Env = append(command.Env, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1")
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		return "", fmt.Errorf("list git files in %s: %w: %s", source, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

func listGitFiles(ctx context.Context, source, prefix string, depth int, count *int, files, directories map[string]bool) error {
	selected, err := gitFileList(ctx, source, "--cached", "--others", "--exclude-standard")
	if err != nil {
		return err
	}
	markFile := func(rel string) {
		files[rel] = true
		for parent := filepath.Dir(rel); parent != "." && !directories[parent]; parent = filepath.Dir(parent) {
			directories[parent] = true
		}
	}
	for name := range strings.SplitSeq(selected, "\x00") {
		if name == "" || strings.HasSuffix(name, "/") {
			continue
		}
		name = filepath.FromSlash(name)
		markFile(filepath.Join(prefix, name))
	}
	if info, err := os.Lstat(filepath.Join(source, ".gitmodules")); err != nil || !info.Mode().IsRegular() {
		return nil
	}
	staged, err := gitFileList(ctx, source, "--stage")
	if err != nil {
		return err
	}
	for entry := range strings.SplitSeq(staged, "\x00") {
		if !strings.HasPrefix(entry, "160000 ") {
			continue
		}
		mode, name, ok := strings.Cut(entry, "\t")
		name = filepath.FromSlash(name)
		if !ok || !strings.HasSuffix(mode, " 0") || !filepath.IsLocal(name) {
			continue
		}
		child := filepath.Join(source, name)
		if info, err := os.Lstat(filepath.Join(child, ".git")); err != nil || !info.IsDir() && !info.Mode().IsRegular() {
			continue
		}
		if depth >= 8 || *count >= 128 {
			return errors.New("git source exceeds its submodule count or nesting limit")
		}
		(*count)++
		if resolved, err := filepath.EvalSymlinks(child); err != nil || resolved != child {
			return fmt.Errorf("git submodule %q must be a real directory inside its source", name)
		}
		if err := listGitFiles(ctx, child, filepath.Join(prefix, name), depth+1, count, files, directories); err != nil {
			return err
		}
	}
	return nil
}
