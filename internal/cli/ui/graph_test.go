package ui

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

type graphBackend struct{}

func (graphBackend) Check(context.Context, workflow.Job) ([]workflow.Diagnostic, error) {
	return nil, nil
}

func (graphBackend) Execute(context.Context, engine.JobInvocation, engine.JobOutput) (engine.JobResult, error) {
	return engine.JobResult{}, nil
}

func graphPlan(t *testing.T, jobs ...workflow.Job) *engine.Plan {
	t.Helper()
	for i := range jobs {
		jobs[i].Action.Path = "test-command"
	}
	model, err := workflow.New(jobs)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := engine.New(engine.Options{Backends: map[string]engine.Backend{"test": graphBackend{}}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := runner.Plan(context.Background(), engine.PlanRequest{Workflow: model, Backend: "test"})
	if err != nil || result.Plan == nil {
		t.Fatalf("plan: %v, diagnostics: %v", err, result.Diagnostics)
	}
	return result.Plan
}

func TestPlanGraphDisplaysManualConfirmation(t *testing.T) {
	graph := newRunGraph(graphPlan(t, workflow.Job{
		ID: "review", Manual: true, ManualConfirmation: "Confirm the production deployment",
	}))
	if got := graph.jobState(graph.jobs["review"]); !strings.Contains(got, "confirmation: Confirm the production deployment") {
		t.Fatalf("manual job state = %q", got)
	}
}

func TestRunGraphShowsReusedJobSource(t *testing.T) {
	sourceID := "1234567890abcdef1234567890abcdef"
	graph := graphForPlan(engine.PlanSnapshot{
		Jobs: []engine.JobSnapshot{{ID: "build"}},
	})
	graph.finish(engine.RunResult{
		ID: "abcdefabcdefabcdefabcdefabcdefab",
		Jobs: []engine.JobRunResult{{
			JobID: "build", Status: engine.StatusReused, ReusedFrom: sourceID,
		}},
	})
	if got := graph.jobState(graph.jobs["build"]); got != "Reused from 12345678" {
		t.Fatalf("reused job state = %q", got)
	}
}

func TestChildEventsDoNotMutateParentGraph(t *testing.T) {
	var output bytes.Buffer
	reporter, err := New(Options{Stdout: &output, Stderr: &output})
	if err != nil {
		t.Fatal(err)
	}
	defer reporter.Close()
	if err := reporter.SetPlan(graphPlan(t, workflow.Job{ID: "same"})); err != nil {
		t.Fatal(err)
	}
	for _, event := range []engine.Event{
		{Type: engine.EventRunStarted, RunID: "parent"},
		{Type: engine.EventJobStarted, RunID: "parent", JobID: "same", Attempt: 1},
		{Type: engine.EventRunStarted, RunID: "child"},
		{Type: engine.EventJobFinished, RunID: "child", JobID: "same", Attempt: 1, Status: engine.StatusFailed},
		{Type: engine.EventRunFinished, RunID: "child", Outcome: engine.OutcomeFailed},
	} {
		if err := reporter.Emit(context.Background(), event); err != nil {
			t.Fatal(err)
		}
	}
	if reporter.runID != "parent" || reporter.graph.jobs["same"].status != string(engine.StatusRunning) {
		t.Fatalf("run=%q, job=%#v", reporter.runID, reporter.graph.jobs["same"])
	}
	identity := engine.JobIdentity{RunID: "child", JobID: "same", Attempt: 1}
	streams, err := reporter.Output(context.Background(), identity)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(streams.Stdout, "child output\n"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "child output") {
		t.Fatalf("child output lost: %s", output.String())
	}
	reporter.LogReady(identity)
	if len(reporter.jobLogs[logKey("parent", "same")]) != 0 || !reporter.savedLogs[identity.AttemptID()] {
		t.Fatal("child log was attached to the parent graph")
	}
}

func TestDependencyGraphForkJoinAndDisconnectedJob(t *testing.T) {
	plan := graphPlan(t,
		workflow.Job{ID: "build"},
		workflow.Job{ID: "lint", Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnSuccess}}},
		workflow.Job{ID: "test", Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnSuccess}}},
		workflow.Job{ID: "deploy", Dependencies: []workflow.Dependency{
			{JobID: "lint", Condition: workflow.OnSuccess}, {JobID: "test", Condition: workflow.OnSuccess},
		}},
		workflow.Job{ID: "independent"},
	)
	graph := newRunGraph(plan)
	reporter := &Reporter{}
	got := strings.Join(graph.lines(reporter, true), "\n")
	want := "○  build        Waiting\n│  ○  independent  Waiting\n├──╮\n│  ○  lint         Waiting\n│  │\n○  │  test         Waiting\n├──╯\n○  deploy       Waiting"
	if got != want {
		t.Fatalf("graph:\n%s\nwant:\n%s", got, want)
	}
}

func TestStageGroupsPreserveNamesOrderAndActualDependencies(t *testing.T) {
	plan := graphPlan(t,
		workflow.Job{ID: "test", Group: &workflow.Group{Name: "a:test+Now", Order: 2}, Dependencies: []workflow.Dependency{{JobID: "build:linux", Condition: workflow.OnSuccess}}},
		workflow.Job{ID: "build:linux", Group: &workflow.Group{Name: "z-build", Order: 1}},
		workflow.Job{ID: "build:windows", Group: &workflow.Group{Name: "z-build", Order: 1}},
	)
	graph := newRunGraph(plan)
	got := strings.Join(graph.lines(&Reporter{}, true), "\n")
	want := "○ z-build  0/2 passed · 2 waiting\n" +
		"  ╭─ ○ build:linux    Waiting\n" +
		"  ╰─ ○ build:windows  Waiting\n" +
		"○ a:test+Now  0/1 passed · 1 waiting\n" +
		"  ╰─ ○ test           Waiting · needs build:linux"
	if got != want {
		t.Fatalf("grouped graph:\n%s\nwant:\n%s", got, want)
	}
	for _, final := range []bool{false, true} {
		summary := strings.Join(graph.runLines(&Reporter{options: Options{WindowLines: 12}}, final), "\n")
		if strings.Contains(summary, "needs ") || !strings.Contains(summary, "test") {
			t.Fatalf("run summary (final=%v): %s", final, summary)
		}
	}
}

func TestStageGroupsBoundVisibleJobsAndRetainAllStatusCounts(t *testing.T) {
	var jobs []workflow.Job
	for i := 0; i < 10; i++ {
		jobs = append(jobs, workflow.Job{ID: fmt.Sprintf("Unit %02d", i+1), Group: &workflow.Group{Name: "Checks"}})
	}
	graph := newRunGraph(graphPlan(t, jobs...))
	for i := 1; i <= 7; i++ {
		graph.update(engine.Event{Type: engine.EventJobFinished, JobID: fmt.Sprintf("Unit %02d", i), Status: engine.StatusSuccess})
	}
	graph.update(engine.Event{Type: engine.EventJobFinished, JobID: "Unit 08", Status: engine.StatusFailed, ExitCode: 1, Attempt: 1})
	graph.update(engine.Event{Type: engine.EventJobStarted, JobID: "Unit 09", Attempt: 1})
	graph.update(engine.Event{Type: engine.EventJobStarted, JobID: "Unit 10", Attempt: 1})
	viewer := &logViewer{onKey: graph.navigate}
	reporter := &Reporter{graph: graph, viewer: viewer, runID: "run", options: Options{WindowLines: 8}}
	lines := reporter.displayLines()
	got := strings.Join(lines, "\n")
	if len(lines) > 8 || !strings.Contains(got, "7/10 passed · 2 running · 1 failed") ||
		!strings.Contains(got, "Unit 09") || strings.Contains(got, "Unit 01") || !strings.Contains(got, "more jobs") {
		t.Fatalf("bounded live groups: %q", lines)
	}
	viewerKeys(viewer, "\r")
	got = strings.Join(reporter.displayLines(), "\n")
	if !strings.Contains(got, "7/10 passed · 2 running · 1 failed") ||
		strings.Contains(got, "Unit ") || !strings.Contains(got, "Enter to expand") {
		t.Fatalf("collapsed group renders children or loses aggregate counts: %q", got)
	}
	viewerKeys(viewer, "\n\x1b[F")
	got = strings.Join(reporter.displayLines(), "\n")
	if !strings.Contains(got, "Unit 10") || !strings.Contains(got, "Checks") {
		t.Fatalf("End did not reveal last job with its group: %q", got)
	}
	viewerKeys(viewer, "\x1b[H")
	got = strings.Join(reporter.displayLines(), "\n")
	if !strings.Contains(got, "Unit 01") || strings.Contains(got, "Unit 10") {
		t.Fatalf("Home did not reveal first jobs: %q", got)
	}
	graph.update(engine.Event{Type: engine.EventJobFinished, JobID: "Unit 09", Status: engine.StatusSuccess})
	got = strings.Join(reporter.displayLines(), "\n")
	if !strings.Contains(got, "Unit 01") || strings.Contains(got, "Unit 10") {
		t.Fatalf("status update changed user's viewport: %q", got)
	}
	viewerKeys(viewer, "\r")
	plain := strings.Join(graph.lines(reporter, true), "\n")
	if strings.Contains(plain, "Enter to") || strings.Contains(plain, "more jobs") ||
		!strings.Contains(plain, "Unit 01") || !strings.Contains(plain, "Unit 10") {
		t.Fatalf("plain graph must expand all jobs without interactive controls: %q", plain)
	}
}

