package engine

import (
	"context"
	"reflect"
	"sort"
	"testing"

	"github.com/azinke/nodra/pkg/workflow"
)

func TestFocusedSelectionPreservesRequiredDependencies(t *testing.T) {
	jobs := []workflow.Job{
		{ID: "build", Group: &workflow.Group{Name: "build"}},
		{ID: "test:unit", Group: &workflow.Group{Name: "test"}, Dependencies: []workflow.Dependency{{JobID: "build"}}},
		{ID: "test:integration", Group: &workflow.Group{Name: "test"}, Dependencies: []workflow.Dependency{{JobID: "build"}}},
		{ID: "deploy", Group: &workflow.Group{Name: "deploy"}, Dependencies: []workflow.Dependency{{JobID: "test:unit"}}},
		{ID: "lint", Group: &workflow.Group{Name: "test"}},
	}
	for _, tt := range []struct {
		name    string
		request PlanRequest
		want    []string
		code    string
	}{
		{"stage", PlanRequest{Stages: []string{"test"}}, []string{"build", "lint", "test:integration", "test:unit"}, ""},
		{"pattern", PlanRequest{JobPatterns: []string{"test:*"}}, []string{"build", "test:integration", "test:unit"}, ""},
		{"regex", PlanRequest{JobRegexps: []string{`^test:(unit|integration)$`}}, []string{"build", "test:integration", "test:unit"}, ""},
		{"invalid regex", PlanRequest{JobRegexps: []string{"["}}, nil, "plan.regex.invalid"},
		{"empty regex", PlanRequest{JobRegexps: []string{"^missing$"}}, nil, "plan.regex.empty"},
		{"union", PlanRequest{Jobs: []string{"lint"}, JobPatterns: []string{"test:unit"}}, []string{"build", "lint", "test:unit"}, ""},
		{"exclude", PlanRequest{ExcludeJobs: []string{"deploy", "test:integration"}}, []string{"build", "lint", "test:unit"}, ""},
		{"exclude required", PlanRequest{Jobs: []string{"deploy"}, ExcludeJobs: []string{"build"}}, nil, "plan.exclude.required"},
		{"from retains prerequisites", PlanRequest{From: []string{"test:unit"}}, []string{"build", "deploy", "test:unit"}, ""},
		{"until", PlanRequest{Until: []string{"test:unit"}}, []string{"build", "test:unit"}, ""},
		{"range", PlanRequest{From: []string{"test:unit"}, Until: []string{"deploy"}}, []string{"build", "deploy", "test:unit"}, ""},
		{"intersection empty", PlanRequest{Jobs: []string{"lint"}, Until: []string{"deploy"}}, nil, "plan.selection.empty"},
		{"missing stage", PlanRequest{Stages: []string{"missing"}}, nil, "plan.stage.missing"},
		{"missing glob", PlanRequest{JobPatterns: []string{"absent*"}}, nil, "plan.pattern.empty"},
		{"invalid glob", PlanRequest{JobPatterns: []string{"["}}, nil, "plan.pattern.invalid"},
		{"missing boundary", PlanRequest{From: []string{"absent"}}, nil, "plan.range.missing"},
		{"missing exclusion", PlanRequest{ExcludeJobs: []string{"absent"}}, nil, "plan.exclude.missing"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			selected, diagnostics := selectJobs(tt.request, jobs)
			if tt.code != "" {
				for _, diagnostic := range diagnostics {
					if diagnostic.Code == tt.code {
						return
					}
				}
				t.Fatalf("want %s, got %#v", tt.code, diagnostics)
			}
			if len(diagnostics) != 0 {
				t.Fatalf("diagnostics: %#v", diagnostics)
			}
			var got []string
			for id := range selected {
				got = append(got, id)
			}
			sort.Strings(got)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("jobs %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRetryChildReusesSuccessfulJobsAndRejectsChangedPlan(t *testing.T) {
	backend := &fakeBackend{exitCodes: map[string][]int{"test": {1}}}
	child := newWorkflow(t,
		workflow.Job{ID: "build", Action: workflow.Command{Path: "build"}},
		workflow.Job{ID: "test", Action: workflow.Command{Path: "test"}, Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnSuccess}}},
	)
	parent := newWorkflow(t, workflow.Job{ID: "trigger", Trigger: &workflow.Trigger{Workflow: &child, Strategy: "mirror"}})
	runner := newTestEngine(t, backend)
	planned := plan(t, runner, parent)
	first, err := runner.Run(context.Background(), planned, RunOptions{})
	if err != nil || first.Outcome != OutcomeFailed || len(first.Children) != 1 {
		t.Fatalf("initial child: %#v %v", first, err)
	}

	priorChild := first.Children[0]
	retry := &RetryState{SourceRunID: first.ID, Jobs: []RetryJob{{JobID: "trigger", Status: StatusFailed}}, Children: map[string]*RetryState{
		"trigger": {SourceRunID: priorChild.ID, ExecutionDigest: priorChild.ExecutionDigest, Jobs: []RetryJob{{JobID: "build", Status: StatusSuccess}, {JobID: "test", Status: StatusFailed}}},
	}}
	backend.exitCodes["test"] = []int{0}
	second, err := runner.Run(context.Background(), planned, RunOptions{Retry: retry})
	if err != nil || second.Outcome != OutcomeSuccess || len(second.Children) != 1 {
		t.Fatalf("retried child: %#v %v", second, err)
	}
	if second.Children[0].Jobs[0].Status != StatusReused || second.Children[0].Jobs[1].Status != StatusSuccess {
		t.Fatalf("child results: %#v", second.Children[0])
	}
	if second.Children[0].ID == priorChild.ID || second.Children[0].ParentRunID != second.ID {
		t.Fatalf("child identity not renewed: %#v", second.Children[0])
	}
	changedChild := newWorkflow(t,
		workflow.Job{ID: "build", Action: workflow.Command{Path: "changed"}},
		workflow.Job{ID: "test", Action: workflow.Command{Path: "test"}, Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnSuccess}}},
	)
	changedParent := newWorkflow(t, workflow.Job{ID: "trigger", Trigger: &workflow.Trigger{Workflow: &changedChild, Strategy: "mirror"}})
	before := len(backend.executions)
	third, err := runner.Run(context.Background(), plan(t, runner, changedParent), RunOptions{Retry: retry})
	if err != nil || third.Outcome != OutcomeFailed || len(backend.executions) != before {
		t.Fatalf("changed child executed: %#v %v", third, err)
	}
}

