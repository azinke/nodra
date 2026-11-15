//go:build linux

package local

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func platformSupportError() error { return nil }

func findExecutable(command string, environment map[string]string, workDir string) (string, error) {
	if strings.ContainsRune(command, os.PathSeparator) {
		candidate := command
		if !filepath.IsAbs(candidate) {
			candidate = filepath.Join(workDir, candidate)
		}
		return executableFile(candidate)
	}

	path, exists := lookupEnvironment(environment, "PATH")
	if !exists {
		path = "/usr/local/bin:/usr/bin:/bin"
	}
	directories := filepath.SplitList(path)
	if path == "" {
		// POSIX: an explicitly empty PATH is one zero-length prefix, which
		// means the working directory. filepath.SplitList returns nothing.
		directories = []string{""}
	}
	for _, directory := range directories {
		if directory == "" {
			directory = workDir
		} else if !filepath.IsAbs(directory) {
			directory = filepath.Join(workDir, directory)
		}
		candidate, err := executableFile(filepath.Join(directory, command))
		if err == nil && candidate != "" {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("executable was not found on PATH")
}

func executableFile(candidate string) (string, error) {
	info, err := os.Stat(candidate)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return "", nil
	}
	absolute, err := filepath.Abs(candidate)
	if err != nil {
		return "", err
	}
	return absolute, nil
}
