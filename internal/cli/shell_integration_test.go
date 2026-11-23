//go:build linux

package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/liveattach"
	"golang.org/x/sys/unix"
)

func TestShellIntegrationCLIHelper(t *testing.T) {
	if os.Getenv("NODRA_SHELL_INTEGRATION_HELPER") != "1" {
		return
	}
	for index, arg := range os.Args {
		if arg != "--" {
			continue
		}
		code := Execute(context.Background(), os.Args[index+1:], Options{
			Dir:        os.Getenv("NODRA_SHELL_INTEGRATION_PROJECT"),
			UserConfig: filepath.Join(os.Getenv("NODRA_SHELL_INTEGRATION_ROOT"), "user.yaml"),
			Stdin:      os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr,
			LookupEnv: func(name string) (string, bool) {
				switch name {
				case "PATH", "HOME", "XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME":
					return os.LookupEnv(name)
				}
				return "", false
			},
		})
		os.Exit(code)
	}
	os.Exit(2)
}

func TestLiveShellLocalJob(t *testing.T) {
	for _, keep := range []bool{false, true} {
		t.Run(fmt.Sprintf("keep=%t", keep), func(t *testing.T) {
			runShellAttachmentIntegration(t, "shell", "", keep)
		})
	}
}

func TestLiveShellOCIJob(t *testing.T) {
	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Skip("Docker CLI is unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if output, err := exec.CommandContext(ctx, docker, "info", "--format", "{{.ServerVersion}}").CombinedOutput(); err != nil {
		t.Skipf("Docker daemon is unavailable: %v: %s", err, output)
	}
	if output, err := exec.CommandContext(ctx, docker, "image", "inspect", "alpine:3.20").CombinedOutput(); err != nil {
		t.Skipf("alpine:3.20 is not already available locally: %v: %s", err, output)
	}
	for _, keep := range []bool{false, true} {
		t.Run(fmt.Sprintf("keep=%t", keep), func(t *testing.T) {
			runShellAttachmentIntegration(t, "oci", docker, keep)
		})
	}
}

func TestViewerUsesConfiguredAttachShell(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	cache := filepath.Join(root, "cache")
	for _, path := range []string{project, cache} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	workflow := "job:\n  script:\n    - 'i=0; while [ ! -e .release ] && [ \"$i\" -lt 500 ]; do sleep 0.05; i=$((i + 1)); done'\n" +
		"    - 'test -e .release'\n"
	if err := os.WriteFile(filepath.Join(project, ".gitlab-ci.yml"), []byte(workflow), 0o600); err != nil {
		t.Fatal(err)
	}
	shell := filepath.Join(root, "attach-shell")
	if err := os.WriteFile(shell, []byte("#!/bin/sh\nprintf '__CUSTOM_ATTACH_SHELL__\\n'\nexec /bin/sh \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	session := startTerminalIntegrationSession(t, ctx, project, root, cache,
		"run", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--backend", "local",
		"--storage-root", filepath.Join(root, "state"), "--isolation", "shared",
		"--no-git-context", "--offline", "--attach-shell", shell)
	waitForShellIntegrationAttempt(t, ctx, filepath.Join(cache, "nodra", "attach"), session.done, filepath.Join(root, "run.log"))
	waitForShellTranscript(t, ctx, &session.mu, &session.transcript, "Running")
	if _, err := session.master.Write([]byte("\x1bOR")); err != nil {
		t.Fatal(err)
	}
	waitForShellTranscript(t, ctx, &session.mu, &session.transcript, "__CUSTOM_ATTACH_SHELL__")
	if _, err := session.master.Write([]byte("touch .release; exit\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-session.done:
		if session.err != nil {
			t.Fatalf("run failed: %v\n%s", session.err, shellTranscript(&session.mu, &session.transcript))
		}
	case <-ctx.Done():
		t.Fatal("run did not finish")
	}
}

func TestShellInvalidArgumentsExitTwo(t *testing.T) {
	for _, args := range [][]string{
		{"shell", "not-hex"},
		{"shell", "1234", "--shell", "relative"},
		{"shell", "1234", "--shell", ""},
		{"shell", "1234"},
	} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			root := t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			session := startTerminalIntegrationSession(t, ctx, root, root, root, args...)
			select {
			case <-session.done:
				var exitErr *exec.ExitError
				if !errors.As(session.err, &exitErr) || exitErr.ExitCode() != 2 {
					t.Fatalf("exit = %v, want 2", session.err)
				}
			case <-ctx.Done():
				t.Fatal("shell did not exit")
			}
		})
	}
}

