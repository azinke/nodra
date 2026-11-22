package oci

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestServiceLogsCollectedDuringFailedReadiness(t *testing.T) {
	backend, _ := serviceTestBackend(t, "inspect-fail")
	script, err := os.ReadFile(backend.runtime)
	if err != nil {
		t.Fatal(err)
	}
	script = bytes.Replace(script, []byte("\texit 0\n"), []byte("\tif [ \"$1\" = logs ]; then printf 'service application output\\n'; printf ready > \"$trace.logs\"; fi\n\texit 0\n"), 1)
	script = bytes.Replace(script, []byte(`[ "$mode" = inspect-fail ] && exit 7`), []byte(`if [ "$mode" = inspect-fail ]; then
  count=0
  while [ ! -f "$trace.logs" ] && [ "$count" -lt 200 ]; do /bin/sleep 0.005; count=$((count+1)); done
  exit 7
fi`), 1)
	if err := os.WriteFile(backend.runtime, script, 0700); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	_, err = backend.Execute(context.Background(), engine.JobInvocation{Job: workflow.Job{ID: "job", Action: workflow.Command{Image: "client", Path: "sh"}, Services: []workflow.Service{{Image: "redis"}}}, Workspace: t.TempDir()}, engine.JobOutput{Stderr: &output})
	if err == nil || !strings.Contains(output.String(), "service application output") {
		t.Fatalf("logs missing: %v %q", err, output.String())
	}
}

func TestServiceLogCaptureBoundedAndBestEffort(t *testing.T) {
	var output bytes.Buffer
	writer := &serviceLogCollector{cancel: func() {}}
	if n, err := io.WriteString(writer, strings.Repeat("x", maxServiceLogBytes+100)); n != maxServiceLogBytes+100 || err != nil || writer.buffer.Len() != maxServiceLogBytes || !writer.truncated {
		t.Fatalf("bounded writer: %d %v %#v", n, err, writer)
	}
	output.Reset()
	root := t.TempDir()
	collector := startServiceLogs(context.Background(), filepath.Join(root, "missing"), nil, "service")
	select {
	case <-collector.done:
	case <-time.After(time.Second):
		t.Fatal("collector was not reaped")
	}
	writeServiceLogs(serviceResources{logs: []*serviceLogCollector{collector}}, &output)
	if !strings.Contains(output.String(), "logs unavailable") {
		t.Fatalf("missing best effort diagnostic: %q", output.String())
	}
}

type logTestWorkspace struct{ root string }

func (workspace logTestWorkspace) Path() string                                { return workspace.root }
func (workspace logTestWorkspace) Release(context.Context, bool) (bool, error) { return false, nil }
func (workspace logTestWorkspace) Prepare(context.Context, engine.JobIdentity) (engine.Workspace, error) {
	return workspace, nil
}
func (workspace logTestWorkspace) Finish(context.Context, string) error { return nil }

type logTestFiles struct{ published bool }

func (*logTestFiles) RestoreArtifacts(context.Context, engine.JobIdentity, string) error { return nil }
func (files *logTestFiles) PublishArtifacts(ctx context.Context, _ engine.JobIdentity, _ workflow.ArtifactSpec, _ string) (bool, error) {
	files.published = ctx.Err() == nil
	return files.published, ctx.Err()
}
func (*logTestFiles) RestoreCache(context.Context, string, string) (bool, error)  { return false, nil }
func (*logTestFiles) SaveCache(context.Context, workflow.CacheSpec, string) error { return nil }

type logTestSecret struct{}

func (logTestSecret) Resolve(context.Context, secret.Ref) (secret.Value, error) {
	return secret.NewValue([]byte("redaction-token"))
}

type delayingDiagnosticWriter struct {
	output io.Writer
	delay  time.Duration
	once   sync.Once
}

func (writer *delayingDiagnosticWriter) Write(data []byte) (int, error) {
	writer.once.Do(func() { time.Sleep(writer.delay) })
	return writer.output.Write(data)
}

func TestSlowServiceLogsDoNotChangeCoverageTimeoutOrArtifacts(t *testing.T) {
	for _, delay := range []time.Duration{0, 650 * time.Millisecond} {
		t.Run(delay.String(), func(t *testing.T) { runServiceLogIsolationTest(t, delay) })
	}
}

