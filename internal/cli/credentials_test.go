package cli

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/pkg/secret"
)

func TestUnifiedGitLabCredentialMapping(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(user, []byte("version: 1\ncredentials:\n  gitlab.example:8443:\n    gitlab: {env: SHARED_TOKEN}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	source := "include:\n  project: group/config\n  ref: " + strings.Repeat("a", 40) + "\n  file: ci.yml\n"
	workflow := "job:\n  script: cat payload.txt\n  needs: [{project: group/build, ref: main, job: produce, artifacts: true}]\n"
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	file, err := writer.Create("payload.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write([]byte("mapped-artifact-ok")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	var sourceToken, artifactToken string
	artifactHost := "gitlab.example:8443"
	var requests int
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = utilityRoundTripper(func(request *http.Request) (*http.Response, error) {
		host, token := artifactHost, artifactToken
		body := workflow
		switch {
		case strings.HasSuffix(request.URL.Path, "/repository/files/ci.yml/raw"):
			host, token = "gitlab.example:8443", sourceToken
		case strings.HasSuffix(request.URL.Path, "/jobs"):
			body = `[{"id":1,"name":"produce","ref":"main","status":"success","artifacts":[{"file_type":"archive"}]}]`
		case strings.HasSuffix(request.URL.Path, "/jobs/1/artifacts"):
			body = archive.String()
		default:
			return nil, fmt.Errorf("unexpected API route")
		}
		if request.URL.Host != host || request.Header.Get("PRIVATE-TOKEN") != token {
			return nil, fmt.Errorf("unexpected credential host or token")
		}
		requests++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: request}, nil
	})
	var invocations int
	invoke := func(command string, flags ...string) (int, string) {
		invocations++
		var output, stderr bytes.Buffer
		args := append([]string{command, "--frontend", "gitlab", "--gitlab-url", "https://gitlab.example:8443", "--artifact-source", "gitlab",
			"--storage-root", filepath.Join(dir, fmt.Sprintf("state-%d", invocations)), "--format", "json"}, flags...)
		code := Execute(t.Context(), args, Options{
			Dir: dir, UserConfig: user, Stdout: &output, Stderr: &stderr,
			LookupEnv: func(name string) (string, bool) {
				switch name {
				case "SHARED_TOKEN":
					return "mapped-private-token", true
				case "OVERRIDE_TOKEN":
					return "explicit-private-token", true
				case "PATH":
					return os.LookupEnv(name)
				}
				return "", false
			},
		})
		text := output.String() + stderr.String()
		if strings.Contains(text, "mapped-private-token") || strings.Contains(text, "explicit-private-token") {
			t.Fatal("credential appeared in CLI output")
		}
		return code, text
	}
	sourceToken, artifactToken = "mapped-private-token", "mapped-private-token"
	if code, text := invoke("plan"); code != 0 || requests != 1 {
		t.Fatalf("mapped planning failed: code=%d requests=%d %s", code, requests, text)
	}
	requests = 0
	if code, text := invoke("run"); code != 0 || requests != 3 || !strings.Contains(text, "mapped-artifact-ok") {
		t.Fatalf("mapped download failed: code=%d requests=%d %s", code, requests, text)
	}
	sourceToken, artifactToken = "explicit-private-token", "explicit-private-token"
	requests = 0
	if code, text := invoke("run", "--gitlab-token-env", "OVERRIDE_TOKEN", "--artifact-token-env", "OVERRIDE_TOKEN",
		"--artifact-url", "https://gitlab.example:8443"); code != 0 || requests != 3 {
		t.Fatalf("explicit overrides failed: code=%d requests=%d %s", code, requests, text)
	}
	sourceToken = "mapped-private-token"
	requests = 0
	if code, text := invoke("run", "--artifact-token-env", "OVERRIDE_TOKEN"); code != 0 || requests != 3 {
		t.Fatalf("artifact token did not follow the GitLab instance: code=%d requests=%d %s", code, requests, text)
	}
}

func TestGitLabSourceUsesKeyringCredential(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "config.yaml")
	workflow := "include:\n  project: group/config\n  ref: " + strings.Repeat("a", 40) + "\n  file: ci.yml\n"
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(workflow), 0600); err != nil {
		t.Fatal(err)
	}
	if code, output, stderr := configInvocation(t, dir, user, nil, "config", "credential", "set", "gitlab.example", "--gitlab-ref", "default/gitlab-api"); code != 0 {
		t.Fatalf("set credential: code=%d %s %s", code, output, stderr)
	}
	store := newFakeSecretStore()
	token, err := secret.NewValue([]byte("keyring-api-token"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Set(t.Context(), secret.Ref{Scope: "default", Name: "gitlab-api"}, token); err != nil {
		t.Fatal(err)
	}
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	requests := 0
	http.DefaultTransport = utilityRoundTripper(func(request *http.Request) (*http.Response, error) {
		requests++
		if request.URL.Host != "gitlab.example" || request.Header.Get("PRIVATE-TOKEN") != "keyring-api-token" {
			t.Fatal("incorrect source credential or host")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Request: request,
			Body: io.NopCloser(strings.NewReader("job: {script: echo ok}\n"))}, nil
	})
	var output bytes.Buffer
	code := Execute(t.Context(), []string{"validate", "--frontend", "gitlab", "--gitlab-url", "https://gitlab.example",
		"--storage-root", filepath.Join(dir, "state"), "--format", "json"}, Options{
		Dir: dir, UserConfig: user, Stdout: &output, SecretStore: store,
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	if code != 0 || requests != 1 || store.resolveN == 0 || strings.Contains(output.String(), "keyring-api-token") {
		t.Fatalf("keyring source: code=%d requests=%d lookups=%d %s", code, requests, store.resolveN, &output)
	}
}

func TestRegistryMappingUsesExplicitPurposeAndKeyring(t *testing.T) {
	store := newFakeSecretStore()
	token, err := secret.NewValue([]byte("keyring-password"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Set(t.Context(), secret.Ref{Scope: "default", Name: "registry"}, token); err != nil {
		t.Fatal(err)
	}
	app := &application{options: Options{
		SecretStore: store,
		LookupEnv:   func(name string) (string, bool) { return "registry-user", name == "REGISTRY_USER" },
	}}
	s := settings.Settings{Credentials: map[string]settings.HostCredentials{
		"gitlab.example": {GitLab: &settings.CredentialSource{Ref: "default/registry"}},
		"registry.example:5000": {Registry: &settings.RegistryCredential{
			Username: settings.CredentialSource{Env: "REGISTRY_USER"},
			Password: settings.CredentialSource{Ref: "default/registry"},
		}},
	}}
	provider := app.registryPullCredentials(s)
	for _, host := range []string{"gitlab.example", "other.example", "registry.example", "child.registry.example:5000"} {
		if _, found, err := provider(t.Context(), host); found || err != nil {
			t.Fatalf("unexpected registry credential match for %s: %v", host, err)
		}
	}
	if store.resolveN != 0 {
		t.Fatal("unmatched registry read the keyring")
	}
	credential, found, err := provider(t.Context(), "registry.example:5000")
	if err != nil || !found || string(credential.Username.Reveal()) != "registry-user" || string(credential.Password.Reveal()) != "keyring-password" {
		t.Fatalf("mapped registry credential failed: found=%v err=%v", found, err)
	}
	if store.resolveN != 1 {
		t.Fatalf("keyring reads = %d", store.resolveN)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := provider(ctx, "registry.example:5000"); err != context.Canceled {
		t.Fatalf("canceled credential lookup = %v", err)
	}
}
