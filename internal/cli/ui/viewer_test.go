package ui

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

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
