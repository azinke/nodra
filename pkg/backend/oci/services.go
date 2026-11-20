package oci

import (
	"context"
	"fmt"
	"os/exec"
	"sort"
	"strings"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

type serviceResources struct {
	network    string
	containers []string
}

func runtimeControlVariable(name string) bool {
	name = strings.ToUpper(name)
	switch name {
	case "PATH", "HOME", "TMPDIR", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
		"REGISTRY_AUTH_FILE", "STORAGE_DRIVER", "STORAGE_OPTS":
		return true
	}
	for _, prefix := range []string{"DOCKER_", "CONTAINER_", "CONTAINERS_", "PODMAN_", "XDG_"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func (backend *Backend) startServices(ctx context.Context, runtimePath string, job workflow.Job, runID, jobName, workspace string, output engine.JobOutput, resources *serviceResources) error {
	environment := cloneEnvironment(backend.environment)
	forwarded := make(map[string]bool, len(environment)+len(job.Action.Env))
	for name := range environment {
		if !strings.EqualFold(name, "PATH") {
			forwarded[name] = true
		}
	}
	for name, value := range job.Action.Env {
		setEnvironment(environment, name, value)
		forwarded[name] = true
	}

	resources.network = jobName + "-network"
	args := []string{"network", "create"}
	if runID != "" {
		args = append(args, "--label", runLabel+"="+runID)
	}
	args = append(args, resources.network)
	command := exec.CommandContext(ctx, runtimePath, args...)
	configureRunCommand(command)
	command.Env, command.Stderr = environmentList(backend.clientEnvironment(environment)), output.Stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("create service network: %w", err)
	}

	for _, service := range job.Services {
		name, err := containerName(runID)
		if err != nil {
			return err
		}
		resources.containers = append(resources.containers, name)
		args := []string{"run", "--detach", "--name", name, "--network", resources.network}
		if runID != "" {
			args = append(args, "--label", runLabel+"="+runID)
		}
		args = append(args, backend.workspaceMount(workspace)...)
		args = backend.appendSecurity(args)
		for _, alias := range service.Aliases {
			args = append(args, "--network-alias", alias)
		}
		if backend.offline {
			args = append(args, "--pull=never")
		}
		if backend.platform != "" {
			args = append(args, "--platform", backend.platform)
		}
		args = appendLimits(args, backend.serviceLimits)

		serviceEnvironment := cloneEnvironment(environment)
		serviceForwarded := make(map[string]bool, len(forwarded)+len(service.Variables))
		for name := range forwarded {
			serviceForwarded[name] = true
		}
		for name, value := range service.Variables {
			setEnvironment(serviceEnvironment, name, strings.ReplaceAll(value, workflow.WorkspacePlaceholder, containerWorkspace))
			serviceForwarded[name] = true
		}
		variables := make([]string, 0, len(serviceForwarded))
		for name := range serviceForwarded {
			variables = append(variables, name)
		}
		sort.Strings(variables)
		for _, name := range variables {
			args = append(args, "--env", name)
		}
		args = append(args, service.Image)
		command := exec.CommandContext(ctx, runtimePath, args...)
		configureRunCommand(command)
		command.Env, command.Stderr = environmentList(backend.clientEnvironment(serviceEnvironment)), output.Stderr
		if err := command.Run(); err != nil {
			return fmt.Errorf("start service %q: %w", service.Image, err)
		}
	}
	return nil
}
