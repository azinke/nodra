package ui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
)

func TestEnableTerminalMode(t *testing.T) {
	const vt = 4
	unsupportedErr := errors.New("unsupported")
	failure := errors.New("access denied")
	tests := []struct {
		name        string
		initial     uint32
		getErr      error
		setErr      error
		supported   bool
		wantErr     error
		wantSetMode []uint32
	}{
		{name: "enable and restore", initial: 1, supported: true, wantSetMode: []uint32{5, 1}},
		{name: "already enabled", initial: 5, supported: true},
		{name: "unsupported", initial: 1, setErr: unsupportedErr, wantSetMode: []uint32{5}},
		{name: "get failure", getErr: failure, wantErr: failure},
		{name: "set failure", initial: 1, setErr: failure, wantErr: failure, wantSetMode: []uint32{5}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var changes []uint32
			supported, restore, err := enableTerminalMode(
				func() (uint32, error) { return test.initial, test.getErr },
				func(mode uint32) error {
					changes = append(changes, mode)
					return test.setErr
				},
				func(err error) bool { return errors.Is(err, unsupportedErr) },
				vt,
			)
			if supported != test.supported || !errors.Is(err, test.wantErr) {
				t.Fatalf("enable = (%v, %v), want (%v, %v)", supported, err, test.supported, test.wantErr)
			}
			if restore != nil {
				if err := restore(); err != nil {
					t.Fatal(err)
				}
			}
			if len(changes) != len(test.wantSetMode) {
				t.Fatalf("mode changes = %v, want %v", changes, test.wantSetMode)
			}
			for i := range changes {
				if changes[i] != test.wantSetMode[i] {
					t.Fatalf("mode changes = %v, want %v", changes, test.wantSetMode)
				}
			}
		})
	}
}

func TestTerminalSetupOnlyForAnimatedText(t *testing.T) {
	for _, options := range []Options{
		{Terminal: true, Format: "json"},
		{Terminal: true, Quiet: true},
		{Terminal: false},
	} {
		called := false
		reporter, err := newReporter(options, func(io.Writer) (bool, func() error, error) {
			called = true
			return true, nil, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := reporter.Close(); err != nil {
			t.Fatal(err)
		}
		if called {
			t.Errorf("terminal mode changed for %#v", options)
		}
	}
}

func TestUnsupportedTerminalStreamsWithoutEscapes(t *testing.T) {
	var stderr bytes.Buffer
	reporter, err := newReporter(Options{Terminal: true, Stderr: &stderr}, func(io.Writer) (bool, func() error, error) {
		return false, nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := reporter.Emit(ctx, engine.Event{Type: engine.EventJobStarted, JobID: "build"}); err != nil {
		t.Fatal(err)
	}
	output, err := reporter.Output(ctx, engine.JobIdentity{JobID: "build"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(output.Stdout, "\x1b[31mhello\x1b[0m\n"); err != nil {
		t.Fatal(err)
	}
	if err := reporter.Finish(Outcome{Version: 1, Command: "run"}); err != nil {
		t.Fatal(err)
	}
	if err := reporter.Close(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stderr.String(), "\x1b") || !strings.Contains(stderr.String(), "hello") {
		t.Fatalf("unsupported console output = %q", stderr.String())
	}
}

func TestTerminalRestorationAndErrors(t *testing.T) {
	failure := errors.New("restore failed")
	for _, finish := range []bool{false, true} {
		t.Run(map[bool]string{false: "close", true: "finish"}[finish], func(t *testing.T) {
			restored := 0
			var stdout bytes.Buffer
			reporter, err := newReporter(Options{Terminal: true, Stdout: &stdout}, func(io.Writer) (bool, func() error, error) {
				return true, func() error {
					if finish && stdout.Len() == 0 {
						t.Error("terminal restored before writing the styled result")
					}
					restored++
					return failure
				}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if finish {
				err = reporter.Finish(Outcome{Version: 1, Command: "test", Data: "result"})
				if !errors.Is(err, failure) {
					t.Fatalf("Finish error = %v, want %v", err, failure)
				}
			}
			if err := reporter.Close(); !errors.Is(err, failure) {
				t.Fatalf("Close error = %v, want %v", err, failure)
			}
			if restored != 1 {
				t.Fatalf("terminal restored %d times, want once", restored)
			}
		})
	}
	failure = errors.New("setup failed")
	_, err := newReporter(Options{Terminal: true}, func(io.Writer) (bool, func() error, error) {
		return false, nil, failure
	})
	if !errors.Is(err, failure) {
		t.Fatalf("New error = %v, want %v", err, failure)
	}
}