func runShellAttachmentIntegration(t *testing.T, backend, runtimePath string, keep bool) {
	t.Helper()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	state := filepath.Join(root, "state")
	cache := filepath.Join(root, "cache")
	for _, path := range []string{project, state, cache} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(project, ".source-sentinel"), []byte("not in the isolated workspace"), 0o600); err != nil {
		t.Fatal(err)
	}

	image := ""
	runner := `runners:
  shell:
    executor: shell
    tags: [shell]
    concurrency: 1
`
	tags := "shell"
	if backend == "oci" {
		image = "  image:\n    name: alpine:3.20\n    entrypoint: ['']\n"
		tags = "oci"
		runner = fmt.Sprintf(`runners:
  oci:
    executor: oci
    tags: [oci]
    concurrency: 1
    oci: {runtime: %q}
`, runtimePath)
	}
	workflow := fmt.Sprintf("job:\n  tags: [%s]\n%s  script:\n"+
		"    - 'printf started > .job-started'\n"+
		"    - 'i=0; while [ ! -e .nodra-release ] && [ \"$i\" -lt 200 ]; do sleep 0.05; i=$((i + 1)); done'\n"+
		"    - 'test -e .nodra-release'\n"+
		"  variables:\n    ATTACH_TEST_VALUE: from-job\n    PS1: '__ATTACH_PROMPT__ '\n", tags, image)
	for name, content := range map[string]string{
		".gitlab-ci.yml": workflow,
		"runners.yaml":   runner,
	} {
		if err := os.WriteFile(filepath.Join(project, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	attachRoot := filepath.Join(cache, "nodra", "attach")
	runCtx, cancelRun := context.WithTimeout(context.Background(), 20*time.Second)
	args := []string{
		"run", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--runners", "runners.yaml",
		"--storage-root", state, "--workspace-seed", "empty", "--no-git-context", "--offline", "--format", "json",
	}
	if !keep {
		args = append(args, "--keep-attached-shell=false")
	}
	run := shellIntegrationCommand(runCtx, project, root, cache, args...)
	runLog, err := os.OpenFile(filepath.Join(root, "run.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	run.Stdout, run.Stderr = runLog, runLog
	if err := run.Start(); err != nil {
		runLog.Close()
		t.Fatalf("start run: %v", err)
	}
	if err := runLog.Close(); err != nil {
		t.Fatal(err)
	}
	var runErr error
	runDoneSignal := make(chan struct{})
	go func() {
		runErr = run.Wait()
		close(runDoneSignal)
	}()
	attemptID := ""
	t.Cleanup(func() {
		if attemptID != "" {
			cleanupCtx, stopCleanup := context.WithTimeout(context.Background(), 2*time.Second)
			_ = liveattach.Attach(cleanupCtx, attachRoot, attemptID, "/bin/sh",
				strings.NewReader("touch .nodra-release\r"), io.Discard, io.Discard)
			stopCleanup()
		}
		select {
		case <-runDoneSignal:
		case <-time.After(12 * time.Second):
			cancelRun()
			<-runDoneSignal
		}
		cancelRun()
	})

	attempt := waitForShellIntegrationAttempt(t, ctx, attachRoot, runDoneSignal, filepath.Join(root, "run.log"))
	if attempt.Identity.JobID != "job" || attempt.AttemptID == "" {
		t.Fatalf("unexpected live attempt: %#v", attempt)
	}
	attemptID = attempt.AttemptID

	session := startShellIntegrationSession(t, ctx, project, root, cache, attempt.AttemptID)
	master, transcript, transcriptMu := session.master, &session.transcript, &session.mu

	promptCtx, stopWaitingForPrompt := context.WithTimeout(ctx, 5*time.Second)
	waitForShellTranscript(t, promptCtx, transcriptMu, transcript, "__ATTACH_PROMPT__")
	stopWaitingForPrompt()
	for _, command := range []struct {
		line   string
		marker string
	}{
		{`printf '__JOB_ENV__%s\n' "$ATTACH_TEST_VALUE"`, "__JOB_ENV__from-job"},
		{`printf '__PWD__'; pwd`, "\n__PWD__"},
		{`while [ ! -f .job-started ]; do sleep 0.05; done; printf '__STARTED__%s\n' "$ATTACH_TEST_VALUE"`, "__STARTED__from-job"},
		{`test -f .job-started && printf '__WS__%s\n' "$ATTACH_TEST_VALUE"`, "__WS__from-job"},
		{`test ! -e .source-sentinel && printf '__CLEAN__%s\n' "$ATTACH_TEST_VALUE"`, "__CLEAN__from-job"},
		{`printf '__READY__%s\n' "$ATTACH_TEST_VALUE"`, "__READY__from-job"},
	} {
		if _, err := master.Write([]byte(command.line + "\r")); err != nil {
			t.Fatalf("write shell command: %v", err)
		}
		waitForShellTranscript(t, ctx, transcriptMu, transcript, command.marker)
	}
	text := shellTranscript(transcriptMu, transcript)
	if !strings.Contains(text, "__JOB_ENV__from-job") ||
		!strings.Contains(text, "__WS__from-job") || !strings.Contains(text, "__CLEAN__from-job") {
		t.Fatalf("attached shell did not inherit job environment and workspace:\n%s", text)
	}
	select {
	case <-session.done:
		t.Fatalf("shell attachment exited before the job finished: %s (%v)", text, session.err)
	case <-time.After(100 * time.Millisecond):
	}

	var workspace string
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r", "\n"), "\n") {
		if strings.HasPrefix(line, "__PWD__") {
			workspace = strings.TrimPrefix(line, "__PWD__")
		}
	}
	if workspace == "" || filepath.Clean(workspace) == filepath.Clean(project) {
		t.Fatalf("attached shell did not enter an isolated workspace: pwd=%q transcript=%s", workspace, text)
	}
	if backend == "oci" {
		if _, err := master.Write([]byte("export ATTACH_SESSION_ONLY=first; printf '__DISCONNECT_READY__\\n'\r")); err != nil {
			t.Fatalf("prepare first shell: %v", err)
		}
		waitForShellTranscript(t, ctx, transcriptMu, transcript, "\n__DISCONNECT_READY__")
		session.stopReading()
		if err := master.Close(); err != nil {
			t.Fatalf("disconnect first shell: %v", err)
		}
		select {
		case <-session.done:
		case <-time.After(5 * time.Second):
			t.Fatal("first shell did not disconnect")
		}
		select {
		case <-runDoneSignal:
			t.Fatal("disconnecting an OCI shell stopped the foreground job")
		default:
		}
		session = startShellIntegrationSession(t, ctx, project, root, cache, attempt.AttemptID)
		master, transcript, transcriptMu = session.master, &session.transcript, &session.mu
		promptCtx, stopWaitingForPrompt := context.WithTimeout(ctx, 5*time.Second)
		waitForShellTranscript(t, promptCtx, transcriptMu, transcript, "__ATTACH_PROMPT__")
		stopWaitingForPrompt()
		if _, err := master.Write([]byte(`printf '__FRESH__%s\n' "${ATTACH_SESSION_ONLY:-fresh}"` + "\r")); err != nil {
			t.Fatalf("check second shell: %v", err)
		}
		waitForShellTranscript(t, ctx, transcriptMu, transcript, "__FRESH__fresh")
	}
	if _, err := master.Write([]byte("touch .nodra-release\r")); err != nil {
		t.Fatalf("release job: %v", err)
	}
	if keep {
		// Once the attempt disappears from discovery the foreground command
		// has finished. Its existing shell can still read the job workspace.
		waitCtx, stopWaiting := context.WithTimeout(ctx, 5*time.Second)
		defer stopWaiting()
		for {
			attempts, err := liveattach.List(waitCtx, attachRoot)
			if err != nil {
				t.Fatal(err)
			}
			if len(attempts) == 0 {
				break
			}
			select {
			case <-waitCtx.Done():
				t.Fatal("finished job still accepts new attachments")
			case <-time.After(20 * time.Millisecond):
			}
		}
		if _, err := master.Write([]byte("test -f .job-started && printf '%s\\n' __STILL_\"${ATTACH_TEST_VALUE}\"\r")); err != nil {
			t.Fatalf("use retained shell: %v", err)
		}
		waitForShellTranscript(t, waitCtx, transcriptMu, transcript, "\n__STILL_from-job")
		if _, err := master.Write([]byte("exit\r")); err != nil {
			t.Fatalf("exit retained shell: %v", err)
		}
	}
	select {
	case <-runDoneSignal:
		if runErr != nil {
			log, _ := os.ReadFile(filepath.Join(root, "run.log"))
			t.Fatalf("run failed: %v\n%s", runErr, log)
		}
	case <-ctx.Done():
		t.Fatalf("run did not finish: %v", ctx.Err())
	}
	select {
	case <-session.done:
		if session.err != nil {
			t.Fatalf("shell failed: %v\n%s", session.err, shellTranscript(transcriptMu, transcript))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("attached shell stayed alive after its job finished")
	}
	if attempts, err := liveattach.List(ctx, attachRoot); err != nil || len(attempts) != 0 {
		t.Fatalf("live attempts remained after run completion: %#v, %v", attempts, err)
	}
	if backend == "shell" {
		if _, err := os.Stat(workspace); !os.IsNotExist(err) {
			t.Fatalf("isolated workspace was not cleaned after the job: %q, %v", workspace, err)
		}
	}
	select {
	case <-session.readerDone:
	case <-time.After(time.Second):
		t.Fatal("PTY reader did not stop after attachment cleanup")
	}
}

type shellIntegrationSession struct {
	master     *os.File
	mu         sync.Mutex
	transcript bytes.Buffer
	done       chan struct{}
	readerDone chan struct{}
	stopReader chan struct{}
	stopOnce   sync.Once
	err        error
}

func (session *shellIntegrationSession) stopReading() {
	session.stopOnce.Do(func() { close(session.stopReader) })
	<-session.readerDone
}

func startShellIntegrationSession(t *testing.T, ctx context.Context, project, root, cache, attemptID string) *shellIntegrationSession {
	t.Helper()
	return startTerminalIntegrationSession(t, ctx, project, root, cache, "shell", attemptID)
}

func startTerminalIntegrationSession(t *testing.T, ctx context.Context, project, root, cache string, args ...string) *shellIntegrationSession {
	t.Helper()
	master, slave := shellIntegrationPTY(t)
	shell := shellIntegrationCommand(ctx, project, root, cache, args...)
	shell.Stdin, shell.Stdout, shell.Stderr = slave, slave, slave
	shell.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := shell.Start(); err != nil {
		master.Close()
		slave.Close()
		t.Fatalf("start shell attachment: %v", err)
	}
	_ = slave.Close()
	session := &shellIntegrationSession{
		master: master, done: make(chan struct{}), readerDone: make(chan struct{}), stopReader: make(chan struct{}),
	}
	go func() {
		session.err = shell.Wait()
		close(session.done)
	}()
	go func() {
		defer close(session.readerDone)
		buffer := make([]byte, 4096)
		for {
			select {
			case <-session.stopReader:
				return
			default:
			}
			fd := []unix.PollFd{{Fd: int32(master.Fd()), Events: unix.POLLIN}}
			n, err := unix.Poll(fd, 25)
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if err != nil || n > 0 && fd[0].Revents&(unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) != 0 {
				return
			}
			if n == 0 {
				continue
			}
			n, err = master.Read(buffer)
			if n > 0 {
				_, _ = (&lockedBuffer{mu: &session.mu, buffer: &session.transcript}).Write(buffer[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		session.stopReading()
		select {
		case <-session.done:
		default:
			_ = master.Close()
			_ = shell.Process.Kill()
			select {
			case <-session.done:
			case <-time.After(2 * time.Second):
				t.Errorf("shell helper did not stop")
			}
		}
		_ = master.Close()
	})
	return session
}

type lockedBuffer struct {
	mu     *sync.Mutex
	buffer *bytes.Buffer
}

func (buffer *lockedBuffer) Write(data []byte) (int, error) {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	return buffer.buffer.Write(data)
}

func shellTranscript(mu *sync.Mutex, buffer *bytes.Buffer) string {
	mu.Lock()
	defer mu.Unlock()
	return buffer.String()
}

func waitForShellTranscript(t *testing.T, ctx context.Context, mu *sync.Mutex, buffer *bytes.Buffer, marker string) {
	t.Helper()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if strings.Contains(shellTranscript(mu, buffer), marker) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %q in attached shell transcript:\n%s", marker, shellTranscript(mu, buffer))
		case <-ticker.C:
		}
	}
}

func waitForShellIntegrationAttempt(t *testing.T, ctx context.Context, root string, runDone <-chan struct{}, logPath string) liveattach.Attempt {
	t.Helper()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		attempts, err := liveattach.List(ctx, root)
		if err != nil {
			t.Fatalf("list live attempts: %v", err)
		}
		for _, attempt := range attempts {
			if attempt.Identity.JobID == "job" {
				return attempt
			}
		}
		select {
		case <-runDone:
			log, _ := os.ReadFile(logPath)
			t.Fatalf("run finished before registering a live attempt:\n%s", log)
		case <-ctx.Done():
			log, _ := os.ReadFile(logPath)
			t.Fatalf("timed out waiting for a running job: %v\n%s", ctx.Err(), log)
		case <-ticker.C:
		}
	}
}

func shellIntegrationPTY(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("PTY unavailable: %v", err)
	}
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		master.Close()
		t.Skipf("unlock PTY: %v", err)
	}
	number, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		master.Close()
		t.Fatalf("get PTY number: %v", err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR, 0)
	if err != nil {
		master.Close()
		t.Fatalf("open PTY slave: %v", err)
	}
	if err := unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: 80, Row: 24}); err != nil {
		master.Close()
		slave.Close()
		t.Fatalf("set PTY size: %v", err)
	}
	return master, slave
}

