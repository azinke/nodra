package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/pkg/engine"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestEnvironmentReapRejectsSimulationBeforeRemovingState(t *testing.T) {
	dir, stateRoot := t.TempDir(), t.TempDir()
	scope := storeScope(settings.Settings{Workspace: dir})
	state := storelocal.EnvironmentState{
		Name: "review", Generation: strings.Repeat("a", 32), Deadline: time.Now().Add(-time.Minute),
	}
	store, err := storelocal.Open(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := store.LockEnvironment(t.Context(), scope, state.Name)
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if err := errors.Join(lease.Save(state), lease.Close(), store.Close()); err != nil {
		t.Fatal(err)
	}

	code, output, _ := retryInvocation(t, dir, stateRoot, "env", "reap", "--simulate", "--format=json")
	if code != 2 || !strings.Contains(output, "unknown flag: --simulate") {
		t.Fatalf("reap exit=%d: %s", code, output)
	}
	code, output, _ = retryInvocation(t, dir, stateRoot, "env", "reap", "--file=workflow.json", "--format=json")
	if code != 2 || !strings.Contains(output, "unknown flag: --file") {
		t.Fatalf("reap with alternate workflow exit=%d: %s", code, output)
	}
	code, output, stderr := retryInvocation(t, dir, stateRoot, "env", "reap")
	if code != 0 || output != "Stopped environment \"review\"\n" || stderr != "" {
		t.Fatalf("original environment was not available for cleanup: exit=%d: %s", code, output)
	}
	code, output, stderr = retryInvocation(t, dir, stateRoot, "env", "reap")
	if code != 0 || output != "No due environments stopped\n" || stderr != "" {
		t.Fatalf("empty reap: exit=%d stdout=%q stderr=%q", code, output, stderr)
	}
}

