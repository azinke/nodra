//go:build darwin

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
		if !filepath.IsAbs(command) {
			command = filepath.Join(workDir, command)
		}
		return executableFile(command)
	}
	path, exists := lookupEnvironment(environment, "PATH")
	if !exists {
		path = "/usr/local/bin:/usr/bin:/bin"
	}
	for _, directory := range strings.Split(path, ":") {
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
	return filepath.Abs(candidate)
}
