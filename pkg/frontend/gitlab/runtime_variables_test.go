package gitlab

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	scopedvars "github.com/azinke/nodra/pkg/variables"
)

func TestGitLabRuntimeVariableLayersAndScopes(t *testing.T) {
	paths := make(chan string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet || req.Header.Get("PRIVATE-TOKEN") != "private-api-key" {
			http.Error(w, "unexpected request", http.StatusUnauthorized)
			return
		}
		path := req.URL.EscapedPath()
		paths <- path
		switch path {
		case "/api/v4/projects/team%2Fchild%2Fapp/variables":
			fmt.Fprint(w, `[
				{"key":"TARGET","value":"project","environment_scope":"staging/*"},
				{"key":"CREDENTIAL","value":"file value","variable_type":"file","protected":true}
			]`)
		case "/api/v4/groups/team%2Fchild/variables":
			fmt.Fprint(w, `[{"key":"TARGET","value":"subgroup"}]`)
		case "/api/v4/groups/team/variables":
			fmt.Fprint(w, `[{"key":"TARGET","value":"group"}]`)
		case "/api/v4/admin/ci/variables":
			fmt.Fprint(w, `[{"key":"INSTANCE","value":"instance"}]`)
		default:
			http.NotFound(w, req)
		}
	}))
	defer server.Close()
	origin, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	resolver, err := NewHTTPSourceResolver(RemoteOptions{
		Endpoint: server.URL, TrustedHosts: []string{origin.Host}, AllowHTTPForTests: true,
		Tokens: map[string]string{origin.Host: "private-api-key"},
	})
	if err != nil {
		t.Fatal(err)
	}
	layers, err := resolver.LoadRuntimeVariables(t.Context(), VariableSources{
		Project: "team/child/app", Groups: []string{"team", "team/child"}, Instance: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	close(paths)
	var read []string
	for path := range paths {
		read = append(read, path)
	}
	if !slices.Equal(read, []string{
		"/api/v4/projects/team%2Fchild%2Fapp/variables", "/api/v4/groups/team%2Fchild/variables",
		"/api/v4/groups/team/variables", "/api/v4/admin/ci/variables",
	}) {
		t.Fatalf("paths=%v", read)
	}
	for _, item := range []struct {
		environment string
		target      string
		protected   bool
	}{
		{"staging/green", "project", false},
		{"production", "subgroup", true},
	} {
		selector, err := scopedvars.NewScoped(layers, item.protected)
		if err != nil {
			t.Fatal(err)
		}
		values, err := selector.Variables(t.Context(), engine.VariableRequest{Environment: item.environment})
		if err != nil || string(values["TARGET"].Value.Reveal()) != item.target ||
			string(values["INSTANCE"].Value.Reveal()) != "instance" || values["CREDENTIAL"].File != item.protected {
			t.Fatalf("incorrect runtime variables for %s: %v, %v", item.environment, values, err)
		}
	}
}
