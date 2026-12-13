package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/pages"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
	"github.com/azinke/nodra/pkg/workflow"
)

const pagesJobFixture = `pages:
  script:
    - mkdir -p public
    - printf '%s\n' "$SITE" > public/index.html
    - printf 'ordinary artifact\n' > report.txt
    - echo pages-script-executed
  pages: {path_prefix: review}
  artifacts:
    paths: [report.txt]
`

func assertPagesWarning(t *testing.T, diagnostics []workflow.Diagnostic, want bool) {
	t.Helper()
	count := 0
	for _, item := range diagnostics {
		if item.Code != "plan.pages.disabled" {
			continue
		}
		count++
		message := strings.ToLower(item.Message)
		if item.Severity != workflow.SeverityWarning || item.JobID != "pages" ||
			!strings.Contains(message, "--pages") || !strings.Contains(message, "deploy") ||
			!strings.Contains(message, "without") && !strings.Contains(message, "skip") &&
				!strings.Contains(message, "not") && !strings.Contains(message, "disabled") {
			t.Errorf("Pages diagnostic does not explain skipped deployment: %+v", item)
		}
	}
	wantCount := 0
	if want {
		wantCount = 1
	}
	if count != wantCount {
		t.Errorf("top-level Pages warnings = %d, want %d: %+v", count, wantCount, diagnostics)
	}
}

func TestGitLabPagesJobPublicationFlag(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("artifact workspace capture requires Linux or Windows")
	}
	dir, execute := capabilityFixture(t, map[string]string{".gitlab-ci.yml": pagesJobFixture})
	run := func(content string, deploy bool) engine.RunResult {
		t.Helper()
		args := []string{"run", "--no-git-context", "--env", "SITE=" + content}
		if deploy {
			args = append(args, "--pages")
		}
		code, output, stderr := execute(args...)
		if code != 0 || !strings.Contains(stderr, "pages-script-executed") {
			t.Fatalf("run: code=%d output=%s stderr=%s", code, output, stderr)
		}
		var outcome struct {
			Data        engine.RunResult      `json:"data"`
			Diagnostics []workflow.Diagnostic `json:"diagnostics"`
		}
		if err := json.Unmarshal(output, &outcome); err != nil {
			t.Fatal(err)
		}
		assertPagesWarning(t, outcome.Diagnostics, !deploy)
		result := outcome.Data
		if result.Outcome != engine.OutcomeSuccess || len(result.Jobs) != 1 ||
			result.Jobs[0].JobID != "pages" || result.Jobs[0].Status != engine.StatusSuccess ||
			len(result.Jobs[0].Attempts) != 1 || result.Jobs[0].Attempts[0].ID == "" {
			t.Fatalf("run result: %s", output)
		}
		return result
	}
	list := func() []ui.PagesDeployment {
		t.Helper()
		code, stdout, stderr := logInvocation(t, dir, "pages", "list", "--format", "json")
		if code != 0 || stderr != "" {
			t.Fatalf("list Pages: code=%d stdout=%s stderr=%s", code, stdout, stderr)
		}
		var result struct {
			Data ui.PagesList `json:"data"`
		}
		if err := json.Unmarshal([]byte(stdout), &result); err != nil {
			t.Fatal(err)
		}
		return result.Data.Deployments
	}

	first := run("first", false)
	if deployments := list(); len(deployments) != 0 {
		t.Fatalf("run without --pages created deployments: %+v", deployments)
	}
	published := run("published", true)
	deployments := list()
	if len(deployments) != 1 || deployments[0].ID == "" || deployments[0].RunID != published.ID ||
		deployments[0].Job != "pages" || deployments[0].Publish != "public" ||
		deployments[0].PathPrefix != "review" || deployments[0].Files != 1 {
		t.Fatalf("unexpected Pages deployments: %+v", deployments)
	}
	code, want, stderr := logInvocation(t, dir, "pages", "list", "--workspace", dir, "--format", "json")
	if code != 0 || stderr != "" {
		t.Fatalf("pages list: code=%d stdout=%s stderr=%s", code, want, stderr)
	}
	code, got, stderr := logInvocation(t, dir, "pages", "ls", "--workspace", dir, "--format", "json")
	if code != 0 || stderr != "" || got != want {
		t.Fatalf("pages ls differs from list: code=%d stdout=%s stderr=%s; want %s", code, got, stderr, want)
	}
	if doc := document(t, got, code); doc["command"] != "nod pages list" {
		t.Fatalf("alias changed canonical command reporting: %v", doc)
	}
	later := run("later", false)
	if after := list(); !reflect.DeepEqual(after, deployments) {
		t.Fatalf("run without --pages changed deployment: before=%+v after=%+v", deployments, after)
	}
	for _, test := range []struct {
		result  engine.RunResult
		content string
	}{
		{first, "first"},
		{later, "later"},
	} {
		code, stdout, stderr := logInvocation(t, dir, "artifact", "extract", test.result.Jobs[0].Attempts[0].ID,
			"--output", test.content+"-artifacts", "--format", "json")
		if code != 0 || stderr != "" {
			t.Fatalf("extract artifacts: code=%d stdout=%s stderr=%s", code, stdout, stderr)
		}
		for name, want := range map[string]string{
			"report.txt":        "ordinary artifact\n",
			"public/index.html": test.content + "\n",
		} {
			data, err := os.ReadFile(filepath.Join(dir, test.content+"-artifacts", filepath.FromSlash(name)))
			if err != nil || string(data) != want {
				t.Errorf("artifact %s = %q, %v; want %q", name, data, err, want)
			}
		}
	}
	store, err := storelocal.Open(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	deployment, err := pages.Find(store, storeScope(settings.Settings{Workspace: dir}), deployments[0].ID, store.Now())
	if err != nil {
		t.Fatal(err)
	}
	site, err := pages.Open(context.Background(), store, deployment)
	if err != nil {
		t.Fatal(err)
	}
	data, err := site.Read("index.html")
	if err != nil || string(data) != "published\n" {
		t.Fatalf("deployed site = %q, %v; want published content", data, err)
	}
}

