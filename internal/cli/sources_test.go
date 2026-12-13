package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCLIGitLabSourceFileLimit(t *testing.T) {
	_, execute := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": "include: shared.yml\n",
		"shared.yml":     "job: {script: echo ok}\n",
		".nod.yaml":      "version: 1\ngitlab:\n  max_source_files: 1\n",
	})
	code, output, stderr := execute("validate", "--frontend", "gitlab")
	if code != 2 || !strings.Contains(string(output)+stderr, "exceeds 1 source files") {
		t.Fatalf("configured limit: code=%d output=%s stderr=%s", code, output, stderr)
	}
	code, output, stderr = execute("validate", "--frontend", "gitlab", "--gitlab-max-source-files", "2")
	if code != 0 {
		t.Fatalf("flag override: code=%d output=%s stderr=%s", code, output, stderr)
	}
	code, output, stderr = execute("validate", "--frontend", "gitlab", "--gitlab-max-source-files", "0")
	if code != 2 || !strings.Contains(string(output)+stderr, "positive integer") {
		t.Fatalf("invalid flag: code=%d output=%s stderr=%s", code, output, stderr)
	}
}

func TestCLIGitLabExtendsDepthLimit(t *testing.T) {
	_, execute := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": ".base: {script: echo ok}\n.parent: {extends: .base}\njob: {extends: .parent}\n",
		".nod.yaml":      "version: 1\ngitlab:\n  max_extends_depth: 1\n",
	})
	code, output, stderr := execute("validate", "--frontend", "gitlab")
	if code != 2 || !strings.Contains(string(output)+stderr, "exceeds extends depth 1") {
		t.Fatalf("configured limit: code=%d output=%s stderr=%s", code, output, stderr)
	}
	code, output, stderr = execute("validate", "--frontend", "gitlab", "--gitlab-max-extends-depth", "2")
	if code != 0 {
		t.Fatalf("flag override: code=%d output=%s stderr=%s", code, output, stderr)
	}
	code, output, stderr = execute("validate", "--frontend", "gitlab", "--gitlab-max-extends-depth", "0")
	if code != 2 || !strings.Contains(string(output)+stderr, "positive integer") {
		t.Fatalf("invalid flag: code=%d output=%s stderr=%s", code, output, stderr)
	}
}

func TestCLIComponentServerVariablesAndCredentials(t *testing.T) {
	for _, test := range []struct {
		name, component, host string
		flags                 []string
	}{
		{"host", "$CI_SERVER_HOST", "gitlab.example", nil},
		{"fqdn with port", "$CI_SERVER_FQDN", "gitlab.example:8443", []string{"--gitlab-url", "https://gitlab.example:8443"}},
		{"explicit variable", "$CI_SERVER_HOST", "other.example", []string{"--env", "CI_SERVER_HOST=other.example"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir, _ := capabilityFixture(t, map[string]string{
				".gitlab-ci.yml": "include:\n  component: " + test.component + "/group/project/build@" + strings.Repeat("a", 40) + "\n",
			})
			user := filepath.Join(dir, "user.yaml")
			config := fmt.Sprintf("version: 1\ngitlab:\n  url: https://gitlab.example\ncredentials:\n  %s:\n    gitlab: {env: SOURCE_TOKEN}\n", test.host)
			if err := os.WriteFile(user, []byte(config), 0600); err != nil {
				t.Fatal(err)
			}
			previous := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = previous })
			requests := 0
			http.DefaultTransport = utilityRoundTripper(func(request *http.Request) (*http.Response, error) {
				requests++
				if request.URL.Host != test.host || request.Header.Get("PRIVATE-TOKEN") != "token-value" {
					t.Fatalf("unexpected component request to %s or token", request.URL.Host)
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Request: request,
					Body: io.NopCloser(strings.NewReader("job: {script: echo ok}\n"))}, nil
			})
			var output bytes.Buffer
			args := append([]string{"validate", "--frontend", "gitlab", "--no-git-context", "--storage-root", filepath.Join(dir, "state"), "--format", "json"}, test.flags...)
			code := Execute(t.Context(), args, Options{Dir: dir, UserConfig: user, Stdout: &output,
				LookupEnv: func(name string) (string, bool) { return "token-value", name == "SOURCE_TOKEN" }})
			if code != 0 || requests == 0 || strings.Contains(output.String(), "token-value") {
				t.Fatalf("code=%d requests=%d output=%s", code, requests, &output)
			}
		})
	}
}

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

