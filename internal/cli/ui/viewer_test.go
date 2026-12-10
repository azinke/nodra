package ui

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/azinke/nodra/internal/termsafe"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

func testLogViewer(t *testing.T) *logViewer {
	t.Helper()
	file, err := os.CreateTemp(".", ".viewer-test-*")
	if err != nil {
		t.Fatal(err)
	}
	v := &logViewer{file: file, path: file.Name(), follow: true, page: 1}
	t.Cleanup(func() {
		if err := v.Close(); err != nil {
			t.Error(err)
		}
	})
	return v
}

func TestLogViewerColorsPreviewLines(t *testing.T) {
	tests := []struct {
		name         string
		writePreview func(*logViewer, []byte) error
		writeOutput  func(*logViewer, []byte) error
		view         func(*logViewer)
	}{
		{
			name: "full output",
			writePreview: func(viewer *logViewer, data []byte) error {
				_, err := viewer.writePreview(data)
				return err
			},
			writeOutput: func(viewer *logViewer, data []byte) error {
				_, err := viewer.Write(data)
				return err
			},
		},
		{
			name: "selected job",
			writePreview: func(viewer *logViewer, data []byte) error {
				return viewer.writeJobPreview("build", data)
			},
			writeOutput: func(viewer *logViewer, data []byte) error {
				return viewer.writeJob("build", data)
			},
			view: func(viewer *logViewer) {
				viewer.jobSource = func() (string, string) { return "build", "build" }
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			viewer := testLogViewer(t)
			viewer.color = true
			if test.view != nil {
				test.view(viewer)
			}
			if err := test.writePreview(viewer, []byte("[build · attempt 1] $ echo first\n")); err != nil {
				t.Fatal(err)
			}
			if err := test.writeOutput(viewer, []byte("[build · attempt 1] ordinary output\n")); err != nil {
				t.Fatal(err)
			}
			lines, err := viewer.Lines(120, 12)
			if err != nil {
				t.Fatal(err)
			}
			text := strings.Join(lines, "\n")
			if !strings.Contains(text, "\x1b[36m[build · attempt 1] $ echo first\x1b[0m") ||
				strings.Contains(text, "\x1b[36m[build · attempt 1] ordinary output") {
				t.Fatalf("viewer lines = %q", text)
			}
		})
	}
}

func TestSavedLogPreviewSplitterMarksCommandLines(t *testing.T) {
	viewer := testLogViewer(t)
	viewer.color = true
	splitter := &savedPreviewSplitter{viewer: viewer, lineStart: true}
	for _, chunk := range []string{"$", " echo first\nfirst\n", "\n$x\n$ ", "echo second\nsecond $ no\n"} {
		if _, err := io.WriteString(splitter, chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := splitter.close(); err != nil {
		t.Fatal(err)
	}
	lines, err := viewer.Lines(120, 12)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"\x1b[36m$ echo first\x1b[0m", "first", "", "$x", "\x1b[36m$ echo second\x1b[0m", "second $ no"}
	if got := lines[1:]; strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("viewer lines = %q, want %q", got, want)
	}
}

