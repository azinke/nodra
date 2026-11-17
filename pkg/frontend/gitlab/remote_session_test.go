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

	"github.com/azinke/nodra/pkg/engine"
)

func TestOfflineMissingCacheAllowsLocalFrontendLoad(t *testing.T) {
	root := t.TempDir()
	cache := filepath.Join(root, "missing-cache")
	resolver, err := NewHTTPSourceResolver(RemoteOptions{
		Offline: true, CacheDir: cache, TrustedHosts: []string{"trusted.test"},
	})
	if err != nil {
		t.Fatalf("missing offline cache rejected before a remote request: %v", err)
	}
	path := filepath.Join(root, ".gitlab-ci.yml")
	if err := os.WriteFile(path, []byte("job: {script: echo local}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	frontend := Frontend{Resolver: resolver}
	request := engine.LoadRequest{Workspace: root, File: ".gitlab-ci.yml", Offline: true}
	result, err := frontend.Load(context.Background(), request)
	if err != nil || len(result.Diagnostics) != 0 || result.Workflow.Len() != 1 {
		t.Fatalf("local offline load failed: %#v %v", result.Diagnostics, err)
	}
	if _, err := os.Stat(cache); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("offline resolver created a cache directory: %v", err)
	}
	if err := os.WriteFile(path, []byte("include: 'https://trusted.test/config.yml'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := frontend.Load(context.Background(), request); !errors.Is(err, ErrCacheMiss) {
		t.Fatalf("remote request without a cache must report a cache miss: %v", err)
	}
	if err := os.WriteFile(cache, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewHTTPSourceResolver(RemoteOptions{Offline: true, CacheDir: cache}); err == nil {
		t.Fatal("unsafe existing offline cache path accepted")
	}
}

func TestRemoteFrontendRefreshesRefsPerLoadAndPinsEachGraph(t *testing.T) {
	const movedCommit = "abcdefabcdefabcdefabcdefabcdefabcdefabcd"
	var moved atomic.Bool
	var commits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if strings.Contains(request.URL.Path, "/repository/commits/") {
			commits.Add(1)
			sha := testCommit
			if moved.Load() {
				sha = movedCommit
			}
			fmt.Fprintf(writer, `{"id":%q}`, sha)
			return
		}
		expected := testCommit
		if commits.Load() > 1 {
			expected = movedCommit
		}
		if request.URL.Query().Get("ref") != expected {
			t.Errorf("file fetched at %q, want graph snapshot %q", request.URL.Query().Get("ref"), expected)
		}
		moved.Store(true)
		name := "first"
		if strings.Contains(request.URL.Path, "two.yml") {
			name = "second"
		}
		fmt.Fprintf(writer, "%s: {script: echo %s}\n", name, expected)
	}))
	defer server.Close()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".gitlab-ci.yml"), []byte(
		"include:\n  project: group/project\n  file: [one.yml, two.yml]\n  ref: main\n",
	), 0600); err != nil {
		t.Fatal(err)
	}
	frontend := Frontend{Resolver: newHTTPTestResolver(t, server, RemoteOptions{})}
	for index, sha := range []string{testCommit, movedCommit} {
		result, err := frontend.Load(context.Background(), engine.LoadRequest{Workspace: root, File: ".gitlab-ci.yml"})
		if err != nil || len(result.Diagnostics) != 0 || result.Workflow.Len() != 2 {
			t.Fatalf("load %d failed: %#v %v", index, result.Diagnostics, err)
		}
		remoteSources := 0
		for _, source := range result.Sources {
			if strings.HasPrefix(source.Identity, "gitlab+") {
				remoteSources++
				if !strings.Contains(source.Identity, "@"+sha+"/") {
					t.Errorf("load %d has stale or inconsistent identity %q", index, source.Identity)
				}
			}
		}
		if remoteSources != 2 || commits.Load() != int32(index+1) {
			t.Fatalf("load %d: sources=%d ref resolutions=%d", index, remoteSources, commits.Load())
		}
	}
}