func TestStageGroupAllowedFailuresAreWarnings(t *testing.T) {
	for _, test := range []struct {
		name    string
		status  engine.JobStatus
		allowed bool
		want    string
	}{
		{"allowed failure", engine.StatusSuccess, false, "\x1b[38;5;214m●\x1b[0m Checks  1/2 passed · 1 warning"},
		{"blocking failure", engine.StatusFailed, false, "\x1b[31m●\x1b[0m Checks  0/2 passed · 1 failed · 1 warning"},
		{"multiple warnings", engine.StatusFailed, true, "\x1b[38;5;214m●\x1b[0m Checks  0/2 passed · 2 warnings"},
		{"still running", engine.StatusRunning, false, "\x1b[36m⠋\x1b[0m Checks  0/2 passed · 1 running · 1 warning"},
	} {
		t.Run(test.name, func(t *testing.T) {
			group := &workflow.Group{Name: "Checks"}
			graph := newRunGraph(graphPlan(t,
				workflow.Job{ID: "allowed", Group: group},
				workflow.Job{ID: "other", Group: group},
			))
			jobs := []engine.JobRunResult{
				{JobID: "allowed", Status: engine.StatusFailed, AllowedFailure: true},
				{JobID: "other", Status: test.status, AllowedFailure: test.allowed},
			}
			reporter := &Reporter{color: true}
			for _, job := range jobs {
				graph.update(engine.Event{
					Type: engine.EventJobFinished, JobID: job.JobID,
					Status: job.Status, AllowedFailure: job.AllowedFailure,
				})
			}
			if got := graph.groups[0].summary(reporter); got != test.want {
				t.Fatalf("live summary = %q, want %q", got, test.want)
			}
			graph.finish(engine.RunResult{ID: "run", Jobs: jobs})
			if got := graph.groups[0].summary(reporter); got != test.want {
				t.Fatalf("final summary = %q, want %q", got, test.want)
			}
		})
	}
}

func TestStageGroupNavigationStaysWithinWindowAcrossGroups(t *testing.T) {
	var jobs []workflow.Job
	for i := 0; i < 30; i++ {
		jobs = append(jobs, workflow.Job{ID: fmt.Sprintf("job-%02d", i), Group: &workflow.Group{Name: fmt.Sprintf("stage-%d", i/3), Order: i / 3}})
	}
	for height := 1; height <= 12; height++ {
		graph := newRunGraph(graphPlan(t, jobs...))
		reporter := &Reporter{graph: graph, viewer: &logViewer{}, options: Options{WindowLines: height}}
		for i := 0; i < 50; i++ {
			lines := reporter.displayLines()
			if len(lines) > height {
				t.Fatalf("height %d, cursor %d: rendered %d rows: %q", height, graph.cursor, len(lines), lines)
			}
			// A one-line window has only room for the input help.
			if height > 1 {
				group, child := graph.groupRow(graph.cursor, true)
				name := group.label.Name
				if child >= 0 {
					name = group.jobs[child].id
				}
				if !strings.Contains(strings.Join(lines, "\n"), name) {
					t.Fatalf("height %d: selected %q is hidden: %q", height, name, lines)
				}
			}
			graph.navigate("\x1b[B")
		}
		graph.navigate("\x1b[H")
		graph.navigate("\r")
		lines := strings.Join(reporter.displayLines(), "\n")
		if strings.Contains(lines, "job-00") || strings.Contains(lines, "job-01") {
			t.Fatalf("height %d: collapsed jobs rendered: %q", height, lines)
		}
	}
}

func TestStageGroupSummariesRetainTerminalStatesAndFailureOutput(t *testing.T) {
	group := &workflow.Group{Name: "Checks"}
	graph := newRunGraph(graphPlan(t,
		workflow.Job{ID: "fail", Group: group},
		workflow.Job{ID: "skip", Group: group},
		workflow.Job{ID: "cancel", Group: group},
		workflow.Job{ID: "manual", Group: group},
	))
	for id, status := range map[string]engine.JobStatus{
		"fail": engine.StatusFailed, "skip": engine.StatusSkipped,
		"cancel": engine.StatusCanceled, "manual": engine.StatusManual,
	} {
		graph.update(engine.Event{Type: engine.EventJobFinished, JobID: id, Status: status})
	}
	reporter := &Reporter{
		jobs:    map[string]*jobView{"fail": {identity: engine.JobIdentity{JobID: "fail", Attempt: 1}, lines: []string{"failure details"}}},
		jobLogs: map[string][]string{logKey("", "fail"): {"1234567890abcdef"}},
	}
	got := strings.Join(graph.runLines(reporter, true), "\n")
	for _, want := range []string{"1 failed", "1 skipped", "1 canceled", "1 manual", "failure details", "log: nod log show 12345678"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
}

func TestBlockedJobGraphStateAndColor(t *testing.T) {
	graph := graphForPlan(engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{
		ID: "build", BlockedReason: "no configured runner matches the job tags",
	}}})
	job := graph.jobs["build"]
	if job.status != string(engine.StatusBlocked) {
		t.Fatalf("planned status = %q, want blocked", job.status)
	}
	if got := graph.jobState(job); !strings.Contains(got, "Blocked · no configured runner") {
		t.Fatalf("blocked state = %q", got)
	}
	reporter := &Reporter{color: true}
	if got := reporter.jobIcon(job.status, false); got != "\x1b[38;5;141m○\x1b[0m" {
		t.Fatalf("blocked icon = %q, want purple hollow circle", got)
	}
	graph.reset("retry")
	if graph.jobs["build"].status != string(engine.StatusBlocked) {
		t.Fatal("graph reset lost the planned blocked state")
	}
	graph.finish(engine.RunResult{ID: "run", Outcome: engine.OutcomeIncomplete, Jobs: []engine.JobRunResult{{
		JobID: "build", Status: engine.StatusBlocked, BlockedReason: job.blockedReason,
	}}})
	if graph.jobs["build"].status != string(engine.StatusBlocked) ||
		!strings.Contains(graph.jobState(graph.jobs["build"]), "no configured runner") {
		t.Fatalf("finished graph lost blocked status or reason: %#v", graph.jobs["build"])
	}
}