func TestReporterColorsPreviewsInFullOutputViewer(t *testing.T) {
	viewer := testLogViewer(t)
	viewer.color = true
	reporter := &Reporter{
		tty: true, color: true, viewer: viewer, format: "text",
		options: Options{Stderr: io.Discard, WindowLines: 12},
		jobs:    make(map[string]*jobView),
	}
	output, err := reporter.Output(context.Background(), engine.JobIdentity{JobID: "build", Attempt: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(output.Preview, "$ echo first\n"); err != nil {
		t.Fatal(err)
	}
	lines, err := viewer.Lines(120, 12)
	if err != nil {
		t.Fatal(err)
	}
	if text := strings.Join(lines, "\n"); !strings.Contains(text, "\x1b[36m[build · attempt 1] $ echo first\x1b[0m") {
		t.Fatalf("viewer lines = %q", text)
	}
}

func TestGroupedViewerShowsOnlySelectedJob(t *testing.T) {
	v := testLogViewer(t)
	reporter := &Reporter{
		tty: true, viewer: v, format: "text",
		options: Options{Stderr: io.Discard, WindowLines: 12},
		jobs:    make(map[string]*jobView),
	}
	if err := reporter.SetPlan(graphPlan(t,
		workflow.Job{ID: "build", Group: &workflow.Group{Name: "stage"}},
		workflow.Job{ID: "test", Group: &workflow.Group{Name: "stage"}},
		workflow.Job{ID: "pending", Group: &workflow.Group{Name: "stage"}},
	)); err != nil {
		t.Fatal(err)
	}
	child := graphForPlan(engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "build"}}})
	reporter.graph.jobs["build"].child = child
	reporter.graph.cacheDescendants()
	ctx := context.Background()
	for _, event := range []engine.Event{
		{Type: engine.EventRunStarted, RunID: "parent"},
		{Type: engine.EventRunStarted, RunID: "child", ParentRunID: "parent", ParentJobID: "build"},
	} {
		if err := reporter.Emit(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	write := func(id engine.JobIdentity, text string) {
		t.Helper()
		output, err := reporter.Output(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(output.Stdout, text); err != nil {
			t.Fatal(err)
		}
	}
	build, err := reporter.Output(ctx, engine.JobIdentity{RunID: "parent", JobID: "build", Attempt: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(build.Stdout, "parent "); err != nil {
		t.Fatal(err)
	}
	write(engine.JobIdentity{RunID: "child", JobID: "build", Attempt: 1}, "child only\n")
	write(engine.JobIdentity{RunID: "parent", JobID: "test", Attempt: 1}, "other job\n")
	if _, err := io.WriteString(build.Stdout, "one"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(build.Stderr, "stderr\n"); err != nil {
		t.Fatal(err)
	}
	write(engine.JobIdentity{RunID: "parent", JobID: "build", Attempt: 2}, "parent retry\n")

	check := func(want []string, absent []string) {
		t.Helper()
		lines, err := v.Lines(120, 12)
		if err != nil {
			t.Fatal(err)
		}
		text := strings.Join(lines, "\n")
		for _, s := range want {
			if !strings.Contains(text, s) {
				t.Fatalf("viewer missing %q: %q", s, text)
			}
		}
		for _, s := range absent {
			if strings.Contains(text, s) {
				t.Fatalf("viewer unexpectedly contains %q: %q", s, text)
			}
		}
	}
	viewerKeys(v, "\x1bOQ")
	check([]string{"Select a job"}, []string{"parent one", "child only", "other job"})
	viewerKeys(v, "\x1bOQ\x1b[B\x1bOQ")
	check([]string{"parent one\n[build · attempt 1] stderr", "parent retry"}, []string{"child only", "other job"})
	write(engine.JobIdentity{RunID: "parent", JobID: "build", Attempt: 2}, "live update\n")
	check([]string{"live update"}, []string{"child only", "other job"})
	viewerKeys(v, "\x1bOQ\x1b[B\x1bOQ")
	check([]string{"child only"}, []string{"parent one", "parent retry", "other job"})
	viewerKeys(v, "\x1bOQ\x1b[B\x1bOQ")
	check([]string{"other job"}, []string{"parent one", "child only"})
	viewerKeys(v, "\x1bOQ\x1b[B\x1bOQ")
	check([]string{"Output: pending", "0-0/0"}, []string{"parent one", "child only", "other job"})

	paths := make([]string, 0, len(v.jobPaths))
	for _, path := range v.jobPaths {
		paths = append(paths, path)
	}
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("job spool still exists: %v", err)
		}
	}
}

func TestGroupedViewerFollowsJobSelectedBeforeRunStarts(t *testing.T) {
	for _, child := range []bool{false, true} {
		t.Run(fmt.Sprintf("child=%v", child), func(t *testing.T) {
			v := testLogViewer(t)
			reporter := &Reporter{
				tty: true, viewer: v, format: "text",
				options: Options{Stderr: io.Discard, WindowLines: 12},
				jobs:    make(map[string]*jobView),
			}
			job := workflow.Job{ID: "target", Group: &workflow.Group{Name: "stage"}}
			if child {
				job.ID = "trigger"
			}
			if err := reporter.SetPlan(graphPlan(t, job)); err != nil {
				t.Fatal(err)
			}
			childPlan := engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "target"}}}
			if child {
				reporter.graph.jobs["trigger"].child = graphForPlan(childPlan)
				reporter.graph.cacheDescendants()
				reporter.graph.cursor = 2
			} else {
				reporter.graph.cursor = 1
			}
			viewerKeys(v, "\x1bOQ")
			ctx := context.Background()
			if err := reporter.Emit(ctx, engine.Event{Type: engine.EventRunStarted, RunID: "root"}); err != nil {
				t.Fatal(err)
			}
			runID := "root"
			if child {
				runID = "child"
				if err := reporter.Emit(ctx, engine.Event{
					Type: engine.EventRunStarted, RunID: runID, ParentRunID: "root",
					ParentJobID: "trigger", Plan: &childPlan,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if target := reporter.viewerJobTarget; target == nil || target.runID != runID || target.jobID != "target" {
				t.Fatalf("selected shell target = %#v", target)
			}
			output, err := reporter.Output(ctx, engine.JobIdentity{RunID: runID, JobID: "target", Attempt: 1})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(output.Stdout, "live stdout\n"); err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(output.Stderr, "live stderr\n"); err != nil {
				t.Fatal(err)
			}
			lines, err := v.Lines(120, 12)
			if err != nil {
				t.Fatal(err)
			}
			text := strings.Join(lines, "\n")
			if !strings.Contains(text, "live stdout") || !strings.Contains(text, "live stderr") {
				t.Fatalf("viewer did not follow selected job: %q", text)
			}
			if child {
				if err := reporter.Emit(ctx, engine.Event{
					Type: engine.EventRunStarted, RunID: "retry", ParentRunID: "root",
					ParentJobID: "trigger", Plan: &childPlan,
				}); err != nil {
					t.Fatal(err)
				}
				if key, _ := v.jobSource(); key != logKey(runID, "target") {
					t.Fatalf("viewer switched to another run: %q", key)
				}
			}
		})
	}
}

func TestGroupedViewerPendingChildDoesNotFollowReplacedAncestor(t *testing.T) {
	v := testLogViewer(t)
	reporter := &Reporter{
		tty: true, viewer: v, format: "text",
		options: Options{Stderr: io.Discard, WindowLines: 12},
		jobs:    make(map[string]*jobView),
	}
	if err := reporter.SetPlan(graphPlan(t, workflow.Job{ID: "trigger", Group: &workflow.Group{Name: "stage"}})); err != nil {
		t.Fatal(err)
	}
	childPlan := engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{
		ID: "nested-trigger", Child: &engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "target"}}},
	}}}
	ctx := context.Background()
	for _, event := range []engine.Event{
		{Type: engine.EventRunStarted, RunID: "root"},
		{Type: engine.EventRunStarted, RunID: "child", ParentRunID: "root", ParentJobID: "trigger", Plan: &childPlan},
	} {
		if err := reporter.Emit(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	reporter.graph.cursor = 3
	viewerKeys(v, "\x1bOQ")
	for _, event := range []engine.Event{
		{Type: engine.EventRunStarted, RunID: "retry", ParentRunID: "root", ParentJobID: "trigger", Plan: &childPlan},
		{Type: engine.EventRunStarted, RunID: "grandchild", ParentRunID: "retry", ParentJobID: "nested-trigger",
			Plan: &engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "target"}}}},
	} {
		if err := reporter.Emit(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	if key, name := v.jobSource(); key != logKey("", "target") || name != "target" {
		t.Fatalf("viewer switched to replacement ancestor: %q, %q", key, name)
	}
}

func TestViewerRedrawsAfterDirectTerminalOutput(t *testing.T) {
	v := testLogViewer(t)
	var stderr bytes.Buffer
	reporter := &Reporter{
		tty: true, viewer: v, format: "text",
		options: Options{Stderr: &stderr, WindowLines: 12},
		jobs:    make(map[string]*jobView),
	}
	ctx := context.Background()
	id := engine.JobIdentity{RunID: "r", JobID: "build", Attempt: 1}
	if err := reporter.Emit(ctx, engine.Event{Type: engine.EventJobStarted, RunID: id.RunID, JobID: id.JobID, Attempt: id.Attempt}); err != nil {
		t.Fatal(err)
	}
	output, err := reporter.Output(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(output.Stdout, "failed output\n"); err != nil {
		t.Fatal(err)
	}
	viewerKeys(v, "\x1bOQ")
	reporter.render()
	stderr.Reset()
	if err := reporter.Emit(ctx, engine.Event{Type: engine.EventJobAttemptFinished, RunID: id.RunID, JobID: id.JobID, Attempt: id.Attempt, Status: engine.StatusFailed}); err != nil {
		t.Fatal(err)
	}
	if got := stderr.String(); !strings.Contains(got, "failed output") || !strings.Contains(got, "\x1b[H\x1b[2J") {
		t.Fatalf("viewer was not restored after direct output: %q", got)
	}
}

func viewerKeys(v *logViewer, keys string) {
	for _, b := range []byte(keys) {
		v.key(b)
	}
}

func TestViewerNonTerminal(t *testing.T) {
	for _, input := range []io.Reader{nil, strings.NewReader("input")} {
		v, err := newLogViewer(input)
		if err != nil || v != nil {
			t.Fatalf("newLogViewer(nonterminal) = %v, %v", v, err)
		}
	}
}

func TestViewerRoutesJobKeysOnlyOutsideFullOutput(t *testing.T) {
	var keys []string
	v := &logViewer{onKey: func(key string) { keys = append(keys, key) }}
	viewerKeys(v, "\x1b[B\r\x1bOQ\x1b[A\r\x1bOQ\x1b[H\n")
	if got := strings.Join(keys, "|"); got != "\x1b[B|\r|\x1b[H|\n" {
		t.Fatalf("job navigation keys = %q", got)
	}
}

func TestViewerClearsShellNoticeOnCloseAndReopen(t *testing.T) {
	for name, keys := range map[string]string{
		"F2": "\x1bOQ", "q": "q", "escape followed by key": "\x1bx",
	} {
		t.Run(name, func(t *testing.T) {
			v := &logViewer{active: true, notice: "old error"}
			viewerKeys(v, keys)
			if v.active || v.notice != "" {
				t.Fatalf("after close: active=%v notice=%q", v.active, v.notice)
			}
			viewerKeys(v, "\x1bOQ")
			if !v.active || v.notice != "" {
				t.Fatalf("after reopen: active=%v notice=%q", v.active, v.notice)
			}
		})
	}
}

func TestViewerShellNoticeWithoutJobOutput(t *testing.T) {
	for _, name := range []string{"job", ""} {
		for _, height := range []int{1, 2, 5} {
			v := testLogViewer(t)
			v.jobSource = func() (string, string) { return "missing", name }
			v.notice = "Shell error: attach failed\x1b[31m"
			lines, err := v.Lines(80, height)
			if err != nil {
				t.Fatal(err)
			}
			text := strings.Join(lines, "\n")
			if !strings.Contains(text, "Shell error: attach failed") || strings.Contains(text, "\x1b") {
				t.Fatalf("name %q height %d: error not safely visible: %q", name, height, text)
			}
			if len(lines) > height {
				t.Fatalf("height %d: got %d lines", height, len(lines))
			}
		}
	}
}

func TestUngroupedShellSelectionMarkersIncludeChildRows(t *testing.T) {
	child := &engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "child"}}}
	graph := graphForPlan(engine.PlanSnapshot{Jobs: []engine.JobSnapshot{
		{ID: "trigger", Child: child},
		{ID: "last"},
	}})
	graph.runID = "root"
	graph.jobs["trigger"].child.runID = "child-run"
	reporter := &Reporter{
		graph: graph, viewer: &logViewer{},
		options: Options{WindowLines: 12},
		shellHandler: func(context.Context, engine.JobIdentity) error {
			return nil
		},
	}
	jobs := []*graphJob{graph.jobs["trigger"], graph.jobs["trigger"].child.jobs["child"], graph.jobs["last"]}
	for cursor, want := range jobs {
		graph.cursor, graph.browsing = cursor, true
		lines := graph.runLines(reporter, false)
		if len(lines) != len(jobs) {
			t.Fatalf("lines = %q", lines)
		}
		for row, line := range lines {
			if strings.HasPrefix(line, "> ") != (row == cursor) {
				t.Fatalf("cursor %d: incorrect marker on row %d: %q", cursor, row, lines)
			}
		}
		if selected := graph.selectedJob(); selected != want {
			t.Fatalf("cursor %d: selected %#v, want %#v", cursor, selected, want)
		}
	}
}

