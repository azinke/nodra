package gitlab

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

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
