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
	err = ViewLog(context.Background(), slave, output, func(w io.Writer) error {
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
	err := ViewLog(ctx, slave, output, func(w io.Writer) error {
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
