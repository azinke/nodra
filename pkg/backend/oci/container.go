package oci

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

// runLabel marks every job container with its run ID, so containers of
// abandoned runs can be found and removed.
const runLabel = "nod.run"

const cleanupTimeout = 30 * time.Second

func containerName(runID string) (string, error) {
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", fmt.Errorf("name container: %w", err)
	}
	prefix := runID
	if len(prefix) > 12 {
		prefix = prefix[:12]
	}
	if prefix == "" {
		prefix = "job"
	}
	return "nod-" + prefix + "-" + hex.EncodeToString(suffix[:]), nil
}

// cleanup removes all containers before restoring ownership of their shared
// workspace. An attempt workspace whose containers may still run is busy.
func (backend *Backend) cleanup(runtimePath, name string, action workflow.Command, workspace string, isolated bool, environment []string, resources serviceResources, attached ...bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	containerErr := removeContainers(ctx, runtimePath, environment, name)
	for index := len(resources.containers) - 1; index >= 0; index-- {
		containerErr = errors.Join(containerErr, removeContainers(ctx, runtimePath, environment, resources.containers[index]))
	}
	var networkErr error
	if resources.network != "" {
		networkErr = removeNetwork(ctx, runtimePath, environment, resources.network)
	}
	if containerErr != nil {
		// A disconnected exec may still be alive. Even legacy shared-workspace
		// execution must confirm container removal after any attachment.
		if isolated || backend.requireImage || len(attached) > 0 && attached[0] {
			return errors.Join(fmt.Errorf("%w: %v", engine.ErrWorkspaceBusy, containerErr), networkErr)
		}
		if resources.network != "" {
			return errors.Join(containerErr, networkErr)
		}
		// Preserve the existing shared-workspace behavior for jobs without services.
		return nil
	}
	if !isolated || !foreignOwned(workspace) {
		return networkErr
	}
	// Restoring the owner of the mount point itself is correct for rootful
	// runtimes (the host user) and rootless ones (container root is the user).
	args := []string{"run", "--rm", "--pull=never", "--user", "0"}
	if platform := backend.commandPlatform(action); platform != "" {
		args = append(args, "--platform", platform)
	}
	args = appendLimits(args, backend.limits)
	args = backend.appendSecurity(args)
	args = append(args, backend.workspaceMount(workspace)...)
	args = append(args,
		"--entrypoint", "sh", action.Image, "-c", `chown -R "$(stat -c %u:%g "$1")" "$1"`, "sh", containerWorkspace,
	)
	command := exec.CommandContext(ctx, runtimePath, args...)
	command.Env = environment
	command.WaitDelay = cleanupGracePeriod
	if err := command.Run(); err != nil {
		return errors.Join(networkErr, fmt.Errorf("restore OCI workspace ownership: %w", err))
	}
	return networkErr
}

func removeNetwork(ctx context.Context, runtimePath string, environment []string, network string) error {
	command := exec.CommandContext(ctx, runtimePath, "network", "rm", network)
	command.Env = environment
	command.WaitDelay = cleanupGracePeriod
	output, err := command.CombinedOutput()
	message := strings.ToLower(string(output))
	name := strings.ToLower(network)
	if err == nil || strings.Contains(message, "no such network: "+name) ||
		strings.Contains(message, "network "+name+" not found") ||
		strings.Contains(message, "unable to find network with name or id "+name+": network not found") {
		return nil
	}
	return fmt.Errorf("remove service network %s: %v: %s", network, err, strings.TrimSpace(string(output)))
}

// removeContainers force-removes containers by name or ID. Containers that
// no longer exist, such as those already removed by --rm, count as removed.
func removeContainers(ctx context.Context, runtimePath string, environment []string, containers ...string) error {
	command := exec.CommandContext(ctx, runtimePath, append([]string{"rm", "--force"}, containers...)...)
	command.Env = environment
	command.WaitDelay = cleanupGracePeriod
	output, err := command.CombinedOutput()
	if err == nil || strings.Contains(strings.ToLower(string(output)), "no such container") && len(containers) == 1 {
		return nil
	}
	return fmt.Errorf("remove container %s: %v: %s", strings.Join(containers, " "), err, strings.TrimSpace(string(output)))
}

// RemoveRunContainers force-removes containers and service networks labeled
// with any of runIDs. It fails when their removal cannot be confirmed.
func (backend *Backend) RemoveRunContainers(ctx context.Context, runIDs []string) error {
	if len(runIDs) == 0 {
		return nil
	}
	runtimePath, err := backend.runtimePath()
	if err != nil {
		return err
	}
	environment := environmentList(backend.jobClientEnvironment(backend.environment))
	for _, runID := range runIDs {
		command := exec.CommandContext(ctx, runtimePath, "ps", "--all", "--quiet", "--filter", "label="+runLabel+"="+runID)
		command.Env = environment
		command.WaitDelay = cleanupGracePeriod
		listed, err := command.Output()
		if err != nil {
			return fmt.Errorf("list containers of run %s: %w", runID, err)
		}
		ids := strings.Fields(string(listed))
		if len(ids) > 0 {
			if err := removeContainers(ctx, runtimePath, environment, ids...); err != nil {
				return fmt.Errorf("run %s: %w", runID, err)
			}
		}
		command = exec.CommandContext(ctx, runtimePath, "network", "ls", "--quiet", "--filter", "label="+runLabel+"="+runID)
		command.Env = environment
		command.WaitDelay = cleanupGracePeriod
		listed, err = command.Output()
		if err != nil {
			return fmt.Errorf("list service networks of run %s: %w", runID, err)
		}
		for _, network := range strings.Fields(string(listed)) {
			if err := removeNetwork(ctx, runtimePath, environment, network); err != nil {
				return fmt.Errorf("run %s: %w", runID, err)
			}
		}
	}
	return nil
}
