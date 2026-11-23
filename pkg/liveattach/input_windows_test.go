package liveattach

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWindowsAttachCancellationLeavesCallerInputOpen(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	forwarded := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- copyFileInput(ctx, signalWindowsInput{forwarded}, reader)
	}()
	if _, err := io.WriteString(writer, "ready"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-forwarded:
	case <-time.After(5 * time.Second):
		t.Fatal("attachment did not read the input pipe")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("copy returned %v, want cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not interrupt input")
	}
	if _, err := io.WriteString(writer, "after"); err != nil {
		t.Fatal(err)
	}
	var data [5]byte
	if _, err := io.ReadFull(reader, data[:]); err != nil || string(data[:]) != "after" {
		t.Fatalf("caller input = %q, err = %v", data, err)
	}
}

type signalWindowsInput struct{ ready chan struct{} }

func (input signalWindowsInput) Write(p []byte) (int, error) {
	select {
	case <-input.ready:
	default:
		close(input.ready)
	}
	return len(p), nil
}

func TestWindowsAttachShellPathsMatchBackend(t *testing.T) {
	local, err := defaultLocalShell()
	if err != nil || !filepath.IsAbs(local) || !strings.EqualFold(filepath.Base(local), "cmd.exe") {
		t.Fatalf("default native shell = %q, %v", local, err)
	}
	for _, test := range []struct {
		backend, shell string
		valid          bool
	}{
		{"local", local, true},
		{"local", "/bin/sh", false},
		{"oci", "/bin/sh", true},
		{"oci", local, false},
	} {
		if err := ValidateShellForBackend(test.shell, test.backend); (err == nil) != test.valid {
			t.Errorf("validate %s shell %q: %v", test.backend, test.shell, err)
		}
	}
}
