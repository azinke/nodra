package oci

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func runServiceNamespaceProbe(pid int, id, address string, ports []int, timeout time.Duration) int {
	runtime.LockOSThread()
	// This function runs in its own goroutine. Leaving the thread locked makes
	// Go retire it on return, so the namespace cannot leak to an embedding caller.
	process, err := os.Open(fmt.Sprintf("/proc/%d", pid))
	if err != nil {
		return 3
	}
	defer process.Close()
	processPath := fmt.Sprintf("/proc/self/fd/%d", process.Fd())
	cgroup, err := os.ReadFile(processPath + "/cgroup")
	if err != nil || !strings.Contains(string(cgroup), id) {
		return 3
	}
	namespace, err := os.Open(processPath + "/ns/net")
	if err != nil {
		return 3
	}
	defer namespace.Close()
	if err := unix.Setns(int(namespace.Fd()), unix.CLONE_NEWNET); err != nil {
		return 3
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if waitServiceTCP(ctx, address, ports) != nil {
		return 1
	}
	return 0
}

func localServiceNamespace(inspection serviceInspection) bool {
	if inspection.State.Pid <= 0 || len(inspection.ID) != 64 {
		return false
	}
	for _, character := range inspection.ID {
		if !strings.ContainsRune("0123456789abcdef", character) {
			return false
		}
	}
	cgroup, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", inspection.State.Pid))
	return err == nil && strings.Contains(string(cgroup), inspection.ID)
}

func probeServiceNamespace(ctx context.Context, runtimePath string, environment []string, inspection serviceInspection, address string, ports []int) error {
	ctx, cancel := context.WithTimeout(ctx, serviceWaitTimeout)
	defer cancel()
	if !localServiceNamespace(inspection) {
		return errors.New("cannot verify a local service network namespace")
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) <= 0 {
		return context.DeadlineExceeded
	}
	timeout := time.Until(deadline)
	if timeout > serviceWaitTimeout {
		timeout = serviceWaitTimeout
	}
	values := make([]string, len(ports))
	for index, port := range ports {
		values[index] = strconv.Itoa(port)
	}
	args := []string{serviceProbeArgument, strconv.Itoa(inspection.State.Pid), inspection.ID, address, strings.Join(values, ","), timeout.String()}
	command := exec.CommandContext(ctx, executable, args...)
	configureRunCommand(command)
	command.Env = environment
	err = command.Run()
	var exitError *exec.ExitError
	// Podman's existing rootless user namespace grants permission to enter its
	// service network namespace. Rootful runtimes use existing host permissions.
	if errors.As(err, &exitError) && exitError.ExitCode() == 3 && ctx.Err() == nil && strings.EqualFold(filepath.Base(runtimePath), "podman") {
		command = exec.CommandContext(ctx, runtimePath, append([]string{"unshare", executable}, args...)...)
		configureRunCommand(command)
		command.Env = environment
		err = command.Run()
	}
	return err
}
