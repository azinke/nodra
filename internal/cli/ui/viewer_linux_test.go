//go:build linux

package ui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
	"golang.org/x/sys/unix"
)

func viewerPTY(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("pty unavailable: %v", err)
	}
	t.Cleanup(func() { master.Close() })
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Skipf("unlock pty: %v", err)
	}
	number, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Skipf("pty number: %v", err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR, 0)
	if err != nil {
		t.Skipf("open pty: %v", err)
	}
	t.Cleanup(func() { slave.Close() })
	if err := unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: 80, Row: 24}); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(".", ".viewer-cache-test-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	absolute, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CACHE_HOME", absolute+"/"+dir)
	return master, slave
}

func TestViewerPollAndTerminalRestoration(t *testing.T) {
	master, slave := viewerPTY(t)
	before, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	v, err := newLogViewer(slave)
	if err != nil || v == nil {
		t.Fatalf("new viewer: %v", err)
	}
	defer v.Close()
	during, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if err != nil || before.Oflag != during.Oflag {
		t.Fatalf("output flags changed while raw: %v", err)
	}
	if _, err := master.Write([]byte("\x1b[12~")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for !v.Active() && time.Now().Before(deadline) {
		if err := v.Poll(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	if !v.Active() {
		t.Fatal("F2 input was not processed")
	}
	if _, err := master.Write([]byte{27}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(time.Second)
	for v.Active() && time.Now().Before(deadline) {
		if err := v.Poll(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if v.Active() {
		t.Fatal("Escape did not close")
	}
	path := v.path
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("terminal state not restored: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("spool not removed: %v", err)
	}
}

func TestViewerRetainsOutputDuringSingleRowFallback(t *testing.T) {
	for _, grouped := range []bool{false, true} {
		t.Run(fmt.Sprintf("grouped=%v", grouped), func(t *testing.T) {
			_, slave := viewerPTY(t)
			v := testLogViewer(t)
			stderr := &sizedWriter{file: slave}
			reporter := &Reporter{
				tty: true, viewer: v, format: "text",
				options: Options{Stderr: stderr, WindowLines: 12},
				jobs:    make(map[string]*jobView),
			}
			job := workflow.Job{ID: "target"}
			if grouped {
				job.Group = &workflow.Group{Name: "stage"}
			}
			if err := reporter.SetPlan(graphPlan(t, job)); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if err := reporter.Emit(ctx, engine.Event{Type: engine.EventRunStarted, RunID: "run"}); err != nil {
				t.Fatal(err)
			}
			if err := unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: 80, Row: 1}); err != nil {
				t.Fatal(err)
			}
			output, err := reporter.Output(ctx, engine.JobIdentity{RunID: "run", JobID: "target", Attempt: 1})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(output.Stdout, "fallback stdout\n"); err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(output.Stderr, "fallback stderr\n"); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(stderr.String(), "fallback stdout\nfallback stderr\n") {
				t.Fatalf("single-row output was not streamed: %q", stderr.String())
			}
			if err := unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: 80, Row: 24}); err != nil {
				t.Fatal(err)
			}
			if grouped {
				reporter.graph.cursor = 1
			}
			viewerKeys(v, "\x1bOQ")
			lines, err := v.Lines(80, 24)
			if err != nil {
				t.Fatal(err)
			}
			text := strings.Join(lines, "\n")
			if !strings.Contains(text, "fallback stdout") || !strings.Contains(text, "fallback stderr") {
				t.Fatalf("viewer lost output during fallback: %q", text)
			}
		})
	}
}

type viewerTestOutput struct {
	file *os.File
	bytes.Buffer
	failRender bool
	onEnter    func()
}

func (w *viewerTestOutput) Fd() uintptr { return w.file.Fd() }
func (w *viewerTestOutput) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}
func (w *viewerTestOutput) Write(p []byte) (int, error) {
	if w.failRender && strings.HasPrefix(string(p), "\x1b[H") {
		return 0, errors.New("render failed")
	}
	if w.onEnter != nil && strings.HasPrefix(string(p), "\x1b[?1049h") {
		w.onEnter()
	}
	return w.Buffer.Write(p)
}

func TestViewLogRestoresScreenOnRenderError(t *testing.T) {
	_, slave := viewerPTY(t)
	before, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}

	output := &viewerTestOutput{file: slave, failRender: true}
	err = ViewLog(context.Background(), slave, output, false, func(w io.Writer) error {
		_, err := io.WriteString(w, "log")
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "render failed") {
		t.Fatalf("ViewLog error = %v", err)
	}
	if !strings.Contains(output.String(), "\x1b[?1049h") || !strings.Contains(output.String(), "\x1b[?1049l") {
		t.Fatalf("alternate screen not restored: %q", output.String())
	}
	after, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("terminal state not restored: %v", err)
	}
}

