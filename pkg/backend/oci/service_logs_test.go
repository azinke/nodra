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

	"github.com/azinke/nodra/pkg/artifact"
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
	result, err := backend.Execute(context.Background(), engine.JobInvocation{Job: workflow.Job{ID: "job", Action: workflow.Command{Image: "client", Path: "sh"}, Services: []workflow.Service{{Image: "redis"}}}, Workspace: t.TempDir()}, engine.JobOutput{Stderr: &output})
	if err != nil || result.FailureKind != workflow.FailureRunnerSystem || !strings.Contains(output.String(), "service application output") {
		t.Fatalf("logs missing: %+v, %v %q", result, err, output.String())
	}
}

func TestServiceLogsReadBeforeRemovalWhenFollowerHasNotStarted(t *testing.T) {
	backend, _ := serviceTestBackend(t, "inspect-fail")
	script, err := os.ReadFile(backend.runtime)
	if err != nil {
		t.Fatal(err)
	}
	addition := `if [ "$1" = rm ]; then
  IFS= read -r service < "$trace.service"
  if [ "$4" = "$service" ]; then touch "$trace.removed"; fi
fi
if [ "$1" = logs ]; then
  if [ "$2" = --follow ]; then exec /bin/sleep 10; fi
  [ ! -e "$trace.removed" ] || exit 3
  printf 'service failed before readiness\n'
fi
`
	script = bytes.Replace(script, []byte("\texit 0\n"), []byte(addition+"\texit 0\n"), 1)
	if err := os.WriteFile(backend.runtime, script, 0700); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	result, err := backend.Execute(context.Background(), engine.JobInvocation{Job: workflow.Job{
		ID: "job", Action: workflow.Command{Image: "client", Path: "sh"},
		Services: []workflow.Service{{Image: "redis", Aliases: []string{"database"}}},
	}, Workspace: t.TempDir()}, engine.JobOutput{Diagnostics: &output})
	if err != nil || result.FailureKind != workflow.FailureRunnerSystem ||
		!strings.Contains(output.String(), "inspect OCI services") ||
		!strings.Contains(output.String(), `service 1 logs ("redis" as "database")`) ||
		!strings.Contains(output.String(), "service failed before readiness") {
		t.Fatalf("startup failure diagnostics: %+v, %v %q", result, err, output.String())
	}
}

func TestServiceLogFollowerSurvivesFailedFinalRead(t *testing.T) {
	backend, trace := serviceTestBackend(t, "inspect-fail")
	script, err := os.ReadFile(backend.runtime)
	if err != nil {
		t.Fatal(err)
	}
	// The follower delivers its first line only after mandatory cleanup begins.
	// Keep the job-removal command alive until that line has drained.
	addition := `if [ "$1" = logs ]; then
  if [ "$2" != --follow ]; then
    touch "$trace.final-read"
    exit 3
  fi
  while [ ! -e "$trace.cleaning" ]; do /bin/sleep 0.005; done
  printf 'delayed service output\n'
  touch "$trace.followed"
fi
if [ "$1" = rm ]; then
  IFS= read -r service < "$trace.service"
  if [ "$4" != "$service" ]; then
    touch "$trace.cleaning"
    count=0
    while [ ! -e "$trace.followed" ] && [ "$count" -lt 50 ]; do
      /bin/sleep 0.01
      count=$((count+1))
    done
    /bin/sleep 0.05
  fi
fi
`
	script = bytes.Replace(script, []byte("\texit 0\n"), []byte(addition+"\texit 0\n"), 1)
	if err := os.WriteFile(backend.runtime, script, 0700); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	result, err := backend.Execute(t.Context(), engine.JobInvocation{Job: workflow.Job{
		ID: "job", Action: workflow.Command{Image: "client", Path: "sh"},
		Services: []workflow.Service{{Image: "redis"}},
	}, Workspace: t.TempDir()}, engine.JobOutput{Diagnostics: &output})
	if err != nil || result.FailureKind != workflow.FailureRunnerSystem ||
		!strings.Contains(output.String(), "inspect OCI services") ||
		!strings.Contains(output.String(), "delayed service output") {
		t.Fatalf("final read discarded follower output: %+v, %v %q", result, err, output.String())
	}
	if _, err := os.Stat(trace + ".final-read"); err != nil {
		t.Fatalf("final read was not attempted: %v", err)
	}
}

func TestServiceLogCaptureBoundedAndBestEffort(t *testing.T) {
	var output bytes.Buffer
	writer := &serviceLogCollector{cancel: func() {}}
	if n, err := io.WriteString(writer, strings.Repeat("x", maxServiceLogBytes+100)); n != maxServiceLogBytes+100 || err != nil || writer.buffer.Len() != maxServiceLogBytes || writer.truncated != "1 MiB per service limit" {
		t.Fatalf("bounded writer: %d %v %#v", n, err, writer)
	}
	writer = &serviceLogCollector{cancel: func() {}, budget: &serviceLogBudget{remaining: 1}}
	if n, err := io.WriteString(writer, "xx"); n != 2 || err != nil || writer.buffer.Len() != 1 || writer.truncated != "8 MiB total service log limit" {
		t.Fatalf("shared log budget: %d %v %#v", n, err, writer)
	}
	output.Reset()
	root := t.TempDir()
	collector := startServiceLogs(context.Background(), filepath.Join(root, "missing"), nil, "service", true, nil)
	select {
	case <-collector.done:
	case <-time.After(time.Second):
		t.Fatal("collector was not reaped")
	}
	writeServiceLogs(serviceResources{logs: []serviceLog{{collector: collector}}}, &output)
	if !strings.Contains(output.String(), "logs unavailable") {
		t.Fatalf("missing best effort diagnostic: %q", output.String())
	}
}