func TestShellRejectsNonRunningAndTriggerRows(t *testing.T) {
	child := &engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "child"}}}
	graph := graphForPlan(engine.PlanSnapshot{Jobs: []engine.JobSnapshot{
		{ID: "trigger", Group: &workflow.Group{Name: "stage"}, Child: child},
		{ID: "deferred", Group: &workflow.Group{Name: "stage"}, Deferred: true},
		{ID: "pending", Group: &workflow.Group{Name: "stage"}},
		{ID: "finished", Group: &workflow.Group{Name: "stage"}},
	}})
	graph.runID = "run"
	for _, id := range []string{"trigger", "deferred"} {
		graph.jobs[id].status = string(engine.StatusRunning)
		graph.jobs[id].attempt = 1
	}
	graph.jobs["finished"].status = string(engine.StatusSuccess)
	graph.jobs["finished"].attempt = 1
	called := make(chan struct{}, 1)
	reporter := &Reporter{
		graph: graph, viewer: &logViewer{notice: "previous shell failure"},
		shellHandler: func(context.Context, engine.JobIdentity) error {
			called <- struct{}{}
			return nil
		},
	}
	for cursor := 0; cursor < graph.groupRowCount(true); cursor++ {
		graph.cursor = cursor
		reporter.startShell()
		if reporter.shellDone != nil {
			t.Fatalf("shell started for row %d", cursor)
		}
		if reporter.viewer.notice != "previous shell failure" {
			t.Fatalf("invalid row %d erased shell error", cursor)
		}
	}
	select {
	case <-called:
		t.Fatal("shell handler was called for an invalid row")
	default:
	}
}