func shellIntegrationCommand(ctx context.Context, project, root, cache string, args ...string) *exec.Cmd {
	arguments := append([]string{"-test.run=^TestShellIntegrationCLIHelper$", "--"}, args...)
	command := exec.CommandContext(ctx, os.Args[0], arguments...)
	command.Dir = project
	command.Env = shellIntegrationEnv(root, project, cache)
	return command
}

func shellIntegrationEnv(root, project, cache string) []string {
	allowed := map[string]bool{
		"PATH": true, "HOME": true, "DOCKER_HOST": true, "DOCKER_CONTEXT": true, "DOCKER_CONFIG": true,
		"DOCKER_CERT_PATH": true, "DOCKER_TLS_VERIFY": true,
		"XDG_RUNTIME_DIR": true, "XDG_CONFIG_HOME": true, "XDG_DATA_HOME": true,
	}
	var environment []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if allowed[name] {
			environment = append(environment, entry)
		}
	}
	return append(environment,
		"XDG_CACHE_HOME="+cache,
		"XDG_STATE_HOME="+filepath.Join(root, "xdg-state"),
		"NODRA_SHELL_INTEGRATION_HELPER=1",
		"NODRA_SHELL_INTEGRATION_PROJECT="+project,
		"NODRA_SHELL_INTEGRATION_ROOT="+root,
	)
}

