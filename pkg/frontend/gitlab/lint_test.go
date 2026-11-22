package gitlab

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

type lintRoundTripper func(*http.Request) (*http.Response, error)

func (roundTrip lintRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTrip(request)
}

func testLintResolver(t *testing.T, handler http.HandlerFunc) *HTTPSourceResolver {
	t.Helper()
	resolver, err := NewHTTPSourceResolver(RemoteOptions{Endpoint: "https://gitlab.example", TrustedHosts: []string{"gitlab.example"}, Tokens: map[string]string{"gitlab.example": "private-test-token"}})
	if err != nil {
		t.Fatal(err)
	}
	resolver.client.Transport = lintRoundTripper(func(request *http.Request) (*http.Response, error) {
		recorder := httptest.NewRecorder()
		handler(recorder, request)
		return recorder.Result(), nil
	})
	return resolver
}

func TestLintUploadsExplicitContentWithScopedTokenAndRedactsResponse(t *testing.T) {
	resolver := testLintResolver(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.EscapedPath() != "/api/v4/projects/group%2Fproject/ci/lint" || r.Header.Get("PRIVATE-TOKEN") != "private-test-token" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.EscapedPath())
		}
		var request struct {
			Content     string `json:"content"`
			DryRun      bool   `json:"dry_run"`
			IncludeJobs bool   `json:"include_jobs"`
			Ref         string `json:"ref"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		if request.Content != "test: {script: echo ok}\n" || !request.DryRun || !request.IncludeJobs || request.Ref != "feature" {
			t.Errorf("unexpected payload: %#v", request)
		}
		fmt.Fprint(w, `{"valid":true,"jobs":[{"name":"z"},{"name":"a"}],"warnings":["private-test-token"],"merged_yaml":"do not retain this"}`)
	})
	result, err := resolver.Lint(context.Background(), "group/project", []byte("test: {script: echo ok}\n"), "feature")
	if err != nil || !result.Valid || !slices.Equal(result.Jobs, []string{"a", "z"}) || !slices.Equal(result.Warnings, []string{"[REDACTED]"}) {
		t.Fatalf("result=%#v err=%v", result, err)
	}
}

func TestLintRefusesNetworkWithoutExplicitTrustAndOffline(t *testing.T) {
	calls := 0
	resolver := testLintResolver(t, func(http.ResponseWriter, *http.Request) { calls++ })
	resolver.trusted = nil
	if _, err := resolver.Lint(context.Background(), "1", []byte("job: {}"), ""); err == nil || !strings.Contains(err.Error(), "trusted") {
		t.Fatalf("missing trust: %v", err)
	}
	resolver.options.Offline = true
	if _, err := resolver.Lint(context.Background(), "1", []byte("job: {}"), ""); err == nil || !strings.Contains(err.Error(), "offline") {
		t.Fatalf("offline: %v", err)
	}
	if calls != 0 {
		t.Fatal("unauthorized network request")
	}
}

func TestLintRejectsRedirectsMalformedAndOversizeResponses(t *testing.T) {
	for _, test := range []struct {
		name, response string
		status         int
		want           string
	}{
		{"redirect", `private-test-token`, 302, "redirects are not followed"},
		{"malformed", `private-test-token`, 200, "invalid GitLab lint response"},
		{"missing validity", `{"jobs":[]}`, 200, "invalid GitLab lint response"},
		{"missing jobs", `{"valid":true}`, 200, "omitted requested jobs"},
		{"oversize", strings.Repeat("x", MaxSourceBytes+1), 200, "size budget"},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			resolver := testLintResolver(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.Header().Set("Location", "/other")
				w.WriteHeader(test.status)
				fmt.Fprint(w, test.response)
			})
			_, err := resolver.Lint(context.Background(), "1", []byte("job: {}"), "")
			if err == nil || !strings.Contains(err.Error(), test.want) || strings.Contains(err.Error(), "private-test-token") {
				t.Fatalf("error=%v", err)
			}
			if calls != 1 {
				t.Fatalf("redirect followed: %d calls", calls)
			}
		})
	}
}