func TestRetryChildRejectsChangedFallbackPlacement(t *testing.T) {
	backend := &fakeBackend{exitCodes: map[string][]int{"child": {1}}}
	child := newWorkflow(t, workflow.Job{ID: "child", Action: workflow.Command{Path: "run"}})
	parent := newWorkflow(t, workflow.Job{ID: "trigger", Trigger: &workflow.Trigger{Workflow: &child, Strategy: "mirror"}})
	firstEngine := extensionEngine(t, backend, Options{})
	first, err := firstEngine.Run(context.Background(), plan(t, firstEngine, parent), RunOptions{})
	if err != nil || first.Outcome != OutcomeFailed || len(first.Children) != 1 {
		t.Fatalf("initial child: %#v %v", first, err)
	}
	priorChild := first.Children[0]
	retry := &RetryState{SourceRunID: first.ID, Jobs: []RetryJob{{JobID: "trigger", Status: StatusFailed}}, Children: map[string]*RetryState{
		"trigger": {SourceRunID: priorChild.ID, ExecutionDigest: priorChild.ExecutionDigest, Jobs: []RetryJob{{JobID: "child", Status: StatusFailed}}},
	}}
	secondEngine := extensionEngine(t, backend, Options{
		FallbackBackend: "fake",
		Runners:         map[string]RunnerProfile{"tagged": {Backend: "fake", Tags: []string{"other"}, Concurrency: 1}},
	})
	secondPlan := plan(t, secondEngine, parent)
	if !secondPlan.Jobs()[0].Child().Jobs()[0].Fallback() {
		t.Fatal("child did not use fallback")
	}
	before := len(backend.executions)
	second, err := secondEngine.Run(context.Background(), secondPlan, RunOptions{Retry: retry})
	if err != nil || second.Outcome != OutcomeFailed || len(backend.executions) != before {
		t.Fatalf("changed fallback placement executed during retry: %#v %v", second, err)
	}
}