func TestSkippedJobGraphStateAndReason(t *testing.T) {
	graph := graphForPlan(engine.PlanSnapshot{Jobs: []engine.JobSnapshot{
		{ID: "build"},
		{ID: "notify", SkipReason: "never runs"},
		{ID: "deploy", Dependencies: []workflow.Dependency{
			{JobID: "build", Condition: workflow.OnSuccessOrSkipped}, {JobID: "notify", Condition: workflow.OnSuccessOrSkipped},
		}},
	}})
	graph.reset("run")
	if got := graph.jobState(graph.jobs["notify"]); got != "Skipped · never runs" {
		t.Fatalf("planned state = %q", got)
	}
	if got := strings.Join(dependencyLabels(graph.jobs["deploy"].dependencies, true), ", "); got != "build, notify" {
		t.Fatalf("dependency labels = %q", got)
	}
	graph.finish(engine.RunResult{ID: "run", Outcome: engine.OutcomeFailed, Jobs: []engine.JobRunResult{
		{JobID: "build", Status: engine.StatusFailed},
		{JobID: "notify", Status: engine.StatusSkipped, SkipReason: "never runs"},
		{JobID: "deploy", Status: engine.StatusSkipped},
	}})
	if got := graph.jobState(graph.jobs["notify"]); got != "Skipped · never runs" {
		t.Fatalf("finished state = %q", got)
	}
	if got := graph.jobState(graph.jobs["deploy"]); got != "Blocked by build" {
		t.Fatalf("blocked state = %q", got)
	}
}

func TestDependencyGraphFinalStatusesAndColors(t *testing.T) {
	plan := graphPlan(t,
		workflow.Job{ID: "build"},
		workflow.Job{ID: "lint", AllowFailure: true},
		workflow.Job{ID: "test"},
		workflow.Job{ID: "review", Manual: true},
		workflow.Job{ID: "skip"},
		workflow.Job{ID: "cancel"},
		workflow.Job{ID: "notify", Dependencies: []workflow.Dependency{{JobID: "test", Condition: workflow.OnFailure}}},
	)
	run := engine.RunResult{ID: "r", Outcome: engine.OutcomeFailed, Jobs: []engine.JobRunResult{
		{JobID: "build", Status: engine.StatusSuccess, Attempts: []engine.AttemptResult{{ID: "1234567890abcdef", Number: 1}}},
		{JobID: "lint", Status: engine.StatusFailed, AllowedFailure: true, Attempts: []engine.AttemptResult{
			{ID: "aaaaaaaa12345678", Number: 1, ExitCode: 7},
			{ID: "bbbbbbbb12345678", Number: 2, ExitCode: 7},
		}},
		{JobID: "test", Status: engine.StatusFailed},
		{JobID: "review", Status: engine.StatusManual},
		{JobID: "skip", Status: engine.StatusSkipped},
		{JobID: "cancel", Status: engine.StatusCanceled},
		{JobID: "notify", Status: engine.StatusSuccess},
	}}
	for _, noColor := range []bool{false, true} {
		t.Run(fmt.Sprint("no-color=", noColor), func(t *testing.T) {
			var stdout bytes.Buffer
			reporter, err := newReporter(Options{Stdout: &stdout, Terminal: true, NoColor: noColor}, func(io.Writer) (bool, func() error, error) {
				return true, nil, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = reporter.Close() })
			if err := reporter.SetPlan(plan); err != nil {
				t.Fatal(err)
			}
			reporter.graph.finish(run)
			stdout.WriteString(strings.Join(reporter.graph.lines(reporter, true), "\n"))
			for _, expected := range []string{
				"build", "Failed · exit 7 · attempt 2 · allow failure",
				"test", "review", "Manual", "skip", "Skipped", "cancel", "Canceled", "test on failure",
				"Done · id 12345678", "allow failure · id bbbbbbbb",
			} {
				if !strings.Contains(stdout.String(), expected) {
					t.Errorf("missing %q in %q", expected, stdout.String())
				}
			}
			if strings.Contains(stdout.String(), "aaaaaaaa") || strings.Contains(stdout.String(), "1234567890abcdef") {
				t.Fatalf("graph contains an old or unabbreviated attempt ID: %q", stdout.String())
			}
			if noColor && strings.Contains(stdout.String(), "\x1b") {
				t.Fatalf("no-color emitted ANSI: %q", stdout.String())
			}
			if !noColor {
				for _, color := range []string{"\x1b[32m●", "\x1b[31m●", "\x1b[38;5;214m●"} {
					if !strings.Contains(stdout.String(), color) {
						t.Errorf("missing status color %q in %q", color, stdout.String())
					}
				}
			}
		})
	}
}

