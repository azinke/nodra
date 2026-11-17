package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLISourceTrustAndCredentialFlags(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".gitlab-ci.yml")
	if err := os.WriteFile(path, []byte("job: {script: echo safe}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name  string
		flags []string
		want  string
	}{
		{"insecure endpoint", []string{"--gitlab-url", "http://gitlab.example"}, "HTTPS"},
		{"token needs trust", []string{"--gitlab-token-env", "SOURCE_TOKEN"}, "explicitly trusted"},
		{"missing token", []string{"--source-host", "gitlab.com", "--gitlab-token-env", "ABSENT"}, "unset or empty"},
		{"invalid token name", []string{"--gitlab-token-env", "BAD-NAME"}, "variable name"},
		{"invalid host", []string{"--source-host", "https://gitlab.com"}, "exact host"},
		{"unpinned templates", []string{"--gitlab-template-ref", "main"}, "pinned"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			args := append([]string{"validate", "--frontend", "gitlab", "--file", path, "--format", "json", "--storage-root", filepath.Join(dir, "state")}, test.flags...)
			code := Execute(context.Background(), args, Options{
				Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr,
				LookupEnv: func(name string) (string, bool) { return "private-token-value", name == "SOURCE_TOKEN" },
			})
			if code != 2 || !strings.Contains(stdout.String(), test.want) || strings.Contains(stdout.String()+stderr.String(), "private-token-value") {
				t.Fatalf("code=%d stdout=%s stderr=%s", code, &stdout, &stderr)
			}
		})
	}
}

func TestCLIConfiguredGitLabEndpointDoesNotGrantSourceTrust(t *testing.T) {
	_, execute := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": "include:\n  project: group/project\n  file: ci.yml\n  ref: main\n",
	})
	code, output, stderr := execute("validate", "--gitlab-url", "https://gitlab.example")
	if code != 2 || !bytes.Contains(output, []byte("not explicitly trusted")) {
		t.Fatalf("code=%d output=%s stderr=%s", code, output, stderr)
	}
	code, output, stderr = execute("validate", "--gitlab-url", "https://gitlab.example", "--source-host", "gitlab.example", "--offline")
	if code != 3 || !bytes.Contains(output, []byte("cache miss")) {
		t.Fatalf("offline: code=%d output=%s stderr=%s", code, output, stderr)
	}
}

func TestCLISourceTokenIsNotInheritedByJobs(t *testing.T) {
	dir, _ := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": "job:\n  script: 'test \"${SOURCE_TOKEN-unset}\" = unset && echo isolated-token'\n",
	})
	var stdout, stderr bytes.Buffer
	code := Execute(context.Background(), []string{
		"run", "--frontend", "gitlab", "--file", ".gitlab-ci.yml", "--format", "json",
		"--storage-root", filepath.Join(dir, "state"), "--source-host", "gitlab.com", "--gitlab-token-env", "SOURCE_TOKEN",
	}, Options{
		Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &stdout, Stderr: &stderr,
		LookupEnv: func(name string) (string, bool) {
			switch name {
			case "SOURCE_TOKEN":
				return "private-token-value", true
			case "PATH":
				return os.Getenv(name), true
			}
			return "", false
		},
	})
	if code != 0 || !strings.Contains(stderr.String(), "isolated-token") || strings.Contains(stdout.String()+stderr.String(), "private-token-value") {
		t.Fatalf("code=%d stdout=%s stderr=%s", code, &stdout, &stderr)
	}
}
