//go:build windows

package local

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func platformSupportError() error { return nil }

func findExecutable(command string, environment map[string]string, workDir string) (string, error) {
	ext := filepath.Ext(command)
	if ext != "" && !strings.EqualFold(ext, ".exe") {
		return "", fmt.Errorf("only native .exe commands are supported; scripts require an explicit interpreter")
	}
	if ext == "" {
		command += ".exe"
	}
	if strings.ContainsAny(command, `\/:`) {
		if filepath.VolumeName(command) != "" && !filepath.IsAbs(command) {
			return "", fmt.Errorf("drive-relative executable paths are unsupported")
		}
		if !filepath.IsAbs(command) {
			command = filepath.Join(workDir, command)
		}
		return windowsExecutable(command)
	}

	path, _ := lookupEnvironment(environment, "PATH")
	if path == "" {
		return "", fmt.Errorf("executable was not found: explicit PATH is empty or absent")
	}
	for _, directory := range filepath.SplitList(path) {
		if directory == "" {
			directory = workDir
		} else if filepath.VolumeName(directory) != "" && !filepath.IsAbs(directory) {
			continue
		} else if !filepath.IsAbs(directory) {
			directory = filepath.Join(workDir, directory)
		}
		if found, err := windowsExecutable(filepath.Join(directory, command)); err == nil && found != "" {
			return found, nil
		}
	}
	return "", fmt.Errorf("executable was not found on explicit PATH")
}

func windowsExecutable(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", nil
	}
	return filepath.Abs(path)
}
