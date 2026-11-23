package settings

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

const defaultJSONWorkflow = "nod.workflow.json"

var gitLabWorkflows = []string{".gitlab-ci.yml", ".gitlab-ci.yaml"}

// DiscoverWorkflow fills implicit workflow settings from searchRoot. The
// resulting file path is relative to the real workspace, even if searchRoot
// is a frozen tree used for a commit or staged run.
func (e *Effective) DiscoverWorkflow(searchRoot string) error {
	implicit := func(key string) bool {
		source := e.Sources[key]
		return source == "default" || source == "discovered"
	}
	s := &e.Settings
	if !implicit("file") {
		if implicit("frontend") && IsConventionalGitLabWorkflow(s.File) {
			s.Frontend, e.Sources["frontend"] = "gitlab", "discovered"
		}
		return nil
	}
	if implicit("frontend") {
		s.Frontend, e.Sources["frontend"] = "json", "default"
		found, err := regularWorkflow(searchRoot, defaultJSONWorkflow)
		if err != nil {
			return err
		}
		if found {
			s.File, e.Sources["file"] = filepath.Join(s.Workspace, defaultJSONWorkflow), "default"
			return nil
		}
	}
	if s.Frontend == "gitlab" || implicit("frontend") {
		name, err := FindGitLabWorkflow(searchRoot)
		if err != nil {
			return err
		}
		if name != "" {
			if implicit("frontend") {
				s.Frontend, e.Sources["frontend"] = "gitlab", "discovered"
			}
			s.File, e.Sources["file"] = filepath.Join(s.Workspace, name), "discovered"
			return nil
		}
	}
	s.File, e.Sources["file"] = defaultWorkflowPath(s.Workspace, s.Frontend), "default"
	return nil
}

// IsConventionalGitLabWorkflow reports whether the path has a GitLab CI basename.
func IsConventionalGitLabWorkflow(path string) bool {
	return slices.Contains(gitLabWorkflows, filepath.Base(path))
}

// FindGitLabWorkflow returns the conventional GitLab CI filename in dir, or
// an empty name when neither conventional file exists.
func FindGitLabWorkflow(dir string) (string, error) {
	for _, candidate := range gitLabWorkflows {
		found, err := regularWorkflow(dir, candidate)
		if err != nil {
			return "", err
		}
		if found {
			return candidate, nil
		}
	}
	return "", nil
}

func defaultWorkflowPath(workspace, frontend string) string {
	name := defaultJSONWorkflow
	if frontend == "gitlab" {
		name = gitLabWorkflows[0]
	}
	return filepath.Join(workspace, name)
}

func regularWorkflow(root, name string) (bool, error) {
	info, err := os.Stat(filepath.Join(root, name))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect workflow %s: %w", name, err)
	}
	return info.Mode().IsRegular(), nil
}
