package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRunnerPoolCLIHelper(t *testing.T) {
	if os.Getenv("NOD_POOL_TEST_HELPER") != "1" {
		return
	}
	for index, arg := range os.Args {
		if arg == "--" {
			code := Execute(context.Background(), os.Args[index+1:], Options{
				Dir: os.Getenv("NOD_POOL_TEST_PROJECT"), UserConfig: os.Getenv("NOD_POOL_TEST_CONFIG"),
				Stdout: os.Stdout, Stderr: os.Stderr,
			})
			os.Exit(code)
		}
	}
	os.Exit(2)
}

func TestCLIRunnerPoolAcrossProcessesAndRecovery(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("crash recovery verification uses Linux process state")
	}
	root := t.TempDir()
	project := filepath.Join(root, "project")
	state := filepath.Join(root, "state")
	if err := os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"bash", "sleep"} {
		executable, err := exec.LookPath(name)
		if err != nil {
			t.Skipf("requires %s: %v", name, err)
		}
		if err := os.Symlink(executable, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range map[string]string{
		"workflow.yml": `job:
  tags: [shell]
  script:
    - 'printf "%s" "$$" > "$PID_FILE"'
    - ': > "$STARTED"'
    - 'while [ ! -f "$RELEASE" ]; do sleep 0.05; done'
    - ': > "$FINISHED"'
`,
		"runners.yaml": `pools:
  workstation:
    capacity: {cpu: 1, memory: 64MiB}
runners:
  shell:
    executor: shell
    tags: [shell]
    concurrency: 1
    queue_limit: 4
    queue_timeout: 10s
    pool: workstation
    resources: {cpu: 1, memory: 64MiB}
`,
	} {
		if err := os.WriteFile(filepath.Join(project, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	command := func(args ...string) *exec.Cmd {
		t.Helper()
		arguments := append([]string{"-test.run=^TestRunnerPoolCLIHelper$", "--"}, args...)
		cmd := exec.CommandContext(ctx, os.Args[0], arguments...)
		cmd.Dir = project
		cmd.Env = []string{
			"PATH=" + bin, "HOME=" + root, "XDG_STATE_HOME=" + state,
			"NOD_POOL_TEST_HELPER=1", "NOD_POOL_TEST_PROJECT=" + project,
			"NOD_POOL_TEST_CONFIG=" + filepath.Join(root, "config", "config.yaml"),
		}
		return cmd
	}
	type running struct {
		cmd      *exec.Cmd
		done     chan error
		log      string
		started  string
		release  string
		finished string
		pid      string
	}
	start := func(name string) *running {
		t.Helper()
		run := &running{
			log: filepath.Join(root, name+".log"), started: filepath.Join(root, name+".started"),
			release: filepath.Join(root, name+".release"), finished: filepath.Join(root, name+".finished"),
			pid: filepath.Join(root, name+".pid"), done: make(chan error, 1),
		}
		run.cmd = command("run", "--frontend", "gitlab", "--file", "workflow.yml", "--runners", "runners.yaml",
			"--storage-root", filepath.Join(root, name+"-storage"), "--workspace-seed", "empty",
			"--no-git-context", "--format", "json",
			"--env", "PID_FILE="+run.pid, "--env", "STARTED="+run.started,
			"--env", "RELEASE="+run.release, "--env", "FINISHED="+run.finished)
		log, err := os.OpenFile(run.log, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		run.cmd.Stdout, run.cmd.Stderr = log, log
		err = run.cmd.Start()
		closeErr := log.Close()
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			run.done <- run.cmd.Wait()
			close(run.done)
		}()
		t.Cleanup(func() {
			_ = os.WriteFile(run.release, nil, 0o600)
			select {
			case <-run.done:
			case <-time.After(3 * time.Second):
				_ = run.cmd.Process.Kill()
				<-run.done
			}
			if data, err := os.ReadFile(run.pid); err == nil {
				if err := waitRunnerTestProcess(strings.TrimSpace(string(data)), 3*time.Second); err != nil {
					t.Errorf("clean up runner test process: %v", err)
				}
			}
		})
		if closeErr != nil {
			t.Fatal(closeErr)
		}
		return run
	}
	waitFile := func(path string) {
		t.Helper()
		for {
			if _, err := os.Stat(path); err == nil {
				return
			} else if !os.IsNotExist(err) {
				t.Fatal(err)
			}
			select {
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %s", path)
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	finish := func(run *running) {
		t.Helper()
		if err := os.WriteFile(run.release, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-run.done:
			if err != nil {
				log, _ := os.ReadFile(run.log)
				t.Fatalf("run failed: %v\n%s", err, log)
			}
		case <-ctx.Done():
			t.Fatal("run did not finish")
		}
	}
	leases := func() []struct {
		ID string `json:"id"`
	} {
		t.Helper()
		output, err := command("runners", "leases", "--format", "json").CombinedOutput()
		if err != nil {
			t.Fatalf("list runner leases: %v\n%s", err, output)
		}
		var result struct {
			Data struct {
				Leases []struct {
					ID string `json:"id"`
				} `json:"leases"`
			} `json:"data"`
		}
		if err := json.Unmarshal(output, &result); err != nil {
			t.Fatalf("decode leases: %v\n%s", err, output)
		}
		return result.Data.Leases
	}
	recoverLease := func(id string, confirm bool) error {
		t.Helper()
		args := []string{"runners", "recover", id, "--format", "json"}
		if confirm {
			args = append(args, "--confirm-stopped")
		}
		output, err := command(args...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%w: %s", err, output)
		}
		return nil
	}

	first := start("first")
	waitFile(first.started)
	active := leases()
	if len(active) != 1 || active[0].ID == "" {
		t.Fatalf("expected one active lease, got %#v", active)
	}
	if err := recoverLease(active[0].ID, true); err == nil {
		t.Fatal("recovered an active job's lease")
	}
	second := start("second")
	select {
	case err := <-second.done:
		log, _ := os.ReadFile(second.log)
		t.Fatalf("contending run exited early: %v\n%s", err, log)
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := os.Stat(second.started); !os.IsNotExist(err) {
		t.Fatalf("second job started before the first released capacity: %v", err)
	}
	finish(first)
	waitFile(second.started)
	finish(second)
	if got := leases(); len(got) != 0 {
		t.Fatalf("released leases remain: %#v", got)
	}

	crashed := start("crashed")
	waitFile(crashed.started)
	if err := crashed.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-crashed.done
	if err := os.WriteFile(crashed.release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFile(crashed.finished)
	pid, err := os.ReadFile(crashed.pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := waitRunnerTestProcess(strings.TrimSpace(string(pid)), 3*time.Second); err != nil {
		t.Fatal(err)
	}
	retained := leases()
	if len(retained) != 1 || retained[0].ID == "" {
		t.Fatalf("crashed job did not retain its lease: %#v", retained)
	}
	if err := recoverLease(retained[0].ID, false); err == nil {
		t.Fatal("recovery succeeded without explicit confirmation")
	}
	blocked := start("blocked")
	select {
	case err := <-blocked.done:
		log, _ := os.ReadFile(blocked.log)
		t.Fatalf("run blocked by retained lease exited early: %v\n%s", err, log)
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := os.Stat(blocked.started); !os.IsNotExist(err) {
		t.Fatalf("job started against retained lease: %v", err)
	}
	if err := recoverLease(retained[0].ID, true); err != nil {
		t.Fatalf("recover retained lease: %v", err)
	}
	waitFile(blocked.started)
	finish(blocked)
	if got := leases(); len(got) != 0 {
		t.Fatalf("recovered leases remain: %#v", got)
	}

	fakeRuntime := filepath.Join(root, "runtime")
	runtimeTrace := filepath.Join(root, "runtime.log")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\nif [ \"$1\" = rm ]; then echo cleanup-failed >&2; exit 1; fi\nexit 0\n", runtimeTrace)
	if err := os.WriteFile(fakeRuntime, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	containerRunner := fmt.Sprintf(`pools:
  workstation:
    capacity: {cpu: 1, memory: 64MiB}
runners:
  container:
    executor: oci
    tags: [container]
    concurrency: 1
    pool: workstation
    resources: {cpu: 1, memory: 64MiB}
    limits: {cpu: 1, memory: 64MiB}
    oci: {runtime: %q}
`, fakeRuntime)
	containerWorkflow := `{"version":1,"jobs":[{"id":"job","tags":["container"],"command":{"path":"sh","image":"alpine"}}]}`
	for name, content := range map[string]string{"workflow.json": containerWorkflow, "runners.yaml": containerRunner} {
		if err := os.WriteFile(filepath.Join(project, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	containerStorage := filepath.Join(root, "container-storage")
	output, err := command("run", "--frontend", "json", "--file", "workflow.json", "--runners", "runners.yaml",
		"--storage-root", containerStorage, "--workspace-seed", "empty", "--no-git-context", "--format", "json").CombinedOutput()
	if err == nil || !strings.Contains(string(output), "retained") {
		t.Fatalf("unconfirmed OCI cleanup was not reported: %v\n%s", err, output)
	}
	retained = leases()
	if len(retained) != 1 {
		t.Fatalf("failed OCI cleanup did not retain capacity: %#v", retained)
	}
	output, err = command("workspace", "prune", "--storage-root", containerStorage, "--format", "json").CombinedOutput()
	if err != nil {
		t.Fatalf("prune stopped OCI workspace: %v\n%s", err, output)
	}
	var pruned struct {
		Data struct {
			Runs []string `json:"removed_runs"`
		} `json:"data"`
	}
	if err := json.Unmarshal(output, &pruned); err != nil || len(pruned.Data.Runs) != 1 {
		t.Fatalf("workspace was not pruned: %v\n%s", err, output)
	}
	trace, err := os.ReadFile(runtimeTrace)
	if err != nil || !strings.Contains(string(trace), "ps --all --quiet") {
		t.Fatalf("recorded runtime was not used for pruning: %v\n%s", err, trace)
	}
	if err := recoverLease(retained[0].ID, true); err != nil {
		t.Fatalf("recover cleaned OCI lease: %v", err)
	}
	if got := leases(); len(got) != 0 {
		t.Fatalf("quarantined lease remains after recovery: %#v", got)
	}

	if err := os.Symlink(fakeRuntime, filepath.Join(bin, "podman")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "workflow.yml"), []byte("job:\n  image: alpine\n  script: echo done\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	legacyStorage := filepath.Join(root, "legacy-storage")
	output, err = command("run", "--frontend", "gitlab", "--file", "workflow.yml", "--runners", "",
		"--storage-root", legacyStorage, "--workspace-seed", "empty", "--no-git-context", "--format", "json",
		"--env", "DOCKER_HOST=unix:///different-daemon").CombinedOutput()
	if err == nil {
		t.Fatalf("fake cleanup unexpectedly succeeded: %s", output)
	}
	before, err := os.ReadFile(runtimeTrace)
	if err != nil {
		t.Fatal(err)
	}
	output, err = command("workspace", "prune", "--storage-root", legacyStorage, "--format", "json").CombinedOutput()
	if err == nil || !strings.Contains(string(output), "--confirm-stopped") {
		t.Fatalf("prune did not reject unknown runtime context: %v\n%s", err, output)
	}
	output, err = command("workspace", "prune", "--storage-root", legacyStorage, "--format", "json", "--confirm-stopped").CombinedOutput()
	if err != nil {
		t.Fatalf("confirmed prune failed: %v\n%s", err, output)
	}
	if err := json.Unmarshal(output, &pruned); err != nil || len(pruned.Data.Runs) != 1 {
		t.Fatalf("confirmed workspace was not pruned: %v\n%s", err, output)
	}
	after, err := os.ReadFile(runtimeTrace)
	if err != nil || string(after) != string(before) {
		t.Fatalf("prune invoked an unknown daemon context: %v\n%s", err, after)
	}
}

func waitRunnerTestProcess(pid string, timeout time.Duration) error {
	if _, err := strconv.Atoi(pid); err != nil {
		return fmt.Errorf("invalid test process ID %q: %w", pid, err)
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(filepath.Join("/proc", pid, "stat"))
		if os.IsNotExist(err) || err == nil && strings.Contains(string(data), ") Z ") {
			return nil
		}
		if err != nil {
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("test process %s did not stop", pid)
}
