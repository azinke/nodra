package oci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

type serviceResources struct {
	network    string
	containers []string
	logs       []serviceLog
	logBudget  *serviceLogBudget
}

const serviceWaitTimeout = 30 * time.Second

func servicePrivileges(images []string) map[string]bool {
	if len(images) == 0 {
		return nil
	}
	result := make(map[string]bool, len(images))
	for _, image := range images {
		result[image] = true
	}
	return result
}

func validatePrivilegedServices(images []string) error {
	if len(images) > 100 {
		return errors.New("OCI privileged service allowlist accepts at most 100 exact images")
	}
	seen := make(map[string]bool, len(images))
	for _, image := range images {
		if image == "" || len(image) > 512 || strings.HasPrefix(image, "-") || strings.ContainsAny(image, "\x00\r\n\t *?[") {
			return fmt.Errorf("invalid privileged service image %q", image)
		}
		if seen[image] {
			return fmt.Errorf("duplicate privileged service image %q", image)
		}
		seen[image] = true
	}
	return nil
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
	for _, diagnostic := range serviceOptionDiagnostics(job) {
		return errors.New(diagnostic.Message)
	}
	environment := cloneEnvironment(backend.environment)
	forwarded := make(map[string]bool, len(environment)+len(job.Action.Env))
	for name := range environment {
		if !strings.EqualFold(name, "PATH") {
			forwarded[name] = true
		}
	}
	for name, value := range job.Action.Env {
		setEnvironment(environment, name, value)
		setForwarded(forwarded, name)
	}
	managedImages := make([]bool, len(job.Services))
	clientEnvironment := environmentList(backend.jobClientEnvironment(environment))
	for index, service := range job.Services {
		managed, err := backend.pullServiceImage(ctx, runtimePath, clientEnvironment, service, output.Stderr)
		if err != nil {
			return err
		}
		managedImages[index] = managed
	}

	resources.network = jobName + "-network"
	args := []string{"network", "create"}
	if runID != "" {
		args = append(args, "--label", runLabel+"="+runID)
	}
	args = append(args, resources.network)
	command := exec.CommandContext(ctx, runtimePath, args...)
	configureRunCommand(command)
	command.Env, command.Stderr = clientEnvironment, output.Stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("create service network: %w", err)
	}

	for index, service := range job.Services {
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
		for _, port := range service.Ports {
			args = append(args, "--expose", fmt.Sprintf("%d/tcp", port))
		}
		if backend.privilegedServices[service.Image] {
			args = append(args, "--privileged")
		}
		for _, alias := range service.Aliases {
			args = append(args, "--network-alias", alias)
		}
		if backend.offline || len(service.PullPolicy) > 0 || managedImages[index] {
			args = append(args, "--pull=never")
		}
		platform := backend.platform
		if service.Platform != "" {
			platform = service.Platform
		}
		if platform != "" {
			args = append(args, "--platform", platform)
		}
		if service.User != "" {
			args = append(args, "--user", service.User)
		}
		if len(service.Entrypoint) > 0 {
			args = append(args, "--entrypoint", service.Entrypoint[0])
		}
		args = appendLimits(args, backend.serviceLimits)

		serviceEnvironment := cloneEnvironment(environment)
		serviceForwarded := make(map[string]bool, len(forwarded)+len(service.Variables))
		for name := range forwarded {
			serviceForwarded[name] = true
		}
		for name, value := range service.Variables {
			setEnvironment(serviceEnvironment, name, strings.ReplaceAll(value, workflow.WorkspacePlaceholder, containerWorkspace))
			setForwarded(serviceForwarded, name)
		}
		variables := containerEnvironmentArguments(serviceEnvironment, serviceForwarded, nil, backend.isolatesJobEnvironment())
		for _, name := range variables {
			args = append(args, "--env", name)
		}
		args = append(args, service.Image)
		if len(service.Entrypoint) > 1 {
			args = append(args, service.Entrypoint[1:]...)
		}
		args = append(args, service.Command...)
		command := exec.CommandContext(ctx, runtimePath, args...)
		configureRunCommand(command)
		command.Env, command.Stderr = environmentList(backend.jobClientEnvironment(serviceEnvironment)), output.Stderr
		if err := command.Run(); err != nil {
			return fmt.Errorf("start service %q: %w", service.Image, err)
		}
		if diagnosticOutput(output) != nil {
			if resources.logBudget == nil {
				resources.logBudget = &serviceLogBudget{remaining: maxTotalServiceLogBytes}
			}
			label := strconv.Quote(service.Image)
			if len(service.Aliases) > 0 {
				aliases := make([]string, 0, len(service.Aliases))
				for _, alias := range service.Aliases {
					aliases = append(aliases, strconv.Quote(alias))
				}
				label += " as " + strings.Join(aliases, ", ")
			}
			resources.logs = append(resources.logs, serviceLog{
				name: name, label: label, environment: command.Env,
				collector: startServiceLogs(ctx, runtimePath, command.Env, name, true, resources.logBudget),
			})
		}
	}
	return backend.waitServices(ctx, runtimePath, environment, job.Services, resources, output.Stderr, serviceWaitTimeout)
}