func TestShellResolvesOpenLogTargetAfterGraphReplacement(t *testing.T) {
	for _, grouped := range []bool{false, true} {
		for _, change := range []string{"replace-child", "retry-child", "remove-job", "replace-plan"} {
			t.Run(fmt.Sprintf("grouped=%v/%s", grouped, change), func(t *testing.T) {
				v := testLogViewer(t)
				reporter := &Reporter{viewer: v, format: "text", options: Options{Stderr: io.Discard}}
				var group *workflow.Group
				if grouped {
					group = &workflow.Group{Name: "stage"}
				}
				plan := graphPlan(t, workflow.Job{ID: "trigger", Group: group})
				if err := reporter.SetPlan(plan); err != nil {
					t.Fatal(err)
				}
				childPlan := engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "job"}}}
				reporter.graph.update(engine.Event{Type: engine.EventRunStarted, RunID: "root"})
				reporter.graph.update(engine.Event{
					Type: engine.EventRunStarted, RunID: "child", ParentRunID: "root",
					ParentJobID: "trigger", Plan: &childPlan,
				})
				reporter.graph.update(engine.Event{
					Type: engine.EventJobStarted, RunID: "child", ParentRunID: "root",
					ParentJobID: "trigger", JobID: "job", Attempt: 1,
				})
				reporter.graph.cursor = 1
				if grouped {
					reporter.graph.cursor = 2
				}
				viewerKeys(v, "\x1bOQ")
				v.notice = "previous shell failure"
				childRun := "child"
				switch change {
				case "retry-child":
					childRun = "retry"
				case "remove-job":
					childPlan.Jobs = []engine.JobSnapshot{{ID: "other"}}
				case "replace-plan":
					if err := reporter.SetPlan(plan); err != nil {
						t.Fatal(err)
					}
				}
				if change != "replace-plan" {
					reporter.graph.update(engine.Event{
						Type: engine.EventRunStarted, RunID: childRun, ParentRunID: "root",
						ParentJobID: "trigger", Plan: &childPlan,
					})
					reporter.graph.update(engine.Event{
						Type: engine.EventJobStarted, RunID: childRun, ParentRunID: "root",
						ParentJobID: "trigger", JobID: "job", Attempt: 3,
					})
				}
				if grouped && change != "replace-plan" {
					key, name := v.jobSource()
					if key != logKey("child", "job") || name != "job" {
						t.Fatalf("displayed log identity changed: %q, %q", key, name)
					}
				}
				called := make(chan engine.JobIdentity, 1)
				reporter.shellHandler = func(_ context.Context, identity engine.JobIdentity) error {
					called <- identity
					return nil
				}
				reporter.mu.Lock()
				reporter.startShell()
				done := reporter.shellDone
				notice := v.notice
				reporter.mu.Unlock()
				if change != "replace-child" {
					if done != nil || notice != "previous shell failure" {
						t.Fatalf("missing target started shell or cleared notice: done=%v notice=%q", done, notice)
					}
					return
				}
				if done == nil {
					t.Fatal("replacement job was not resolved")
				}
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					t.Fatal("shell did not complete")
				}
				if identity := <-called; identity != (engine.JobIdentity{RunID: "child", JobID: "job", Attempt: 3}) {
					t.Fatalf("shell used stale target: %#v", identity)
				}
				if notice != "" {
					t.Fatalf("started shell retained error: %q", notice)
				}
			})
		}
	}
}