func TestServiceLogRenderingPrefersFollowersWithinTotalBudget(t *testing.T) {
	const followerLine = "followed line\n"
	budget := &serviceLogBudget{remaining: len(followerLine) + 6}
	capture := func(line string, budget *serviceLogBudget) *serviceLogCollector {
		t.Helper()
		collector := &serviceLogCollector{budget: budget}
		if _, err := io.WriteString(collector, line); err != nil {
			t.Fatal(err)
		}
		return collector
	}
	resources := serviceResources{
		logBudget: budget,
		logs: []serviceLog{
			{label: "followed service", collector: capture(followerLine, budget), fallback: capture("duplicate fallback", nil)},
			{label: "exited service", collector: capture("", budget), fallback: capture("final-overshoot", nil)},
		},
	}
	var output bytes.Buffer
	writeServiceLogs(resources, &output)
	if text := output.String(); strings.Count(text, followerLine) != 1 ||
		strings.Contains(text, "duplicate fallback") || strings.Contains(text, "overshoot") ||
		!strings.Contains(text, "final-\n[service log truncated: 8 MiB total service log limit]\n") {
		t.Fatalf("unexpected captured or truncated output: %q", text)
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
		t.Run(delay.String(), func(t *testing.T) { runServiceLogIsolationTest(t, delay, 500*time.Millisecond, 0, false) })
	}
	t.Run("stalled final read", func(t *testing.T) { runServiceLogIsolationTest(t, 0, 2*time.Second, 0, true) })
	t.Run("deadline takes priority", func(t *testing.T) { runServiceLogIsolationTest(t, 0, 500*time.Millisecond, 0, true) })
	t.Run("slow mandatory cleanup", func(t *testing.T) {
		// Two container removals fit within the deadline only if the optional
		// 500 ms read does not delay mandatory cleanup.
		runServiceLogIsolationTest(t, 0, 1380*time.Millisecond, 470*time.Millisecond, true)
	})
}

func runServiceLogIsolationTest(t *testing.T, sinkDelay, attemptTimeout, cleanupDelay time.Duration, stalledRead bool) {
	t.Helper()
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
	if stalledRead {
		addition = `if [ "$1" = logs ]; then
  if [ "$2" != --follow ]; then touch "$trace.final-read"; fi
  exec /bin/sleep 10
fi
if [ "$1" = run ] && [ "$2" = --rm ]; then
  printf 'Coverage 99%%\n'
  exit 17
fi
`
	}
	if cleanupDelay > 0 {
		addition += fmt.Sprintf("if [ \"$1\" = rm ]; then /bin/sleep %.3f; fi\n", cleanupDelay.Seconds())
	}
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
	job := workflow.Job{ID: "job", Action: workflow.Command{Path: "true", Image: "client", Timeout: attemptTimeout}, Coverage: `Coverage [0-9]+%`, Secrets: map[string]string{"token": "TOKEN"}, Services: []workflow.Service{{Image: "service"}}, Artifacts: &workflow.ArtifactSpec{Paths: []string{"out"}, When: artifact.Always}}
	graph, err := workflow.New([]workflow.Job{job})
	if err != nil {
		t.Fatal(err)
	}
	planned, err := runner.Plan(context.Background(), engine.PlanRequest{Workflow: graph, Backend: "oci", SecretGrants: []engine.SecretGrant{{JobID: "job", Binding: "token", Ref: secret.Ref{Scope: "default", Name: "token"}}}})
	if err != nil || planned.Plan == nil {
		t.Fatalf("plan: %v %#v", err, planned.Diagnostics)
	}
	start := time.Now()
	result, err := runner.Run(context.Background(), planned.Plan, engine.RunOptions{})
	if err != nil || time.Since(start) > 3*time.Second || !files.published {
		t.Fatalf("diagnostics changed job outcome: %#v %v duration=%v published=%v", result, err, time.Since(start), files.published)
	}
	if stalledRead {
		attempt := result.Jobs[0].Attempts[0]
		if result.Outcome != engine.OutcomeFailed || attempt.ExitCode != 17 || attempt.FailureKind != workflow.FailureScript {
			t.Fatalf("final read affected failure: %#v\n%s", result, &output)
		}
		if cleanupDelay > 0 {
			if _, err := os.Stat(trace + ".final-read"); err != nil {
				t.Fatalf("final read was not attempted during cleanup: %v", err)
			}
		}
		return
	}
	if result.Outcome != engine.OutcomeSuccess {
		t.Fatalf("unexpected job failure: %#v", result)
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
	collector := startServiceLogs(context.Background(), runtime, []string{"PATH=/usr/bin:/bin"}, "service", true, nil)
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
