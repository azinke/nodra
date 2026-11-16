//go:build linux

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/storage"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
	"golang.org/x/sys/unix"
)

type pagerTerminalOutput struct {
	file *os.File
	bytes.Buffer
}

func (output *pagerTerminalOutput) Fd() uintptr { return output.file.Fd() }

func TestAutomaticPagingAndNonInteractiveOutput(t *testing.T) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("pty unavailable: %v", err)
	}
	defer master.Close()
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Skipf("unlock pty: %v", err)
	}
	number, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer slave.Close()
	dir := t.TempDir()
	marker := filepath.Join(dir, "calls")
	if err := os.WriteFile(filepath.Join(dir, "less"), []byte("#!/bin/sh\nprintf x >> \"$PAGER_TEST_MARKER\"\n/bin/cat \"$3\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("PAGER_TEST_MARKER", marker)
	store, err := storelocal.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 64)
	_, err = storage.Publish(store, storage.Record{Version: 1, Kind: "logs", ID: id, Created: time.Now()}, strings.NewReader("log text\n"))
	if err != nil {
		t.Fatal(err)
	}
	runID := strings.Repeat("b", 32)
	data, err := json.Marshal(engine.RunSnapshot{Version: 1, ID: runID})
	if err != nil {
		t.Fatal(err)
	}
	_, err = storage.Publish(store, storage.Record{Version: 1, Kind: "runs", ID: runID, Created: time.Now()}, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	var output pagerTerminalOutput
	output.file = slave
	var stderr bytes.Buffer
	invoke := func(args ...string) int {
		t.Helper()
		output.Reset()
		stderr.Reset()
		return Execute(context.Background(), append([]string{"--storage-root", filepath.Join(dir, "state")}, args...), Options{
			Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdin: slave, Stdout: &output, Stderr: &stderr,
			LookupEnv: func(string) (string, bool) { return "", false },
		})
	}
	for _, args := range [][]string{{"log", "show", id}, {"runs"}} {
		if code := invoke(args...); code != 0 || stderr.Len() != 0 {
			t.Fatalf("%v: %d %q %q", args, code, output.String(), stderr.String())
		}
	}
	for _, args := range [][]string{
		{"log", "show", id, "--non-interactive"}, {"runs", "--non-interactive"},
		{"log", "show", id, "--format", "json"}, {"runs", "--format", "json"},
	} {
		if code := invoke(args...); code != 0 || stderr.Len() != 0 {
			t.Fatalf("%v: %d %q %q", args, code, output.String(), stderr.String())
		}
	}
	var redirected bytes.Buffer
	if code := Execute(context.Background(), []string{"--storage-root", filepath.Join(dir, "state"), "log", "show", id}, Options{
		Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdin: slave, Stdout: &redirected, Stderr: &stderr,
		LookupEnv: func(string) (string, bool) { return "", false },
	}); code != 0 || redirected.String() != "log text\n" {
		t.Fatalf("redirected log: %d %q %q", code, redirected.String(), stderr.String())
	}
	calls, err := os.ReadFile(marker)
	if err != nil || string(calls) != "xx" {
		t.Fatalf("pager calls = %q, %v", calls, err)
	}
}
