package gitlab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
)

const testCommit = "1234567890123456789012345678901234567890"

func TestRemoteAPITokenProviderIsLazyAndScoped(t *testing.T) {
	var expectedToken string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Header.Get("PRIVATE-TOKEN") != expectedToken {
			t.Errorf("request used an unexpected API credential")
		}
		fmt.Fprint(w, "job: {script: echo ok}\n")
	}))
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	for _, test := range []struct {
		name     string
		api      bool
		offline  bool
		explicit bool
		reads    int
	}{
		{name: "generic source has no API credential"},
		{name: "API lazily resolves its exact host", api: true, reads: 1},
		{name: "explicit token takes precedence", api: true, explicit: true},
		{name: "offline does not resolve credentials", api: true, offline: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			reads := 0
			options := RemoteOptions{
				Endpoint: server.URL, TrustedHosts: []string{host}, AllowHTTPForTests: true, Offline: test.offline,
				TokenProvider: func(_ context.Context, requestedHost string) (string, error) {
					reads++
					if requestedHost != host {
						t.Errorf("credential provider received a different host")
					}
					return "mapped-token", nil
				},
			}
			expectedToken = ""
			if test.api {
				expectedToken = "mapped-token"
			}
			if test.explicit {
				expectedToken = "explicit-token"
				options.Tokens = map[string]string{host: expectedToken}
			}
			resolver, err := NewHTTPSourceResolver(options)
			if err != nil {
				t.Fatal(err)
			}
			if reads != 0 {
				t.Fatal("constructing the resolver read a credential")
			}
			_, err = resolver.get(t.Context(), server.URL+"/config.yml", test.api)
			if test.offline && !errors.Is(err, ErrCacheMiss) || !test.offline && err != nil || reads != test.reads {
				t.Fatalf("API request: reads=%d err=%v", reads, err)
			}
		})
	}
}

type resolverFunc func(context.Context, SourceRequest) (ResolvedSource, error)

func (resolve resolverFunc) Resolve(ctx context.Context, request SourceRequest) (ResolvedSource, error) {
	return resolve(ctx, request)
}

func newTestSourceLoader(t *testing.T, resolver SourceResolver) *sourceLoader {
	t.Helper()
	root := t.TempDir()
	rootFS, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rootFS.Close() })
	return &sourceLoader{
		ctx: context.Background(), root: root, rootFS: rootFS, variables: map[string]string{},
		stack: map[string]bool{}, sources: map[string]engine.Source{}, origins: map[string]sourceMark{}, resolver: resolver,
	}
}

