package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIArtifactSourceIsIndependentOfWorkflowFrontend(t *testing.T) {
	dir, _ := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": "job:\n  script: echo ok\n  needs: [{project: group/build, ref: main, job: produce, artifacts: true}]\n",
		"remote.yml":     "include: [{remote: 'https://gitlab.invalid/config.yml'}]\njob:\n  script: echo ok\n",
		"workflow.json":  `{"version":1,"jobs":[{"id":"job","command":{"path":"echo"},"artifacts":{"projects":[{"project":"group/build","ref":"main","job":"produce"}]}}]}`,
	})
	configured := []string{"--artifact-source", "gitlab", "--artifact-url", "https://gitlab.invalid", "--artifact-token-env", "SOURCE_TOKEN"}
	for _, test := range []struct {
		name  string
		file  string
		flags []string
		code  int
		want  string
	}{
		{"disabled", ".gitlab-ci.yml", nil, 2, "project artifacts require a configured restorer"},
		{"unauthenticated", ".gitlab-ci.yml", []string{"--artifact-source", "gitlab"}, 2, "requires --artifact-token-env"},
		{"offline", ".gitlab-ci.yml", append([]string{"--offline"}, configured...), 2, "offline mode"},
		{"configured", ".gitlab-ci.yml", configured, 0, "group/build"},
		{"neutral JSON", "workflow.json", configured, 0, "group/build"},
		{"artifact trust is distinct", "remote.yml", configured, 2, "not explicitly trusted"},
		{"redirect host requires source", ".gitlab-ci.yml", []string{"--artifact-host", "gitlab.invalid"}, 2, "require --artifact-source"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output, stderr bytes.Buffer
			frontend := "gitlab"
			if test.file == "workflow.json" {
				frontend = "json"
			}
			args := append([]string{"plan", "--frontend", frontend, "--file", test.file, "--storage-root", filepath.Join(dir, "state"), "--format", "json"}, test.flags...)
			code := Execute(t.Context(), args, Options{
				Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &output, Stderr: &stderr,
				LookupEnv: func(name string) (string, bool) {
					if name == "SOURCE_TOKEN" {
						return "secret-test-token", true
					}
					if name == "PATH" {
						return os.Getenv(name), true
					}
					return "", false
				},
			})
			if code != test.code || !bytes.Contains(output.Bytes(), []byte(test.want)) || bytes.Contains(output.Bytes(), []byte("secret-test-token")) || bytes.Contains(stderr.Bytes(), []byte("secret-test-token")) {
				t.Fatalf("code=%d output=%s stderr=%s", code, &output, &stderr)
			}
		})
	}
}