func runServiceLogIsolationTest(t *testing.T, sinkDelay time.Duration) {
	backend, trace := serviceTestBackend(t, "")
	script, err := os.ReadFile(backend.runtime)
	if err != nil {
		t.Fatal(err)
	}
	addition := `if [ "$1" = logs ]; then
  printf 'Coverage 1%% redaction-token\n'
  printf ready > "$trace.logs"
  exec /bin/sleep 10
fi
if [ "$1" = run ] && [ "$2" = --rm ]; then
  while [ ! -f "$trace.logs" ]; do /bin/sleep 0.001; done
  /bin/sleep 0.01
  printf 'Coverage 99%%\n'
fi
`
	script = bytes.Replace(script, []byte("\texit 0\n"), []byte(addition+"\texit 0\n"), 1)
	if err := os.WriteFile(backend.runtime, script, 0700); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	files := &logTestFiles{}
	runner, err := engine.New(engine.Options{Backends: map[string]engine.Backend{"oci": backend}, Workspaces: logTestWorkspace{t.TempDir()}, Files: files, Secrets: logTestSecret{}, Output: func(context.Context, engine.JobIdentity) (engine.JobOutput, error) {
		return engine.JobOutput{Stdout: io.Discard, Stderr: io.Discard, Diagnostics: &delayingDiagnosticWriter{output: &output, delay: sinkDelay}}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	graph, err := workflow.New([]workflow.Job{{ID: "job", Action: workflow.Command{Path: "true", Image: "client", Timeout: 500 * time.Millisecond}, Coverage: `Coverage [0-9]+%`, Secrets: map[string]string{"token": "TOKEN"}, Services: []workflow.Service{{Image: "service"}}, Artifacts: &workflow.ArtifactSpec{Paths: []string{"out"}}}})
	if err != nil {
		t.Fatal(err)
	}
	planned, err := runner.Plan(context.Background(), engine.PlanRequest{Workflow: graph, Backend: "oci", SecretGrants: []engine.SecretGrant{{JobID: "job", Binding: "token", Ref: secret.Ref{Scope: "default", Name: "token"}}}})
	if err != nil || planned.Plan == nil {
		t.Fatalf("plan: %v %#v", err, planned.Diagnostics)
	}
	start := time.Now()
	result, err := runner.Run(context.Background(), planned.Plan, engine.RunOptions{})
	if err != nil || result.Outcome != engine.OutcomeSuccess || time.Since(start) > 3*time.Second || !files.published {
		t.Fatalf("diagnostics changed job outcome: %#v %v duration=%v published=%v", result, err, time.Since(start), files.published)
	}
	if coverage := result.Jobs[0].Coverage; coverage == nil || *coverage != 99 {
		t.Fatalf("service logs affected coverage: %v", coverage)
	}
	if !strings.Contains(output.String(), "Coverage 1% [REDACTED]") || strings.Contains(output.String(), "redaction-token") {
		t.Fatalf("missing or unredacted diagnostics: %q", output.String())
	}
	data, _ := os.ReadFile(trace)
	if !strings.Contains(string(data), "<logs>") {
		t.Fatal("service logs were never requested")
	}
}

func TestServiceLogCollectorCancellationReapsClient(t *testing.T) {
	root := t.TempDir()
	ready := filepath.Join(root, "ready")
	runtime := filepath.Join(root, "runtime")
	script := fmt.Sprintf("#!/bin/sh\nprintf ready > %q\nprintf 'service startup\\n'\nexec /bin/sleep 10\n", ready)
	if err := os.WriteFile(runtime, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	collector := startServiceLogs(context.Background(), runtime, []string{"PATH=/usr/bin:/bin"}, "service")
	defer collector.cancel()
	deadline := time.Now().Add(time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("collector did not start")
		}
		time.Sleep(time.Millisecond)
	}
	collector.cancel()
	select {
	case <-collector.done:
	case <-time.After(time.Second):
		t.Fatal("collector cancellation did not reap runtime")
	}
}
