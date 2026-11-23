package gitlab

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestGitLabPipelineStatusPinsDefaultBranchPipeline(t *testing.T) {
	var calls int
	const host, project, branch = "gitlab.example", "group/project", "default/test"
	options := RemoteOptions{Endpoint: "https://" + host, TrustedHosts: []string{host}, Tokens: map[string]string{host: "test-token"}}
	resolver, err := NewHTTPSourceResolver(options)
	if err != nil {
		t.Fatal(err)
	}
	resolver.client.Transport = lintRoundTripper(func(request *http.Request) (*http.Response, error) {
		calls++
		recorder := httptest.NewRecorder()
		if request.Method != http.MethodGet || request.Header.Get("PRIVATE-TOKEN") != "test-token" {
			t.Fatalf("unexpected request method or credentials to %s", request.URL)
		}
		switch request.URL.EscapedPath() {
		case "/api/v4/projects/group%2Fproject":
			_, _ = fmt.Fprintf(recorder, `{"default_branch":%q}`, branch)
		case "/api/v4/projects/group%2Fproject/pipelines":
			query := request.URL.Query()
			if query.Get("ref") != branch || query.Get("order_by") != "id" || query.Get("sort") != "desc" || query.Get("per_page") != "1" {
				t.Fatalf("latest query = %v", query)
			}
			_, _ = fmt.Fprintf(recorder, `[{"id":71,"ref":%q,"status":"pending"}]`, branch)
		case "/api/v4/projects/group%2Fproject/pipelines/71":
			_, _ = fmt.Fprintf(recorder, `{"id":71,"ref":%q,"status":"failed"}`, branch)
		default:
			t.Fatalf("unexpected request to %s", request.URL)
		}
		response := recorder.Result()
		response.Request = request
		return response, nil
	})
	provider, err := resolver.NewProjectArtifacts(artifact.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	status, err := provider.ResolvePipelineStatus(t.Context(), workflow.PipelineStatus{Project: project})
	if err != nil || status != engine.StatusFailed || calls != 3 {
		t.Fatalf("status = %q, err = %v, calls = %d", status, err, calls)
	}
}
