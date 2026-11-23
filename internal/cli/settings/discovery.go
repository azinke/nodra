package settings

import (
	"fmt"
	"os"
	"path/filepath"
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
		if implicit("frontend") {
			for _, candidate := range gitLabWorkflows {
				if filepath.Base(s.File) == candidate {
					s.Frontend, e.Sources["frontend"] = "gitlab", "discovered"
				}
			}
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
		for _, candidate := range gitLabWorkflows {
			found, err := regularWorkflow(searchRoot, candidate)
			if err != nil {
				return err
			}
			if found {
				if implicit("frontend") {
					s.Frontend, e.Sources["frontend"] = "gitlab", "discovered"
				}
				s.File, e.Sources["file"] = filepath.Join(s.Workspace, candidate), "discovered"
				return nil
			}
		}
	}
	file := defaultJSONWorkflow
	if s.Frontend == "gitlab" {
		file = gitLabWorkflows[0]
	}
	s.File, e.Sources["file"] = filepath.Join(s.Workspace, file), "default"
	return nil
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
