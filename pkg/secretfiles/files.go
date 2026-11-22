package secretfiles

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/azinke/nodra/pkg/secret"
)

type Set struct {
	directory string
	paths     map[string]string
}

// PlatformSupported reports whether restrictive Unix permission modes are available.
func PlatformSupported() bool {
	return runtime.GOOS != "windows"
}

func New(values map[string]secret.Value, names []string) (*Set, error) {
	if len(names) == 0 {
		return nil, nil
	}
	if !PlatformSupported() {
		return nil, errors.New("secret files are unsupported on Windows")
	}
	directory, err := os.MkdirTemp("", "nod-secret-files-")
	if err != nil {
		return nil, fmt.Errorf("create secret file directory: %w", err)
	}
	set := &Set{directory: directory, paths: make(map[string]string, len(names))}
	fail := func(err error) (*Set, error) {
		return nil, errors.Join(err, set.Close())
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		return fail(fmt.Errorf("restrict secret file directory permissions: %w", err))
	}
	for _, name := range names {
		if !secret.ValidEnvName(name) {
			return fail(errors.New("secret file destination is not a valid environment name"))
		}
		if _, exists := set.paths[name]; exists {
			return fail(errors.New("duplicate secret file destination"))
		}
		value, exists := values[name]
		if !exists {
			return fail(fmt.Errorf("secret file value for %q is unavailable", name))
		}
		file := filepath.Join(directory, name)
		content := value.Reveal()
		err := os.WriteFile(file, content, 0o600)
		clear(content)
		if err != nil {
			return fail(fmt.Errorf("write secret file for %q: %w", name, err))
		}
		set.paths[name] = file
	}
	return set, nil
}

func (set *Set) Paths() map[string]string {
	if set == nil || set.directory == "" {
		return nil
	}
	paths := make(map[string]string, len(set.paths))
	for name, path := range set.paths {
		paths[name] = path
	}
	return paths
}

func Validate(paths map[string]string, names []string) error {
	if len(paths) == 0 && len(names) == 0 {
		return nil
	}
	if !PlatformSupported() {
		return errors.New("secret files are unsupported on Windows")
	}
	if len(paths) != len(names) {
		return errors.New("secret file paths do not match declared destinations")
	}
	var directory string
	for _, name := range names {
		if !secret.ValidEnvName(name) {
			return errors.New("secret file destination is not a valid environment name")
		}
		file, exists := paths[name]
		if !exists || !filepath.IsAbs(file) {
			return fmt.Errorf("secret file path for %q is unavailable or not absolute", name)
		}
		info, err := os.Lstat(file)
		if err != nil {
			return fmt.Errorf("inspect secret file for %q: %w", name, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("secret file for %q is not a regular file", name)
		}
		mode := info.Mode().Perm()
		if mode != 0o600 && mode != 0o400 && mode != 0o444 {
			return fmt.Errorf("secret file for %q permissions are too broad", name)
		}
		parent := filepath.Dir(file)
		if directory == "" {
			directory = parent
		} else if parent != directory {
			return errors.New("secret files must share one temporary directory")
		}
		if filepath.Base(file) != name {
			return fmt.Errorf("secret file path for %q has an unexpected name", name)
		}
	}
	if directory != "" {
		info, err := os.Lstat(directory)
		if err != nil {
			return fmt.Errorf("inspect secret file directory: %w", err)
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("secret file directory is not a real directory")
		}
		if info.Mode().Perm()&0o077 != 0 {
			return errors.New("secret file directory permissions are too broad")
		}
	}
	return nil
}

func (set *Set) Close() error {
	if set == nil || set.directory == "" {
		return nil
	}
	directory := set.directory
	set.directory = ""
	set.paths = nil
	if err := os.RemoveAll(directory); err != nil {
		return fmt.Errorf("remove secret file directory: %w", err)
	}
	return nil
}