func TestViewerNavigationAndCompleteSpool(t *testing.T) {
	v := testLogViewer(t)
	for i := 0; i < 5000; i++ {
		if _, err := fmt.Fprintf(v, "[job] line %04d\n", i); err != nil {
			t.Fatal(err)
		}
	}
	viewerKeys(v, "\x1bOQ")
	if !v.Active() {
		t.Fatal("F2 did not open")
	}
	lines, err := v.Lines(80, 4)
	if err != nil || len(lines) != 4 || lines[1] != "[job] line 4997" || lines[3] != "[job] line 4999" {
		t.Fatalf("end page = %q, %v", lines, err)
	}
	viewerKeys(v, "\x1b[H")
	lines, err = v.Lines(80, 4)
	if err != nil || lines[1] != "[job] line 0000" || lines[3] != "[job] line 0002" {
		t.Fatalf("home page = %q, %v", lines, err)
	}
	viewerKeys(v, "\x1b[6~\x1b[B")
	lines, err = v.Lines(80, 4)
	if err != nil || lines[1] != "[job] line 0004" {
		t.Fatalf("page down and down = %q, %v", lines, err)
	}
	viewerKeys(v, "\x1b[5~\x1b[A")
	lines, err = v.Lines(80, 4)
	if err != nil || lines[1] != "[job] line 0000" {
		t.Fatalf("page up and up = %q, %v", lines, err)
	}
	viewerKeys(v, "\x1b[F")
	if _, err := io.WriteString(v, "[job] appended\n"); err != nil {
		t.Fatal(err)
	}
	lines, err = v.Lines(80, 4)
	if err != nil || lines[3] != "[job] appended" {
		t.Fatalf("follow appended output = %q, %v", lines, err)
	}
	viewerKeys(v, "\x1b[12~")
	if v.Active() {
		t.Fatal("F2 did not close")
	}
	viewerKeys(v, "\x1b[12~q")
	if v.Active() {
		t.Fatal("q did not close")
	}
	viewerKeys(v, "\x1bOQ\x03")
	if !v.Interrupted() {
		t.Fatal("raw Ctrl-C was not reported")
	}
}