func TestCLIHomeGitLabInstanceIsTrustedAndOtherHostsAreNot(t *testing.T) {
	dir, execute := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": "include:\n  project: group/project\n  file: ci.yml\n  ref: " + strings.Repeat("a", 40) + "\n",
		"component.yml":  "include:\n  component: other.example/group/project/build@" + strings.Repeat("a", 40) + "\n",
	})
	var hosts []string
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = utilityRoundTripper(func(request *http.Request) (*http.Response, error) {
		hosts = append(hosts, request.URL.Host)
		if request.Header.Get("PRIVATE-TOKEN") != "" {
			t.Fatal("an unmapped host received a credential")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Request: request,
			Body: io.NopCloser(strings.NewReader("job: {script: echo remote}\n"))}, nil
	})
	user := filepath.Join(dir, "user.yaml")
	if err := os.WriteFile(user, []byte("version: 1\ngitlab:\n  url: https://gitlab.example\n"), 0600); err != nil {
		t.Fatal(err)
	}
	validate := func(args ...string) (int, string) {
		var output bytes.Buffer
		code := Execute(t.Context(), append([]string{"validate", "--frontend", "gitlab", "--storage-root", filepath.Join(dir, "state"), "--format", "json"}, args...),
			Options{Dir: dir, UserConfig: user, Stdout: &output, LookupEnv: func(string) (string, bool) { return "", false }})
		return code, output.String()
	}
	if code, output := validate(); code != 0 || !slices.Equal(hosts, []string{"gitlab.example"}) {
		t.Fatalf("saved home instance: code=%d hosts=%v output=%s", code, hosts, output)
	}
	hosts = nil
	if code, output := validate("--file", "component.yml"); code != 2 || len(hosts) != 0 || !strings.Contains(output, "not explicitly trusted") {
		t.Fatalf("other instance: code=%d hosts=%v output=%s", code, hosts, output)
	}
	if code, output := validate("--file", "component.yml", "--source-host", "other.example"); code != 0 || !slices.Contains(hosts, "other.example") {
		t.Fatalf("additional host: code=%d hosts=%v output=%s", code, hosts, output)
	}
	hosts = nil
	if code, output, stderr := execute("validate", "--gitlab-url", "https://gitlab.example", "--offline"); code != 0 || len(hosts) != 0 {
		t.Fatalf("offline cache: code=%d hosts=%v output=%s stderr=%s", code, hosts, output, stderr)
	}
}

