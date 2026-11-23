package workflow

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestEnvironmentDeploymentTierIsProviderNeutral(t *testing.T) {
	job := Job{ID: "deploy", Action: Command{Path: "deploy"}, Environment: &Environment{Name: "preview"}}
	for _, tier := range []string{"", "canary α", strings.Repeat("x", 255)} {
		job.Environment.DeploymentTier = tier
		flow, err := New([]Job{job})
		if err != nil {
			t.Fatalf("tier %q was rejected: %v", tier, err)
		}
		planned, _ := flow.Job("deploy")
		if planned.Environment.DeploymentTier != tier {
			t.Errorf("tier = %q, want %q", planned.Environment.DeploymentTier, tier)
		}
	}
	for _, tier := range []string{"   ", "preview\ncanary", "preview\x00", "\xff", strings.Repeat("x", 256)} {
		job.Environment.DeploymentTier = tier
		if _, err := New([]Job{job}); err == nil {
			t.Errorf("invalid tier %q was accepted", tier)
		}
	}
}

func TestExtensionSnapshotIncludesNestedChildren(t *testing.T) {
	child, err := NewWithName([]Job{{ID: "child", Steps: []Step{{Name: "build", Command: Command{Path: "build", Env: map[string]string{"KEY": "original"}}}}}}, "child")
	if err != nil {
		t.Fatal(err)
	}
	jobs := []Job{
		{ID: "parent", Requirements: []string{"service"}, Trigger: &Trigger{Workflow: &child, Strategy: "mirror"}},
		{ID: "metadata", Tags: []string{"linux"}, Action: Command{Path: "run"}, Environment: &Environment{Name: "review"},
			Secrets: map[string]string{"binding": "TOKEN"}, SecretFiles: []string{"TOKEN"},
			Hooks: &Hooks{PreGetSources: []Command{{Path: "hook", Args: []string{"original"}, Env: map[string]string{"KEY": "original"}}}}},
	}
	snapshot, err := New(jobs)
	if err != nil {
		t.Fatal(err)
	}
	jobs[1].Tags[0] = "changed"
	jobs[0].Requirements[0] = "changed"
	jobs[1].Environment.Name = "changed"
	jobs[1].SecretFiles[0] = "changed"
	jobs[1].Hooks.PreGetSources[0].Args[0] = "changed"
	jobs[1].Hooks.PreGetSources[0].Env["KEY"] = "changed"
	child = Workflow{}
	first := snapshot.Jobs()[0]
	metadata := snapshot.Jobs()[1]
	if metadata.Tags[0] != "linux" || first.Requirements[0] != "service" || metadata.Environment.Name != "review" ||
		metadata.SecretFiles[0] != "TOKEN" || metadata.Hooks.PreGetSources[0].Args[0] != "original" ||
		metadata.Hooks.PreGetSources[0].Env["KEY"] != "original" || first.Trigger.Workflow.Len() != 1 {
		t.Fatalf("caller mutation reached snapshot: %#v", first)
	}
	copyChild := first.Trigger.Workflow.Jobs()
	copyChild[0].Steps[0].Command.Env["KEY"] = "changed"
	*first.Trigger.Workflow = Workflow{}
	second := snapshot.Jobs()[0]
	if second.Trigger.Workflow.Jobs()[0].Steps[0].Command.Env["KEY"] != "original" {
		t.Fatal("returned child leaked mutable snapshot")
	}
	data, err := json.Marshal(second)
	if err != nil || !strings.Contains(string(data), `"id":"child"`) {
		t.Fatalf("embedded snapshot omitted from JSON: %s %v", data, err)
	}
}