func TestEnvironmentTimerWarnsWhenDeploymentOverridesNeedManualReplay(t *testing.T) {
	dir, stateRoot := t.TempDir(), t.TempDir()
	config := fmt.Sprintf(`{"version":1,"jobs":[
		{"id":"deploy","command":%[1]s,"environment":{"name":"preview","on_stop":"cleanup","auto_stop_in":"1h"}},
		{"id":"cleanup","command":%[1]s,"manual":true,"allow_failure":true,"environment":{"name":"preview","action":"stop"}},
		{"id":"metadata","command":%[1]s,"environment":{"name":"metadata","auto_stop_in":"1h"}}
	]}`, testCommand(t, "success"))
	if err := os.WriteFile(filepath.Join(dir, "nod.workflow.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	code, output, _ := retryInvocation(t, dir, stateRoot, "run", "--env", "MODE=fixture-value", "--format=json")
	if code != 0 || !strings.Contains(output, "the worker omits --env.") || !strings.Contains(output, "nod env reap") ||
		strings.Contains(output, "fixture-value") {
		t.Fatalf("deployment replay diagnostic: exit=%d output=%s", code, output)
	}
	var outcome struct {
		Data engine.RunResult `json:"data"`
	}
	if err := json.Unmarshal([]byte(output), &outcome); err != nil {
		t.Fatal(err)
	}
	store, err := storelocal.Open(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	snapshot, err := readRunSnapshot(store, outcome.Data.ID)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Result == nil || len(snapshot.Result.Diagnostics) != 1 ||
		snapshot.Result.Diagnostics[0].Code != "cli.environment.timer.manual" ||
		!strings.Contains(snapshot.Result.Diagnostics[0].Message, `"preview"`) {
		t.Fatalf("expected one retained warning for the linked deployment: %+v", snapshot.Result)
	}
	code, _, warning := retryInvocation(t, dir, stateRoot, "graph", outcome.Data.ID)
	if code != 0 || !strings.Contains(warning, snapshot.Result.Diagnostics[0].Message) || strings.Contains(warning, "fixture-value") {
		t.Fatalf("stored graph diagnostic: exit=%d stderr=%q", code, warning)
	}
	scope := storeScope(settings.Settings{Workspace: dir})
	states, err := store.Environments(scope)
	if err != nil || len(states) != 2 {
		t.Fatalf("expected durable deadlines for both deployments: states=%+v err=%v", states, err)
	}
	for _, state := range states {
		if state.Deadline.IsZero() {
			t.Errorf("environment %q lost its deadline", state.Name)
		}
	}
	lease, err := store.LockEnvironment(t.Context(), scope, "preview")
	if err != nil {
		t.Fatal(err)
	}
	pending, err := lease.State()
	if err != nil {
		_ = lease.Close()
		t.Fatal(err)
	}
	pending.Deadline = time.Now().Add(-time.Minute)
	if err := errors.Join(lease.Save(pending), lease.Close()); err != nil {
		t.Fatal(err)
	}
	code, output, _ = retryInvocation(t, dir, stateRoot, "env", "reap", "--env", "MODE=fixture-value")
	if code != 0 || output != "Stopped environment \"preview\"\n" {
		t.Fatalf("manual timer replay: exit=%d stdout=%q", code, output)
	}
}

func TestEnvironmentTimerReusesVerifiedDeployment(t *testing.T) {
	dir, stateDir := t.TempDir(), t.TempDir()
	path := filepath.Join(dir, "nod.workflow.json")
	config := fmt.Sprintf(`{"version":1,"jobs":[
		{"id":"deploy","command":%s,"environment":{"name":"preview","on_stop":"cleanup","auto_stop_in":"1h"}},
		{"id":"cleanup","command":%s,"manual":true,"allow_failure":true,"environment":{"name":"preview","action":"stop"}}
	]}`, testCommand(t, "success"), testCommand(t, "success"))
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	user := []byte(fmt.Sprintf(`version: 1
commands:
  env:
    reap:
      runners: %q
    stop:
      shell-on-failure: true
`, filepath.Join(dir, "missing-runners.yaml")))
	if err := os.WriteFile(filepath.Join(dir, "user.yaml"), user, 0600); err != nil {
		t.Fatal(err)
	}
	code, run, output := selectionRun(t, dir, stateDir, "run", "--file", path)
	if code != 0 || run.ID == "" {
		t.Fatalf("deploy exit=%d: %s", code, output)
	}
	store, err := storelocal.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	scope := storeScope(settings.Settings{Workspace: dir})
	lease, err := store.LockEnvironment(t.Context(), scope, "preview")
	if err != nil {
		t.Fatal(err)
	}
	pending, err := lease.State()
	if err != nil || pending.DeploymentRun != run.ID || pending.Deadline.IsZero() {
		_ = lease.Close()
		t.Fatalf("schedule = %+v error=%v", pending, err)
	}
	pending.Deadline = time.Now().Add(-time.Minute)
	if err := lease.Save(pending); err != nil {
		_ = lease.Close()
		t.Fatal(err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	code, _, output = selectionRun(t, dir, stateDir, "env", "stop", "preview", run.ID, "--file", path, "--timer-generation="+strings.Repeat("0", 32))
	if code != 2 || !strings.Contains(output, errEnvironmentTimerStale.Error()) {
		t.Fatalf("stale-generation exit=%d: %s", code, output)
	}
	changed := append([]byte(config), ' ')
	if err := os.WriteFile(path, changed, 0600); err != nil {
		t.Fatal(err)
	}
	code, output, _ = retryInvocation(t, dir, stateDir, "env", "reap", "--generation="+pending.Generation, "--format=json")
	if code == 0 || !strings.Contains(output, "workflow or execution context changed") {
		t.Fatalf("changed-source reap exit=%d: %s", code, output)
	}
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	code, output, _ = retryInvocation(t, dir, stateDir, "env", "stop", "preview", run.ID, "--format=json")
	if code != 2 || !strings.Contains(output, "--shell-on-failure requires") {
		t.Fatalf("manual stop did not use command defaults: exit=%d: %s", code, output)
	}
	code, output, _ = retryInvocation(t, dir, stateDir, "env", "reap", "--generation="+pending.Generation,
		"--gitlab-url=https://gitlab.example", "--format=json")
	if code != 0 || !strings.Contains(output, `"preview"`) {
		t.Fatalf("reap exit=%d: %s", code, output)
	}
	states, err := store.Environments(scope)
	if err != nil || len(states) != 0 {
		t.Fatalf("environment records after cleanup = %+v, error %v", states, err)
	}
}

func TestEnvironmentTimerRenewal(t *testing.T) {
	now := time.Now().UTC()
	state := storelocal.EnvironmentState{
		Name: "review", DeploymentRun: strings.Repeat("a", 32), HasStop: true,
		Deadline: now.Add(time.Minute), Lifetime: 5 * time.Minute, Generation: strings.Repeat("b", 32),
	}
	for _, test := range []struct {
		action   string
		duration time.Duration
		never    bool
		changed  bool
		deadline time.Time
	}{
		{action: "access", changed: true, deadline: now.Add(5 * time.Minute)},
		{action: "prepare", duration: time.Hour, changed: true, deadline: now.Add(time.Hour)},
		{action: "verify", deadline: state.Deadline},
		{action: "verify", duration: 2 * time.Hour, changed: true, deadline: now.Add(2 * time.Hour)},
		{action: "start", never: true, changed: true},
	} {
		op := engine.Deployment{Identity: engine.JobIdentity{RunID: strings.Repeat("c", 32)},
			Environment: workflow.Environment{Name: "review", Action: test.action, AutoStopIn: test.duration, AutoStopDisabled: test.never}}
		updated, changed, err := nextEnvironmentState(state, op, now)
		if err != nil || changed != test.changed || !updated.Deadline.Equal(test.deadline) ||
			changed && updated.Generation == state.Generation {
			t.Errorf("%s %+v changed=%v err=%v", test.action, updated, changed, err)
		}
		if test.action != "start" && (updated.DeploymentRun != state.DeploymentRun || updated.Lifetime != state.Lifetime) {
			t.Errorf("%s discarded the last deployment: %+v", test.action, updated)
		}
	}
}