func TestViewLogRestoresScreenOnCancel(t *testing.T) {
	_, slave := viewerPTY(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	output := &viewerTestOutput{file: slave, onEnter: cancel}
	err := ViewLog(ctx, slave, output, false, func(w io.Writer) error {
		_, err := io.WriteString(w, "\x1b[31msafe\x1b[0m")
		return err
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ViewLog error = %v", err)
	}
	screen := output.String()
	if !strings.Contains(screen, "safe") || strings.Contains(screen, "\x1b[31m") ||
		!strings.Contains(screen, "\x1b[?1049l") {
		t.Fatalf("unsafe or unrestored screen: %q", screen)
	}
}

func TestReporterViewerPTYIntegration(t *testing.T) {
	master, slave := viewerPTY(t)
	before, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	stderr := &sizedWriter{file: slave}
	reporter, err := New(Options{Stdin: slave, Stdout: &stdout, Stderr: stderr, Terminal: true, NoColor: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reporter.Close(); err != nil {
			t.Error(err)
		}
	})
	reporter.mu.Lock()
	if reporter.viewer == nil {
		reporter.mu.Unlock()
		t.Fatal("terminal reporter did not create viewer")
	}
	spool := reporter.viewer.path
	reporter.mu.Unlock()

	ctx := context.Background()
	id := engine.JobIdentity{RunID: "run", JobID: "build", Attempt: 1}
	output, err := reporter.Output(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := reporter.Emit(ctx, engine.Event{Type: engine.EventJobStarted, RunID: id.RunID, JobID: id.JobID, Attempt: id.Attempt}); err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	for i := 0; i < 32; i++ {
		fmt.Fprintf(&log, "line %02d\n", i)
	}
	if _, err := io.WriteString(output.Stdout, log.String()); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		reporter.mu.Lock()
		defer reporter.mu.Unlock()
		return stderr.String()
	}
	waitFor := func(description string, predicate func(string) bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if predicate(snapshot()) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s; output: %q", description, snapshot())
	}
	if strings.Contains(snapshot(), "line 00") {
		t.Fatal("early line unexpectedly remained in the live tail")
	}
	if _, err := master.Write([]byte("\x1bOQ")); err != nil {
		t.Fatal(err)
	}
	waitFor("alternate screen", func(s string) bool { return strings.Contains(s, "\x1b[?1049h") })
	if _, err := master.Write([]byte("\x1b[H")); err != nil {
		t.Fatal(err)
	}
	waitFor("first full-output line", func(s string) bool {
		start := strings.Index(s, "\x1b[?1049h")
		return start >= 0 && strings.Contains(s[start:], "[build · attempt 1] line 00")
	})

	if err := reporter.Emit(ctx, engine.Event{Type: engine.EventJobFinished, RunID: id.RunID, JobID: id.JobID, Attempt: id.Attempt, Status: engine.StatusSuccess}); err != nil {
		t.Fatal(err)
	}
	if err := reporter.Emit(ctx, engine.Event{Type: engine.EventRunFinished, RunID: id.RunID, Outcome: engine.OutcomeSuccess}); err != nil {
		t.Fatal(err)
	}
	result := &engine.RunResult{ID: id.RunID, Outcome: engine.OutcomeSuccess}
	if err := reporter.Finish(Outcome{Version: 1, Command: "run", Data: result}); err != nil {
		t.Fatal(err)
	}
	rendered := snapshot()
	enter, exit := strings.LastIndex(rendered, "\x1b[?1049h"), strings.LastIndex(rendered, "\x1b[?1049l")
	if enter < 0 || exit <= enter {
		t.Fatalf("Finish did not restore alternate screen: %q", rendered)
	}
	after, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("Finish did not restore input terminal state: %v", err)
	}
	if _, err := os.Stat(spool); !os.IsNotExist(err) {
		t.Fatalf("Finish did not remove viewer spool: %v", err)
	}
	if text := strings.ToLower(stdout.String() + rendered[exit:]); strings.Contains(text, "failed") {
		t.Fatalf("successful run leaked a failure summary: %q", text)
	}
}

func TestReporterViewerUsesTerminalHeightOnResize(t *testing.T) {
	_, slave := viewerPTY(t)
	stderr := &sizedWriter{file: slave}
	reporter, err := New(Options{Stdin: slave, Stderr: stderr, Terminal: true, NoColor: true, WindowLines: 5})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reporter.Close(); err != nil {
			t.Error(err)
		}
	})

	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	for i := 0; i < 200; i++ {
		if _, err := fmt.Fprintf(reporter.viewer, "line %03d\n", i); err != nil {
			t.Fatal(err)
		}
	}
	viewerKeys(reporter.viewer, "\x1bOQ\x1b[H")
	for _, height := range []int{24, 8, 130, 1} {
		if err := unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: 80, Row: uint16(height)}); err != nil {
			t.Fatal(err)
		}
		stderr.Reset()
		reporter.render()
		if reporter.err != nil {
			t.Fatal(reporter.err)
		}
		screen := stderr.String()
		start := strings.LastIndex(screen, "\x1b[H\x1b[2J")
		if start < 0 {
			t.Fatalf("height %d: missing viewer render: %q", height, screen)
		}
		lines := strings.Split(screen[start+len("\x1b[H\x1b[2J"):], "\r\n")
		if len(lines) != height {
			t.Fatalf("height %d: rendered %d lines", height, len(lines))
		}
		if height > 1 && (lines[1] != "line 000" || lines[height-1] != fmt.Sprintf("line %03d", height-2)) {
			t.Fatalf("height %d: unexpected output lines: %q", height, lines)
		}
	}
	if err := unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: 80, Row: 24}); err != nil {
		t.Fatal(err)
	}
	reporter.render()
	viewerKeys(reporter.viewer, "\x1b[6~")
	reporter.render()
	if reporter.viewer.top != 23 {
		t.Fatalf("page down moved to line %d, want 23", reporter.viewer.top)
	}
	if got := reporter.windowLines(); got != 5 {
		t.Fatalf("compact window height = %d, want 5", got)
	}
}