func TestGitLabPagesPlanningWithoutFlag(t *testing.T) {
	_, execute := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": pagesJobFixture,
	})
	for _, test := range []struct {
		operation, want string
	}{
		{"validate", `"valid":true`},
		{"plan", `"id":"pages"`},
		{"graph", `"id":"pages"`},
	} {
		t.Run(test.operation, func(t *testing.T) {
			code, output, stderr := execute(test.operation, "--no-git-context")
			if code != 0 || strings.Contains(stderr, "pages-script-executed") {
				t.Fatalf("%s: code=%d output=%s stderr=%s", test.operation, code, output, stderr)
			}
			var outcome struct {
				Data        json.RawMessage       `json:"data"`
				Diagnostics []workflow.Diagnostic `json:"diagnostics"`
			}
			if err := json.Unmarshal(output, &outcome); err != nil {
				t.Fatal(err)
			}
			assertPagesWarning(t, outcome.Diagnostics, true)
			if !strings.Contains(string(outcome.Data), test.want) {
				t.Fatalf("%s omitted the Pages job: %s", test.operation, output)
			}
		})
	}
}

func TestGitLabPagesRunWithoutSiteWarnsOnce(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("artifact workspace capture requires Linux or Windows")
	}
	dir, _ := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": `pages:
  script:
    - echo pages-script-executed
    - printf 'ordinary artifact\n' > report.txt
  artifacts:
    paths: [report.txt]
`,
	})
	code, stdout, stderr := logInvocation(t, dir, "run", "--frontend", "gitlab", "--file", ".gitlab-ci.yml",
		"--no-git-context", "--env", "PATH="+os.Getenv("PATH"))
	if code != 0 || !strings.Contains(stderr, "pages-script-executed") ||
		!strings.Contains(stderr, "pages / plan.pages.disabled: 1") ||
		strings.Contains(stderr, "[plan.pages.disabled]") {
		t.Fatalf("run without a site: code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
}

func TestGitLabPagesDeploymentWarningAppearsOnce(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("artifact workspace capture requires Linux or Windows")
	}
	dir, _ := capabilityFixture(t, map[string]string{
		".gitlab-ci.yml": `deploy-pages:
  script:
    - printf 'ordinary artifact\n' > report.txt
  pages: true
  artifacts:
    paths: [report.txt]
`,
	})
	code, stdout, stderr := logInvocation(t, dir, "run", "--frontend", "gitlab", "--file", ".gitlab-ci.yml",
		"--no-git-context", "--pages", "--env", "PATH="+os.Getenv("PATH"))
	if code != 1 || !strings.Contains(stdout, "deploy-pages") ||
		!strings.Contains(stderr, "deploy-pages / run.warning: 1") ||
		strings.Contains(stdout, "! warning: deploy Pages:") ||
		strings.Contains(stderr, "[run.warning] (deploy-pages): deploy Pages:") {
		t.Fatalf("run: code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
}

func TestLocalPagesVariables(t *testing.T) {
	tests := []struct {
		value string
		want  map[string]string
	}{
		{
			value: "http://localhost:8080",
			want:  map[string]string{"CI_PAGES_URL": "http://localhost:8080/", "CI_PAGES_HOSTNAME": "localhost"},
		},
		{
			value: "https://example.test:8443/project/",
			want:  map[string]string{"CI_PAGES_URL": "https://example.test:8443/project/", "CI_PAGES_HOSTNAME": "example.test"},
		},
	}
	for _, test := range tests {
		got, err := localPagesVariables(test.value)
		if err != nil || !reflect.DeepEqual(got, test.want) {
			t.Errorf("localPagesVariables(%q) = %#v, %v; want %#v", test.value, got, err, test.want)
		}
	}
	for _, value := range []string{
		"", "/relative", "ftp://example.test", "http://user@example.test", "http://example.test/?q=x",
		"http://example.test/#fragment", "http://example.test/%2e%2e/",
	} {
		if _, err := localPagesVariables(value); err == nil {
			t.Errorf("accepted invalid Pages URL %q", value)
		}
	}
}