func TestViewerLongLinesSanitizationAndBounds(t *testing.T) {
	v := testLogViewer(t)
	if _, err := io.WriteString(v, "\x1b[31mred\x1b[0m\x1b]0;title\x07\t\n"+strings.Repeat("x", 200000)+"\n\u009b\u202eabc"); err != nil {
		t.Fatal(err)
	}
	v.follow = false
	lines, err := v.Lines(12, 4)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 4 || lines[1] != "red " || lines[2] != "xxxxxxxxxxxx" || lines[3] != "abc" {
		t.Fatalf("rendered = %q", lines)
	}
	for _, line := range lines {
		if len(line) > 12 || !utf8.ValidString(line) {
			t.Fatalf("line exceeds width or invalid UTF-8: %q", line)
		}
	}
	lines, err = v.Lines(1, 1)
	if err != nil || len(lines) != 1 || len(lines[0]) > 1 {
		t.Fatalf("small screen = %q, %v", lines, err)
	}
}

func TestViewerIndexIncrementalPagesAndSplitSequences(t *testing.T) {
	v := testLogViewer(t)
	var input strings.Builder
	for i := 0; i < 390; i++ {
		fmt.Fprintf(&input, "line %03d\r\n", i)
	}
	input.WriteString("\x1b]title\nhidden\x07part\xe2\x82\xac\x1b[31mred\x1b[0m")
	data := []byte(input.String())
	written := 0
	for _, end := range []int{1, 1200, len(data) - 10, len(data) - 5, len(data) - 1, len(data)} {
		if _, err := v.Write(data[written:end]); err != nil {
			t.Fatal(err)
		}
		written = end
		for _, start := range []int{0, 126, 128, 255, 388} {
			v.follow = false
			v.top = start
			lines, err := v.Lines(18, 5)
			if err != nil {
				t.Fatal(err)
			}
			expected := referenceViewerLines(data[:end], 18)
			top := min(start, max(0, len(expected)-4))
			want := expected[top:min(len(expected), top+4)]
			if !reflect.DeepEqual(lines[1:], want) || v.total != len(expected) {
				t.Fatalf("bytes %d, start %d: lines %q total %d, want %q total %d",
					end, start, lines[1:], v.total, want, len(expected))
			}
		}
		if v.index.offset != int64(end) {
			t.Fatalf("indexed %d bytes, want %d", v.index.offset, end)
		}
	}
	if len(v.index.checkpoints) < 4 {
		t.Fatalf("missing sparse checkpoints: %d", len(v.index.checkpoints))
	}
}