func TestRunDisplayRetainsJobStatusesAndOnlyFailureOutput(t *testing.T) {
	plan := graphPlan(t,
		workflow.Job{ID: "build"},
		workflow.Job{ID: "test", Dependencies: []workflow.Dependency{{JobID: "build", Condition: workflow.OnSuccess}}},
		workflow.Job{ID: "publish", Dependencies: []workflow.Dependency{{JobID: "test", Condition: workflow.OnSuccess}}},
	)
	for _, failed := range []bool{false, true} {
		t.Run(fmt.Sprint("failed=", failed), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			reporter, err := newReporter(Options{Stdout: &stdout, Stderr: &stderr, Terminal: true, NoColor: true}, func(io.Writer) (bool, func() error, error) {
				return true, nil, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			defer reporter.Close()
			if err := reporter.SetPlan(plan); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			identity := engine.JobIdentity{RunID: "abcd1234", JobID: "test", Attempt: 1}
			output, err := reporter.Output(ctx, identity)
			if err != nil {
				t.Fatal(err)
			}
			if err := reporter.Emit(ctx, engine.Event{Type: engine.EventJobStarted, RunID: identity.RunID, JobID: identity.JobID, Attempt: 1}); err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(output.Stderr, "auth.test.ts:42 - expected 200, received 401\n"); err != nil {
				t.Fatal(err)
			}
			status, outcome, exit := engine.StatusSuccess, engine.OutcomeSuccess, 0
			publish := engine.StatusSuccess
			if failed {
				status, outcome, exit, publish = engine.StatusFailed, engine.OutcomeFailed, 1, engine.StatusSkipped
			}
			for _, kind := range []engine.EventType{engine.EventJobAttemptFinished, engine.EventJobFinished} {
				if err := reporter.Emit(ctx, engine.Event{Type: kind, RunID: identity.RunID, JobID: identity.JobID, Attempt: 1, Status: status, ExitCode: exit, Duration: time.Second}); err != nil {
					t.Fatal(err)
				}
			}
			reporter.LogReady(identity)
			result := engine.RunResult{ID: identity.RunID, Outcome: outcome, Jobs: []engine.JobRunResult{
				{JobID: "build", Status: engine.StatusSuccess},
				{JobID: "test", Status: status, Attempts: []engine.AttemptResult{{ID: identity.AttemptID(), Number: 1, ExitCode: exit, Duration: time.Second}}},
				{JobID: "publish", Status: publish},
			}}
			if err := reporter.Finish(Outcome{Data: result}); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(stdout.String(), "│") || strings.Contains(stdout.String(), "exit 0") {
				t.Fatalf("run summary contains graph or redundant exit code: %q", stdout.String())
			}
			for _, name := range []string{"build", "test", "publish"} {
				if strings.Count(stdout.String(), name+" ") != 1 {
					t.Errorf("expected one status row for %s in %q", name, stdout.String())
				}
			}
			if failed {
				for _, expected := range []string{"Failed · exit 1 · 1.0s", "Blocked by test", "auth.test.ts:42", "nod log show"} {
					if !strings.Contains(stdout.String(), expected) {
						t.Errorf("missing failure context %q in %q", expected, stdout.String())
					}
				}
			} else {
				if !strings.HasPrefix(stdout.String(), "Run abcd1234: success\n") ||
					strings.Count(stdout.String(), "Done") != 3 {
					t.Fatalf("success summary = %q", stdout.String())
				}
				if strings.Contains(stdout.String(), "auth.test.ts:42") || strings.Contains(stdout.String(), "nod log show") {
					t.Fatalf("successful job output was retained: %q", stdout.String())
				}
			}
			if reporter.renderedLines != 0 {
				t.Fatalf("live window remains after completion: %d", reporter.renderedLines)
			}
			if !strings.Contains(stdout.String(), " · id "+shortID(identity.AttemptID())) {
				t.Fatalf("run summary omits job ID: %q", stdout.String())
			}
		})
	}
}

func TestRunWindowKeepsActiveWorkVisibleAboveManyPendingJobs(t *testing.T) {
	var jobs []workflow.Job
	for index := 0; index < 30; index++ {
		jobs = append(jobs, workflow.Job{ID: fmt.Sprintf("job-%02d", index)})
	}
	graph := newRunGraph(graphPlan(t, jobs...))
	graph.update(engine.Event{Type: engine.EventJobStarted, JobID: "job-00", Attempt: 1})
	reporter := &Reporter{graph: graph, runID: "abcd", options: Options{WindowLines: 5}}
	lines := reporter.displayLines()
	if len(lines) > 5 || !strings.Contains(strings.Join(lines, "\n"), "job-00") ||
		!strings.Contains(strings.Join(lines, "\n"), "Running") {
		t.Fatalf("active work hidden in %q", lines)
	}
}

// referenceRunLines formats the whole run before applying the live viewport.
func referenceRunLines(graph *runGraph, reporter *Reporter, final bool) []string {
	width := graph.nameWidth()
	var lines []string
	active := -1
	for _, row := range graph.expandedRows() {
		job := row.job
		if job == nil {
			continue
		}
		if !final && active < 0 && job.status == string(engine.StatusRunning) {
			active = len(lines)
		}
		if row.nested != nil {
			lines = append(lines, graph.nestedLine(reporter, *row.nested, final, true))
		} else {
			line := reporter.jobIcon(job.status, job.allowFailure) + "  " +
				fmt.Sprintf("%-*s  %s", width, safeInline(job.id), graph.jobState(job))
			if job.description != "" {
				line += " · " + safeInline(job.description)
			}
			lines = append(lines, line)
		}
		var tail *jobView
		if !final || job.status == string(engine.StatusFailed) {
			for _, view := range reporter.jobs {
				if view.identity.RunID == job.run.runID && view.identity.JobID == job.id &&
					(tail == nil || view.identity.Attempt > tail.identity.Attempt) {
					tail = view
				}
			}
		}
		var output []string
		if tail != nil {
			output = append(output, tail.lines...)
			if len(tail.current) > 0 {
				output = append(output, tail.currentLine())
			}
			output = output[max(0, len(output)-jobTailLines):]
		}
		if final && job.status == string(engine.StatusFailed) {
			for _, warning := range job.warnings {
				output = append(output, reporter.severityIcon(workflow.SeverityWarning)+" warning: "+safeInline(warning))
			}
		}
		if final && job.status != string(engine.StatusSuccess) {
			for _, id := range reporter.jobLogs[logKey(job.run.runID, job.id)] {
				output = append(output, "log: nod log show "+shortID(id))
			}
		}
		indent := "   "
		if row.nested != nil {
			indent = strings.Repeat(" ", len([]rune(row.nested.prefix))) + indent
		}
		for _, text := range output {
			lines = append(lines, indent+text)
		}
	}
	if !final {
		limit := max(1, reporter.windowLines()-2)
		if len(lines) > limit {
			start := min(max(0, active), len(lines)-limit)
			lines = lines[start : start+limit]
		}
	}
	return lines
}

func TestRunLinesMatchesFullRenderAndClipping(t *testing.T) {
	grandchild := &engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "same"}}}
	child := &engine.PlanSnapshot{Jobs: []engine.JobSnapshot{
		{ID: "same", Child: grandchild}, {ID: "child-last"},
	}}
	graph := graphForPlan(engine.PlanSnapshot{Jobs: []engine.JobSnapshot{
		{ID: "same", Description: "parent\x1b[31m"},
		{ID: "trigger", Child: child, Dependencies: []workflow.Dependency{{JobID: "same"}}},
		{ID: "last"},
	}})
	graph.runID = "parent"
	childGraph := graph.jobs["trigger"].child
	childGraph.runID = "child"
	childGraph.jobs["same"].child.runID = "grandchild"
	childGraph.jobs["same"].warnings = []string{"warning\x1b[31m"}
	reporter := &Reporter{
		jobs: map[string]*jobView{
			"parent-old": {identity: engine.JobIdentity{RunID: "parent", JobID: "same", Attempt: 1}, lines: []string{"old"}},
			"parent-new": {identity: engine.JobIdentity{RunID: "parent", JobID: "same", Attempt: 3}, lines: []string{"one", "two", "three", "four", "five", "six"}, current: []byte("partial"), lineTruncated: true},
			"child":      {identity: engine.JobIdentity{RunID: "child", JobID: "same", Attempt: 2}, lines: []string{"child output"}},
			"grandchild": {identity: engine.JobIdentity{RunID: "grandchild", JobID: "same", Attempt: 1}, current: []byte("grandchild output")},
			"last":       {identity: engine.JobIdentity{RunID: "parent", JobID: "last", Attempt: 1}, lines: []string{"last output"}},
			"unrelated":  {identity: engine.JobIdentity{RunID: "other", JobID: "same", Attempt: 9}, lines: []string{"wrong run"}},
		},
		jobLogs: map[string][]string{
			logKey("child", "same"):  {"first-log-id", "second-log-id"},
			logKey("parent", "last"): {"last-log-id"},
		},
	}
	jobs := []*graphJob{graph.jobs["same"], graph.jobs["trigger"], childGraph.jobs["same"],
		childGraph.jobs["same"].child.jobs["same"], childGraph.jobs["child-last"], graph.jobs["last"]}
	for _, active := range []int{-1, 0, 2, 3, 5} {
		for _, job := range jobs {
			job.status = string(engine.StatusPending)
		}
		childGraph.jobs["same"].status = string(engine.StatusFailed)
		graph.jobs["last"].status = string(engine.StatusFailed)
		if active >= 0 {
			jobs[active].status = string(engine.StatusRunning)
		}
		for _, color := range []bool{false, true} {
			reporter.color = color
			for _, height := range []int{0, 3, 5, 8, 12, 100} {
				reporter.options.WindowLines = height
				for _, final := range []bool{false, true} {
					got := graph.runLines(reporter, final)
					want := referenceRunLines(graph, reporter, final)
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("active=%d color=%t height=%d final=%t\ngot:  %q\nwant: %q", active, color, height, final, got, want)
					}
				}
			}
		}
	}
	if got := graphForPlan(engine.PlanSnapshot{}).runLines(reporter, false); got != nil {
		t.Fatalf("empty run = %q, want nil", got)
	}
}

func BenchmarkRunLinesLargeWorkflow(b *testing.B) {
	const size = 1000
	jobs := make([]workflow.Job, 0, size)
	reporter := &Reporter{options: Options{WindowLines: 12}, jobs: make(map[string]*jobView)}
	for i := 0; i < size; i++ {
		id := fmt.Sprintf("job-%04d", i)
		jobs = append(jobs, workflow.Job{ID: id})
		reporter.jobs[id] = &jobView{identity: engine.JobIdentity{JobID: id, Attempt: 1}, lines: []string{"output"}}
	}
	graph := graphForJobs(jobs)
	graph.cacheDescendants()
	graph.jobs["job-0999"].status = string(engine.StatusRunning)
	for _, bench := range []struct {
		name string
		run  func(*runGraph, *Reporter, bool) []string
	}{
		{"visible", (*runGraph).runLines},
		{"full-render-reference", referenceRunLines},
	} {
		b.Run(bench.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if len(bench.run(graph, reporter, false)) == 0 {
					b.Fatal("empty run")
				}
			}
		})
	}
}

