package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/backend/local"
	"github.com/azinke/nodra/pkg/liveattach"
	"golang.org/x/sys/windows"
)

func TestWindowsAttachedShellCLI(t *testing.T) {
	t.Run("separate command", func(t *testing.T) { testWindowsAttachedShellCLI(t, false) })
	t.Run("F3", func(t *testing.T) { testWindowsAttachedShellCLI(t, true) })
}

func testWindowsAttachedShellCLI(t *testing.T, viaF3 bool) {
	t.Helper()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	if err := os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LocalAppData", filepath.Join(root, "cache"))
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	workflow, err := json.Marshal(map[string]any{
		"version": 1,
		"jobs": []map[string]any{{
			"id": "console",
			"command": map[string]any{
				"path": executable,
				"args": []string{"-test.run=^TestWindowsAttachedShellJobHelper$"},
				"env": map[string]string{
					"NODRA_WINDOWS_ATTACH_JOB":   "1",
					"NODRA_WINDOWS_ATTACH_VALUE": "shell-env",
					"SystemRoot":                 os.Getenv("SystemRoot"),
				},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "workflow.json"), workflow, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	config := filepath.Join(root, "user.yaml")
	runArgs := []string{"run", "--frontend", "json", "--file", "workflow.json", "--offline",
		"--storage-root", filepath.Join(root, "state"), "--isolation", "shared"}
	input, keys := io.Pipe()
	defer keys.Close()
	stopInput := context.AfterFunc(ctx, func() { _ = input.Close() })
	defer stopInput()
	var runOutput, console windowsAttachTranscript
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("run output: %s\nconsole transcript: %s", runOutput.String(), console.String())
		}
	})
	var shellErr error
	shell := make(chan struct{})
	startConsole := func(args []string) {
		go func() {
			defer close(shell)
			defer input.Close()
			shellErr = local.RunAttachedCommand(ctx, executable,
				append([]string{"-test.run=^TestWindowsAttachedShellClientHelper$", "--", config}, args...),
				project, append(os.Environ(), "NODRA_WINDOWS_ATTACH_CLIENT=1"), input, &console, &console)
		}()
		t.Cleanup(func() { cancel(); <-shell })
	}
	run := shell
	var runExit int
	if viaF3 {
		startConsole(runArgs)
	} else {
		run = make(chan struct{})
		go func() {
			defer close(run)
			runExit = Execute(ctx, append(runArgs, "--format", "json"), Options{
				Dir: project, UserConfig: config, Stdout: &runOutput, Stderr: &runOutput,
				LookupEnv: windowsAttachLookupEnv,
			})
		}()
		t.Cleanup(func() { cancel(); <-run })
	}
	var attemptID string
	waitWindowsAttach(t, ctx, func() (bool, error) {
		select {
		case <-run:
			if viaF3 {
				return false, fmt.Errorf("F3 console stopped before attachment (%v): %s", shellErr, console.String())
			}
			return false, fmt.Errorf("workflow stopped before attachment (exit %d): %s", runExit, runOutput.String())
		default:
		}
		attempts, err := liveattach.List(ctx, "")
		if err != nil || len(attempts) == 0 {
			return false, err
		}
		attemptID = attempts[0].AttemptID
		return true, nil
	})

	if !viaF3 {
		startConsole([]string{"shell", attemptID})
	}
	waitForText := func(want string) {
		t.Helper()
		waitWindowsAttach(t, ctx, func() (bool, error) {
			if strings.Contains(console.String(), want) {
				return true, nil
			}
			select {
			case <-shell:
				return false, fmt.Errorf("shell stopped waiting for %q (%v): %s", want, shellErr, console.String())
			default:
				return false, nil
			}
		})
	}
	sendKeys := func(command string) {
		t.Helper()
		if _, err := io.WriteString(keys, command+"\r"); err != nil {
			t.Fatalf("write shell command: %v; console: %s", err, console.String())
		}
	}
	waitForText("__NOD_CLIENT_READY__")
	firstCommand := "echo ATTACH:%NODRA_WINDOWS_ATTACH_VALUE%"
	if viaF3 {
		waitForText("Running")
		// Queue input behind F3 to exercise the viewer-to-shell handoff.
		firstCommand = "\x1bOR" + firstCommand
	}
	sendKeys(firstCommand)
	waitForText("ATTACH:shell-env")
	if err := os.WriteFile(filepath.Join(project, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitWindowsAttach(t, ctx, func() (bool, error) {
		attempts, err := liveattach.List(ctx, "")
		return len(attempts) == 0, err
	})
	select {
	case <-run:
		t.Fatalf("workflow completed without waiting for the shell: %s", runOutput.String())
	default:
	}
	sendKeys("if exist job.marker echo RETAINED:%NODRA_WINDOWS_ATTACH_VALUE%")
	waitForText("RETAINED:shell-env")
	sendKeys("exit")
	waitForText("__NOD_CONSOLE_RESTORED__")
	select {
	case <-shell:
		if shellErr != nil {
			t.Fatalf("shell exited with error: %v; output: %s", shellErr, console.String())
		}
	case <-ctx.Done():
		t.Fatalf("shell did not exit: %s", console.String())
	}
	select {
	case <-run:
		if runExit != 0 {
			t.Fatalf("workflow exit %d: %s", runExit, runOutput.String())
		}
	case <-ctx.Done():
		t.Fatalf("workflow did not complete after the shell exited: %s", runOutput.String())
	}
}

func TestWindowsAttachedShellJobHelper(t *testing.T) {
	if os.Getenv("NODRA_WINDOWS_ATTACH_JOB") != "1" {
		return
	}
	if err := os.WriteFile("job.marker", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	waitWindowsAttach(t, ctx, func() (bool, error) {
		_, err := os.Stat("release")
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return err == nil, err
	})
}

func TestWindowsAttachedShellClientHelper(t *testing.T) {
	if os.Getenv("NODRA_WINDOWS_ATTACH_CLIENT") != "1" {
		return
	}
	separator := slices.Index(os.Args, "--")
	if separator < 0 || len(os.Args) < separator+3 {
		t.Fatal("missing attachment arguments")
	}
	config, args := os.Args[separator+1], os.Args[separator+2:]
	console := []windows.Handle{windows.Handle(os.Stdin.Fd()), windows.Handle(os.Stdout.Fd())}
	var before [2]uint32
	for i, handle := range console {
		if err := windows.GetConsoleMode(handle, &before[i]); err != nil {
			t.Fatal(err)
		}
	}
	fmt.Println("__NOD_CLIENT_READY__")
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	if code := Execute(ctx, args, Options{
		UserConfig: config, Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr,
		LookupEnv: windowsAttachLookupEnv,
	}); code != 0 {
		t.Fatalf("attachment exit %d", code)
	}
	for i, handle := range console {
		var after uint32
		if err := windows.GetConsoleMode(handle, &after); err != nil || before[i] != after {
			t.Fatalf("console handle %d mode not restored: before %#x, after %#x, error %v", i, before[i], after, err)
		}
	}
	fmt.Println("__NOD_CONSOLE_RESTORED__")
}

func windowsAttachLookupEnv(name string) (string, bool) {
	if strings.EqualFold(name, "PATH") {
		return os.LookupEnv(name)
	}
	return "", false
}

func waitWindowsAttach(t *testing.T, ctx context.Context, ready func() (bool, error)) {
	t.Helper()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		ok, err := ready()
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
}

type windowsAttachTranscript struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (output *windowsAttachTranscript) Write(data []byte) (int, error) {
	output.mu.Lock()
	defer output.mu.Unlock()
	return output.buf.Write(data)
}

func (output *windowsAttachTranscript) String() string {
	output.mu.Lock()
	defer output.mu.Unlock()
	return output.buf.String()
}