func TestViewerIndexSingleRowWithPartialCheckpoint(t *testing.T) {
	v := testLogViewer(t)
	if _, err := io.WriteString(v, strings.Repeat("x\n", viewerIndexInterval-1)+"unfinished"); err != nil {
		t.Fatal(err)
	}
	lines, err := v.Lines(40, 1)
	if err != nil || len(lines) != 1 || v.total != viewerIndexInterval {
		t.Fatalf("single row = %q, total %d, error %v", lines, v.total, err)
	}
}

func TestViewerIndexPagesAcrossLongHistoricalLine(t *testing.T) {
	v := testLogViewer(t)
	var input strings.Builder
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&input, "before %03d\n", i)
	}
	input.WriteString(strings.Repeat("x", viewerIndexLongLine*2) + "\r\n")
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&input, "after %03d\n", i)
	}
	data := []byte(input.String())
	if _, err := v.Write(data); err != nil {
		t.Fatal(err)
	}
	expected := referenceViewerLines(data, 20)
	for _, start := range []int{199, 200, 201, 202, 260} {
		v.follow = false
		v.top = start
		lines, err := v.Lines(20, 5)
		if err != nil {
			t.Fatal(err)
		}
		if want := expected[start : start+4]; !reflect.DeepEqual(lines[1:], want) {
			t.Fatalf("start %d: lines %q, want %q", start, lines[1:], want)
		}
	}
	if checkpoint := v.index.checkpoint(201); checkpoint.line != 201 {
		t.Fatalf("missing checkpoint after long line: %#v", checkpoint)
	}
}

func TestViewerIndexBoundsHistoricalScanByBytes(t *testing.T) {
	v := testLogViewer(t)
	line := strings.Repeat("x", 8191) + "\n"
	data := []byte(strings.Repeat(line, 320))
	if _, err := v.Write(data); err != nil {
		t.Fatal(err)
	}
	v.follow = false
	v.top = 100
	lines, err := v.Lines(20, 5)
	if err != nil {
		t.Fatal(err)
	}
	expected := referenceViewerLines(data, 20)
	if want := expected[100:104]; !reflect.DeepEqual(lines[1:], want) {
		t.Fatalf("lines %q, want %q", lines[1:], want)
	}
	checkpoint := v.index.checkpoint(100)
	if distance := int64(100*len(line)) - checkpoint.offset; distance > viewerIndexLongLine {
		t.Fatalf("historical page starts %d bytes after checkpoint", distance)
	}
}

func TestViewerIndexSkipsControlOnlyHistoricalLine(t *testing.T) {
	v := testLogViewer(t)
	data := []byte(strings.Repeat("\x1b[0m", 2*viewerIndexLongLine) + "\n" +
		strings.Repeat("after\n", 300))
	if _, err := v.Write(data); err != nil {
		t.Fatal(err)
	}
	v.follow = false
	lines, err := v.Lines(20, 5)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"", "after", "after", "after"}; !reflect.DeepEqual(lines[1:], want) {
		t.Fatalf("lines %q, want %q", lines[1:], want)
	}
	checkpoint := v.index.checkpoint(1)
	if checkpoint.line != 1 || !checkpoint.empty {
		t.Fatalf("missing empty-line checkpoint: %#v", checkpoint)
	}
}

func TestViewerIndexBlankCRLFAcrossCheckpoints(t *testing.T) {
	v := testLogViewer(t)
	data := []byte(strings.Repeat("\r\n", 257) + "partial")
	if _, err := v.Write(data); err != nil {
		t.Fatal(err)
	}
	expected := referenceViewerLines(data, 20)
	for _, start := range []int{0, 126, 127, 128, 254, 255, 256} {
		v.follow = false
		v.top = start
		lines, err := v.Lines(20, 5)
		if err != nil {
			t.Fatal(err)
		}
		top := min(start, len(expected)-4)
		if want := expected[top : top+4]; !reflect.DeepEqual(lines[1:], want) {
			t.Fatalf("start %d: lines %q, want %q", start, lines[1:], want)
		}
	}
}

