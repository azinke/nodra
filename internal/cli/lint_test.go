package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGitLabLintSelectsOnlyGitLabWorkflowBeforeUpload(t *testing.T) {
	const (
		native      = `{"version":1,"jobs":[{"id":"local","command":{"path":"not-executed"}}]}`
		gitLabYML   = "test: {script: echo yml}\n"
		gitLabYAML  = "test: {script: echo yaml}\n"
		gitLabOther = `{"test":{"script":"echo alternate"}}`
	)
	for _, test := range []struct {
		name         string
		config       string
		userConfig   string
		env          map[string]string
		files        map[string]string
		nativeLoop   bool
		flagFrontend string
		flagFile     string
		editRoot     string
		wantUpload   string
		wantError    string
	}{
		{
			name:       "mixed checkout uses yml first",
			files:      map[string]string{".gitlab-ci.yml": gitLabYML, ".gitlab-ci.yaml": gitLabYAML},
			wantUpload: gitLabYML,
		},
		{
			name:       "implicit file uses yaml when yml is absent",
			files:      map[string]string{".gitlab-ci.yaml": gitLabYAML},
			wantUpload: gitLabYAML,
		},
		{
			name:         "explicit GitLab frontend overrides configured native frontend",
			config:       "frontend: json\n",
			files:        map[string]string{".gitlab-ci.yml": gitLabYML},
			flagFrontend: "gitlab",
			wantUpload:   gitLabYML,
		},
		{
			name:      "configured native frontend is honored",
			config:    "frontend: json\n",
			files:     map[string]string{".gitlab-ci.yml": gitLabYML},
			wantError: "use nod validate or select --frontend gitlab",
		},
		{
			name:         "explicit native frontend is rejected even with explicit file",
			flagFrontend: "json",
			flagFile:     "nod.workflow.json",
			wantError:    "use nod validate or select --frontend gitlab",
		},
		{
			name:       "implicit discovery skips the native workflow path",
			files:      map[string]string{".gitlab-ci.yml": gitLabYML},
			nativeLoop: true,
			wantUpload: gitLabYML,
		},
		{
			name:      "configured native workflow is rejected",
			config:    "file: nod.workflow.json\n",
			files:     map[string]string{".gitlab-ci.yml": gitLabYML},
			wantError: "use --file to select a GitLab CI workflow",
		},
		{
			name:         "frontend flag cannot reclassify a configured native path for upload",
			config:       "frontend: json\nfile: nod.workflow.json\n",
			files:        map[string]string{".gitlab-ci.yml": gitLabYML},
			flagFrontend: "gitlab",
			wantError:    "use --file to select a GitLab CI workflow",
		},
		{
			name:      "frontend environment override cannot reclassify a configured native path",
			config:    "frontend: json\nfile: nod.workflow.json\n",
			env:       map[string]string{"NOD_FRONTEND": "gitlab"},
			wantError: "use --file to select a GitLab CI workflow",
		},
		{
			name:         "configured GitLab workflow is honored with a redundant frontend flag",
			config:       "frontend: gitlab\nfile: alternate.json\n",
			files:        map[string]string{"alternate.json": gitLabOther},
			flagFrontend: "gitlab",
			wantUpload:   gitLabOther,
		},
		{
			name:         "explicit frontend and file override native selection",
			config:       "frontend: json\nfile: nod.workflow.json\n",
			files:        map[string]string{"alternate.json": gitLabOther},
			flagFrontend: "gitlab",
			flagFile:     "alternate.json",
			wantUpload:   gitLabOther,
		},
		{
			name:       "saved lint project and source trust are applied",
			userConfig: "commands:\n  lint:\n    project: group/project\n    source-host: [gitlab.example]\n",
			files:      map[string]string{".gitlab-ci.yml": gitLabYML},
			wantUpload: gitLabYML,
		},
		{
			name:       "local validation reads the same root even if it changes during upload",
			files:      map[string]string{".gitlab-ci.yml": gitLabYML},
			wantUpload: gitLabYML,
			editRoot:   "different: {script: echo changed}\n",
		},
		{
			name:      "no GitLab workflow is rejected",
			wantError: "no .gitlab-ci.yml or .gitlab-ci.yaml found",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name, content string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if test.nativeLoop {
				if err := os.Symlink("nod.workflow.json", filepath.Join(dir, "nod.workflow.json")); err != nil {
					t.Skipf("cannot create symlink fixture: %v", err)
				}
			} else {
				write("nod.workflow.json", native)
			}
			if test.config != "" {
				write(".nod.yaml", "version: 1\n"+test.config)
			}
			if test.userConfig != "" {
				write("user.yaml", "version: 1\n"+test.userConfig)
			}
			for name, content := range test.files {
				write(name, content)
			}
			calls := 0
			previous := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = previous })
			http.DefaultTransport = utilityRoundTripper(func(request *http.Request) (*http.Response, error) {
				calls++
				if test.wantUpload == "" || request.Method != http.MethodPost || request.URL.Host != "gitlab.example" {
					t.Fatalf("unexpected request: %s %s", request.Method, request.URL)
				}
				var body struct {
					Content string `json:"content"`
				}
				if err := json.NewDecoder(request.Body).Decode(&body); err != nil || body.Content != test.wantUpload {
					t.Fatalf("uploaded %q, want %q: %v", body.Content, test.wantUpload, err)
				}
				if test.editRoot != "" {
					write(".gitlab-ci.yml", test.editRoot)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"valid":true,"jobs":[{"name":"test"}],"errors":[],"warnings":[]}`)),
					Request:    request,
				}, nil
			})
			args := []string{"lint", "--gitlab-url", "https://gitlab.example",
				"--storage-root", filepath.Join(dir, "state"), "--format=json", "--no-git-context"}
			if test.userConfig == "" {
				args = append(args, "--project", "group/project", "--source-host", "gitlab.example")
			}
			if test.flagFrontend != "" {
				args = append(args, "--frontend", test.flagFrontend)
			}
			if test.flagFile != "" {
				args = append(args, "--file", test.flagFile)
			}
			code, output, stderr := configInvocation(t, dir, filepath.Join(dir, "user.yaml"), test.env, args...)
			if test.wantError != "" {
				if code != 2 || calls != 0 || !strings.Contains(output, test.wantError) {
					t.Fatalf("code=%d calls=%d stdout=%s stderr=%s", code, calls, output, stderr)
				}
			} else if code != 0 || calls != 1 || !strings.Contains(output, `"matching":true`) {
				t.Fatalf("code=%d calls=%d stdout=%s stderr=%s", code, calls, output, stderr)
			}
		})
	}
}

func TestLintRejectsWorkflowOutsideWorkspaceBeforeUpload(t *testing.T) {
	dir := t.TempDir()
	external := filepath.Join(t.TempDir(), ".gitlab-ci.yml")
	if err := os.WriteFile(external, []byte("test: {script: echo safe}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, filepath.Join(dir, ".gitlab-ci.yml")); err != nil {
		t.Skipf("cannot create symlink fixture: %v", err)
	}
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = utilityRoundTripper(func(request *http.Request) (*http.Response, error) {
		t.Fatalf("unexpected request: %s %s", request.Method, request.URL)
		return nil, nil
	})
	for _, file := range [][]string{nil, {"--file", external}} {
		args := append([]string{"lint", "--project", "group/project", "--source-host", "gitlab.com", "--format=json", "--no-git-context"}, file...)
		code, output, stderr := configInvocation(t, dir, filepath.Join(dir, "user.yaml"), nil, args...)
		if code != 2 || stderr != "" || !strings.Contains(output, "escapes the workspace") {
			t.Fatalf("code=%d stdout=%s stderr=%s", code, output, stderr)
		}
	}
}

type utilityRoundTripper func(*http.Request) (*http.Response, error)

func (f utilityRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestGitLabLintRejectsImplicitTrustAndOfflineBeforeNetwork(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte("job: {script: echo safe}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		flags []string
		want  string
	}{
		{nil, "explicitly trusted"},
		{[]string{"--offline"}, "offline"},
		{[]string{"--gitlab-url", "http://example.invalid"}, "HTTPS"},
	} {
		args := append([]string{"lint", "--project", "group/project", "--file", ".gitlab-ci.yml", "--format", "json"}, test.flags...)
		code, output, stderr := configInvocation(t, dir, filepath.Join(dir, "user.yaml"), nil, args...)
		if code != 2 || !strings.Contains(output, test.want) {
			t.Fatalf("code=%d output=%s stderr=%s", code, output, stderr)
		}
	}
}

func TestGitLabLintComparesSelectionAndPreservesServerResultOnLocalFailure(t *testing.T) {
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = utilityRoundTripper(func(request *http.Request) (*http.Response, error) {
		if request.Method != "POST" || request.URL.Host != "gitlab.example" {
			t.Fatalf("unexpected request: %s %s", request.Method, request.URL)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"valid":true,"jobs":[{"name":"test"}],"errors":[],"warnings":[]}`)), Request: request}, nil
	})
	for _, test := range []struct {
		workflow string
		code     int
		want     string
	}{
		{"test: {script: echo safe}\n", 0, `"matching":true`},
		{"other: {script: echo safe}\n", 2, `"only_server":["test"]`},
		{"bad: [\n", 2, `"local_valid":false`},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, ".gitlab-ci.yml"), []byte(test.workflow), 0600); err != nil {
			t.Fatal(err)
		}
		code, output, stderr := configInvocation(t, dir, filepath.Join(dir, "user.yaml"), nil, "lint", "--project", "group/project", "--file", ".gitlab-ci.yml", "--gitlab-url", "https://gitlab.example", "--source-host", "gitlab.example", "--storage-root", filepath.Join(dir, "state"), "--format", "json", "--no-git-context")
		if code != test.code || !strings.Contains(output, test.want) || !strings.Contains(output, `"server":{"valid":true`) {
			t.Fatalf("code=%d output=%s stderr=%s", code, output, stderr)
		}
	}
}
