package gitlab

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestProjectArtifactsFindLatestSuccessfulJobAndPinItsID(t *testing.T) {
	var payload bytes.Buffer
	zipped := zip.NewWriter(&payload)
	entry, err := zipped.Create("build/package")
	if err != nil {
		t.Fatal(err)
	}
	_, err = entry.Write([]byte("latest job output"))
	if err != nil {
		t.Fatal(err)
	}
	if err := zipped.Close(); err != nil {
		t.Fatal(err)
	}

	var downloads, listings atomic.Int32
	const host, cdnHost = "gitlab.example", "artifacts.example"
	cdn := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloads.Add(1)
		if r.URL.Path != "/storage/artifact" || r.URL.Query().Get("signature") != "ephemeral" || r.Header.Get("PRIVATE-TOKEN") != "" {
			t.Error("artifact redirect lost its signature or leaked GitLab credentials")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write(payload.Bytes())
	})
	server := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != "private-test-token" {
			t.Error("missing GitLab request credentials")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.EscapedPath() {
		case "/api/v4/projects/group%2Fproject/jobs":
			listings.Add(1)
			query := r.URL.Query()
			if query.Get("scope") != "success" || query.Get("ref") != "release" || query.Get("pagination") != "keyset" || query.Get("per_page") != strconv.Itoa(projectArtifactPageSize) {
				t.Error("unexpected GitLab jobs query")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			jobs := make([]projectArtifactJob, 0, projectArtifactPageSize)
			switch query.Get("cursor") {
			case "":
				query.Set("cursor", "opaque-next")
				w.Header().Set("Link", "<"+r.URL.EscapedPath()+"?"+query.Encode()+">; rel=\"next\"")
				for i := range projectArtifactPageSize {
					jobs = append(jobs, projectArtifactJob{ID: int64(200 - i), Name: "build", Ref: "other", Status: "success"})
				}
			case "opaque-next":
				jobs = []projectArtifactJob{
					{ID: 100, Name: "build", Ref: "release", Status: "failed"},
					{ID: 99, Name: "other", Ref: "release", Status: "success"},
					{ID: 98, Name: "build", Ref: "release", Status: "success"},
					{ID: 97, Name: "build", Ref: "release", Status: "success"},
				}
			default:
				t.Error("unexpected GitLab jobs cursor")
			}
			_ = json.NewEncoder(w).Encode(jobs)
		case "/api/v4/projects/group%2Fproject/jobs/98/artifacts":
			http.Redirect(w, r, "https://"+cdnHost+"/storage/artifact?signature=ephemeral", http.StatusFound)
		default:
			t.Errorf("unexpected GitLab request %q", r.URL.EscapedPath())
			http.NotFound(w, r)
		}
	})
	options := RemoteOptions{
		Endpoint:     "https://" + host + "/",
		TrustedHosts: []string{host, cdnHost}, Tokens: map[string]string{host: "private-test-token"},
	}
	for _, trusted := range []bool{true, false} {
		t.Run(fmt.Sprintf("CDN trust %v", trusted), func(t *testing.T) {
			if !trusted {
				options.TrustedHosts = []string{host}
			}
			resolver, err := NewHTTPSourceResolver(options)
			if err != nil {
				t.Fatal(err)
			}
			resolver.client.Transport = lintRoundTripper(func(request *http.Request) (*http.Response, error) {
				recorder := httptest.NewRecorder()
				if request.URL.Host == cdnHost {
					cdn.ServeHTTP(recorder, request)
				} else {
					server.ServeHTTP(recorder, request)
				}
				response := recorder.Result()
				response.Request = request
				return response, nil
			})
			provider, err := resolver.NewProjectArtifacts(artifact.DefaultLimits())
			if err != nil {
				t.Fatal(err)
			}
			err = provider.RestoreProjectArtifacts(t.Context(), workflow.ProjectArtifact{Project: "42", Ref: "release", JobID: "build"}, t.TempDir())
			if err == nil || !strings.Contains(err.Error(), "full project path") {
				t.Fatalf("invalid GitLab project selector: %v", err)
			}
			source := workflow.ProjectArtifact{Project: "group/project", Ref: "refs/heads/release", JobID: "build"}
			for range 2 {
				root := t.TempDir()
				err := provider.RestoreProjectArtifacts(t.Context(), source, root)
				if !trusted {
					if err == nil || !strings.Contains(err.Error(), "explicitly trusted") {
						t.Fatalf("redirect error = %v", err)
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				file, err := os.ReadFile(filepath.Join(root, "build", "package"))
				if err != nil || string(file) != "latest job output" {
					t.Fatalf("materialized file = %q, %v", file, err)
				}
			}
		})
	}
	if listings.Load() != 4 || downloads.Load() != 2 {
		t.Fatalf("listings = %d, downloads = %d", listings.Load(), downloads.Load())
	}
}

type waitingLookupContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (ctx *waitingLookupContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.waiting) })
	return ctx.Context.Done()
}

func TestProjectArtifactLookupWaiterSurvivesCanceledOwner(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const host = "gitlab.example"
	resolver, err := NewHTTPSourceResolver(RemoteOptions{
		Endpoint: "https://" + host, TrustedHosts: []string{host}, Tokens: map[string]string{host: "private-test-token"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	started := make(chan struct{})
	resolver.client.Transport = lintRoundTripper(func(request *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-request.Context().Done()
			return nil, request.Context().Err()
		}
		recorder := httptest.NewRecorder()
		_, _ = fmt.Fprint(recorder, `[{"id":19,"name":"build","ref":"release","status":"success"}]`)
		return recorder.Result(), nil
	})
	provider, err := resolver.NewProjectArtifacts(artifact.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	const address = "https://gitlab.example/api/v4/projects/group%2Fproject/jobs"
	source := workflow.ProjectArtifact{Project: "group/project", Ref: "release", JobID: "build"}
	ownerCtx, cancelOwner := context.WithCancel(ctx)
	defer cancelOwner()
	ownerResult := make(chan error, 1)
	go func() {
		_, err := provider.job(ownerCtx, source, address)
		ownerResult <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("owner did not start a project lookup")
	}
	waiterCtx := &waitingLookupContext{Context: ctx, waiting: make(chan struct{})}
	type result struct {
		id  int64
		err error
	}
	waiterResult := make(chan result, 1)
	go func() {
		job, err := provider.job(waiterCtx, source, address)
		waiterResult <- result{job.ID, err}
	}()
	select {
	case <-waiterCtx.waiting:
	case <-ctx.Done():
		t.Fatal("waiter did not join the existing lookup")
	}
	cancelOwner()
	select {
	case err := <-ownerResult:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("owner error = %v, want cancellation", err)
		}
	case <-ctx.Done():
		t.Fatal("owner did not return after cancellation")
	}
	select {
	case got := <-waiterResult:
		if got.id != 19 || got.err != nil || calls.Load() != 2 {
			t.Fatalf("waiter lookup = %#v, requests = %d", got, calls.Load())
		}
	case <-ctx.Done():
		t.Fatal("waiter did not resolve the job after owner cancellation")
	}
}
