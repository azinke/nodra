package oci

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/azinke/nodra/pkg/engine"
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

// cleanup force-removes a job container, whose runtime client may exit (or
// be killed on cancellation) before the container stops. Only once removal is
// confirmed, so nothing writes to it anymore, files the container created in
// an attempt workspace are given back to the user so it can be removed. An
// attempt workspace whose container may still run is reported busy.
func (backend *Backend) cleanup(runtimePath, name, image, workspace string, isolated bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	if err := removeContainers(ctx, runtimePath, name); err != nil {
		if !isolated {
			return nil
		}
		return fmt.Errorf("%w: %v", engine.ErrWorkspaceBusy, err)
	}
	if !isolated || !foreignOwned(workspace) {
		return nil
	}
	// Restoring the owner of the mount point itself is correct for rootful
	// runtimes (the host user) and rootless ones (container root is the user).
	_ = exec.CommandContext(ctx, runtimePath, "run", "--rm", "--pull=never", "--user", "0",
		"--mount", "type=bind,source="+workspace+",target="+containerWorkspace,
		"--entrypoint", "sh", image, "-c", `chown -R "$(stat -c %u:%g "$1")" "$1"`, "sh", containerWorkspace,
	).Run()
	return nil
}

// removeContainers force-removes containers by name or ID. Containers that
// no longer exist, such as those already removed by --rm, count as removed.
func removeContainers(ctx context.Context, runtimePath string, containers ...string) error {
	output, err := exec.CommandContext(ctx, runtimePath, append([]string{"rm", "--force"}, containers...)...).CombinedOutput()
	if err == nil || strings.Contains(strings.ToLower(string(output)), "no such container") && len(containers) == 1 {
		return nil
	}
	return fmt.Errorf("remove container %s: %v: %s", strings.Join(containers, " "), err, strings.TrimSpace(string(output)))
}

// RemoveRunContainers force-removes containers labeled with any of runIDs.
// It fails when the runtime is unavailable, since containers cannot then be
// confirmed absent.
func (backend *Backend) RemoveRunContainers(ctx context.Context, runIDs []string) error {
	if len(runIDs) == 0 {
		return nil
	}
	runtimePath, err := backend.runtimePath()
	if err != nil {
		return err
	}
	for _, runID := range runIDs {
		listed, err := exec.CommandContext(ctx, runtimePath, "ps", "--all", "--quiet", "--filter", "label="+runLabel+"="+runID).Output()
		if err != nil {
			return fmt.Errorf("list containers of run %s: %w", runID, err)
		}
		ids := strings.Fields(string(listed))
		if len(ids) == 0 {
			continue
		}
		if err := removeContainers(ctx, runtimePath, ids...); err != nil {
			return fmt.Errorf("run %s: %w", runID, err)
		}
	}
	return nil
}
