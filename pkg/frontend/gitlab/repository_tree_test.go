package gitlab

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
)

func TestRulesExistsUsesPinnedRemoteTreesAndLocalJobContext(t *testing.T) {
	const (
		host         = "gitlab.example"
		templates    = "group/templates"
		conditions   = "group/conditions"
		templateSHA  = "2222222222222222222222222222222222222222"
		conditionSHA = "9999999999999999999999999999999999999999"
	)
	const api = "/api/v4/projects/"
	var treeCalls int
	options := RemoteOptions{
		Endpoint: "https://" + host + "/", TrustedHosts: []string{host},
		Tokens: map[string]string{host: "test-secret"}, CacheDir: filepath.Join(t.TempDir(), "cache"),
	}
	resolver, err := NewHTTPSourceResolver(options)
	if err != nil {
		t.Fatal(err)
	}
	resolver.client.Transport = lintRoundTripper(func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodGet || request.URL.Host != host || request.Header.Get("PRIVATE-TOKEN") != "test-secret" {
			return nil, errors.New("unexpected GitLab method, host or authentication")
		}
		response := httptest.NewRecorder()
		query := request.URL.Query()
		switch request.URL.EscapedPath() {
		case api + "group%2Ftemplates/repository/commits/HEAD":
			fmt.Fprintf(response, `{"id":%q}`, templateSHA)
		case api + "group%2Fconditions/repository/commits/v2":
			fmt.Fprintf(response, `{"id":%q}`, conditionSHA)
		case api + "group%2Ftemplates/repository/files/template.yml/raw":
			if query.Get("ref") != templateSHA {
				return nil, errors.New("template was not pinned")
			}
			fmt.Fprint(response, `include:
  - local: included.yml
    rules:
      - exists: [release/]
  - local: reject.yml
    rules:
      - exists: [local-gate.txt]
`)
		case api + "group%2Ftemplates/repository/files/included.yml/raw":
			if query.Get("ref") != templateSHA {
				return nil, errors.New("nested source was not pinned")
			}
			fmt.Fprint(response, `nested:
  script: echo included
  rules:
    - exists: [local-gate.txt]
`)
		case api + "group%2Ftemplates/repository/tree":
			treeCalls++
			if query.Get("ref") != templateSHA {
				return nil, errors.New("nested existence lookup was not pinned")
			}
			fmt.Fprint(response, `[{"path":"release","type":"tree"},{"path":"release/version.txt","type":"blob"}]`)
		case api + "group%2Fconditions/repository/tree":
			treeCalls++
			if query.Get("ref") != conditionSHA || query.Get("recursive") != "true" || query.Get("pagination") != "keyset" || query.Get("page_token") != "" {
				return nil, errors.New("explicit existence lookup was not pinned and bounded")
			}
			fmt.Fprint(response, `[{"path":"path","type":"tree"},{"path":"path/wanted.txt","type":"blob"}]`)
		default:
			return nil, fmt.Errorf("unexpected GitLab API route %s", request.URL.EscapedPath())
		}
		result := response.Result()
		result.Request = request
		return result, nil
	})
	dir := t.TempDir()
	file := filepath.Join(dir, ".gitlab-ci.yml")
	if err := os.WriteFile(file, []byte(`include:
  - project: group/templates
    file: template.yml
variables: {CONDITIONS: group/conditions, REVISION: v2}
workflow:
  rules:
    - exists:
        project: $CONDITIONS
        ref: $REVISION
        paths: [path/]
explicit:
  script: echo matched
  rules:
    - exists:
        project: $CONDITIONS
        ref: $REVISION
        paths: [path/*.txt]
directory-needs-slash:
  script: exit 1
  rules:
    - exists:
        project: $CONDITIONS
        ref: $REVISION
        paths: [path]
file-rejects-slash:
  script: exit 1
  rules:
    - exists:
        project: $CONDITIONS
        ref: $REVISION
        paths: [path/wanted.txt/]
`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "local-gate.txt"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	frontend := Frontend{Resolver: resolver}
	check := func(result engine.LoadResult, err error) {
		t.Helper()
		if err != nil || len(result.Diagnostics) != 0 || result.Workflow.Len() != 2 {
			t.Fatalf("result=%+v, diagnostics=%+v, error=%v", result.Workflow.Jobs(), result.Diagnostics, err)
		}
		for _, name := range []string{"nested", "explicit"} {
			if _, exists := result.Workflow.Job(name); !exists {
				t.Fatalf("missing expected job %s", name)
			}
		}
		identities := make(map[string]bool)
		for _, source := range result.Sources {
			identities[source.Identity] = len(source.Digest) == 64
		}
		for _, identity := range []string{
			"gitlab-tree://" + host + "/" + templates + "@" + templateSHA,
			"gitlab-tree://" + host + "/" + conditions + "@" + conditionSHA,
		} {
			if !identities[identity] {
				t.Fatalf("missing pinned tree identity %s in %v", identity, identities)
			}
		}
	}
	check(frontend.Load(t.Context(), engine.LoadRequest{Workspace: dir, File: file}))
	if treeCalls != 2 {
		t.Fatalf("tree lookups = %d; want two distinct sources", treeCalls)
	}
	resolver.client.Transport = lintRoundTripper(func(_ *http.Request) (*http.Response, error) {
		t.Error("offline rule attempted network I/O")
		return nil, errors.New("network forbidden in offline mode")
	})
	check(frontend.Load(t.Context(), engine.LoadRequest{Workspace: dir, File: file, Offline: true}))
}

func TestRepositoryTreeHTTPBoundsPagesAndTrust(t *testing.T) {
	const host = "gitlab.example"
	const pin = "1234567890123456789012345678901234567890"
	resolver, err := NewHTTPSourceResolver(RemoteOptions{Endpoint: "https://" + host, TrustedHosts: []string{host}})
	if err != nil {
		t.Fatal(err)
	}
	requestCount := 0
	repeat, outside := false, false
	resolver.client.Transport = lintRoundTripper(func(request *http.Request) (*http.Response, error) {
		requestCount++
		query := request.URL.Query()
		if request.URL.Host != host || query.Get("ref") != pin || query.Get("per_page") != "100" || query.Get("pagination") != "keyset" {
			return nil, errors.New("unexpected tree request parameters")
		}
		response := httptest.NewRecorder()
		var entries []map[string]string
		switch query.Get("page_token") {
		case "":
			for i := range repositoryTreePageSize {
				entries = append(entries, map[string]string{"path": fmt.Sprintf("dir/file-%02d", i), "type": "blob"})
			}
			link := request.URL.EscapedPath() + "?page_token=opaque%2Fnext&ref=forged&per_page=7"
			if outside {
				link = "https://unauthorized.example" + link
			}
			response.Header().Set("Link", "<"+link+">; rel=\"next\"")
		case "opaque/next":
			last := "dir/last"
			if repeat {
				last = "dir/file-00"
			}
			entries = []map[string]string{{"path": last, "type": "blob"}}
		default:
			return nil, errors.New("unexpected tree request page")
		}
		_ = json.NewEncoder(response).Encode(entries)
		result := response.Result()
		result.Request = request
		return result, nil
	})
	tree, err := resolver.ResolveRepositoryTree(t.Context(), RepositoryContext{Project: "group/project", Ref: pin})
	if err != nil || requestCount != 2 || len(tree.Entries) != 101 || tree.Entries[100].Path != "dir/last" {
		t.Fatalf("tree entries=%d, requests=%d, error=%v", len(tree.Entries), requestCount, err)
	}
	repeat = true
	if _, err := resolver.ResolveRepositoryTree(t.Context(), RepositoryContext{Project: "group/project", Ref: pin}); err == nil || !strings.Contains(err.Error(), "duplicated") {
		t.Fatalf("repeated pagination was accepted: %v", err)
	}
	if requestCount != 4 {
		t.Fatalf("negative test should stop on duplicate page; got %d", requestCount)
	}
	if _, err := resolver.ResolveRepositoryTree(t.Context(), RepositoryContext{Host: "unauthorized.example", Project: "group/project", Ref: pin}); err == nil || requestCount != 4 {
		t.Fatalf("untrusted host reached transport: requests=%d, error=%v", requestCount, err)
	}
	if _, err := resolver.ResolveCachedRepositoryTree(t.Context(), RepositoryContext{Project: "group/project", Ref: pin}); !errors.Is(err, ErrCacheMiss) || requestCount != 4 {
		t.Fatalf("offline cache miss reached transport: requests=%d, error=%v", requestCount, err)
	}
	outside = true
	if _, err := resolver.ResolveRepositoryTree(t.Context(), RepositoryContext{Project: "group/project", Ref: pin}); err == nil ||
		!strings.Contains(err.Error(), "invalid repository tree pagination link") || requestCount != 5 {
		t.Fatalf("untrusted next link reached transport: requests=%d, error=%v", requestCount, err)
	}
}
