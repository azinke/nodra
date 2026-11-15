//go:build linux

package ui

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	"golang.org/x/sys/unix"
)

type sizedWriter struct {
	file *os.File
	bytes.Buffer
}

func TestShortTTYWindowAndSingleRowStreaming(t *testing.T) {
	file, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("pseudo-terminal unavailable: %v", err)
	}
	defer file.Close()
	if err := unix.IoctlSetWinsize(int(file.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: 80, Row: 2}); err != nil {
		t.Fatal(err)
	}
	writer := &sizedWriter{file: file}
	reporter, err := New(Options{Stderr: writer, Terminal: true, WindowLines: 8})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	identity := engine.JobIdentity{RunID: "r", JobID: "build", Attempt: 1}
	output, err := reporter.Output(ctx, identity)
	if err != nil {
		t.Fatal(err)
	}
	if err := reporter.Emit(ctx, engine.Event{Type: engine.EventJobStarted, RunID: "r", JobID: "build", Attempt: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(output.Stdout, "first line\nsecond line\n"); err != nil {
		t.Fatal(err)
	}
	reporter.mu.Lock()
	rendered := reporter.renderedLines
	reporter.mu.Unlock()
	if rendered != 1 {
		t.Fatalf("two-row terminal rendered %d window lines, want 1", rendered)
	}
	if err := reporter.Emit(ctx, engine.Event{Type: engine.EventJobFinished, RunID: "r", JobID: "build", Attempt: 1, Status: engine.StatusFailed}); err != nil {
		t.Fatal(err)
	}
	reporter.mu.Lock()
	rendered = reporter.renderedLines
	tail := writer.String()
	reporter.mu.Unlock()
	if rendered != 0 {
		t.Fatalf("completed output should be permanent, got %d animated lines", rendered)
	}
	if !strings.Contains(tail, "second line") {
		t.Fatalf("failed-job tail is missing: %q", tail)
	}
	if err := reporter.Close(); err != nil {
		t.Fatal(err)
	}

	if err := unix.IoctlSetWinsize(int(file.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: 80, Row: 1}); err != nil {
		t.Fatal(err)
	}
	writer = &sizedWriter{file: file}
	reporter, err = New(Options{Stderr: writer, Terminal: true, WindowLines: 8})
	if err != nil {
		t.Fatal(err)
	}
	output, err = reporter.Output(ctx, identity)
	if err != nil {
		t.Fatal(err)
	}
	if err := reporter.Emit(ctx, engine.Event{Type: engine.EventJobStarted, RunID: "r", JobID: "build", Attempt: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(output.Stderr, "\x1b[31mfailure output\x1b[0m\n"); err != nil {
		t.Fatal(err)
	}
	if err := reporter.Emit(ctx, engine.Event{Type: engine.EventJobFinished, RunID: "r", JobID: "build", Attempt: 1, Status: engine.StatusFailed}); err != nil {
		t.Fatal(err)
	}
	if err := reporter.Close(); err != nil {
		t.Fatal(err)
	}
	if got, want := writer.String(), "failure output\n"; got != want {
		t.Fatalf("single-row terminal output = %q, want %q", got, want)
	}
	job := reporter.jobs[jobKey(identity)]
	if job == nil || len(job.lines) != 1 || job.lines[0] != "failure output" {
		t.Fatalf("single-row terminal did not retain bounded failure tail: %#v", job)
	}
}

func (writer *sizedWriter) Fd() uintptr { return writer.file.Fd() }

func TestNarrowTTYWindowDoesNotWrap(t *testing.T) {
	file, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("pseudo-terminal unavailable: %v", err)
	}
	defer file.Close()
	for width := 1; width <= 8; width++ {
		if err := unix.IoctlSetWinsize(int(file.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: uint16(width), Row: 25}); err != nil {
			t.Fatalf("set terminal width: %v", err)
		}
		writer := &sizedWriter{file: file}
		reporter, err := New(Options{Stderr: writer, Terminal: true, NoColor: true})
		if err != nil {
			t.Fatal(err)
		}
		if got := reporter.terminalWidth(); got != width {
			t.Fatalf("terminalWidth() = %d, want %d", got, width)
		}
		event := engine.Event{Type: engine.EventJobStarted, RunID: "r", JobID: "a-very-long-job", Attempt: 1}
		if err := reporter.Emit(context.Background(), event); err != nil {
			t.Fatal(err)
		}
		if err := reporter.Close(); err != nil {
			t.Fatal(err)
		}
		rendered := strings.SplitN(writer.String(), "\n", 2)[0]
		if len(rendered) >= width {
			t.Errorf("width %d rendered line %q (%d bytes), may wrap", width, rendered, len(rendered))
		}
	}
}
