package oci

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestServiceCommandEntrypointAndDockerOptions(t *testing.T) {
	for _, entrypoint := range [][]string{{""}, {"sh", "-c"}} {
		t.Run(fmt.Sprint(entrypoint), func(t *testing.T) {
			backend, trace := serviceTestBackend(t, "")
			backend.platform = "linux/amd64"
			job := workflow.Job{
				ID: "job", Action: workflow.Command{Image: "client", Path: "sh"},
				Services: []workflow.Service{{
					Image: "redis", Command: []string{"server", "argument with spaces"},
					Entrypoint: entrypoint, Platform: "linux/arm64", User: "1000:1001",
				}},
			}
			if _, err := backend.Execute(context.Background(), engine.JobInvocation{Job: job, Workspace: t.TempDir()}, engine.JobOutput{}); err != nil {
				t.Fatal(err)
			}
			calls, _ := serviceCalls(t, trace)
			args := calls[1]
			tail := append([]string{"redis"}, entrypoint[1:]...)
			tail = append(tail, "server", "argument with spaces")
			if optionValue(args, "--platform") != "linux/arm64" || optionValue(args, "--user") != "1000:1001" ||
				optionValue(args, "--entrypoint") != entrypoint[0] ||
				!reflect.DeepEqual(args[len(args)-len(tail):], tail) {
				t.Fatalf("service command arguments = %#v", args)
			}
		})
	}
}

func TestOnlyAllowlistedServiceImagesRunPrivileged(t *testing.T) {
	backend, trace := serviceTestBackend(t, "")
	backend.requireImage = true
	backend.privilegedServices = servicePrivileges([]string{"docker.io/library/docker:28-dind"})
	job := workflow.Job{
		ID: "build", Action: workflow.Command{Image: "docker.io/library/docker:28-cli", Path: "sh"},
		Services: []workflow.Service{
			{Image: "docker.io/library/docker:28-dind", Aliases: []string{"docker"}},
			{Image: "docker:28-dind", Aliases: []string{"other"}},
		},
	}
	if _, err := backend.Execute(context.Background(), engine.JobInvocation{Job: job, Workspace: t.TempDir()}, engine.JobOutput{}); err != nil {
		t.Fatal(err)
	}
	calls, _ := serviceCalls(t, trace)
	privileged := 0
	for _, call := range calls {
		if !slices.Contains(call, "--privileged") {
			continue
		}
		privileged++
		if !slices.Contains(call, "--detach") || !slices.Contains(call, "docker.io/library/docker:28-dind") {
			t.Fatalf("unexpected privileged invocation %q", call)
		}
	}
	if privileged != 1 {
		t.Fatalf("OCI calls = %q, want one privileged service", calls)
	}
	if _, err := New(&localBackend{}, Options{PrivilegedServices: []string{"docker:28-dind"}}); err == nil {
		t.Fatal("legacy backend accepted privileged services")
	}
	for _, images := range [][]string{{"docker:*"}, {"docker:28-dind", "docker:28-dind"}} {
		if _, err := New(&localBackend{}, Options{RequireImage: true, PrivilegedServices: images}); err == nil {
			t.Fatalf("invalid privileged service allowlist accepted: %q", images)
		}
	}
}