func referenceViewerLines(data []byte, width int) []string {
	var lines []string
	var line strings.Builder
	hasData, clipped := false, false
	for _, r := range string(termsafe.Clean(data)) {
		if r == '\n' {
			lines = append(lines, line.String())
			line.Reset()
			hasData, clipped = false, false
			continue
		}
		hasData = true
		if r == '\t' {
			r = ' '
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		if !clipped && line.Len()+utf8.RuneLen(r) <= width {
			line.WriteRune(r)
		} else {
			clipped = true
		}
	}
	if hasData {
		lines = append(lines, line.String())
	}
	return lines
}

func TestViewerJobFileCacheIsBoundedAndReopensEvictedFiles(t *testing.T) {
	v := testLogViewer(t)
	for i := 0; i < maxOpenViewerJobFiles+3; i++ {
		if err := v.writeJob(fmt.Sprint(i), []byte("first\n")); err != nil {
			t.Fatal(err)
		}
		if len(v.jobFiles) > maxOpenViewerJobFiles {
			t.Fatalf("too many open job spools: %d", len(v.jobFiles))
		}
	}
	if err := v.writeJob("0", []byte("second\n")); err != nil {
		t.Fatal(err)
	}
	reopened := v.jobFiles[len(v.jobFiles)-1].file
	if err := v.writeJob("0", []byte("third\n")); err != nil {
		t.Fatal(err)
	}
	if v.jobFiles[len(v.jobFiles)-1].file != reopened {
		t.Fatal("recent job spool was reopened instead of reused")
	}
	v.jobSource = func() (string, string) { return "0", "job" }
	lines, err := v.Lines(80, 5)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(lines[1:], []string{"first", "second", "third"}) {
		t.Fatalf("reopened spool lost output: %q", lines)
	}
	if err := v.jobFiles[len(v.jobFiles)-1].file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := v.writeJob("0", []byte("third")); err == nil {
		t.Fatal("writing to a failed cached spool succeeded")
	}
	// The close error is also reported when the viewer is closed.
	if err := v.Close(); err == nil {
		t.Fatal("closing a failed cached spool succeeded")
	}
}

func BenchmarkViewerIncremental(b *testing.B) {
	line := strings.Repeat("x", 63) + "\n"
	for _, megabytes := range []int{1, 8} {
		b.Run(fmt.Sprintf("%dMiB", megabytes), func(b *testing.B) {
			file, err := os.CreateTemp(b.TempDir(), "viewer-*")
			if err != nil {
				b.Fatal(err)
			}
			v := &logViewer{file: file, path: file.Name(), follow: true}
			b.Cleanup(func() {
				if err := v.Close(); err != nil {
					b.Error(err)
				}
			})
			if _, err := io.WriteString(v, strings.Repeat(line, megabytes*(1<<20)/len(line))); err != nil {
				b.Fatal(err)
			}
			if _, err := v.Lines(80, 24); err != nil {
				b.Fatal(err)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := io.WriteString(v, "next\n"); err != nil {
					b.Fatal(err)
				}
				if _, err := v.Lines(80, 24); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	b.Run("8MiB-partial-line", func(b *testing.B) {
		file, err := os.CreateTemp(b.TempDir(), "viewer-*")
		if err != nil {
			b.Fatal(err)
		}
		v := &logViewer{file: file, path: file.Name(), follow: true}
		b.Cleanup(func() {
			if err := v.Close(); err != nil {
				b.Error(err)
			}
		})
		if _, err := io.WriteString(v, strings.Repeat("x", 8<<20)); err != nil {
			b.Fatal(err)
		}
		if _, err := v.Lines(80, 24); err != nil {
			b.Fatal(err)
		}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := v.Lines(80, 24); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestViewerCloseRemovesSpool(t *testing.T) {
	v := testLogViewer(t)
	path := v.path
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("spool still exists: %v", err)
	}
	if _, err := v.Write([]byte("after close")); err == nil {
		t.Fatal("write after close succeeded")
	}
	if err := v.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
}