func TestFailureShellAutomaticallyOpensInFailedWorkspace(t *testing.T) {
	runFailureShellIntegration(t, "")
}

func TestOCIFailureShellRuntime(t *testing.T) {
	runFailureShellIntegration(t, requiredOCIRuntime(t))
}

func runFailureShellIntegration(t *testing.T, runtimePath string) {
	t.Helper()
	root, err := os.MkdirTemp("", "nod-failure-shell-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	project := filepath.Join(root, "project")
	cache := filepath.Join(root, "cache")
	for _, path := range []string{project, cache} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	runnerArgs := []string{"--runners="}
	testTimeout := 15 * time.Second
	workflow := "job:\n"
	if runtimePath != "" {
		writeOCITestRunners(t, project, runtimePath)
		workflow += fmt.Sprintf("  image: %s\n  tags: [oci]\n", ociTestJobImage)
		runnerArgs = []string{"--runners", "runners.yaml", "--offline"}
		testTimeout = 30 * time.Second
	}
	workflow += "  variables:\n    PS1: '__FAILURE_PROMPT__ '\n    FAILURE_ENV: from-job\n" +
		"  script: 'printf failed-workspace > marker; exit 17'\n"
	if err := os.WriteFile(filepath.Join(project, ".gitlab-ci.yml"), []byte(workflow), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	args := []string{
		"run", "--frontend", "gitlab", "--file", ".gitlab-ci.yml",
		"--storage-root", filepath.Join(root, "state"), "--no-git-context",
		"--shell-on-failure", "--failure-shell-wait", "10s",
	}
	session := startTerminalIntegrationSession(t, ctx, project, root, cache, append(args, runnerArgs...)...)
	waitForShellTranscript(t, ctx, &session.mu, &session.transcript, "__FAILURE_PROMPT__")
	if _, err := session.master.Write([]byte("printf 'debug-%s-%s\\n' \"$FAILURE_ENV\" \"$(cat marker)\"; exit\n")); err != nil {
		t.Fatal(err)
	}
	waitForShellTranscript(t, ctx, &session.mu, &session.transcript, "debug-from-job-failed-workspace")
	select {
	case <-session.done:
		var exitErr *exec.ExitError
		if !errors.As(session.err, &exitErr) || exitErr.ExitCode() != 1 ||
			!strings.Contains(shellTranscript(&session.mu, &session.transcript), "exit 17") {
			t.Fatalf("run did not preserve original failure: %v\n%s", session.err, shellTranscript(&session.mu, &session.transcript))
		}
	case <-ctx.Done():
		t.Fatal("failed attempt did not resume after shell exit")
	}
}