func TestReporterViewerRedrawsOnlyChangedRows(t *testing.T) {
	_, slave := viewerPTY(t)
	if err := unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: 80, Row: 4}); err != nil {
		t.Fatal(err)
	}
	stderr := &sizedWriter{file: slave}
	reporter, err := New(Options{Stdin: slave, Stderr: stderr, Terminal: true, NoColor: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reporter.Close(); err != nil {
			t.Error(err)
		}
	})
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if _, err := io.WriteString(reporter.viewer, "first\n"); err != nil {
		t.Fatal(err)
	}
	viewerKeys(reporter.viewer, "\x1bOQ")
	reporter.render()
	stderr.Reset()
	reporter.render()
	if stderr.Len() != 0 {
		t.Fatalf("unchanged viewer was redrawn: %q", stderr.String())
	}
	if _, err := io.WriteString(reporter.viewer, "second\n"); err != nil {
		t.Fatal(err)
	}
	reporter.render()
	if got := stderr.String(); !strings.Contains(got, "second") || strings.Contains(got, "\x1b[2J") || strings.Contains(got, "first") {
		t.Fatalf("viewer did not update only changed rows: %q", got)
	}
	if _, err := io.WriteString(reporter.viewer, "third\nfourth\n"); err != nil {
		t.Fatal(err)
	}
	reporter.render()
	stderr.Reset()
	viewerKeys(reporter.viewer, "\x1b[H")
	reporter.render()
	if !strings.Contains(stderr.String(), "first") || reporter.viewer.top != 0 {
		t.Fatalf("viewer navigation did not update the page: %q", stderr.String())
	}
	viewerKeys(reporter.viewer, "q")
	reporter.render()
	viewerKeys(reporter.viewer, "\x1bOQ")
	stderr.Reset()
	reporter.render()
	if !strings.Contains(stderr.String(), "\x1b[H\x1b[2J") {
		t.Fatalf("reopened viewer was not fully redrawn: %q", stderr.String())
	}
}