func TestServicePullPolicies(t *testing.T) {
	for _, test := range []struct {
		name                                   string
		policies                               []string
		present, pullFails, offline, wantError bool
		wantPull                               bool
	}{
		{name: "always", policies: []string{"always"}, present: true, wantPull: true},
		{name: "cached", policies: []string{"if-not-present"}, present: true},
		{name: "missing", policies: []string{"if-not-present"}, wantPull: true},
		{name: "never missing", policies: []string{"never"}, wantError: true},
		{name: "never cached", policies: []string{"never"}, present: true},
		{name: "fallback", policies: []string{"always", "if-not-present"}, present: true, pullFails: true, wantPull: true},
		{name: "pull failure", policies: []string{"always"}, pullFails: true, wantError: true, wantPull: true},
		{name: "offline always", policies: []string{"always"}, offline: true},
		{name: "default", present: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend, trace := serviceTestBackend(t, "")
			backend.offline = test.offline
			path := backend.runtime
			script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
if [ "$1" = image ]; then
  [ %q = true ] && exit 0
  exit 1
fi
if [ "$1" = pull ] && [ %q = true ]; then exit 2; fi
exit 0
`, trace, fmt.Sprint(test.present), fmt.Sprint(test.pullFails))
			if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			_, err := backend.pullServiceImage(context.Background(), path, environmentList(backend.jobClientEnvironment(backend.environment)),
				workflow.Service{Image: "redis", PullPolicy: test.policies}, nil)
			if (err != nil) != test.wantError {
				t.Fatalf("pull error = %v, want error %v", err, test.wantError)
			}
			data, readErr := os.ReadFile(trace)
			if readErr != nil && !os.IsNotExist(readErr) {
				t.Fatal(readErr)
			}
			if strings.Contains(string(data), "pull redis") != test.wantPull {
				t.Fatalf("runtime calls = %s", data)
			}
			if test.offline && len(data) > 0 {
				t.Fatalf("offline policy invoked runtime: %s", data)
			}
		})
	}
}

func TestServiceReadinessExecutionCleanup(t *testing.T) {
	for _, mode := range []string{"inspect-fail", "readiness-timeout"} {
		t.Run(mode, func(t *testing.T) {
			backend, trace := serviceTestBackend(t, mode)
			job := workflow.Job{ID: "job", Action: workflow.Command{Image: "client", Path: "sh"},
				Services: []workflow.Service{{Image: "redis"}}}
			ctx := context.Background()
			if mode == "readiness-timeout" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
				defer cancel()
			}
			result, err := backend.Execute(ctx, engine.JobInvocation{Job: job, Workspace: t.TempDir()}, engine.JobOutput{})
			if mode == "inspect-fail" && (err != nil || result.FailureKind != workflow.FailureRunnerSystem) ||
				mode == "readiness-timeout" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("readiness setup/cancellation = %+v, %v", result, err)
			}
			calls, _ := serviceCalls(t, trace)
			if len(calls) != 6 || calls[2][0] != "inspect" || calls[3][0] != "rm" || calls[4][0] != "rm" ||
				!reflect.DeepEqual(calls[5][:2], []string{"network", "rm"}) {
				t.Fatalf("readiness cleanup calls = %#v", calls)
			}
		})
	}
}

func TestServiceEntrypointSuppressesImageCommand(t *testing.T) {
	for _, entrypoint := range [][]string{{""}, {"sh", "-c"}} {
		t.Run(fmt.Sprint(entrypoint), func(t *testing.T) {
			backend, trace := serviceTestBackend(t, "")
			job := workflow.Job{ID: "job", Action: workflow.Command{Image: "client", Path: "sh"},
				Services: []workflow.Service{{Image: "redis", Entrypoint: entrypoint}}}
			if _, err := backend.Execute(context.Background(), engine.JobInvocation{Job: job, Workspace: t.TempDir()}, engine.JobOutput{}); err != nil {
				t.Fatal(err)
			}
			calls, _ := serviceCalls(t, trace)
			args := calls[1]
			want := append([]string{"redis"}, entrypoint[1:]...)
			if !reflect.DeepEqual(args[len(args)-len(want):], want) {
				t.Fatalf("entrypoint received unexpected image CMD: %#v", args)
			}
		})
	}
}

func TestServicePullPlatformAndFailurePreflight(t *testing.T) {
	for _, mode := range []string{"", "pull-fail"} {
		t.Run(mode, func(t *testing.T) {
			backend, trace := serviceTestBackend(t, mode)
			backend.offline = false
			job := workflow.Job{ID: "job", Action: workflow.Command{Image: "client", Path: "sh"},
				Services: []workflow.Service{{Image: "redis", Platform: "linux/arm64", PullPolicy: []string{"always"}}}}
			var output bytes.Buffer
			result, err := backend.Execute(context.Background(), engine.JobInvocation{Job: job, Workspace: t.TempDir()}, engine.JobOutput{Diagnostics: &output})
			failed := result.FailureKind == workflow.FailureRunnerSystem && strings.Contains(output.String(), `pull service "redis": `)
			if err != nil || failed != (mode == "pull-fail") {
				t.Fatalf("pull result = %+v, %v, output %q", result, err, output.String())
			}
			calls, _ := serviceCalls(t, trace)
			if !reflect.DeepEqual(calls[1], []string{"pull", "--platform", "linux/arm64", "redis"}) {
				t.Fatalf("platform not passed to pull: %#v", calls)
			}
			if mode == "pull-fail" {
				for _, call := range calls {
					if call[0] == "network" || call[0] == "run" {
						t.Fatalf("setup occurred after failed preflight pull: %#v", calls)
					}
				}
			}
		})
	}
}

func TestServiceReadinessOptionsValidateBeforeSetup(t *testing.T) {
	for name, service := range map[string]workflow.Service{
		"command":        {Image: "redis", Command: []string{"bad\x00arg"}},
		"entrypoint":     {Image: "redis", Entrypoint: []string{"bad\x00entry"}},
		"pull policy":    {Image: "redis", PullPolicy: []string{"sometimes"}},
		"readiness port": {Image: "redis", Variables: map[string]string{"HEALTHCHECK_TCP_PORT": "65536"}},
		"platform":       {Image: "redis", Platform: "bad platform"},
		"user":           {Image: "redis", User: "--bad"},
	} {
		t.Run(name, func(t *testing.T) {
			backend, trace := serviceTestBackend(t, "")
			job := workflow.Job{ID: "job", Action: workflow.Command{Image: "client", Path: "sh"}, Services: []workflow.Service{service}}
			if err := backend.startServices(context.Background(), backend.runtime, job, "", "job", t.TempDir(), engine.JobOutput{}, &serviceResources{}); err == nil {
				t.Fatal("invalid options accepted")
			}
			if _, err := os.Stat(trace); !os.IsNotExist(err) {
				t.Fatalf("runtime invoked before options validation: %v", err)
			}
		})
	}
}

func TestServiceReadinessPortSelection(t *testing.T) {
	inspection := serviceInspection{}
	inspection.Config.ExposedPorts = make(map[string]json.RawMessage)
	for port := 1; port <= 25; port++ {
		inspection.Config.ExposedPorts[fmt.Sprintf("%d/tcp", port)] = nil
	}
	inspection.Config.ExposedPorts["26/udp"] = nil
	ports, err := serviceTCPPorts(inspection, nil, nil)
	if err != nil || len(ports) != 20 || ports[0] != 1 || ports[19] != 20 {
		t.Fatalf("TCP ports = %v, %v", ports, err)
	}
	ports, err = serviceTCPPorts(inspection, map[string]string{"HEALTHCHECK_TCP_PORT": "25"}, nil)
	if err != nil || !reflect.DeepEqual(ports, []int{25}) {
		t.Fatalf("override ports = %v, %v", ports, err)
	}
	ports, err = serviceTCPPorts(inspection, nil, []int{5432, 5433})
	if err != nil || !reflect.DeepEqual(ports, []int{5432, 5433}) {
		t.Fatalf("explicit ports = %v, %v", ports, err)
	}
}

func TestServiceReadiness(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	for _, mode := range []string{"ready", "override", "timeout", "cancel", "inspect-fail", "malformed", "no-tcp", "inspect-timeout"} {
		t.Run(mode, func(t *testing.T) {
			backend, trace := serviceTestBackend(t, "")
			inspection := fmt.Sprintf(`[{"Config":{"ExposedPorts":{"%d/tcp":{},"1/udp":{}}},"NetworkSettings":{"Networks":{"test-network":{"IPAddress":"127.0.0.1"}}}}]`, port)
			if mode == "timeout" || mode == "cancel" {
				inspection = `[{"Config":{"ExposedPorts":{"1/tcp":{}}},"NetworkSettings":{"Networks":{"test-network":{"IPAddress":"127.0.0.1"}}}}]`
			}
			if mode == "no-tcp" || mode == "override" {
				inspection = `[{"NetworkSettings":{"Networks":{"test-network":{"IPAddress":"127.0.0.1"}}}}]`
			}
			if mode == "malformed" {
				inspection = "not-json"
			}
			path := filepath.Join(t.TempDir(), "runtime")
			script := fmt.Sprintf(`#!/bin/sh
trace=%q
printf 'call' >> "$trace"
for arg do printf ' <%%s>' "$arg" >> "$trace"; done
printf '\n' >> "$trace"
if [ "$1" = inspect ]; then
  [ %q = inspect-fail ] && exit 7
  [ %q = inspect-timeout ] && exec /bin/sleep 10
  printf '%%s\n' %q
fi
exit 0
`, trace, mode, mode, inspection)
			if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if mode == "cancel" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 20*time.Millisecond)
				defer cancel()
			}
			resources := serviceResources{network: "test-network", containers: []string{"service"}}
			services := []workflow.Service{{Image: "redis"}}
			if mode == "override" {
				services[0].Variables = map[string]string{"HEALTHCHECK_TCP_PORT": fmt.Sprint(port)}
			}
			var stderr bytes.Buffer
			start := time.Now()
			err := backend.waitServicesUsing(ctx, path, backend.environment, services, &resources, &stderr, 50*time.Millisecond,
				func(ctx context.Context, _ string, _ []string, _ serviceInspection, address string, ports []int) error {
					return waitServiceTCP(ctx, address, ports)
				})
			if time.Since(start) > time.Second {
				t.Fatal("readiness was not bounded")
			}
			switch mode {
			case "cancel":
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("cancel error = %v", err)
				}
			case "inspect-fail", "malformed":
				if err == nil {
					t.Fatal("inspection setup error was suppressed")
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
				wantWarning := mode == "timeout" || mode == "no-tcp" || mode == "inspect-timeout"
				if strings.Contains(stderr.String(), "WARNING:") != wantWarning {
					t.Fatalf("warnings = %q", stderr.String())
				}
			}
			if err := backend.cleanup(path, "job", workflow.Command{Image: "client"}, "", false, nil, resources); err != nil {
				t.Fatal(err)
			}
			calls, _ := serviceCalls(t, trace)
			if len(calls) != 4 || !reflect.DeepEqual(calls[2], []string{"rm", "--force", "--volumes", "service"}) ||
				!reflect.DeepEqual(calls[3], []string{"network", "rm", "test-network"}) {
				t.Fatalf("readiness cleanup = %#v", calls)
			}
		})
	}
}