func TestRemoteIncludeKindsInputsAndContexts(t *testing.T) {
	var requests []SourceRequest
	resolver := resolverFunc(func(_ context.Context, request SourceRequest) (ResolvedSource, error) {
		requests = append(requests, request)
		identity := fmt.Sprintf("%s/%s/%s/%s/%s", request.URL, request.Project, request.Ref, request.File, request.Template)
		source := ResolvedSource{Identity: identity}
		switch {
		case request.URL != "":
			source.Data = []byte("url-job: {script: echo remote}\n")
		case request.Template != "":
			source.Data = []byte("template-job: {script: echo template}\n")
		case request.File == "parent.yml":
			source.Repository = &RepositoryContext{Host: "gitlab.test", Project: request.Project, Ref: testCommit}
			source.Data = []byte("include:\n - /child.yml\n - project: other/project\n   file: other.yml\n   ref: pinned\nparent-job: {script: echo parent}\n")
		case request.File == "child.yml":
			if request.Host != "gitlab.test" || request.Project != "group/project" || request.Ref != testCommit {
				t.Fatalf("nested local lost repository context: %#v", request)
			}
			source.Data = []byte("child-job: {script: echo child}\n")
		case request.File == "other.yml":
			if request.Host != "gitlab.test" || request.Project != "other/project" || request.Ref != "pinned" {
				t.Fatalf("nested project lost host: %#v", request)
			}
			source.Data = []byte("other-job: {script: echo other}\n")
		case request.File == "templates/check.yml":
			return ResolvedSource{}, ErrSourceNotFound
		case request.File == "templates/check/template.yml":
			if request.Host != "gitlab.test" || request.Project != "group/components" || request.Ref != "v1" {
				t.Fatalf("bad component request: %#v", request)
			}
			source.Data = []byte("spec:\n inputs:\n  name: {}\n---\n'$[[ inputs.name ]]': {script: echo component}\n")
		default:
			t.Fatalf("unexpected request %#v", request)
		}
		return source, nil
	})
	loader := newTestSourceLoader(t, resolver)
	merged, err := loader.loadIncludes([]any{
		map[string]any{"remote": "https://gitlab.test/raw.yml"},
		map[string]any{"project": "group/project", "ref": "main", "file": []any{"parent.yml"}},
		map[string]any{"template": "Go.gitlab-ci.yml"},
		map[string]any{"component": "gitlab.test/group/components/check@v1", "inputs": map[string]any{"name": "first"}},
		map[string]any{"component": "gitlab.test/group/components/check@v1", "inputs": map[string]any{"name": "second"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"url-job", "template-job", "parent-job", "child-job", "other-job", "first", "second"} {
		if merged[name] == nil {
			t.Errorf("missing included job %s: %#v", name, merged)
		}
	}
	if len(requests) != 9 || len(loader.sources) != 6 {
		t.Fatalf("requests=%d sources=%d", len(requests), len(loader.sources))
	}
	for _, source := range loader.sources {
		if len(source.Digest) != 64 {
			t.Fatalf("missing source digest: %#v", source)
		}
	}
}

func TestRemoteRulesCyclesAndBudgets(t *testing.T) {
	t.Run("offline refuses arbitrary transport ports", func(t *testing.T) {
		loader := newTestSourceLoader(t, resolverFunc(func(context.Context, SourceRequest) (ResolvedSource, error) {
			t.Fatal("offline loader called a transport resolver")
			return ResolvedSource{}, nil
		}))
		loader.offline = true
		if _, err := loader.loadIncludes("https://trusted.test/config.yml"); err == nil || !strings.Contains(err.Error(), "cache-only") {
			t.Fatalf("offline transport should be rejected, got %v", err)
		}
	})
	t.Run("rules prevent transport", func(t *testing.T) {
		loader := newTestSourceLoader(t, resolverFunc(func(context.Context, SourceRequest) (ResolvedSource, error) {
			t.Fatal("disabled include called resolver")
			return ResolvedSource{}, nil
		}))
		_, err := loader.loadIncludes(map[string]any{"remote": "https://untrusted.invalid/private", "rules": []any{map[string]any{"when": "never"}}})
		if err != nil {
			t.Fatal(err)
		}
	})
	t.Run("cycle", func(t *testing.T) {
		loader := newTestSourceLoader(t, resolverFunc(func(context.Context, SourceRequest) (ResolvedSource, error) {
			return ResolvedSource{Identity: "immutable", Data: []byte("include: {remote: 'https://trusted.test/config.yml'}\n")}, nil
		}))
		_, err := loader.loadIncludes("https://trusted.test/config.yml")
		if err == nil || !strings.Contains(err.Error(), "cycle") {
			t.Fatalf("expected include cycle, got %v", err)
		}
	})
	t.Run("shared file budget before fetch", func(t *testing.T) {
		loader := newTestSourceLoader(t, resolverFunc(func(context.Context, SourceRequest) (ResolvedSource, error) {
			t.Fatal("exhausted budget called resolver")
			return ResolvedSource{}, nil
		}))
		loader.maxSourceFiles, loader.filesRead = 3, 3
		if _, err := loader.loadIncludes("https://trusted.test/config.yml"); err == nil || !strings.Contains(err.Error(), "exceeds 3 source files") {
			t.Fatalf("file budget not enforced: %v", err)
		}
	})
	t.Run("shared byte budget", func(t *testing.T) {
		loader := newTestSourceLoader(t, resolverFunc(func(context.Context, SourceRequest) (ResolvedSource, error) {
			return ResolvedSource{Identity: "large", Data: []byte("job: {script: echo large}\n")}, nil
		}))
		loader.bytesRead = MaxSourceBytes - 1
		if _, err := loader.loadIncludes("https://trusted.test/config.yml"); err == nil {
			t.Fatal("byte budget not enforced")
		}
	})
}

func TestRemoteNestedLocalAndChildOrigin(t *testing.T) {
	loader := newTestSourceLoader(t, resolverFunc(func(_ context.Context, request SourceRequest) (ResolvedSource, error) {
		if request.URL != "" {
			return ResolvedSource{Identity: "generic", Data: []byte("include: child.yml\n")}, nil
		}
		if request.Host != "trusted.test" || request.Project != "group/repo" || request.Ref != testCommit || request.File != "child.yml" {
			t.Fatalf("child origin lost: %#v", request)
		}
		return ResolvedSource{Identity: "child", Data: []byte("child-job: {script: echo child}\n")}, nil
	}))
	if _, err := loader.loadIncludes("https://trusted.test/config.yml"); err == nil || !strings.Contains(err.Error(), "no repository context") {
		t.Fatalf("generic remote local include should fail, got %v", err)
	}
	loader.contexts["remote-parent"] = sourceContext{remote: true, repository: &RepositoryContext{Host: "trusted.test", Project: "group/repo", Ref: testCommit}}
	result, err := loader.loadPipelineIncludes("child.yml", "remote-parent")
	if err != nil || result["child-job"] == nil {
		t.Fatalf("child resolution failed: %#v %v", result, err)
	}
	if loader.repository != nil || loader.remote {
		t.Fatal("child source context was not restored")
	}
}

func TestRemoteRejectUnsupportedVariants(t *testing.T) {
	loader := newTestSourceLoader(t, resolverFunc(func(context.Context, SourceRequest) (ResolvedSource, error) {
		t.Fatal("invalid source called resolver")
		return ResolvedSource{}, nil
	}))
	for _, include := range []any{
		map[string]any{"project": "group/project", "file": "../escape.yml"},
		map[string]any{"project": "group/project", "file": "*.yml"},
		map[string]any{"remote": "https://trusted.test/x", "integrity": "sha256-value"},
		map[string]any{"component": "trusted.test/project@ref"},
		map[string]any{"project": "group/project", "file": []any{}},
		map[string]any{"local": "x", "remote": "https://trusted.test/x"},
		map[string]any{"template": "x", "inputs": true},
	} {
		if _, err := loader.loadIncludes(include); err == nil {
			t.Errorf("accepted unsupported include %#v", include)
		}
	}
}

func TestParallelChildPipelinePreservesRemoteOrigin(t *testing.T) {
	for _, parallel := range []any{
		2,
		map[string]any{"matrix": []any{map[string]any{"COMPONENT": []any{"api", "worker"}}}},
	} {
		t.Run(fmt.Sprint(parallel), func(t *testing.T) {
			loader := newTestSourceLoader(t, resolverFunc(func(_ context.Context, request SourceRequest) (ResolvedSource, error) {
				if request.Host != "trusted.test" || request.Project != "group/repo" ||
					request.Ref != testCommit || request.File != "child.yml" {
					t.Fatalf("parallel trigger lost its source context: %#v", request)
				}
				return ResolvedSource{Identity: "child", Data: []byte("child-job: {script: echo child}\n")}, nil
			}))
			loader.contexts = map[string]sourceContext{
				"remote-parent": {remote: true, repository: &RepositoryContext{Host: "trusted.test", Project: "group/repo", Ref: testCommit}},
			}
			loader.origins["parent"] = sourceMark{file: "remote-parent", line: 1}
			compiler := pipelineCompiler{loader: loader, files: loader.rootFS.FS(), root: loader.root, shell: "sh", active: make(map[string]bool)}
			graph, diagnostics, err := compiler.compile(map[string]any{
				"parent": map[string]any{
					"parallel": parallel,
					"trigger":  map[string]any{"include": "child.yml", "strategy": "mirror"},
				},
			}, nil, engine.InvocationContext{}, "local-root", &pipelineFrame{})
			if err != nil || len(diagnostics) != 0 {
				t.Fatalf("compile parallel triggers: %v, %#v", err, diagnostics)
			}
			if graph.Len() != 2 {
				t.Fatalf("got %d parallel triggers, want 2", graph.Len())
			}
			for _, job := range graph.Jobs() {
				if job.Trigger == nil || job.Trigger.Workflow.Len() != 1 {
					t.Fatalf("missing child pipeline on %q", job.ID)
				}
			}
		})
	}
}

func newHTTPTestResolver(t *testing.T, server *httptest.Server, options RemoteOptions) *HTTPSourceResolver {
	t.Helper()
	options.Endpoint = server.URL
	options.AllowHTTPForTests = true
	options.TrustedHosts = []string{strings.TrimPrefix(server.URL, "http://")}
	resolver, err := NewHTTPSourceResolver(options)
	if err != nil {
		t.Fatal(err)
	}
	return resolver
}

func TestHTTPGitLabRepositoryCacheOfflineAndTemplates(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		if request.Header.Get("PRIVATE-TOKEN") != "private-test-token" {
			t.Error("API request did not receive exact-host token")
		}
		switch {
		case strings.Contains(request.URL.Path, "/repository/commits/"):
			fmt.Fprintf(writer, `{"id":%q}`, testCommit)
		case strings.Contains(request.URL.Path, "/repository/files/"):
			if request.URL.Query().Get("ref") != testCommit {
				t.Error("raw file was not fetched at immutable commit")
			}
			fmt.Fprintln(writer, "job: {script: echo remote}")
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	cache := filepath.Join(t.TempDir(), "cache")
	host := strings.TrimPrefix(server.URL, "http://")
	options := RemoteOptions{CacheDir: cache, Tokens: map[string]string{host: "private-test-token"}, TemplateRef: testCommit}
	resolver := newHTTPTestResolver(t, server, options)
	request := SourceRequest{Project: "group/project", Ref: "main", File: "ci/build.yml"}
	source, err := resolver.Resolve(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if source.Repository == nil || source.Repository.Ref != testCommit || source.Digest != sourceDigest(source.Data) || !strings.Contains(source.Identity, testCommit) {
		t.Fatalf("source not immutable: %#v", source)
	}
	if _, err := resolver.Resolve(context.Background(), SourceRequest{Template: "Go.gitlab-ci.yml"}); err != nil {
		t.Fatal(err)
	}
	before := requests.Load()
	options.Offline = true
	offline := newHTTPTestResolver(t, server, options)
	cached, err := offline.Resolve(context.Background(), request)
	if err != nil || cached.Identity != source.Identity || string(cached.Data) != string(source.Data) {
		t.Fatalf("offline cache failed: %#v %v", cached, err)
	}
	if _, err := offline.Resolve(context.Background(), SourceRequest{Project: "group/project", Ref: "missing", File: "ci/build.yml"}); !errors.Is(err, ErrCacheMiss) {
		t.Fatalf("expected exact ref cache miss, got %v", err)
	}
	if _, err := offline.Resolve(context.Background(), SourceRequest{URL: server.URL + "/missing"}); !errors.Is(err, ErrCacheMiss) {
		t.Fatalf("expected URL cache miss, got %v", err)
	}
	if requests.Load() != before {
		t.Fatal("offline resolver performed network access")
	}
	cachedByOnline, err := resolver.Resolve(context.Background(), SourceRequest{
		Project: request.Project, Ref: request.Ref, File: request.File, Offline: true,
	})
	if err != nil || cachedByOnline.Identity != source.Identity || requests.Load() != before {
		t.Fatalf("request offline override failed: %#v %v", cachedByOnline, err)
	}
	entries, err := os.ReadDir(cache)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(cache, entry.Name()))
		if err != nil || strings.Contains(string(data), "private-test-token") {
			t.Fatalf("cache contains credentials or unreadable entry: %v", err)
		}
	}
}

func TestHTTPRemoteTimeoutAndStreamingBudget(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/slow":
			<-request.Context().Done()
		case "/stream":
			flusher := writer.(http.Flusher)
			block := strings.Repeat("x", 32<<10)
			for written := 0; written <= MaxSourceBytes; written += len(block) {
				if _, err := writer.Write([]byte(block)); err != nil {
					return
				}
				flusher.Flush()
			}
		}
	}))
	defer server.Close()
	slow := newHTTPTestResolver(t, server, RemoteOptions{Timeout: 20 * time.Millisecond})
	if _, err := slow.Resolve(context.Background(), SourceRequest{URL: server.URL + "/slow"}); err == nil {
		t.Fatal("HTTP timeout was not enforced")
	}
	streaming := newHTTPTestResolver(t, server, RemoteOptions{})
	if _, err := streaming.Resolve(context.Background(), SourceRequest{URL: server.URL + "/stream"}); err == nil {
		t.Fatal("streaming response exceeded body budget without error")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := streaming.Resolve(ctx, SourceRequest{URL: server.URL + "/slow"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation lost: %v", err)
	}
}

func TestRemoteFrontendManifestAndOfflineOverride(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		fmt.Fprintln(writer, "remote-job: {script: echo remote}")
	}))
	defer server.Close()
	resolver := newHTTPTestResolver(t, server, RemoteOptions{CacheDir: filepath.Join(t.TempDir(), "cache")})
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".gitlab-ci.yml"), []byte("include: {remote: '"+server.URL+"/ci.yml'}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	frontend := Frontend{Resolver: resolver}
	request := engine.LoadRequest{Workspace: root, File: ".gitlab-ci.yml"}
	result, err := frontend.Load(context.Background(), request)
	if err != nil || len(result.Diagnostics) != 0 || result.Workflow.Len() != 1 || len(result.Sources) != 2 {
		t.Fatalf("frontend remote load failed: %#v %v", result, err)
	}
	before := calls.Load()
	request.Offline = true
	cached, err := frontend.Load(context.Background(), request)
	if err != nil || len(cached.Diagnostics) != 0 || cached.Workflow.Len() != 1 || calls.Load() != before {
		t.Fatalf("frontend offline override failed: %#v %v (calls %d -> %d)", cached, err, before, calls.Load())
	}
}