func TestReporterStageGroupsPTYNavigation(t *testing.T) {
	master, slave := viewerPTY(t)
	reporter, err := New(Options{Stdin: slave, Stderr: &sizedWriter{file: slave}, Terminal: true, NoColor: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reporter.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := reporter.SetPlan(graphPlan(t,
		workflow.Job{ID: "build:linux", Group: &workflow.Group{Name: "build"}},
		workflow.Job{ID: "build:windows", Group: &workflow.Group{Name: "build"}},
		workflow.Job{ID: "test", Group: &workflow.Group{Name: "test", Order: 1}},
	)); err != nil {
		t.Fatal(err)
	}
	waitFor := func(description string, predicate func() bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			reporter.mu.Lock()
			done := predicate()
			reporter.mu.Unlock()
			if done {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", description)
	}
	if _, err := master.Write([]byte("\r")); err != nil {
		t.Fatal(err)
	}
	waitFor("collapsed build group", func() bool {
		return reporter.graph.groups[0].collapsed &&
			!strings.Contains(strings.Join(reporter.displayLines(), "\n"), "build:linux")
	})
	if _, err := master.Write([]byte("\x1bOQ\r")); err != nil {
		t.Fatal(err)
	}
	waitFor("full output without toggling group", func() bool {
		return reporter.viewer.Active() && reporter.graph.groups[0].collapsed
	})
	if _, err := master.Write([]byte("\x1bOQ\r\x1b[F")); err != nil {
		t.Fatal(err)
	}
	waitFor("expanded groups and last job selected", func() bool {
		return !reporter.viewer.Active() && !reporter.graph.groups[0].collapsed &&
			reporter.graph.cursor == reporter.graph.groupRowCount(true)-1
	})
	if err := reporter.Finish(Outcome{}); err != nil {
		t.Fatal(err)
	}
}

func TestReporterShellHandoff(t *testing.T) {
	for _, grouped := range []bool{false, true} {
		t.Run(fmt.Sprintf("grouped=%v", grouped), func(t *testing.T) {
			master, slave := viewerPTY(t)
			before, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
			if err != nil {
				t.Fatal(err)
			}
			stderr := &sizedWriter{file: slave}
			reporter, err := New(Options{Stdin: slave, Stderr: stderr, Terminal: true, NoColor: true})
			if err != nil {
				t.Fatal(err)
			}
			defer reporter.Close()
			group := (*workflow.Group)(nil)
			if grouped {
				group = &workflow.Group{Name: "stage"}
			}
			child := &engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "same"}}}
			plan := engine.PlanSnapshot{Jobs: []engine.JobSnapshot{
				{ID: "trigger", Group: group, Child: child},
				{ID: "same", Group: group},
			}}
			reporter.mu.Lock()
			reporter.graph = graphForPlan(plan)
			reporter.viewer.onKey = reporter.graph.navigate
			reporter.mu.Unlock()
			ctx := context.Background()
			for _, event := range []engine.Event{
				{Type: engine.EventRunStarted, RunID: "root"},
				{Type: engine.EventJobStarted, RunID: "root", JobID: "trigger", Attempt: 1},
				{Type: engine.EventRunStarted, RunID: "child", ParentRunID: "root", ParentJobID: "trigger"},
				{Type: engine.EventJobStarted, RunID: "child", ParentRunID: "root", ParentJobID: "trigger", JobID: "same", Attempt: 2},
			} {
				if err := reporter.Emit(ctx, event); err != nil {
					t.Fatal(err)
				}
			}
			started := make(chan engine.JobIdentity, 1)
			input := make(chan string, 1)
			release := make(chan struct{})
			reporter.SetShellHandler(func(ctx context.Context, id engine.JobIdentity) error {
				state, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
				if err != nil || !reflect.DeepEqual(before, state) {
					input <- fmt.Sprintf("bad terminal state: %v", err)
					return nil
				}
				started <- id
				buf := make([]byte, 32)
				n, err := slave.Read(buf)
				if err != nil {
					input <- err.Error()
				} else {
					input <- string(buf[:n])
				}
				select {
				case <-release:
				case <-ctx.Done():
				}
				return errors.New("attach failed\x1b[31m")
			})
			// Home, then navigate to the child before F3, followed immediately
			// by shell input in the same terminal write.
			keys := "\x1b[H\x1b[B\x1bORhello\n"
			if grouped {
				keys = "\x1b[H\x1b[B\x1b[B\x1b[13~hello\n"
			}
			if _, err := master.Write([]byte(keys)); err != nil {
				t.Fatal(err)
			}
			select {
			case id := <-started:
				if want := (engine.JobIdentity{RunID: "child", JobID: "same", Attempt: 2}); id != want {
					t.Fatalf("identity = %#v, want %#v", id, want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("shell did not start")
			}
			select {
			case got := <-input:
				if got != "hello\n" {
					t.Fatalf("shell input = %q", got)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("shell input was consumed by viewer")
			}
			reporter.mu.Lock()
			beforeOutput := stderr.String()
			reporter.mu.Unlock()
			out, err := reporter.Output(ctx, engine.JobIdentity{RunID: "child", JobID: "same", Attempt: 2})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(out.Stdout, "job output\n"); err != nil {
				t.Fatal(err)
			}
			if err := reporter.Emit(ctx, engine.Event{Type: engine.EventJobAttemptFinished, RunID: "child", ParentRunID: "root", ParentJobID: "trigger", JobID: "same", Attempt: 2, Status: engine.StatusSuccess}); err != nil {
				t.Fatal(err)
			}
			time.Sleep(250 * time.Millisecond)
			reporter.mu.Lock()
			duringOutput := stderr.String()
			reporter.mu.Unlock()
			if beforeOutput != duringOutput {
				t.Fatal("reporter wrote to terminal during shell")
			}
			close(release)
			deadline := time.Now().Add(3 * time.Second)
			for {
				reporter.mu.Lock()
				done, text := reporter.shellDone == nil, stderr.String()
				reporter.mu.Unlock()
				if done {
					if !strings.Contains(text, "attach failed") || strings.Contains(text, "\x1b[31m") {
						t.Fatalf("shell error not safely displayed: %q", text)
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("viewer did not resume")
				}
				time.Sleep(10 * time.Millisecond)
			}
			state, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
			if err != nil || reflect.DeepEqual(before, state) {
				t.Fatalf("viewer did not resume raw mode: %v", err)
			}
		})
	}
}

func TestReporterShellFinishAndClose(t *testing.T) {
	for _, finish := range []bool{false, true} {
		t.Run(fmt.Sprintf("finish=%v", finish), func(t *testing.T) {
			master, slave := viewerPTY(t)
			before, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
			if err != nil {
				t.Fatal(err)
			}

			reporter, err := New(Options{Stdin: slave, Stderr: &sizedWriter{file: slave}, Terminal: true})
			if err != nil {
				t.Fatal(err)
			}
			defer reporter.Close()
			if err := reporter.SetPlan(graphPlan(t, workflow.Job{ID: "job"})); err != nil {
				t.Fatal(err)
			}
			if err := reporter.Emit(context.Background(), engine.Event{Type: engine.EventJobStarted, RunID: "run", JobID: "job", Attempt: 1}); err != nil {
				t.Fatal(err)
			}
			started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			reporter.SetShellHandler(func(ctx context.Context, _ engine.JobIdentity) error {
				close(started)
				<-ctx.Done()
				close(canceled)
				<-release
				return ctx.Err()
			})
			if _, err := master.Write([]byte("\x1bOR")); err != nil {
				t.Fatal(err)
			}
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("shell did not start")
			}
			done := make(chan error, 1)
			go func() {
				if finish {
					done <- reporter.Finish(Outcome{})
				} else {
					done <- reporter.Close()
				}
			}()
			select {
			case <-canceled:
			case <-time.After(3 * time.Second):
				t.Fatal("handler context was not canceled")
			}
			select {
			case <-done:
				t.Fatal("reporter returned before handler")
			default:
			}
			close(release)
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("reporter did not complete")
			}
			after, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("terminal state not restored: %v", err)
			}
		})
	}
}

func TestReporterShellFromSelectedLogKeepsDisplayedJobIdentity(t *testing.T) {
	for _, grouped := range []bool{false, true} {
		t.Run(fmt.Sprintf("grouped=%v", grouped), func(t *testing.T) {
			master, slave := viewerPTY(t)
			reporter, err := New(Options{Stdin: slave, Stderr: &sizedWriter{file: slave}, Terminal: true})
			if err != nil {
				t.Fatal(err)
			}
			defer reporter.Close()
			var group *workflow.Group
			if grouped {
				group = &workflow.Group{Name: "stage"}
			}
			if err := reporter.SetPlan(graphPlan(t,
				workflow.Job{ID: "trigger", Group: group},
				workflow.Job{ID: "target", Group: group},
			)); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			for _, event := range []engine.Event{
				{Type: engine.EventRunStarted, RunID: "root"},
				{Type: engine.EventJobStarted, RunID: "root", JobID: "trigger", Attempt: 1},
				{Type: engine.EventJobStarted, RunID: "root", JobID: "target", Attempt: 1},
			} {
				if err := reporter.Emit(ctx, event); err != nil {
					t.Fatal(err)
				}
			}
			reporter.mu.Lock()
			reporter.graph.cursor, reporter.graph.browsing = 1, true
			if grouped {
				reporter.graph.cursor = 2
			}
			reporter.mu.Unlock()
			started := make(chan engine.JobIdentity, 1)
			reporter.SetShellHandler(func(_ context.Context, identity engine.JobIdentity) error {
				started <- identity
				return nil
			})
			if _, err := master.Write([]byte("\x1bOQ")); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(3 * time.Second)
			for {
				reporter.mu.Lock()
				viewing := reporter.viewing
				reporter.mu.Unlock()
				if viewing {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("selected log viewer did not open")
				}
				time.Sleep(10 * time.Millisecond)
			}
			reporter.mu.Lock()
			filtered := reporter.viewer.jobSource != nil
			reporter.mu.Unlock()
			if filtered != grouped {
				t.Fatalf("selected log filtering = %v, want %v", filtered, grouped)
			}
			childPlan := engine.PlanSnapshot{Jobs: []engine.JobSnapshot{{ID: "nested"}}}
			for _, event := range []engine.Event{
				{Type: engine.EventRunStarted, RunID: "child", ParentRunID: "root", ParentJobID: "trigger", Plan: &childPlan},
				{Type: engine.EventJobStarted, RunID: "child", ParentRunID: "root", ParentJobID: "trigger", JobID: "nested", Attempt: 2},
			} {
				if err := reporter.Emit(ctx, event); err != nil {
					t.Fatal(err)
				}
			}
			reporter.mu.Lock()
			selected := reporter.graph.selectedJob()
			reporter.mu.Unlock()
			if selected == nil || selected.id != "nested" {
				t.Fatalf("test did not shift graph selection onto nested job: %#v", selected)
			}
			if _, err := master.Write([]byte("\x1bOR")); err != nil {
				t.Fatal(err)
			}
			select {
			case identity := <-started:
				if want := (engine.JobIdentity{RunID: "root", JobID: "target", Attempt: 1}); identity != want {
					t.Fatalf("shell identity = %#v, want displayed log identity %#v", identity, want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("shell did not start")
			}
		})
	}
}

func TestReporterShellResumesOpenLogViewer(t *testing.T) {
	master, slave := viewerPTY(t)
	stderr := &sizedWriter{file: slave}
	reporter, err := New(Options{Stdin: slave, Stderr: stderr, Terminal: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reporter.Close()
	if err := reporter.SetPlan(graphPlan(t, workflow.Job{ID: "job"})); err != nil {
		t.Fatal(err)
	}
	if err := reporter.Emit(context.Background(), engine.Event{Type: engine.EventJobStarted, RunID: "run", JobID: "job", Attempt: 1}); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	reporter.SetShellHandler(func(ctx context.Context, _ engine.JobIdentity) error {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return errors.New("attach failed")
	})
	if _, err := master.Write([]byte("\x1bOQ")); err != nil {
		t.Fatal(err)
	}
	wait := func(predicate func() bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			reporter.mu.Lock()
			ok := predicate()
			reporter.mu.Unlock()
			if ok {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("timed out waiting for viewer")
	}
	wait(func() bool { return reporter.viewing })
	if _, err := master.Write([]byte("\x1bOR")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("shell did not start")
	}
	reporter.mu.Lock()
	suspended := !reporter.viewing && reporter.viewer.active
	reporter.mu.Unlock()
	if !suspended {
		t.Fatal("log viewer was not suspended")
	}
	close(release)
	wait(func() bool { return reporter.viewing && reporter.shellDone == nil })
	reporter.mu.Lock()
	output := stderr.String()
	reporter.mu.Unlock()
	if !strings.Contains(output, "Shell error: attach failed") {
		t.Fatalf("shell error was not visible in resumed viewer: %q", output)
	}
	if strings.Count(output, "\x1b[?1049h") != 2 || strings.Count(output, "\x1b[?1049l") != 1 {
		t.Fatalf("alternate screen transitions = %q", output)
	}

	retryStarted, retryRelease := make(chan struct{}), make(chan struct{})
	reporter.SetShellHandler(func(ctx context.Context, _ engine.JobIdentity) error {
		close(retryStarted)
		select {
		case <-retryRelease:
		case <-ctx.Done():
		}
		return nil
	})
	if _, err := master.Write([]byte("\x1bOR")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-retryStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("retry shell did not start")
	}
	reporter.mu.Lock()
	notice := reporter.viewer.notice
	reporter.mu.Unlock()
	if notice != "" {
		t.Fatalf("notice persisted during retry: %q", notice)
	}
	close(retryRelease)
	wait(func() bool { return reporter.viewing && reporter.shellDone == nil })
	reporter.mu.Lock()
	notice = reporter.viewer.notice
	frame := strings.Join(reporter.viewerFrame, "\n")
	reporter.mu.Unlock()
	if notice != "" || strings.Contains(frame, "Shell error:") {
		t.Fatalf("notice persisted after successful retry: %q, frame %q", notice, frame)
	}
}

func TestViewerClearsShellNoticeOnEscapeTimeout(t *testing.T) {
	_, slave := viewerPTY(t)
	v, err := newLogViewer(slave)
	if err != nil || v == nil {
		t.Fatalf("new viewer: %v", err)
	}
	defer v.Close()
	v.active, v.notice = true, "old error"
	v.escape, v.escapeAt = "\x1b", time.Now().Add(-time.Second)
	if err := v.Poll(); err != nil {
		t.Fatal(err)
	}
	if v.active || v.notice != "" {
		t.Fatalf("after escape: active=%v notice=%q", v.active, v.notice)
	}
}
