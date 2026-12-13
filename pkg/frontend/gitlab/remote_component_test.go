package gitlab

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
)

func TestServerDefaultsForRootAndChildPipelines(t *testing.T) {
	root, project := t.TempDir(), t.TempDir()
	files := map[string]string{
		filepath.Join(root, ".gitlab-ci.yml"): `root:
  script: echo ok
local:
  trigger:
    include: child.yml
    strategy: mirror
project:
  trigger:
    project: group/project
    strategy: mirror
`,
		filepath.Join(root, "child.yml"):         "include:\n  component: $CI_SERVER_FQDN/group/project/build@" + strings.Repeat("a", 40) + "\nchild:\n  script: echo ok\n",
		filepath.Join(project, ".gitlab-ci.yml"): "include:\n  component: $CI_SERVER_FQDN/group/project/build@" + strings.Repeat("a", 40) + "\nchild:\n  script: echo ok\n",
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	resolver, err := NewHTTPSourceResolver(RemoteOptions{Endpoint: "https://gitlab.example:8443", TrustedHosts: []string{"gitlab.example:8443"}})
	if err != nil {
		t.Fatal(err)
	}
	resolver.client.Transport = lintRoundTripper(func(request *http.Request) (*http.Response, error) {
		if request.URL.Host != "gitlab.example:8443" {
			t.Fatalf("unexpected component host: %s", request.URL.Host)
		}
		response := httptest.NewRecorder()
		fmt.Fprint(response, "included:\n  script: echo ok\n")
		return response.Result(), nil
	})
	frontend := Frontend{Resolver: resolver, Projects: map[string]ProjectWorkspace{
		"group/project": {Directory: project, Predefined: map[string]string{"CI_PROJECT_PATH": "group/project"}},
	}}
	request := engine.LoadRequest{File: ".gitlab-ci.yml", Workspace: root, Variables: map[string]string{"CI_SERVER_PROTOCOL": "override"}}
	result, err := frontend.Load(t.Context(), request)
	if err != nil || len(result.Diagnostics) != 0 {
		t.Fatalf("load: %v, %#v", err, result.Diagnostics)
	}
	check := func(label, protocol string, env map[string]string) {
		t.Helper()
		for key, want := range map[string]string{
			"CI_SERVER_HOST": "gitlab.example", "CI_SERVER_FQDN": "gitlab.example:8443",
			"CI_SERVER_PORT": "8443", "CI_SERVER_PROTOCOL": protocol, "CI_SERVER_URL": "https://gitlab.example:8443",
		} {
			if env[key] != want {
				t.Errorf("%s %s = %q, want %q", label, key, env[key], want)
			}
		}
	}
	rootJob, ok := result.Workflow.Job("root")
	if !ok {
		t.Fatal("missing root job")
	}
	check("root", "override", rootJob.Action.Env)
	for _, name := range []string{"local", "project"} {
		trigger, ok := result.Workflow.Job(name)
		if !ok || trigger.Trigger == nil || trigger.Trigger.Workflow == nil {
			t.Fatalf("missing %s child", name)
		}
		child, ok := trigger.Trigger.Workflow.Job("child")
		if !ok {
			t.Fatalf("missing %s child job", name)
		}
		if _, ok := trigger.Trigger.Workflow.Job("included"); !ok {
			t.Fatalf("missing %s child component", name)
		}
		// Pipeline variables are not automatically forwarded to children.
		check(name, "https", child.Action.Env)
	}
}

func TestCatalogGraphQLErrorDoesNotExposeResponse(t *testing.T) {
	resolver, err := NewHTTPSourceResolver(RemoteOptions{Endpoint: "https://catalog.test", TrustedHosts: []string{"catalog.test"}})
	if err != nil {
		t.Fatal(err)
	}
	resolver.client.Transport = lintRoundTripper(func(request *http.Request) (*http.Response, error) {
		response := httptest.NewRecorder()
		fmt.Fprint(response, `{"errors":[{"message":"sensitive server detail"}]}`)
		return response.Result(), nil
	})
	_, err = resolver.catalogComponentVersion(t.Context(), "https://catalog.test", "group/project", "~latest", "", nil)
	if err == nil || !strings.Contains(err.Error(), "rejected") || strings.Contains(err.Error(), "sensitive server detail") {
		t.Fatalf("unexpected GraphQL error: %v", err)
	}
}

func TestHTTPComponentResolverSelectsAndCachesPublishedCatalogVersion(t *testing.T) {
	newer := strings.Repeat("a", 40)
	preview := strings.Repeat("b", 40)
	cache := filepath.Join(t.TempDir(), "cache")
	resolver, err := NewHTTPSourceResolver(RemoteOptions{
		Endpoint: "https://catalog.test", TrustedHosts: []string{"catalog.test"}, CacheDir: cache,
	})
	if err != nil {
		t.Fatal(err)
	}
	pages := 0
	resolver.client.Transport = lintRoundTripper(func(request *http.Request) (*http.Response, error) {
		response := httptest.NewRecorder()
		switch {
		case strings.Contains(request.URL.Path, "/repository/commits/1.2.10"):
			fmt.Fprintf(response, `{"id":%q}`, newer)
		case strings.Contains(request.URL.Path, "/repository/commits/"):
			response.WriteHeader(http.StatusNotFound)
		case request.URL.Path == "/api/graphql":
			pages++
			var variables map[string]string
			if err := json.Unmarshal([]byte(request.URL.Query().Get("variables")), &variables); err != nil || variables["project"] != "example/project" {
				t.Fatalf("Catalog request variables are %v, %v", variables, err)
			}
			if variables["after"] == "page2" || variables["version"] == "1.2.10" {
				fmt.Fprintf(response, `{"data":{"ciCatalogResource":{"versions":{"nodes":[
					{"name":"1.2.10","commit":{"sha":%q}},{"name":"1.2.11-rc","commit":{"sha":%q}}
				],"pageInfo":{"hasNextPage":false}}}}}`, newer, preview)
			} else {
				fmt.Fprintf(response, `{"data":{"ciCatalogResource":{"versions":{"nodes":[
					{"name":"1.2.9","commit":{"sha":%q}}
				],"pageInfo":{"hasNextPage":true,"endCursor":"page2"}}}}}`, testCommit)
			}
		case strings.Contains(request.URL.Path, "/repository/files/"):
			if request.URL.Query().Get("ref") != newer {
				t.Fatalf("source not fetched at selected version commit: %s", request.URL)
			}
			fmt.Fprint(response, "job: {script: echo example}\n")
		default:
			t.Fatalf("unexpected request %s", request.URL)
		}
		return response.Result(), nil
	})
	request := SourceRequest{Project: "example/project", File: "templates/check.yml", Ref: "1.2", Component: "check"}
	for _, ref := range []string{"1.2", "~latest", "1.2.10"} {
		request.Ref = ref
		source, err := resolver.Resolve(context.Background(), request)
		if err != nil || source.Repository == nil || source.Repository.Ref != newer || source.ComponentVersion != "1.2.10" {
			t.Fatalf("component %s = %+v, %v", ref, source, err)
		}
	}
	if pages != 5 {
		t.Fatalf("Catalog requests = %d, want 5", pages)
	}
	offline, err := NewHTTPSourceResolver(RemoteOptions{
		Endpoint: "https://catalog.test", TrustedHosts: []string{"catalog.test"}, CacheDir: cache, Offline: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	offline.client.Transport = lintRoundTripper(func(request *http.Request) (*http.Response, error) {
		t.Fatalf("offline component made API request %s", request.URL)
		return nil, nil
	})
	request.Ref = "1.2"
	source, err := offline.ResolveCached(context.Background(), request)
	if err != nil || source.ComponentVersion != "1.2.10" {
		t.Fatalf("offline component = %+v, %v", source, err)
	}
}