func serviceOptionDiagnostics(job workflow.Job) []workflow.Diagnostic {
	var diagnostics []workflow.Diagnostic
	for index, service := range job.Services {
		add := func(message string) {
			diagnostics = append(diagnostics, workflow.Diagnostic{
				Severity: workflow.SeverityError, Code: "oci.services.options", JobID: job.ID,
				Message: fmt.Sprintf("service %d: %s", index+1, message),
			})
		}
		for _, values := range [][]string{service.Command, service.Entrypoint, {service.Platform, service.User}} {
			for _, value := range values {
				if strings.ContainsRune(value, 0) {
					add("command, entrypoint, platform and user must be NUL-free")
				}
			}
		}
		for _, policy := range service.PullPolicy {
			if policy != "always" && policy != "if-not-present" && policy != "never" {
				add("pull policy must be always, if-not-present or never")
			}
		}
		for _, port := range service.Ports {
			if port < 1 || port > 65535 {
				add("ports must contain TCP ports from 1 to 65535")
			}
		}
		if service.Platform != "" {
			parts := strings.Split(service.Platform, "/")
			valid := len(parts) == 2 || len(parts) == 3
			for _, part := range parts {
				valid = valid && part != "" && !strings.HasPrefix(part, "-") && !strings.ContainsAny(part, "\x00\r\n\t ,")
			}
			if !valid {
				add("platform must have the form os/architecture[/variant]")
			}
		}
		if service.User != "" {
			parts := strings.Split(service.User, ":")
			valid := len(parts) <= 2
			for _, part := range parts {
				valid = valid && part != "" && !strings.HasPrefix(part, "-")
				for _, character := range part {
					valid = valid && (character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' || strings.ContainsRune("_.-", character))
				}
			}
			if !valid {
				add("user must be a username or UID, optionally followed by :group or :GID")
			}
		}
		variables := cloneEnvironment(job.Action.Env)
		for name, value := range service.Variables {
			variables[name] = value
		}
		if _, err := serviceTCPPorts(serviceInspection{}, variables, service.Ports); err != nil {
			add(err.Error())
		}
	}
	return diagnostics
}

func (backend *Backend) pullServiceImage(ctx context.Context, runtimePath string, environment []string, service workflow.Service, stderr io.Writer) (bool, error) {
	platform := service.Platform
	if platform == "" {
		platform = backend.platform
	}
	managed, err := backend.prepareImage(ctx, runtimePath, service.Image, platform, false, service.PullPolicy, environment, stderr)
	if err != nil {
		return false, fmt.Errorf("pull service %q: %w", service.Image, err)
	}
	return managed, nil
}

type serviceInspection struct {
	ID    string `json:"Id"`
	State struct {
		Pid    int
		Status string
	}
	Config struct {
		ExposedPorts map[string]json.RawMessage
	}
	NetworkSettings struct {
		Networks map[string]struct {
			IPAddress         string
			GlobalIPv6Address string
		}
	}
}

// Like Runner, readiness means any of the first 20 exposed TCP ports accepts a
// connection, not application health. No helper image is pulled for this check.
func (backend *Backend) waitServices(ctx context.Context, runtimePath string, environment map[string]string, services []workflow.Service, resources *serviceResources, stderr io.Writer, timeout time.Duration) error {
	return backend.waitServicesUsing(ctx, runtimePath, environment, services, resources, stderr, timeout, probeServiceNamespace)
}

type serviceProbe func(context.Context, string, []string, serviceInspection, string, []int) error

func (backend *Backend) waitServicesUsing(ctx context.Context, runtimePath string, environment map[string]string, services []workflow.Service, resources *serviceResources, stderr io.Writer, timeout time.Duration, probe serviceProbe) error {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	command := exec.CommandContext(waitCtx, runtimePath, append([]string{"inspect"}, resources.containers...)...)
	configureRunCommand(command)
	command.Env = environmentList(backend.jobClientEnvironment(environment))
	data, err := command.Output()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if waitCtx.Err() != nil {
		serviceWarning(stderr, "service readiness inspection timed out; continuing job")
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect OCI services for readiness: %w", err)
	}
	var inspections []serviceInspection
	if err := json.Unmarshal(data, &inspections); err != nil {
		return fmt.Errorf("decode OCI service inspection: %w", err)
	}
	if len(inspections) != len(services) {
		return errors.New("OCI service inspection returned an unexpected container count")
	}
	type check struct {
		address string
		ports   []int
	}
	checks := make([]check, len(inspections))
	for index, inspection := range inspections {
		if index < len(resources.logs) {
			resources.logs[index].exited = inspection.State.Status == "exited" || inspection.State.Status == "dead"
		}
		variables := cloneEnvironment(environment)
		for name, value := range services[index].Variables {
			variables[name] = value
		}
		ports, err := serviceTCPPorts(inspection, variables, services[index].Ports)
		if err != nil {
			return err
		}
		address := inspection.NetworkSettings.Networks[resources.network].IPAddress
		if address == "" {
			address = inspection.NetworkSettings.Networks[resources.network].GlobalIPv6Address
		}
		checks[index] = check{address: address, ports: ports}
	}
	var group sync.WaitGroup
	var warningMu sync.Mutex
	for index, check := range checks {
		group.Add(1)
		go func(index int, address string, ports []int) {
			defer group.Done()
			probeErr := errors.New("no exposed TCP ports or service network address")
			if len(ports) > 0 && address != "" {
				probeErr = probe(waitCtx, runtimePath, environmentList(backend.jobClientEnvironment(environment)), inspections[index], address, ports)
			}
			if probeErr == nil {
				return
			}
			if ctx.Err() == nil {
				warningMu.Lock()
				serviceWarning(stderr, fmt.Sprintf("service %d readiness unavailable or timed out (%v); continuing job", index+1, probeErr))
				warningMu.Unlock()
			}
		}(index, check.address, check.ports)
	}
	group.Wait()
	return ctx.Err()
}

func serviceWarning(stderr io.Writer, message string) {
	if stderr != nil {
		fmt.Fprintln(stderr, "WARNING:", message)
	}
}

func serviceTCPPorts(inspection serviceInspection, variables map[string]string, explicit []int) ([]int, error) {
	if len(explicit) > 0 {
		return append([]int(nil), explicit...), nil
	}
	if value := variables["HEALTHCHECK_TCP_PORT"]; value != "" {
		port, err := strconv.Atoi(value)
		if err != nil || port < 1 || port > 65535 {
			return nil, errors.New("service HEALTHCHECK_TCP_PORT must be a TCP port from 1 to 65535")
		}
		return []int{port}, nil
	}
	var ports []int
	for key := range inspection.Config.ExposedPorts {
		if !strings.HasSuffix(key, "/tcp") {
			continue
		}
		port, err := strconv.Atoi(strings.TrimSuffix(key, "/tcp"))
		if err != nil || port < 1 || port > 65535 {
			return nil, errors.New("OCI service inspection contains an invalid TCP port")
		}
		ports = append(ports, port)
	}
	sort.Ints(ports)
	if len(ports) > 20 {
		ports = ports[:20]
	}
	return ports, nil
}

func waitServiceTCP(ctx context.Context, address string, ports []int) error {
	for {
		for _, port := range ports {
			dialer := net.Dialer{Timeout: 100 * time.Millisecond}
			connection, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(address, strconv.Itoa(port)))
			if err == nil {
				connection.Close()
				return nil
			}
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
