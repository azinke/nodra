package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
)

func TestDirectChildSecretGrantsAndRedactedLogs(t *testing.T) {
	for _, job := range []string{"private", "*"} {
		t.Run(job, func(t *testing.T) {
			testDirectChildSecretGrantsAndRedactedLogs(t, job)
		})
	}
}

func testDirectChildSecretGrantsAndRedactedLogs(t *testing.T, job string) {
	t.Helper()
	dir := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	private := map[string]any{
		"id": "private",
		"command": map[string]any{
			"path": executable, "args": []string{"-test.run=^TestRuntimeProcessHelper$"},
			"env": map[string]string{"NOD_RUNTIME_HELPER": "1", "GORACE": "atexit_sleep_ms=0"},
		},
		"secrets": map[string]string{"token": "TOKEN"},
	}
	source, err := json.Marshal(map[string]any{
		"version": 1,
		"jobs": []any{private, map[string]any{
			"id": "bridge", "trigger": map[string]any{
				"strategy": "mirror", "workflow": map[string]any{"version": 1, "jobs": []any{private}},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "nod.workflow.json"), source, 0600); err != nil {
		t.Fatal(err)
	}
	reads := 0
	execute := func(operation string, child bool) (int, []byte, string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		args := []string{operation, "--format", "json", "--storage-root", filepath.Join(dir, "state"),
			"--secret-provider", "env", "--secret-env", "default/token=CI_TOKEN", "--secret-grant", job + "/token=default/token"}
		if child {
			args = append(args, "--child-secret-grant", "bridge/"+job+"/token=default/token")
		}
		code := Execute(context.Background(), args, Options{
			Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr,
			LookupEnv: func(name string) (string, bool) {
				if name == "CI_TOKEN" {
					reads++
					return "private-child-credential", true
				}
				return "", false
			},
		})
		return code, append([]byte(nil), stdout.Bytes()...), stderr.String()
	}
	code, output, stderr := execute("run", false)
	if code != 2 || reads != 0 || !bytes.Contains(output, []byte("plan.secret.unapproved")) {
		t.Fatalf("root-only grant reached child: code=%d reads=%d output=%s stderr=%s", code, reads, output, stderr)
	}
	for _, operation := range []string{"validate", "plan", "graph", "run"} {
		code, output, stderr = execute(operation, true)
		if code != 0 || strings.Contains(string(output)+stderr, "private-child-credential") {
			t.Fatalf("%s: code=%d output=%s stderr=%s", operation, code, output, stderr)
		}
		if operation != "run" && reads != 0 {
			t.Fatal("inspection resolved a child credential")
		}
	}
	if reads != 2 || strings.Count(stderr, "token=[REDACTED]") != 2 {
		t.Fatalf("child credential reads=%d stderr=%s", reads, stderr)
	}
	var result struct {
		Data engine.RunResult `json:"data"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Data.Children) != 1 || len(result.Data.Children[0].Jobs) != 1 || len(result.Data.Children[0].Jobs[0].Attempts) != 1 {
		t.Fatalf("missing child result: %s", output)
	}
	var replay bytes.Buffer
	childLog := result.Data.Children[0].Jobs[0].Attempts[0].ID
	code = Execute(context.Background(), []string{"log", "show", childLog, "--storage-root", filepath.Join(dir, "state")}, Options{
		Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &replay, Stderr: &replay,
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	if code != 0 || !strings.Contains(replay.String(), "token=[REDACTED]") || strings.Contains(replay.String(), "private-child-credential") {
		t.Fatalf("child log not redacted: code=%d output=%s", code, &replay)
	}
}

func TestChildSecretGrantsRejectMalformedAndDuplicatePaths(t *testing.T) {
	for _, entries := range [][]string{
		{"bridge/private/token"},
		{"bridge/private/token="},
		{"bridge/private/token=default"},
		{"bridge/private/token=default/token/extra"},
		{"bridge/private=default/token"},
		{"/private/token=default/token"},
		{"bridge//token=default/token"},
		{"bridge/private/=default/token"},
		{"bridge/private/token/extra=default/token"},
		{"bad trigger/private/token=default/token"},
		{"bridge/private/token=default/token", "bridge/private/token=other/token"},
	} {
		t.Run(strings.Join(entries, ","), func(t *testing.T) {
			args := []string{"plan", "--format", "json"}
			for _, entry := range entries {
				args = append(args, "--child-secret-grant", entry)
			}
			code, output, stderr := invocation(t, testSource(t, "success"), args...)
			if code != 2 || !strings.Contains(output, "child") {
				t.Fatalf("code=%d output=%s stderr=%s", code, output, stderr)
			}
		})
	}
}
