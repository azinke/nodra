package ui

import (
	"bytes"
	"context"
	"fmt"
	"io"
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