func TestTriggerRejectsIgnoredOperationalFields(t *testing.T) {
	child, err := New([]Job{{ID: "child", Action: Command{Path: "run"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, modify := range []func(*Job){
		func(job *Job) { job.Artifacts = &ArtifactSpec{} },
		func(job *Job) { job.Caches = []CacheSpec{{Key: "key", Paths: []string{"path"}}} },
		func(job *Job) { job.Services = []Service{{Image: "redis"}} },
		func(job *Job) { job.Hooks = &Hooks{} },
		func(job *Job) { job.Environment = &Environment{Name: "review"} },
		func(job *Job) { job.Secrets = map[string]string{"binding": "TOKEN"} },
		func(job *Job) { job.Action.Args = []string{"ignored"} },
		func(job *Job) { job.Action.Env = map[string]string{"MODE": "ignored"} },
		func(job *Job) { job.Action.Image = "ignored" },
		func(job *Job) { job.Action.Dir = "ignored" },
		func(job *Job) { job.Tags = []string{"ignored"} },
		func(job *Job) { job.Coverage = "[0-9]+" },
	} {
		job := Job{ID: "parent", Trigger: &Trigger{Workflow: &child}}
		modify(&job)
		if _, err := New([]Job{job}); err == nil {
			t.Fatalf("trigger silently ignored operational fields: %#v", job)
		}
	}
}

func TestTriggerRunIDValidation(t *testing.T) {
	child, err := New([]Job{{ID: "child", Action: Command{Path: "run"}}})
	if err != nil {
		t.Fatal(err)
	}
	const id = "0123456789abcdef0123456789abcdef"
	if _, err := New([]Job{{ID: "ok", Trigger: &Trigger{Workflow: &child, RunID: id}}}); err != nil {
		t.Fatal(err)
	}
	for _, job := range []Job{
		{ID: "format", Trigger: &Trigger{Workflow: &child, RunID: strings.ToUpper(id)}},
		{ID: "retry", Trigger: &Trigger{Workflow: &child, RunID: id}, Retries: 1},
	} {
		if _, err := New([]Job{job}); err == nil {
			t.Fatalf("accepted invalid trigger run ID: %#v", job)
		}
	}
}

func TestExtensionValidationRejectsInvalidAndCyclicGraphs(t *testing.T) {
	for _, job := range []Job{
		{ID: "step", Steps: []Step{{Command: Command{}}}},
		{ID: "timeout", Steps: []Step{{Command: Command{Path: "run", Timeout: -time.Second}}}},
		{ID: "coverage", Action: Command{Path: "run"}, Coverage: "["},
		{ID: "tags", Action: Command{Path: "run"}, Tags: []string{"linux", "linux"}},
		{ID: "requirements", Action: Command{Path: "run"}, Requirements: []string{""}},
		{ID: "env", Action: Command{Path: "run"}, Environment: &Environment{Name: "review", Action: "destroy"}},
		{ID: "conflict", Steps: []Step{{Command: Command{Path: "run", Env: map[string]string{"token": "public"}}}}, Secrets: map[string]string{"binding": "TOKEN"}},
		{ID: "hook-conflict", Action: Command{Path: "run"}, Hooks: &Hooks{PreGetSources: []Command{{Path: "hook", Env: map[string]string{"TOKEN": "public"}}}}, Secrets: map[string]string{"binding": "TOKEN"}},
		{ID: "orphan-file-secret", Action: Command{Path: "run"}, SecretFiles: []string{"TOKEN"}},
		{ID: "mismatched-file-secret", Action: Command{Path: "run"}, Secrets: map[string]string{"binding": "TOKEN"}, SecretFiles: []string{"OTHER"}},
		{ID: "mismatched-case-file-secret", Action: Command{Path: "run"}, Secrets: map[string]string{"binding": "TOKEN"}, SecretFiles: []string{"token"}},
		{ID: "duplicate-file-secret", Action: Command{Path: "run"}, Secrets: map[string]string{"binding": "TOKEN"}, SecretFiles: []string{"TOKEN", "TOKEN"}},
		{ID: "trigger", Trigger: &Trigger{}},
	} {
		if _, err := New([]Job{job}); err == nil {
			t.Fatalf("accepted invalid job %#v", job)
		}
	}
	cycle := Workflow{}
	cycle.jobs = []Job{{ID: "cycle", Trigger: &Trigger{Workflow: &cycle, Strategy: "mirror"}}}
	cycle.byID = map[string]int{"cycle": 0}
	if _, err := New([]Job{{ID: "root", Trigger: &Trigger{Workflow: &cycle}}}); err == nil {
		t.Fatal("accepted child graph cycle")
	}
	current := Workflow{jobs: []Job{{ID: "leaf", Action: Command{Path: "run"}}}, byID: map[string]int{"leaf": 0}}
	for i := 0; i < 9; i++ {
		child := current
		current = Workflow{jobs: []Job{{ID: "nested", Trigger: &Trigger{Workflow: &child}}}, byID: map[string]int{"nested": 0}}
	}
	if diagnostics := current.Validate(); len(diagnostics) == 0 {
		t.Fatal("accepted excessive child depth")
	}
}
