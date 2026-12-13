package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/secret"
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

func TestGitLabExternalSecretsUseGrantedLocalValues(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file-backed secrets require private directory permissions")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("requires a POSIX shell")
	}
	dir := t.TempDir()
	source := "deploy:\n" +
		"  id_tokens: {VAULT_ID_TOKEN: {aud: 'https://vault.example'}}\n" +
		"  secrets:\n" +
		"    DB_PASSWORD: {vault: production/db/password, token: '$VAULT_ID_TOKEN', file: false}\n" +
		"    TLS_CERT: {vault: production/tls/cert}\n" +
		"  script:\n" +
		"    - 'test \"${VAULT_ID_TOKEN+x}\" != x'\n" +
		"    - 'test -r \"$TLS_CERT\"'\n" +
		"    - 'printf \"env=%s file=\" \"$DB_PASSWORD\"; cat \"$TLS_CERT\"'\n" +
		"other:\n  script: echo should-not-run\n  secrets:\n    OTHER: {vault: other/secret}\n"
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	store := newFakeSecretStore()
	for name, raw := range map[string]string{"password": "private-password", "certificate": "private-certificate"} {
		value, err := secret.NewValue([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		store.values[secret.Ref{Scope: "default", Name: name}] = value
	}
	user := filepath.Join(dir, "user.yaml")
	invoke := func(args ...string) (int, string, string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := Execute(context.Background(), args, Options{
			Dir: dir, UserConfig: user, SecretStore: store, Stdout: &stdout, Stderr: &stderr,
			LookupEnv: func(name string) (string, bool) {
				if name == "PATH" {
					return os.LookupEnv(name)
				}
				return "", false
			},
		})
		return code, stdout.String(), stderr.String()
	}
	base := []string{"--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--no-git-context",
		"--storage-root", filepath.Join(dir, "state"), "--format", "json"}
	code, stdout, stderr := invoke(append([]string{"plan", "deploy"}, base...)...)
	if code == 0 || !strings.Contains(stdout, "plan.secret.unapproved") || store.resolveN != 0 {
		t.Fatalf("ungranted plan: %d %s %s reads=%d", code, stdout, stderr, store.resolveN)
	}
	args := append([]string{"plan", "deploy"}, base...)
	args = append(args, "--secret-grant", "deploy/DB_PASSWORD=default/password", "--secret-grant", "deploy/TLS_CERT=default/certificate")
	code, stdout, stderr = invoke(args...)
	if code != 0 || store.resolveN != 0 {
		t.Fatalf("flagged plan: %d %s %s reads=%d", code, stdout, stderr, store.resolveN)
	}
	for _, mapping := range [][2]string{
		{"secret_grants.*/DB_PASSWORD", "default/password"},
		{"secret_grants.deploy/TLS_CERT", "default/certificate"},
	} {
		code, stdout, stderr = invoke("config", "set", mapping[0], mapping[1], "--format", "json")
		if code != 0 {
			t.Fatalf("configure mapping: %d %s %s", code, stdout, stderr)
		}
	}
	code, stdout, stderr = invoke(append([]string{"plan", "deploy"}, base...)...)
	if code != 0 || store.resolveN != 0 || !strings.Contains(stdout, "gitlab.id_tokens.ignored") ||
		!strings.Contains(stdout, "gitlab.secrets.local") {
		t.Fatalf("plan: %d %s %s reads=%d", code, stdout, stderr, store.resolveN)
	}
	code, stdout, stderr = invoke(append([]string{"run", "deploy"}, base...)...)
	if code != 0 || store.resolveN != 2 || !strings.Contains(stderr, "env=[REDACTED] file=[REDACTED]") ||
		strings.Contains(stdout+stderr, "private-password") || strings.Contains(stdout+stderr, "private-certificate") {
		t.Fatalf("run: %d %s %s reads=%d", code, stdout, stderr, store.resolveN)
	}
}

func TestGitLabConfiguredGrantsAutomaticallyInjectJobVariables(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell and file-backed secrets")
	}
	dir := t.TempDir()
	source := `automatic:
  script: 'test "$CI_JOB_TOKEN" = shared-secret'
override:
  script: 'test "$CI_JOB_TOKEN" = specific-secret'
existing:
  variables: {CI_JOB_TOKEN: existing-value}
  script: 'test "$CI_JOB_TOKEN" = existing-value'
declared:
  secrets:
    CUSTOM: {nodra: CI_JOB_TOKEN}
  script: 'test "$(cat "$CUSTOM")" = shared-secret && test "${CI_JOB_TOKEN+x}" != x'
`
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	user := filepath.Join(dir, "user.yaml")
	config := "version: 1\nsecret_grants:\n  '*/CI_JOB_TOKEN': default/shared\n  override/CI_JOB_TOKEN: default/specific\n"
	if err := os.WriteFile(user, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	store := newFakeSecretStore()
	for name, raw := range map[string]string{"shared": "shared-secret", "specific": "specific-secret"} {
		value, err := secret.NewValue([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		store.values[secret.Ref{Scope: "default", Name: name}] = value
	}
	var stdout, stderr bytes.Buffer
	code := Execute(context.Background(), []string{
		"run", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--no-git-context",
		"--storage-root", filepath.Join(dir, "state"), "--format", "json",
	}, Options{Dir: dir, UserConfig: user, SecretStore: store, Stdout: &stdout, Stderr: &stderr,
		LookupEnv: func(name string) (string, bool) {
			if name == "PATH" {
				return os.LookupEnv(name)
			}
			return "", false
		},
	})
	if code != 0 || store.resolveN != 3 || strings.Contains(stdout.String()+stderr.String(), "shared-secret") ||
		strings.Contains(stdout.String()+stderr.String(), "specific-secret") {
		t.Fatalf("run=%d reads=%d stdout=%s stderr=%s", code, store.resolveN, stdout.String(), stderr.String())
	}
}

func TestGitLabIgnoredIDTokenDoesNotBlockJob(t *testing.T) {
	_, execute := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": "job:\n  id_tokens: {AUTH: {aud: 'https://example.test'}}\n  script: 'test \"${AUTH+x}\" != x && echo token-absent'\n",
	})
	code, stdout, stderr := execute("run", "--no-git-context")
	if code != 0 || !strings.Contains(string(stdout), "gitlab.id_tokens.ignored") || !strings.Contains(stderr, "token-absent") {
		t.Fatalf("run: %d %s %s", code, stdout, stderr)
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
