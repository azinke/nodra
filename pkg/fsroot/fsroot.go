// Package fsroot writes files and symbolic links beneath an os.Root without
// escaping it.
package fsroot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// MaxLinkBytes bounds the length of a symbolic link target.
const MaxLinkBytes = 4096

// maxLinkDepth bounds the chains of links that WriteLinks orders. Longer chains
// cannot be followed anyway.
const maxLinkDepth = 40

// ValidName reports whether name is a clean, relative, slash-separated path
// naming an entry beneath a root: no empty, "." or ".." elements, no leading
// slash, no backslash and no NUL.
func ValidName(name string) bool {
	return name != "." && fs.ValidPath(name) && !strings.ContainsAny(name, "\\\x00")
}

// ValidLink reports whether a symbolic link at name, a ValidName, may point to
// the slash-separated target: a relative path that stays beneath the root. Any
// ".." elements must come first, because one that follows another element can
// leave the root when that element is itself a link.
func ValidLink(name, target string) bool {
	if target == "" || len(target) > MaxLinkBytes || strings.ContainsAny(target, "\\\x00") ||
		path.IsAbs(target) || filepath.VolumeName(filepath.FromSlash(target)) != "" {
		return false
	}
	depth, descended := strings.Count(name, "/"), false
	for part := range strings.SplitSeq(target, "/") {
		switch part {
		case "", ".":
		case "..":
			if descended || depth == 0 {
				return false
			}
			depth--
		default:
			descended = true
		}
	}
	return true
}

// WriteFile creates name beneath root with mode, streaming its content from
// write. Missing parent directories are created one component at a time with
// mode 0755. A symbolic link in place of a parent is replaced by a directory and
// never followed; any other non-directory parent is an error. An existing
// non-directory entry at name is replaced. The new file is removed if write
// fails, so partial content is never left under name.
func WriteFile(root *os.Root, name string, mode fs.FileMode, write func(io.Writer) error) (resultErr error) {
	return writeFile(root, name, mode, write, true)
}

// CreateFile is like WriteFile but fails if the destination already exists or a
// symbolic link takes the place of a parent.
func CreateFile(root *os.Root, name string, mode fs.FileMode, write func(io.Writer) error) error {
	return writeFile(root, name, mode, write, false)
}

func writeFile(root *os.Root, name string, mode fs.FileMode, write func(io.Writer) error, replace bool) (resultErr error) {
	if root == nil || write == nil {
		return errors.New("write file requires a root and a writer")
	}
	native, err := prepare(root, name, replace)
	if err != nil {
		return err
	}
	file, err := root.OpenFile(native, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode.Perm())
	if err != nil {
		return err
	}
	defer func() {
		resultErr = errors.Join(resultErr, file.Close())
		if resultErr != nil {
			_ = root.Remove(native)
		}
	}()
	// Apply the exact mode regardless of the process umask.
	if err := file.Chmod(mode.Perm()); err != nil {
		return err
	}
	return write(file)
}

// Link is a symbolic link to create at Name, holding Target.
type Link struct{ Name, Target string }

// WriteLinks creates links beneath root, each of which must be a ValidLink. It
// prepares destinations like WriteFile and never follows an entry it replaces.
// Write the files the links may point to first: on Windows, a link leads to a
// directory only if its target exists when it is created. For the same reason,
// a link that leads through another one is created after it.
func WriteLinks(ctx context.Context, root *os.Root, links []Link) error {
	return writeLinks(ctx, root, links, true)
}

// CreateLinks is like WriteLinks but fails if a destination already exists.
func CreateLinks(ctx context.Context, root *os.Root, links []Link) error {
	return writeLinks(ctx, root, links, false)
}

func writeLinks(ctx context.Context, root *os.Root, links []Link, replace bool) error {
	if ctx == nil || root == nil {
		return errors.New("write links requires a context and a root")
	}
	for pass := 0; len(links) > 0; pass++ {
		var pending []Link
		for _, link := range links {
			if err := ctx.Err(); err != nil {
				return err
			}
			if pass < maxLinkDepth {
				if _, err := root.Stat(filepath.FromSlash(path.Join(path.Dir(link.Name), link.Target))); err != nil {
					pending = append(pending, link)
					continue
				}
			}
			if err := writeLink(root, link, replace); err != nil {
				return fmt.Errorf("write link %q: %w", link.Name, err)
			}
		}
		if len(pending) == len(links) {
			// Only dangling links and cycles remain.
			pass = maxLinkDepth
		}
		links = pending
	}
	return nil
}

func writeLink(root *os.Root, link Link, replace bool) error {
	if !ValidLink(link.Name, link.Target) {
		return fmt.Errorf("invalid symbolic link target %q", link.Target)
	}
	native, err := prepare(root, link.Name, replace)
	if err != nil {
		return err
	}
	return root.Symlink(filepath.FromSlash(link.Target), native)
}

// prepare creates the parent directories of name, removes the entry it
// replaces and returns the native form of name.
func prepare(root *os.Root, name string, replace bool) (string, error) {
	if !ValidName(name) {
		return "", fmt.Errorf("invalid file name %q", name)
	}
	parts := strings.Split(name, "/")
	for i := 1; i < len(parts); i++ {
		if err := mkdir(root, filepath.FromSlash(strings.Join(parts[:i], "/")), replace); err != nil {
			return "", err
		}
	}
	native := filepath.FromSlash(name)
	if info, err := root.Lstat(native); err == nil {
		if !replace {
			return "", fmt.Errorf("destination %q already exists: %w", name, fs.ErrExist)
		}
		if info.IsDir() {
			return "", fmt.Errorf("cannot replace directory %q with a file", name)
		}
		if err := root.Remove(native); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return native, nil
}

func mkdir(root *os.Root, name string, replaceLink bool) error {
	err := root.Mkdir(name, 0o755)
	if err == nil || !errors.Is(err, fs.ErrExist) {
		return err
	}
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if replaceLink && info.Mode().Type() == fs.ModeSymlink {
		if err := root.Remove(name); err != nil {
			return err
		}
		return root.Mkdir(name, 0o755)
	}
	if !info.IsDir() {
		return fmt.Errorf("path component %q exists and is not a directory", filepath.ToSlash(name))
	}
	return nil
}