func TestCLIProjectGitLabInstanceIsTrustedButUnmappedTokensNeedUserConfirmation(t *testing.T) {
	dir, _ := capabilityFixture(t, map[string]string{
		".nod.yaml":      "version: 1\ngitlab:\n  url: https://project.example\n",
		".gitlab-ci.yml": "include:\n  project: group/project\n  file: ci.yml\n  ref: " + strings.Repeat("a", 40) + "\n",
	})
	var tokens []string
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = utilityRoundTripper(func(request *http.Request) (*http.Response, error) {
		if request.URL.Host != "project.example" {
			t.Fatalf("unexpected request host %s", request.URL.Host)
		}
		tokens = append(tokens, request.Header.Get("PRIVATE-TOKEN"))
		return &http.Response{StatusCode: 200, Header: make(http.Header), Request: request,
			Body: io.NopCloser(strings.NewReader("job: {script: echo remote}\n"))}, nil
	})
	user, state := filepath.Join(t.TempDir(), "config.yaml"), ""
	validate := func(userConfig string, args ...string) (int, string) {
		if !slices.Contains(args, "--offline") {
			state = filepath.Join(t.TempDir(), "state")
		}
		if err := os.WriteFile(user, []byte("version: 1\n"+userConfig), 0600); err != nil {
			t.Fatal(err)
		}
		var output bytes.Buffer
		code := Execute(t.Context(), append([]string{"validate", "--frontend", "gitlab", "--storage-root", state, "--format", "json"}, args...), Options{
			Dir: dir, UserConfig: user, Stdout: &output,
			LookupEnv: func(name string) (string, bool) { return "user-token", name == "USER_TOKEN" },
		})
		return code, output.String()
	}
	if code, output := validate(""); code != 0 || !slices.Equal(tokens, []string{""}) {
		t.Fatalf("project instance: code=%d tokens=%v output=%s", code, tokens, output)
	}
	tokens = nil
	if code, output := validate("", "--gitlab-token-env", "USER_TOKEN"); code != 2 || len(tokens) != 0 || !strings.Contains(output, "comes from project configuration") {
		t.Fatalf("unconfirmed token: code=%d tokens=%v output=%s", code, tokens, output)
	}
	if code, output := validate("gitlab:\n  source_hosts: [project.example]\n", "--gitlab-token-env", "USER_TOKEN"); code != 0 || !slices.Equal(tokens, []string{"user-token"}) {
		t.Fatalf("confirmed token: code=%d tokens=%v output=%s", code, tokens, output)
	}
	tokens = nil
	if code, output := validate("gitlab:\n  url: https://project.example\n", "--gitlab-token-env", "USER_TOKEN"); code != 0 || !slices.Equal(tokens, []string{"user-token"}) {
		t.Fatalf("unchanged user instance: code=%d tokens=%v output=%s", code, tokens, output)
	}
	tokens = nil
	// Offline reuses the previous cache and never transmits the token.
	if code, output := validate("", "--gitlab-token-env", "USER_TOKEN", "--offline"); code != 0 || len(tokens) != 0 {
		t.Fatalf("offline must not require confirmation: code=%d tokens=%v output=%s", code, tokens, output)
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

func TestMappedSourceCredentialsGrantTrustAndResolveOnlyOnline(t *testing.T) {
	dir, _ := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": "include:\n  component: other.example/group/project/build@" + strings.Repeat("a", 40) + "\n",
		"local.yml":      "job: {script: echo local}\n",
	})
	user := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(user, []byte("version: 1\ncredentials:\n  other.example:\n    gitlab: {env: MAPPED_TOKEN}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var requests int
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = utilityRoundTripper(func(request *http.Request) (*http.Response, error) {
		requests++
		if request.URL.Host != "other.example" || request.Header.Get("PRIVATE-TOKEN") != "mapped-token" {
			t.Fatalf("unexpected request host %s or credential", request.URL.Host)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Request: request,
			Body: io.NopCloser(strings.NewReader("job: {script: echo remote}\n"))}, nil
	})
	var resolved int
	validate := func(args ...string) (int, string) {
		var output bytes.Buffer
		code := Execute(t.Context(), append([]string{"validate", "--frontend", "gitlab", "--storage-root", filepath.Join(dir, "state"), "--format", "json"}, args...), Options{
			Dir: dir, UserConfig: user, Stdout: &output,
			LookupEnv: func(name string) (string, bool) {
				if name == "MAPPED_TOKEN" {
					resolved++
					return "mapped-token", true
				}
				return "", false
			},
		})
		if strings.Contains(output.String(), "mapped-token") {
			t.Fatal("credential appeared in CLI output")
		}
		return code, output.String()
	}
	if code, output := validate("--offline"); code != 3 || resolved != 0 || requests != 0 || !strings.Contains(output, "cache miss") {
		t.Fatalf("offline: code=%d resolved=%d output=%s", code, resolved, output)
	}
	if code, output := validate("--file", "local.yml"); code != 0 || resolved != 0 {
		t.Fatalf("local validation resolved an unused credential: code=%d %s", code, output)
	}
	if code, output := validate(); code != 0 || resolved == 0 || requests == 0 {
		t.Fatalf("mapped instance: code=%d resolved=%d requests=%d %s", code, resolved, requests, output)
	}
}

func TestLocalGitLabValidationDoesNotCreateSourceCache(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte("job: {script: echo local}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "state")
	var output bytes.Buffer
	code := Execute(t.Context(), []string{"validate", "--frontend", "gitlab", "--storage-root", state, "--format", "json", "--no-git-context"},
		Options{Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &output, LookupEnv: func(string) (string, bool) { return "", false }})
	if code != 0 {
		t.Fatalf("local validation: code=%d output=%s", code, output.String())
	}
	if _, err := os.Stat(filepath.Join(state, "sources")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("local validation created a source cache: %v", err)
	}
}