func TestSuccessfulJobClearsOnlyItsOutputWhileOtherJobsRun(t *testing.T) {
	reporter, err := newReporter(Options{Terminal: true, NoColor: true}, func(io.Writer) (bool, func() error, error) {
		return true, nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reporter.Close() })
	if err := reporter.SetPlan(graphPlan(t, workflow.Job{ID: "build"}, workflow.Job{ID: "test"})); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, name := range []string{"build", "test"} {
		identity := engine.JobIdentity{RunID: "r", JobID: name, Attempt: 1}
		if err := reporter.Emit(ctx, engine.Event{Type: engine.EventJobStarted, RunID: "r", JobID: name, Attempt: 1}); err != nil {
			t.Fatal(err)
		}
		output, err := reporter.Output(ctx, identity)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(output.Stdout, name+" output\n"); err != nil {
			t.Fatal(err)
		}
	}
	for _, kind := range []engine.EventType{engine.EventJobAttemptFinished, engine.EventJobFinished} {
		if err := reporter.Emit(ctx, engine.Event{Type: kind, RunID: "r", JobID: "build", Attempt: 1, Status: engine.StatusSuccess}); err != nil {
			t.Fatal(err)
		}
	}
	reporter.mu.Lock()
	display := strings.Join(reporter.displayLines(), "\n")
	reporter.mu.Unlock()
	buildID := (engine.JobIdentity{RunID: "r", JobID: "build", Attempt: 1}).AttemptID()
	for _, expected := range []string{"build  Done · id " + shortID(buildID), "test   Running", "test output"} {
		if !strings.Contains(display, expected) {
			t.Errorf("missing %q in %q", expected, display)
		}
	}
	if strings.Contains(display, "build output") {
		t.Fatalf("successful job's output remains visible: %q", display)
	}
}

func TestGroupedRunShowsPreparationAndImagePullProgress(t *testing.T) {
	reporter, err := newReporter(Options{Terminal: true, NoColor: true}, func(io.Writer) (bool, func() error, error) {
		return true, nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reporter.Close() })
	display := func() string {
		reporter.mu.Lock()
		defer reporter.mu.Unlock()
		return strings.Join(reporter.displayLines(), "\n")
	}
	if err := reporter.StartPreparation(); err != nil {
		t.Fatal(err)
	}
	if got := display(); !strings.Contains(got, "Preparing jobs") {
		t.Fatalf("preparation display = %q", got)
	}
	stage := &workflow.Group{Name: "test"}
	if err := reporter.SetPlan(graphPlan(t, workflow.Job{ID: "container", Group: stage, Action: workflow.Command{Image: "alpine"}})); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	identity := engine.JobIdentity{RunID: "run", JobID: "container", Attempt: 1}
	for _, kind := range []engine.EventType{engine.EventRunStarted, engine.EventJobStarted} {
		if err := reporter.Emit(ctx, engine.Event{Type: kind, RunID: identity.RunID, JobID: identity.JobID, Attempt: identity.Attempt}); err != nil {
			t.Fatal(err)
		}
	}
	output, err := reporter.Output(ctx, identity)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"Trying to pull docker.io/library/alpine...", "Unable to find image 'alpine:latest' locally", "db49bbfb61a8: Downloading"} {
		if _, err := io.WriteString(output.Stderr, line+"\n"); err != nil {
			t.Fatal(err)
		}
		if got := display(); !strings.Contains(got, "Image pull · "+line) || strings.Contains(got, "Preparing jobs") {
			t.Fatalf("image pull display = %q", got)
		}
	}
	if _, err := io.WriteString(output.Stdout, "ordinary script output\n"); err != nil {
		t.Fatal(err)
	}
	if got := display(); !strings.Contains(got, "container  Running") || strings.Contains(got, "Image pull") || strings.Contains(got, "ordinary script output") {
		t.Fatalf("script display = %q", got)
	}
}

func TestOnlyFailedJobTailIsPermanentAndPrintedOnce(t *testing.T) {
	for _, status := range []engine.JobStatus{engine.StatusSuccess, engine.StatusFailed} {
		t.Run(string(status), func(t *testing.T) {
			var stderr bytes.Buffer
			reporter, err := newReporter(Options{Stderr: &stderr, Terminal: true, NoColor: true}, func(io.Writer) (bool, func() error, error) {
				return true, nil, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = reporter.Close() })
			ctx := context.Background()
			output, err := reporter.Output(ctx, engine.JobIdentity{RunID: "r", JobID: "build", Attempt: 1})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(output.Stdout, "first\nsecond\nthird\nfourth\nfifth\nsixth\nlast"); err != nil {
				t.Fatal(err)
			}
			// Ignore animation writes; only inspect bytes written at completion.
			stderr.Reset()
			for _, kind := range []engine.EventType{engine.EventJobAttemptFinished, engine.EventJobFinished} {
				if err := reporter.Emit(ctx, engine.Event{Type: kind, RunID: "r", JobID: "build", Attempt: 1, Status: status}); err != nil {
					t.Fatal(err)
				}
			}
			if err := reporter.Finish(Outcome{}); err != nil {
				t.Fatal(err)
			}
			if status == engine.StatusSuccess {
				if strings.Contains(stderr.String(), "  third\n") || strings.Contains(stderr.String(), "use --verbose") {
					t.Fatalf("successful tail was retained: %q", stderr.String())
				}
				return
			}
			for _, expected := range []string{"use --verbose", "  third\n", "  fourth\n", "  fifth\n", "  sixth\n", "  last\n"} {
				if strings.Count(stderr.String(), expected) != 1 {
					t.Errorf("expected %q exactly once in %q", expected, stderr.String())
				}
			}
			if reporter.renderedLines != 0 || strings.Contains(stderr.String(), "  first\n") {
				t.Fatalf("tail was not bounded and permanent: %q", stderr.String())
			}
		})
	}
}

func TestGraphCrossingsDoNotInventDependencies(t *testing.T) {
	lanes := []string{"a", "b", "c"}
	remaining := map[string]int{"a": 0, "b": 1, "c": 0}
	incoming := map[int]bool{0: true, 2: true}
	if got := graphConnector(lanes, incoming, remaining, 0); got != "├──┊──╯" {
		t.Fatalf("unrelated b lane should cross without joining: %q", got)
	}
	incoming[1] = true
	if got := graphConnector(lanes, incoming, remaining, 0); got != "├──┼──╯" {
		t.Fatalf("incoming b lane should join: %q", got)
	}
}

func TestWideGraphsUseBoundedLayoutAndJSONSkipsLayout(t *testing.T) {
	var jobs []workflow.Job
	var dependencies []workflow.Dependency
	for i := 0; i < 64; i++ {
		id := fmt.Sprintf("root-%02d", i)
		jobs = append(jobs, workflow.Job{ID: id})
		dependencies = append(dependencies, workflow.Dependency{JobID: id, Condition: workflow.OnSuccess})
	}
	jobs = append(jobs, workflow.Job{ID: "join", Dependencies: dependencies})
	plan := graphPlan(t, jobs...)
	graph := newRunGraph(plan)
	if !graph.compact || len(graph.rows) != len(jobs) {
		t.Fatalf("wide graph did not collapse to one row per job: %d rows", len(graph.rows))
	}
	for _, row := range graph.rows {
		if len(row.prefix) > maxGraphLanes*9 {
			t.Fatalf("graph prefix exceeded lane cap: %q", row.prefix)
		}
	}
	graph.update(engine.Event{Type: engine.EventJobStarted, JobID: "root-32", Attempt: 1})
	reporter := &Reporter{options: Options{WindowLines: 8}}
	live := graph.lines(reporter, false)
	if len(live) > 6 || !strings.Contains(strings.Join(live, "\n"), "root-32") || !strings.Contains(strings.Join(live, "\n"), "Running") {
		t.Fatalf("live graph did not bound rows or show active work: %v", live)
	}
	final := strings.Join(graph.lines(reporter, true), "\n")
	for _, dependency := range dependencies {
		if !strings.Contains(final, dependency.JobID) {
			t.Fatalf("final graph omitted dependency %s", dependency.JobID)
		}
	}
	if !strings.Contains(final, "Waiting · needs root-00, root-01") {
		t.Fatalf("wide graph did not explicitly list edges: %s", final)
	}
	jsonReporter, err := New(Options{Format: "json"})
	if err != nil {
		t.Fatal(err)
	}
	defer jsonReporter.Close()
	if err := jsonReporter.SetPlan(plan); err != nil {
		t.Fatal(err)
	}
	if jsonReporter.graph != nil {
		t.Fatal("JSON mode allocated a terminal graph")
	}
}

