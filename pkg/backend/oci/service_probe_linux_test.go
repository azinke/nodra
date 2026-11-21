package oci

import (
	"bytes"
	"context"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestLocalServiceNamespaceRuntime(t *testing.T) {
	runtimePath := os.Getenv("NODRA_TEST_SERVICE_RUNTIME")
	if runtimePath == "" {
		t.Skip("set NODRA_TEST_SERVICE_RUNTIME to opt into local offline OCI integration")
	}
	backend, err := New(&localBackend{}, Options{
		Workspace: t.TempDir(), Runtime: runtimePath, RequireImage: true, Offline: true,
		Environment: map[string]string{"PATH": os.Getenv("PATH")},
	})
	if err != nil {
		t.Fatal(err)
	}
	job := workflow.Job{
		ID: "service-probe-test", Action: workflow.Command{Image: "alpine:3.22", Path: "true"},
		Services: []workflow.Service{{Image: "postgres:16-alpine",
			Variables: map[string]string{"POSTGRES_HOST_AUTH_METHOD": "trust"}}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	var stderr bytes.Buffer
	result, err := backend.Execute(ctx, engine.JobInvocation{Job: job, Workspace: t.TempDir(),
		Identity: engine.JobIdentity{RunID: "nodra-service-probe-test"}}, engine.JobOutput{Stderr: &stderr})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("offline runtime integration = %#v, %v; stderr=%s", result, err, stderr.String())
	}
	if strings.Contains(stderr.String(), "readiness unavailable or timed out") {
		t.Fatalf("namespace probe did not succeed: %s", stderr.String())
	}
}

func TestServiceNamespaceNeverFallsBackToHost(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	inspection := serviceInspection{ID: strings.Repeat("0", 64)}
	inspection.State.Pid = os.Getpid()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	started := time.Now()
	if err := probeServiceNamespace(ctx, "docker", nil, inspection, "127.0.0.1", []int{listener.Addr().(*net.TCPAddr).Port}); err == nil {
		t.Fatal("unverified namespace falsely passed host TCP readiness")
	}
	if time.Since(started) > 100*time.Millisecond {
		t.Fatal("unavailable namespace incurred readiness timeout")
	}
	handled, code := HandleServiceProbe([]string{serviceProbeArgument, strconv.Itoa(os.Getpid()), inspection.ID,
		"127.0.0.1", strconv.Itoa(listener.Addr().(*net.TCPAddr).Port), "100ms"})
	if !handled || code != 3 {
		t.Fatalf("helper accepted an unverified process namespace: %v, %d", handled, code)
	}
}

func TestServiceReadinessAcceptsAnyExposedPort(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := waitServiceTCP(ctx, "127.0.0.1", []int{1, listener.Addr().(*net.TCPAddr).Port}); err != nil {
		t.Fatalf("first unreachable port blocked ready later port: %v", err)
	}
}