func TestHTTPRemoteTrustRedirectAndBodyLimits(t *testing.T) {
	var leaked atomic.Bool
	destination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked.Store(true) }))
	defer destination.Close()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/large":
			writer.Header().Set("Content-Length", fmt.Sprint(MaxSourceBytes+1))
		case "/generic":
			if request.Header.Get("PRIVATE-TOKEN") != "" {
				t.Error("GitLab API token leaked to a generic remote URL")
			}
			fmt.Fprintln(writer, "job: {script: echo ok}")
		default:
			http.Redirect(writer, request, destination.URL+"/secret", http.StatusFound)
		}
	}))
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	resolver := newHTTPTestResolver(t, server, RemoteOptions{Tokens: map[string]string{host: "test-secret"}})
	for _, request := range []SourceRequest{
		{URL: server.URL + "/redirect"},
		{Project: "group/project", Ref: "main", File: "x.yml"},
		{URL: server.URL + "/large"},
		{URL: destination.URL + "/untrusted"},
		{URL: "http://user:password@" + host + "/x"},
		{URL: server.URL + "/x?token=secret"},
	} {
		if _, err := resolver.Resolve(context.Background(), request); err == nil {
			t.Errorf("expected security rejection: %#v", request)
		}
	}
	if leaked.Load() {
		t.Fatal("redirect destination was contacted")
	}
	if _, err := resolver.Resolve(context.Background(), SourceRequest{URL: server.URL + "/generic"}); err != nil {
		t.Fatal(err)
	}
	httpsOnly, err := NewHTTPSourceResolver(RemoteOptions{TrustedHosts: []string{host}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := httpsOnly.Resolve(context.Background(), SourceRequest{URL: server.URL + "/generic"}); err == nil {
		t.Fatal("HTTP accepted without explicit test option")
	}
}

func TestRemoteCacheIntegrityAndConfinement(t *testing.T) {
	identity := "https://trusted.test/config.yml"
	options := RemoteOptions{TrustedHosts: []string{"trusted.test"}, CacheDir: filepath.Join(t.TempDir(), "cache")}
	resolver, err := NewHTTPSourceResolver(options)
	if err != nil {
		t.Fatal(err)
	}

	source := ResolvedSource{Identity: identity, Data: []byte("job: {}"), Digest: "incorrect"}
	if err := resolver.writeCache("source:"+identity, source); err != nil {
		t.Fatal(err)
	}
	options.Offline = true
	offline, err := NewHTTPSourceResolver(options)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := offline.Resolve(context.Background(), SourceRequest{URL: identity}); err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("corrupt cached digest accepted: %v", err)
	}
	name := filepath.Join(options.CacheDir, sourceDigest([]byte("source:"+identity))+".json")
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../outside", name); err != nil {
		t.Fatal(err)
	}
	if _, err := offline.Resolve(context.Background(), SourceRequest{URL: identity}); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("symlink cache entry accepted: %v", err)
	}
}

