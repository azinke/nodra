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

	"github.com/azinke/nodra/pkg/engine"
)

func TestRuntimeProcessHelper(t *testing.T) {
	if os.Getenv("NOD_RUNTIME_HELPER") != "1" {
		return
	}
	fmt.Fprintf(os.Stdout, "mode=%s;flag=%s;empty=%s;token=%s;unrelated=%s",
		os.Getenv("MODE"), os.Getenv("FLAG"), os.Getenv("EMPTY"), os.Getenv("TOKEN"), os.Getenv("UNRELATED"))
	os.Exit(0)
}

func TestRuntimeBindingsHeadlessAndNoPlanningCredentialReads(t *testing.T) {
	dir := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	source, err := json.Marshal(map[string]any{
		"version": 1,
		"jobs": []any{map[string]any{
			"id": "build",
			"command": map[string]any{
				"path": executable,
				"args": []string{"-test.run=^TestRuntimeProcessHelper$"},
				"env":  map[string]string{"NOD_RUNTIME_HELPER": "1", "GORACE": "atexit_sleep_ms=0", "MODE": "workflow"},
			},
			"secrets": map[string]string{"token": "TOKEN"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "nod.workflow.json"), source, 0600); err != nil {
		t.Fatal(err)
	}
	user := filepath.Join(dir, "user.yaml")
	if err := os.WriteFile(user, []byte("version: 1\nenvironment:\n  MODE: user\n  FLAG: user\nsecret_provider: env\nsecret_env:\n  default/token: CI_TOKEN\n"), 0600); err != nil {
		t.Fatal(err)
	}
	reads := 0
	for _, operation := range []string{"validate", "plan", "run"} {
		var stdout, stderr bytes.Buffer
		code := Execute(context.Background(), []string{operation, "--storage-root", filepath.Join(dir, "state"), "--secret-grant", "build/token=default/token", "--env", "FLAG=cli", "--env", "EMPTY=", "--format", "json"}, Options{
			Dir: dir, UserConfig: user, Stdout: &stdout, Stderr: &stderr,
			LookupEnv: func(name string) (string, bool) {
				if name == "CI_TOKEN" {
					reads++
					return "private-credential", true
				}
				if name == "UNRELATED" {
					return "must-not-inherit", true
				}
				return "", false
			},
		})
		if code != 0 {
			t.Fatalf("%s: %d %s %s", operation, code, stdout.String(), stderr.String())
		}
		document(t, stdout.String(), code)
		if strings.Contains(stdout.String()+stderr.String(), "private-credential") {
			t.Fatal("unredacted secret")
		}
		if operation != "run" && reads != 0 {
			t.Fatal("planning/validation read secret")
		}
		if operation == "run" {
			if reads != 1 || !strings.Contains(stderr.String(), "mode=workflow;flag=cli;empty=;token=[REDACTED];unrelated=") ||
				strings.Contains(stderr.String(), "must-not-inherit") {
				t.Fatalf("runtime bindings or inheritance failed: reads=%d %q", reads, stderr.String())
			}
			var result struct {
				Data engine.RunResult `json:"data"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			var replay bytes.Buffer
			code := Execute(context.Background(), []string{
				"log", "show", result.Data.Jobs[0].Attempts[0].ID[:8], "--storage-root", filepath.Join(dir, "state"),
			}, Options{Dir: dir, UserConfig: user, Stdout: &replay, Stderr: &replay,
				LookupEnv: func(string) (string, bool) { return "", false },
			})
			if code != 0 || !strings.Contains(replay.String(), "[REDACTED]") || strings.Contains(replay.String(), "private-credential") {
				t.Fatalf("persisted log was not redacted: %d %q", code, replay.String())
			}
		}
	}
}

func TestRuntimeSecretMissingAndUnapproved(t *testing.T) {
	source := fmt.Sprintf(`{"version":1,"jobs":[{"id":"x","command":%s,"secrets":{"token":"TOKEN"}}]}`, testCommand(t, "success"))
	for _, test := range []struct {
		args []string
		code int
	}{
		{[]string{"run", "--secret-provider", "env"}, 2},
		{[]string{"run", "--secret-provider", "env", "--secret-env", "default/token=MISSING", "--secret-grant", "x/token=default/token"}, 2},
		{[]string{"plan", "--secret-provider", "env", "--secret-grant", "x/token=default/token", "--secret-grant", "x/token=other/token"}, 2},
		{[]string{"run", "--env", "BAD-NAME=value"}, 2},
	} {
		code, out, stderr := invocation(t, source, append(test.args, "--format", "json")...)
		if code != test.code {
			t.Fatalf("%v: %d %s %s", test.args, code, out, stderr)
		}

		document(t, out, code)
	}
}

func TestDefaultKeyringRemainsClosedWithoutCredentialResolution(t *testing.T) {
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nodra-nonexistent-session-bus")
	private := fmt.Sprintf(`{"version":1,"jobs":[{"id":"x","command":%s,"secrets":{"token":"TOKEN"}}]}`, testCommand(t, "success"))
	for _, operation := range []string{"validate", "plan"} {
		code, out, stderr := invocation(t, private, operation, "--secret-grant", "x/token=default/token", "--format", "json")
		if code != 0 {
			t.Fatalf("%s opened keyring during inspection: %d %s %s", operation, code, out, stderr)
		}
	}
	code, out, stderr := invocation(t, testSource(t, "success"), "run", "--format", "json")
	if code != 0 {
		t.Fatalf("no-secret run opened keyring: %d %s %s", code, out, stderr)
	}
}
