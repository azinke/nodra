package cli

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/pkg/backend/simulate"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
	"github.com/spf13/cobra"
)

func simulationSettings(cmd *cobra.Command, s settings.Settings) (settings.Settings, error) {
	if s.Isolation == "shared" {
		return s, errors.New("--simulate requires isolated workspaces")
	}
	for _, name := range []string{"detach", "shell-on-failure", "attach-shell", "record-project-artifacts", "artifact-from"} {
		if workflowFlagRequested(cmd.Flags().Lookup(name)) {
			return s, fmt.Errorf("--simulate cannot be combined with --%s", name)
		}
	}
	s.StorageRoot = filepath.Join(s.StorageRoot, "simulation")
	s.ScratchRoot = ""
	s.Pages = false
	return s, nil
}

func simulationBackends(model workflow.Workflow, config *runnerConfig, frontend string) (simulate.Backend, map[string]engine.Backend) {
	backend := simulate.Backend{Fixtures: make(map[string]map[string]string)}
	if frontend == "gitlab" {
		visited := make(map[*workflow.Workflow]bool)
		var add func(model workflow.Workflow)
		add = func(model workflow.Workflow) {
			for _, job := range model.Jobs() {
				trigger := job.Trigger
				if trigger == nil {
					continue
				}
				if trigger.Source != nil {
					for _, source := range trigger.Source.Artifacts {
						if backend.Fixtures[source.JobID] == nil {
							backend.Fixtures[source.JobID] = make(map[string]string)
						}
						backend.Fixtures[source.JobID][source.Path] = "simulated-child:\n  script: echo simulated\n"
					}
				}
				if trigger.Workflow != nil && !visited[trigger.Workflow] {
					visited[trigger.Workflow] = true
					add(*trigger.Workflow)
				}
			}
		}
		add(model)
	}
	backends := map[string]engine.Backend{"local": backend}
	for _, profile := range config.profiles() {
		backends[profile.Backend] = backend
	}
	return backend, backends
}