func TestCLIPersistentArtifactCredentials(t *testing.T) {
	dir, userDir, state := t.TempDir(), t.TempDir(), t.TempDir()
	user := filepath.Join(userDir, "config.yaml")
	for file, project := range map[string]string{"remote.json": "group/build", "invalid.json": "42", "local.json": ""} {
		artifacts := ""
		if project != "" {
			artifacts = `,"artifacts":{"projects":[{"project":"` + project + `","ref":"main","job":"produce"}]}`
		}
		data := `{"version":1,"jobs":[{"id":"job","command":` + testCommand(t, "success") + artifacts + `}]}`
		if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	store := newFakeSecretStore()
	const token = "private-test-value"
	var reads int
	invoke := func(args ...string) (int, string) {
		var output, stderr bytes.Buffer
		code := Execute(t.Context(), append(args, "--storage-root", state, "--format", "json"), Options{
			Dir: dir, UserConfig: user, SecretStore: store, Stdout: &output, Stderr: &stderr,
			Stdin: strings.NewReader(token),
			LookupEnv: func(name string) (string, bool) {
				if name == "OVERRIDE_TOKEN" {
					reads++
					return token, true
				}
				if name == "PATH" {
					return os.LookupEnv(name)
				}
				return "", false
			},
		})
		if strings.Contains(output.String(), token) || strings.Contains(stderr.String(), token) {
			t.Fatal("artifact token appeared in command output")
		}
		return code, output.String()
	}
	check := func(wantCode int, want string, args ...string) {
		t.Helper()
		code, output := invoke(args...)
		if code != wantCode || !strings.Contains(output, want) {
			t.Fatalf("%v exit=%d: %s", args, code, output)
		}
	}
	check(0, "SOURCE_TOKEN", "config", "set", "artifact_token_env", "SOURCE_TOKEN")
	check(0, "gitlab", "config", "set", "artifact_source", "gitlab")
	check(0, "gitlab.invalid", "config", "set", "artifact_url", "https://gitlab.invalid")
	check(0, "cdn.invalid", "config", "set", "artifact_hosts", `["cdn.invalid"]`)
	check(0, "artifact_token_env", "config", "list", "--show-origin")
	check(0, "group/build", "plan", "--file", "remote.json")
	check(0, "success", "run", "--offline", "--file", "local.json")
	check(2, "require a configured restorer", "plan", "--file", "remote.json", "--artifact-source", "none")
	check(0, "artifact_token_env", "config", "remove", "artifact_token_env")
	check(0, "artifact-token", "secret", "set", "artifact-token", "--stdin", "--yes")
	check(0, "default/artifact-token", "config", "set", "artifact_token_ref", "default/artifact-token")
	check(0, "group/build", "plan", "--file", "remote.json")
	if store.resolveN != 0 || reads != 0 {
		t.Fatal("credential was read before artifact restoration")
	}
	// The adapter rejects this opaque JSON project ID locally, after resolving
	// the credential and before sending an HTTP request.
	check(1, "requires a full project path", "run", "--file", "invalid.json")
	check(1, "requires a full project path", "run", "--file", "invalid.json", "--artifact-token-env", "OVERRIDE_TOKEN")
	if store.resolveN != 1 || reads != 1 {
		t.Fatalf("credential lookups = keyring %d and environment %d", store.resolveN, reads)
	}
	contents, err := os.ReadFile(user)
	if err != nil || bytes.Contains(contents, []byte(token)) {
		t.Fatalf("unexpected credential in user settings or read error: %v", err)
	}
}

func TestMappedArtifactCredentialIsResolvedOnlyForRestoration(t *testing.T) {
	dir, _ := capabilityFixture(t, map[string]string{
		"workflow.json": `{"version":1,"jobs":[{"id":"job","command":{"path":"echo"},"artifacts":{"projects":[{"project":"group/build","ref":"main","job":"produce"}]}}]}`,
	})
	user := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(user, []byte("version: 1\nartifact_source: gitlab\nartifact_url: https://gitlab.example\ncredentials:\n  gitlab.example:\n    gitlab: {env: MAPPED_TOKEN}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"plan", "run"} {
		var output bytes.Buffer
		reads := 0
		code := Execute(t.Context(), []string{command, "--file", "workflow.json", "--format", "json", "--storage-root", filepath.Join(dir, "state")}, Options{
			Dir: dir, UserConfig: user, Stdout: &output,
			LookupEnv: func(name string) (string, bool) {
				if name == "MAPPED_TOKEN" {
					reads++
				}
				if name == "PATH" {
					return os.LookupEnv(name)
				}
				return "", false
			},
		})
		if command == "plan" && (code != 0 || reads != 0) {
			t.Fatalf("planning resolved mapped credentials: code=%d reads=%d %s", code, reads, &output)
		}
		if command == "run" && (code == 0 || reads != 1 || !strings.Contains(output.String(), "unset or empty")) {
			t.Fatalf("restoration did not report missing mapped credentials: code=%d reads=%d %s", code, reads, &output)
		}
	}
}

func TestProjectGitLabInstanceNeedsUserConfirmationForArtifactToken(t *testing.T) {
	dir, _ := capabilityFixture(t, map[string]string{
		".nod.yaml":     "version: 1\ngitlab:\n  url: https://project.example\n",
		"workflow.json": `{"version":1,"jobs":[{"id":"job","command":{"path":"echo"}}]}`,
	})
	user := filepath.Join(t.TempDir(), "config.yaml")
	for _, test := range []struct {
		config string
		code   int
	}{
		{"", 2},
		{"gitlab:\n  source_hosts: [project.example]\n", 0},
	} {
		if err := os.WriteFile(user, []byte("version: 1\nartifact_source: gitlab\nartifact_token_env: ARTIFACT_TOKEN\n"+test.config), 0600); err != nil {
			t.Fatal(err)
		}
		var output bytes.Buffer
		code := Execute(t.Context(), []string{"plan", "--file", "workflow.json", "--format", "json", "--storage-root", filepath.Join(dir, "state")}, Options{
			Dir: dir, UserConfig: user, Stdout: &output, LookupEnv: func(string) (string, bool) { return "", false },
		})
		if code != test.code || test.code != 0 && !strings.Contains(output.String(), "comes from project configuration") {
			t.Fatalf("config %q: code=%d %s", test.config, code, &output)
		}
	}
}