func TestTruncatedSingleLineTailPointsToVerbose(t *testing.T) {
	for _, suffix := range []string{"", "\n"} {
		t.Run(fmt.Sprintf("suffix=%q", suffix), func(t *testing.T) {
			var stderr bytes.Buffer
			reporter, err := newReporter(Options{Stderr: &stderr, Terminal: true, NoColor: true}, func(io.Writer) (bool, func() error, error) {
				return true, nil, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			defer reporter.Close()
			output, err := reporter.Output(context.Background(), engine.JobIdentity{JobID: "build", Attempt: 1})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(output.Stdout, strings.Repeat("x", maxLineBytes+1)+suffix); err != nil {
				t.Fatal(err)
			}
			if err := reporter.Emit(context.Background(), engine.Event{Type: engine.EventJobFinished, JobID: "build", Attempt: 1, Status: engine.StatusFailed}); err != nil {
				t.Fatal(err)
			}
			if err := reporter.Finish(Outcome{}); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(stderr.String(), "use --verbose") ||
				!strings.Contains(stderr.String(), strings.Repeat("x", maxLineBytes)+"…\n") {
				t.Fatalf("long line was silently truncated: %q", stderr.String())
			}
		})
	}
}

func TestVerboseInterleavedPartialLinesKeepAttribution(t *testing.T) {
	for _, sameJob := range []bool{false, true} {
		t.Run(fmt.Sprint("same-job=", sameJob), func(t *testing.T) {
			var stderr bytes.Buffer
			reporter, err := New(Options{Stderr: &stderr, Verbose: true})
			if err != nil {
				t.Fatal(err)
			}
			defer reporter.Close()
			a, err := reporter.Output(context.Background(), engine.JobIdentity{JobID: "a", Attempt: 1})
			if err != nil {
				t.Fatal(err)
			}
			bID := "b"
			if sameJob {
				bID = "a"
			}
			b, err := reporter.Output(context.Background(), engine.JobIdentity{JobID: bID, Attempt: 1})
			if err != nil {
				t.Fatal(err)
			}
			for _, write := range []struct {
				writer io.Writer
				text   string
			}{{a.Stdout, "a"}, {b.Stderr, "b\n"}, {a.Stdout, "c"}} {
				if _, err := io.WriteString(write.writer, write.text); err != nil {
					t.Fatal(err)
				}
			}
			if err := reporter.Finish(Outcome{}); err != nil {
				t.Fatal(err)
			}
			want := "[a · attempt 1] a\n[" + bID + " · attempt 1] b\n[a · attempt 1] c\n"
			if stderr.String() != want {
				t.Fatalf("interleaved output = %q, want %q", stderr.String(), want)
			}
		})
	}
}
func TestVerboseStreamsAllOutputWithoutClearingOrTruncating(t *testing.T) {
	var stderr bytes.Buffer
	reporter, err := newReporter(Options{Stderr: &stderr, Terminal: true, Verbose: true, NoColor: true}, func(io.Writer) (bool, func() error, error) {
		return true, nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reporter.Close() })
	ctx := context.Background()
	output, err := reporter.Output(ctx, engine.JobIdentity{JobID: "build", Attempt: 2})
	if err != nil {
		t.Fatal(err)
	}
	longLine := strings.Repeat("x", maxLineBytes*3)
	if _, err := io.WriteString(output.Stdout, "\x1b[31m"+longLine[:100]); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(output.Stdout, longLine[100:]+"\x1b[0m\n"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxWindowLines+1; i++ {
		if _, err := fmt.Fprintf(output.Stderr, "line %d\n", i); err != nil {
			t.Fatal(err)
		}
	}
	if err := reporter.Finish(Outcome{}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stderr.String(), "\x1b") ||
		!strings.Contains(stderr.String(), "[build · attempt 2] "+longLine+"\n") ||
		strings.Count(stderr.String(), "[build · attempt 2]") != maxWindowLines+2 {
		t.Fatalf("verbose output was cleared, truncated, or missing labels: %q", stderr.String())
	}
}

func TestRunSummaryShowsFailedAttemptWarnings(t *testing.T) {
	for _, grouped := range []bool{false, true} {
		t.Run(fmt.Sprintf("grouped=%v", grouped), func(t *testing.T) {
			build := workflow.Job{ID: "build"}
			other := workflow.Job{ID: "other"}
			if grouped {
				build.Group = &workflow.Group{Name: "build"}
				other.Group = build.Group
			}
			var stdout, stderr bytes.Buffer
			reporter, err := New(Options{Stdout: &stdout, Stderr: &stderr})
			if err != nil {
				t.Fatal(err)
			}
			defer reporter.Close()
			if err := reporter.SetPlan(graphPlan(t, build, other)); err != nil {
				t.Fatal(err)
			}
			const message = "publish artifacts: artifact limit exceeded"
			for _, event := range []engine.Event{
				{Type: engine.EventRunStarted, RunID: "run"},
				{Type: engine.EventJobStarted, RunID: "run", JobID: "build", Attempt: 1},
				{Type: engine.EventWarning, RunID: "run", JobID: "build", Attempt: 1, Message: "old attempt warning"},
				{Type: engine.EventJobAttemptFinished, RunID: "run", JobID: "build", Attempt: 1, Status: engine.StatusFailed},
				{Type: engine.EventJobStarted, RunID: "run", JobID: "build", Attempt: 2},
				{Type: engine.EventWarning, RunID: "run", JobID: "build", Attempt: 2, Message: message + "\x1b[31m"},
				{Type: engine.EventJobFinished, RunID: "run", JobID: "build", Attempt: 2, Status: engine.StatusFailed},
				{Type: engine.EventJobStarted, RunID: "run", JobID: "other", Attempt: 1},
				{Type: engine.EventWarning, RunID: "run", JobID: "other", Attempt: 1, Message: "successful job warning"},
				{Type: engine.EventJobFinished, RunID: "run", JobID: "other", Attempt: 1, Status: engine.StatusSuccess},
			} {
				if err := reporter.Emit(context.Background(), event); err != nil {
					t.Fatal(err)
				}
			}
			if err := reporter.Finish(Outcome{
				Data: engine.RunResult{ID: "run", Outcome: engine.OutcomeFailed, Jobs: []engine.JobRunResult{
					{JobID: "build", Status: engine.StatusFailed, Attempts: []engine.AttemptResult{{Number: 1}, {Number: 2}}},
					{JobID: "other", Status: engine.StatusSuccess, Attempts: []engine.AttemptResult{{Number: 1}}},
				}},
				Diagnostics: []workflow.Diagnostic{{Severity: workflow.SeverityWarning, Code: "run.warning", JobID: "build", Message: message + "\x1b[31m"}},
			}); err != nil {
				t.Fatal(err)
			}
			summary := stdout.String()
			buildAt, warningAt, otherAt := strings.Index(summary, "build  Failed"), strings.Index(summary, "! warning: "+message), strings.Index(summary, "other")
			if buildAt < 0 || warningAt <= buildAt || otherAt <= warningAt ||
				strings.Contains(summary, "old attempt warning") || strings.Contains(summary, "successful job warning") ||
				strings.Contains(summary, "\x1b") {
				t.Fatalf("unexpected summary:\n%s", summary)
			}
			if strings.Contains(stderr.String(), "[run.warning] (build): "+message) {
				t.Fatalf("diagnostic duplicated the summary warning: %q", stderr.String())
			}
		})
	}
}

func TestRunSummaryWarningModeHidesAttemptDetails(t *testing.T) {
	var stdout, stderr bytes.Buffer
	reporter, err := New(Options{Stdout: &stdout, Stderr: &stderr, WarningMode: WarningModeSummary})
	if err != nil {
		t.Fatal(err)
	}
	defer reporter.Close()
	if err := reporter.SetPlan(graphPlan(t, workflow.Job{ID: "build"})); err != nil {
		t.Fatal(err)
	}
	const message = "publish artifacts: artifact limit exceeded"
	for _, event := range []engine.Event{
		{Type: engine.EventRunStarted, RunID: "run"},
		{Type: engine.EventJobStarted, RunID: "run", JobID: "build", Attempt: 1},
		{Type: engine.EventWarning, RunID: "run", JobID: "build", Attempt: 1, Message: message},
		{Type: engine.EventJobFinished, RunID: "run", JobID: "build", Attempt: 1, Status: engine.StatusFailed},
	} {
		if err := reporter.Emit(context.Background(), event); err != nil {
			t.Fatal(err)
		}
	}
	if err := reporter.Finish(Outcome{
		Data: engine.RunResult{ID: "run", Outcome: engine.OutcomeFailed, Jobs: []engine.JobRunResult{
			{JobID: "build", Status: engine.StatusFailed, Attempts: []engine.AttemptResult{{Number: 1}}},
		}},
		Diagnostics: []workflow.Diagnostic{{
			Severity: workflow.SeverityWarning, Code: "run.warning", JobID: "build", Message: message,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stdout.String(), message) || strings.Contains(stderr.String(), message) ||
		!strings.Contains(stderr.String(), "build / run.warning: 1") {
		t.Fatalf("summary stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestRunSummaryDeduplicatesOnlyDisplayedWarnings(t *testing.T) {
	var stdout, stderr bytes.Buffer
	reporter, err := New(Options{Stdout: &stdout, Stderr: &stderr, Quiet: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reporter.Close()
	if err := reporter.SetPlan(graphPlan(t, workflow.Job{ID: "build"}, workflow.Job{ID: "other"})); err != nil {
		t.Fatal(err)
	}
	const repeated = "repeated warning"
	for _, event := range []engine.Event{
		{Type: engine.EventRunStarted, RunID: "run"},
		{Type: engine.EventJobStarted, RunID: "run", JobID: "build", Attempt: 1},
		{Type: engine.EventWarning, RunID: "run", JobID: "build", Attempt: 1, Message: repeated},
		{Type: engine.EventWarning, RunID: "run", JobID: "build", Attempt: 1, Message: "earlier warning"},
		{Type: engine.EventJobAttemptFinished, RunID: "run", JobID: "build", Attempt: 1, Status: engine.StatusFailed},
		{Type: engine.EventJobStarted, RunID: "run", JobID: "build", Attempt: 2},
		{Type: engine.EventWarning, RunID: "run", JobID: "build", Attempt: 2, Message: repeated},
		{Type: engine.EventJobFinished, RunID: "run", JobID: "build", Attempt: 2, Status: engine.StatusFailed},
		{Type: engine.EventJobStarted, RunID: "run", JobID: "other", Attempt: 1},
		{Type: engine.EventWarning, RunID: "run", JobID: "other", Attempt: 1, Message: "successful warning"},
		{Type: engine.EventJobFinished, RunID: "run", JobID: "other", Attempt: 1, Status: engine.StatusSuccess},
	} {
		if err := reporter.Emit(context.Background(), event); err != nil {
			t.Fatal(err)
		}
	}
	warning := func(job, message string) workflow.Diagnostic {
		return workflow.Diagnostic{Severity: workflow.SeverityWarning, Code: "run.warning", JobID: job, Message: message}
	}
	diagnostics := []workflow.Diagnostic{
		warning("build", repeated),
		warning("build", "earlier warning"),
		warning("build", repeated),
		warning("other", "successful warning"),
		warning("build", "warning without event"),
		warning("", "run-wide warning"),
		{Severity: workflow.SeverityWarning, Code: "plan.warning", JobID: "build", Message: repeated},
	}
	if err := reporter.Finish(Outcome{
		Data: engine.RunResult{ID: "run", Outcome: engine.OutcomeFailed, Jobs: []engine.JobRunResult{
			{JobID: "build", Status: engine.StatusFailed, Attempts: []engine.AttemptResult{{Number: 1}, {Number: 2}}},
			{JobID: "other", Status: engine.StatusSuccess, Attempts: []engine.AttemptResult{{Number: 1}}},
		}},
		Diagnostics: diagnostics,
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Count(stdout.String(), "! warning: "+repeated) != 1 ||
		strings.Count(stderr.String(), "[run.warning] (build): "+repeated) != 1 {
		t.Fatalf("repeated warnings: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	for _, message := range []string{"earlier warning", "successful warning", "warning without event", "run-wide warning", "[plan.warning] (build): " + repeated} {
		if !strings.Contains(stderr.String(), message) {
			t.Errorf("missing diagnostic %q in %q", message, stderr.String())
		}
	}
}

func TestRunWarningWithoutSummaryRemainsDiagnostic(t *testing.T) {
	for _, withGraph := range []bool{false, true} {
		t.Run(fmt.Sprintf("graph=%v", withGraph), func(t *testing.T) {
			var stderr bytes.Buffer
			reporter, err := New(Options{Stderr: &stderr})
			if err != nil {
				t.Fatal(err)
			}
			defer reporter.Close()
			if withGraph {
				if err := reporter.SetPlan(graphPlan(t, workflow.Job{ID: "build"})); err != nil {
					t.Fatal(err)
				}
			}
			diagnostic := workflow.Diagnostic{Severity: workflow.SeverityWarning, Code: "run.warning", JobID: "build", Message: "warning"}
			if err := reporter.Finish(Outcome{
				Data: engine.RunResult{ID: "run", Jobs: []engine.JobRunResult{
					{JobID: "build", Status: engine.StatusFailed, Attempts: []engine.AttemptResult{{Number: 1}}},
				}},
				Diagnostics: []workflow.Diagnostic{diagnostic},
			}); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(stderr.String(), "[run.warning] (build): warning") {
				t.Fatalf("warning lost without a matching summary event: %q", stderr.String())
			}
		})
	}
}

func TestChildWarningDoesNotSuppressParentDiagnostic(t *testing.T) {
	var stdout, stderr bytes.Buffer
	reporter, err := New(Options{Stdout: &stdout, Stderr: &stderr})
	if err != nil {
		t.Fatal(err)
	}
	defer reporter.Close()
	reporter.graph = graphForPlan(engine.PlanSnapshot{Jobs: []engine.JobSnapshot{
		{ID: "same"},
		{ID: "trigger", Child: &engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "same"}}}},
	}})
	for _, event := range []engine.Event{
		{Type: engine.EventRunStarted, RunID: "parent"},
		{Type: engine.EventJobStarted, RunID: "parent", JobID: "same", Attempt: 1},
		{Type: engine.EventJobFinished, RunID: "parent", JobID: "same", Attempt: 1, Status: engine.StatusFailed},
		{Type: engine.EventRunStarted, RunID: "child", ParentRunID: "parent", ParentJobID: "trigger"},
		{Type: engine.EventJobStarted, RunID: "child", ParentRunID: "parent", ParentJobID: "trigger", JobID: "same", Attempt: 1},
		{Type: engine.EventWarning, RunID: "child", ParentRunID: "parent", ParentJobID: "trigger", JobID: "same", Attempt: 1, Message: "warning"},
		{Type: engine.EventJobFinished, RunID: "child", ParentRunID: "parent", ParentJobID: "trigger", JobID: "same", Attempt: 1, Status: engine.StatusFailed},
	} {
		if err := reporter.Emit(context.Background(), event); err != nil {
			t.Fatal(err)
		}
	}
	if err := reporter.Finish(Outcome{
		Data: engine.RunResult{
			ID: "parent",
			Jobs: []engine.JobRunResult{
				{JobID: "same", Status: engine.StatusFailed, Attempts: []engine.AttemptResult{{Number: 1}}},
				{JobID: "trigger", Status: engine.StatusFailed},
			},
			Children: []engine.RunResult{{ID: "child", ParentRunID: "parent", ParentJobID: "trigger",
				Jobs: []engine.JobRunResult{{JobID: "same", Status: engine.StatusFailed, Attempts: []engine.AttemptResult{{Number: 1}}}}}},
		},
		Diagnostics: []workflow.Diagnostic{{Severity: workflow.SeverityWarning, Code: "run.warning", JobID: "same", Message: "warning"}},
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "! warning: warning") ||
		!strings.Contains(stderr.String(), "[run.warning] (same): warning") {
		t.Fatalf("child warning confused with parent diagnostic: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestChildPipelineGraphRoutesEventsAndExposesIDs(t *testing.T) {
	child, err := workflow.New([]workflow.Job{{ID: "same", Action: workflow.Command{Path: "child"}}})
	if err != nil {
		t.Fatal(err)
	}
	stage := &workflow.Group{Name: "test"}
	model, err := workflow.New([]workflow.Job{
		{ID: "same", Group: stage, Action: workflow.Command{Path: "parent"}},
		{ID: "trigger", Group: stage, Trigger: &workflow.Trigger{Workflow: &child, Strategy: "depend"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	runner, err := engine.New(engine.Options{Backends: map[string]engine.Backend{"test": graphBackend{}}})
	if err != nil {
		t.Fatal(err)
	}
	planned, err := runner.Plan(context.Background(), engine.PlanRequest{Workflow: model, Backend: "test"})
	if err != nil || planned.Plan == nil {
		t.Fatalf("plan: %v %v", err, planned.Diagnostics)
	}
	reporter, err := New(Options{Stdout: io.Discard, Stderr: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	defer reporter.Close()
	if err := reporter.SetPlan(planned.Plan); err != nil {
		t.Fatal(err)
	}
	const parentRun, childRun = "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	for _, event := range []engine.Event{
		{Type: engine.EventRunStarted, RunID: parentRun},
		{Type: engine.EventJobStarted, RunID: parentRun, JobID: "trigger", Attempt: 1},
		{Type: engine.EventRunStarted, RunID: childRun, ParentRunID: parentRun, ParentJobID: "trigger"},
		{Type: engine.EventJobStarted, RunID: childRun, ParentRunID: parentRun, ParentJobID: "trigger", JobID: "same", Attempt: 1},
		{Type: engine.EventWarning, RunID: childRun, ParentRunID: parentRun, ParentJobID: "trigger", JobID: "same", Attempt: 1, Message: "child artifact limit exceeded"},
		{Type: engine.EventJobFinished, RunID: childRun, ParentRunID: parentRun, ParentJobID: "trigger", JobID: "same", Attempt: 1, Status: engine.StatusFailed, ExitCode: 3},
	} {
		if err := reporter.Emit(context.Background(), event); err != nil {
			t.Fatal(err)
		}
	}
	nested := reporter.graph.jobs["trigger"].child.jobs["same"]
	if reporter.graph.jobs["same"].status != string(engine.StatusPending) || nested.status != string(engine.StatusFailed) {
		t.Fatalf("child event misrouted: parent=%#v child=%#v", reporter.graph.jobs["same"], nested)
	}
	identity := engine.JobIdentity{RunID: childRun, JobID: "same", Attempt: 1}
	reporter.LogReady(identity)
	got := strings.Join(reporter.graph.runLines(reporter, true), "\n")
	for _, want := range []string{
		"trigger  Running", " · child run fedcba98", "     ╰─ ● same  Failed · exit 3 · id " + shortID(identity.AttemptID()),
		"! warning: child artifact limit exceeded",
		"log: nod log show " + shortID(identity.AttemptID()),
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	retried := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	reporter.graph.finish(engine.RunResult{ID: parentRun, Jobs: []engine.JobRunResult{
		{JobID: "same", Status: engine.StatusSuccess}, {JobID: "trigger", Status: engine.StatusSuccess},
	}, Children: []engine.RunResult{{ID: retried, ParentRunID: parentRun, ParentJobID: "trigger", Jobs: []engine.JobRunResult{
		{JobID: "same", Status: engine.StatusSuccess, Attempts: []engine.AttemptResult{{ID: "bbbbbbbb12345678", Number: 1}}},
	}}}})
	got = strings.Join(reporter.graph.lines(reporter, true), "\n")
	if !strings.Contains(got, "child run aaaaaaaa") || !strings.Contains(got, "╰─ ● same  Done · id bbbbbbbb") ||
		strings.Contains(got, "child artifact limit exceeded") {
		t.Fatalf("final child result not applied:\n%s", got)
	}
}

func TestLaneGraphNestsChildPastOpenLanes(t *testing.T) {
	needs := func(id string) []workflow.Dependency {
		return []workflow.Dependency{{JobID: id, Condition: workflow.OnSuccess}}
	}
	child := &engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "c"}}}
	graph := graphForPlan(engine.PlanSnapshot{Jobs: []engine.JobSnapshot{
		{ID: "p"}, {ID: "q"},
		{ID: "r", Dependencies: needs("p"), Child: child},
		{ID: "s", Dependencies: needs("q")},
		{ID: "t", Dependencies: needs("r"), Child: child},
	}})
	got := strings.Join(graph.lines(&Reporter{}, true), "\n")
	want := "○  p  Waiting\n│  ○  q  Waiting\n│  │\n○  │  r  Waiting\n│  │  ╰─ ○ c  Waiting\n│  │\n│  ○  s  Waiting\n│\n○  t  Waiting\n╰─ ○ c  Waiting"
	if got != want {
		t.Fatalf("graph:\n%s\nwant:\n%s", got, want)
	}
}

func TestStoredChildResultsRenderWithoutSavedChildPlan(t *testing.T) {
	graph := graphForPlan(engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "trigger"}}})
	const rootID = "0123456789abcdef0123456789abcdef"
	const childID = "fedcba9876543210fedcba9876543210"
	const attemptID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	graph.finish(engine.RunResult{
		ID: rootID,
		Jobs: []engine.JobRunResult{
			{JobID: "trigger", Status: engine.StatusSuccess},
		},
		Children: []engine.RunResult{{
			ID: childID, ParentRunID: rootID, ParentJobID: "trigger",
			Jobs: []engine.JobRunResult{{
				JobID: "old-child", Status: engine.StatusSuccess,
				Attempts: []engine.AttemptResult{{ID: attemptID, Number: 1}},
			}},
		}},
	})
	got := strings.Join(graph.lines(&Reporter{}, true), "\n")
	if !strings.Contains(got, "child run fedcba98") ||
		!strings.Contains(got, "╰─ ● old-child  Done · id aaaaaaaa") {
		t.Fatalf("stored child result omitted without child plan:\n%s", got)
	}
}

func TestNestedChildPlansKeepTheirTreePrefixes(t *testing.T) {
	grandchild := engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "grandchild"}}}
	child := engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "child", Child: &grandchild}}}
	graph := graphForPlan(engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "trigger", Child: &child}}})
	got := strings.Join(graph.lines(&Reporter{}, true), "\n")
	for _, want := range []string{
		"╰─ ○ child  Waiting",
		"   ╰─ ○ grandchild  Waiting",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing nested row %q in:\n%s", want, got)
		}
	}
}