func TestRemoteCacheAcceptsMaximumSourceEnvelope(t *testing.T) {
	identity := "https://trusted.test/large.yml"
	resolver, err := NewHTTPSourceResolver(RemoteOptions{
		TrustedHosts: []string{"trusted.test"}, CacheDir: filepath.Join(t.TempDir(), "cache"),
	})
	if err != nil {
		t.Fatal(err)
	}
	data := []byte(strings.Repeat("#", MaxSourceBytes))
	digest := sourceDigest(data)
	source := ResolvedSource{Identity: identity + "#sha256=" + digest, Data: data, Digest: digest}
	if err := resolver.writeCache("source:"+identity, source); err != nil {
		t.Fatalf("valid source could not be cached: %v", err)
	}
	cached, err := resolver.ResolveCached(context.Background(), SourceRequest{URL: identity})
	if err != nil || len(cached.Data) != MaxSourceBytes || cached.Digest != digest {
		t.Fatalf("maximum-sized source envelope unreadable offline: bytes=%d error=%v", len(cached.Data), err)
	}
}

func TestRemoteFrontendSeparatesPolicyAndTransportErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	root := t.TempDir()
	path := filepath.Join(root, ".gitlab-ci.yml")
	if err := os.WriteFile(path, []byte("include: '"+server.URL+"/failure.yml'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	request := engine.LoadRequest{Workspace: root, File: ".gitlab-ci.yml"}
	resolver := newHTTPTestResolver(t, server, RemoteOptions{})
	if _, err := (Frontend{Resolver: resolver}).Load(context.Background(), request); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("transport failure should remain an infrastructure error, got %v", err)
	}
	if err := os.WriteFile(path, []byte("include: 'https://untrusted.test/rejected.yml'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := (Frontend{Resolver: resolver}).Load(context.Background(), request)
	if err != nil || len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != "gitlab.config.invalid" {
		t.Fatalf("trust policy rejection should be a configuration diagnostic: %#v %v", result.Diagnostics, err)
	}
}
