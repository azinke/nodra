package cli

import (
	"archive/zip"
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type remoteProjectTestTransport func(*http.Request) (*http.Response, error)

func (transport remoteProjectTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestCLIRemoteStatusAndPinnedProjectCheckout(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("requires a POSIX shell")
	}
	dir, _ := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": `stages: [verify, deploy]
default:
  before_script: [echo inherited]
status:
  stage: verify
  needs: {pipeline: upstream/status}
child:
  stage: deploy
  trigger:
    project: upstream/child
    branch: releases/current
    strategy: mirror
`,
	})
	const commit = "4444444444444444444444444444444444444444"
	var payload bytes.Buffer
	writer := zip.NewWriter(&payload)
	for path, contents := range map[string]string{
		"child-repository/ci/child.yml": "child-job:\n  script: ['test \"$CI_COMMIT_SHA\" = " + commit + "', 'test \"$CI_COMMIT_BRANCH\" = releases/current', 'test \"$CI_PIPELINE_SOURCE\" = pipeline', 'grep from-commit payload']\n",
		"child-repository/payload":      "from-commit\n",
	} {
		entry, err := writer.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write([]byte(contents)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	var requests []string
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = remoteProjectTestTransport(func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodGet || request.URL.Host != "gitlab.example" || request.Header.Get("PRIVATE-TOKEN") != "test-source-token" {
			return nil, fmt.Errorf("unexpected method, host or credentials for %s", request.URL.Path)
		}
		path := request.URL.EscapedPath()
		requests = append(requests, path)
		r := httptest.NewRecorder()
		switch path {
		case "/api/v4/projects/upstream%2Fchild":
			_, _ = fmt.Fprint(r, `{"default_branch":"main","ci_config_path":"ci/child.yml"}`)
		case "/api/v4/projects/upstream%2Fchild/repository/branches/releases%2Fcurrent":
			_, _ = fmt.Fprintf(r, `{"name":"releases/current","commit":{"id":%q}}`, commit)
		case "/api/v4/projects/upstream%2Fchild/repository/archive.zip":
			if query := request.URL.Query(); query.Get("sha") != commit || query.Get("include_lfs_blobs") != "false" {
				return nil, fmt.Errorf("unpinned archive query = %v", query)
			}
			_, _ = r.Write(payload.Bytes())
		case "/api/v4/projects/upstream%2Fstatus":
			_, _ = fmt.Fprint(r, `{"default_branch":"main"}`)
		case "/api/v4/projects/upstream%2Fstatus/pipelines":
			if request.URL.Query().Get("ref") != "main" {
				return nil, fmt.Errorf("pipeline status was not read for main")
			}
			_, _ = fmt.Fprint(r, `[{"id":92,"ref":"main","status":"success"}]`)
		default:
			return nil, fmt.Errorf("unexpected request to %s", request.URL)
		}
		response := r.Result()
		response.Request = request
		return response, nil
	})
	invoke := func(extra ...string) (code int, combined string) {
		var output, stderr bytes.Buffer
		args := append([]string{"run", "--frontend", "gitlab", "--file", ".gitlab-ci.yml",
			"--storage-root", filepath.Join(dir, "state"), "--format", "json",
			"--artifact-source", "gitlab", "--artifact-url", "https://gitlab.example",
			"--artifact-token-env", "SOURCE_TOKEN"}, extra...)
		code = Execute(t.Context(), args, Options{
			Dir: dir, UserConfig: filepath.Join(dir, "user.yaml"), Stdout: &output, Stderr: &stderr,
			LookupEnv: func(name string) (string, bool) {
				if name == "XDG_STATE_HOME" {
					return filepath.Join(dir, "user-state"), true
				}
				if name == "SOURCE_TOKEN" {
					return "test-source-token", true
				}
				if name == "PATH" {
					return os.LookupEnv(name)
				}
				return "", false
			},
		})
		return code, output.String() + "\n" + stderr.String()
	}
	if code, result := invoke("--remote-project", "upstream/unrelated"); code != 2 || len(requests) != 0 || !strings.Contains(result, "explicit authorization") {
		t.Fatalf("untrusted run code = %d, requests = %v, output = %s", code, requests, result)
	}
	if code, result := invoke("--remote-project", "upstream/child"); code != 0 || len(requests) != 5 ||
		!strings.Contains(result, "child-job") || strings.Contains(result, "test-source-token") {
		t.Fatalf("authorized run code = %d, requests = %v, output = %s", code, requests, result)
	}
}
