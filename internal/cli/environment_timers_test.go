package cli

import (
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
	user := []byte(`version: 1
commands:
  env:
    reap:
      commit: missing-snapshot
    stop:
      shell-on-failure: true
`)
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
	code, output, _ = retryInvocation(t, dir, stateDir, "env", "reap", "--generation="+pending.Generation, "--file", path, "--format=json")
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
	code, output, _ = retryInvocation(t, dir, stateDir, "env", "reap", "--generation="+pending.Generation, "--file", path, "--format=json")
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
