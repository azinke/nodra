package pages

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/storage"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
	"github.com/azinke/nodra/pkg/workflow"
)

type snapshot struct {
	identity artifact.Identity
	files    map[string]string
}

func (s snapshot) Identity() artifact.Identity { return s.identity }
func (s snapshot) Paths() []string {
	paths := make([]string, 0, len(s.files))
	for name := range s.files {
		paths = append(paths, name)
	}
	sort.Strings(paths)
	return paths
}
func (s snapshot) Size(name string) (int64, bool) {
	data, ok := s.files[name]
	return int64(len(data)), ok
}
func (s snapshot) Digest(name string) ([32]byte, bool) {
	data, ok := s.files[name]
	return sha256.Sum256([]byte(data)), ok
}
func (s snapshot) Copy(_ context.Context, name string, dst io.Writer) error {
	_, err := io.WriteString(dst, s.files[name])
	return err
}

func openStore(t *testing.T) *storelocal.Store {
	t.Helper()
	store, err := storelocal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func publish(t *testing.T, store *storelocal.Store, scope string, spec workflow.Pages, files map[string]string) Deployment {
	t.Helper()
	deployment, err := Publish(context.Background(), store, scope, snapshot{
		identity: artifact.Identity{RunID: "run", JobID: "pages", Attempt: 1}, files: files,
	}, spec)
	if err != nil {
		t.Fatal(err)
	}
	return deployment
}

func unindexedPublish(t *testing.T, store *storelocal.Store, scope string, spec workflow.Pages, created, expires time.Time, content string) Deployment {
	t.Helper()
	id, err := randomID()
	if err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	file, err := writer.Create("index.html")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(file, content); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(metadata{
		Version: metadataVersion, ScopeDigest: ScopeDigest(scope), PathPrefix: spec.PathPrefix,
		Publish: spec.Publish, Expires: expires, RunID: "run", Job: "pages", Attempt: 1,
		Files: 1, Bytes: int64(len(content)),
	})
	if err != nil {
		t.Fatal(err)
	}
	record, err := storage.Publish(store, storage.Record{
		Version: 1, Kind: Kind, ID: id, Created: created, Retain: true, Metadata: data,
	}, &archive)
	if err != nil {
		t.Fatal(err)
	}
	deployment, err := decode(record, scope)
	if err != nil {
		t.Fatal(err)
	}
	return deployment
}

func TestPublishSupersedeAndRemove(t *testing.T) {
	store := openStore(t)
	first := publish(t, store, "a", workflow.Pages{Publish: "public"}, map[string]string{"public/index.html": "one", "other.txt": "x"})
	if first.Files != 1 || first.Bytes != 3 || !first.Expires.IsZero() {
		t.Fatalf("first = %#v", first)
	}
	second := publish(t, store, "a", workflow.Pages{Publish: "public"}, map[string]string{"public/index.html": "two"})
	review := publish(t, store, "a", workflow.Pages{Publish: "public", PathPrefix: "mr-1", ExpireIn: time.Hour},
		map[string]string{"public/index.html": "review"})
	publish(t, store, "b", workflow.Pages{Publish: "public"}, map[string]string{"public/index.html": "other workspace"})
	if lifetime := review.Expires.Sub(review.Created); lifetime < time.Hour || lifetime > time.Hour+time.Minute {
		t.Fatalf("review expiry = %#v", review)
	}
	if _, err := Publish(context.Background(), store, "a", snapshot{identity: artifact.Identity{RunID: "r", JobID: "j", Attempt: 1},
		files: map[string]string{"publicity/x": "x"}}, workflow.Pages{Publish: "public"}); !errors.Is(err, ErrEmptySite) {
		t.Fatalf("empty site error = %v", err)
	}

	active, err := List(store, "a", store.Now())
	if err != nil || len(active) != 2 || active[0].ID != second.ID || active[1].ID != review.ID {
		t.Fatalf("active = %#v, %v", active, err)
	}
	// Publishing retires the replaced deployment, so it can never return.
	if record, err := store.Lookup(Kind, first.ID, time.Time{}); err != nil || record.Expires.IsZero() || record.Expires.After(store.Now()) {
		t.Fatalf("superseded deployment not retired: %#v, %v", record, err)
	}
	if superseded, err := Superseded(store, store.Now()); err != nil || len(superseded) != 0 {
		t.Fatalf("superseded = %#v, %v", superseded, err)
	}
	if _, err := Find(store, "b", review.ID[:12], store.Now()); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("found deployment of another workspace: %v", err)
	}
	site, err := Open(context.Background(), store, active[0])
	if err != nil {
		t.Fatal(err)
	}
	if data, err := site.Read("index.html"); err != nil || string(data) != "two" || site.Has("other.txt") {
		t.Fatalf("site content = %q, %v", data, err)
	}
	if err := Remove(context.Background(), store, active[0]); err != nil {
		t.Fatal(err)
	}
	if active, err := List(store, "a", store.Now()); err != nil || len(active) != 1 || active[0].ID != review.ID {
		t.Fatalf("replaced deployment came back after removal: %#v, %v", active, err)
	}
}

func TestRetireHandlesLateOlderPublisher(t *testing.T) {
	store := openStore(t)
	newer := publish(t, store, "a", workflow.Pages{Publish: "public"}, map[string]string{"public/index.html": "new"})
	// An older publisher that commits after the newer one retired the rest.
	id, _ := randomID()
	metadata := []byte(`{"version":1,"scope_digest":"` + ScopeDigest("a") + `","publish":"public","run_id":"r","job":"j","attempt":1,"files":1,"bytes":3}`)
	record, err := storage.Publish(store, storage.Record{Version: 1, Kind: Kind, ID: id, Created: newer.Created.Add(-time.Minute), Metadata: metadata},
		strings.NewReader("zip"))
	if err != nil {
		t.Fatal(err)
	}
	late, err := decode(record, "a")
	if err != nil {
		t.Fatal(err)
	}
	if err := retire(store, late); err != nil {
		t.Fatal(err)
	}
	active, err := List(store, "a", store.Now().Add(time.Second))
	if err != nil || len(active) != 1 || active[0].ID != newer.ID {
		t.Fatalf("late publisher was not retired: %#v, %v", active, err)
	}
}

func TestGenerationPreventsResurrectionAfterRemoval(t *testing.T) {
	storePath := t.TempDir()
	store, err := storelocal.Open(storePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	old := publish(t, store, "a", workflow.Pages{Publish: "public"},
		map[string]string{"public/index.html": "old"})
	newer := unindexedPublish(t, store, "a", workflow.Pages{Publish: "public"},
		old.Created.Add(time.Second), time.Time{}, "new")
	if err := Remove(context.Background(), store, newer); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = storelocal.Open(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if active, err := List(store, "a", store.Now()); err != nil || len(active) != 0 {
		t.Fatalf("removed deployment revealed its predecessor: %#v, %v", active, err)
	}
	if _, err := store.PruneSelected(store.Now().Add(24*time.Hour), storage.PruneOptions{Kinds: []string{Kind}}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = storelocal.Open(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if active, err := List(store, "a", store.Now()); err != nil || len(active) != 0 {
		t.Fatalf("pruning removed generation guard: %#v, %v", active, err)
	}
}

func TestCommittedDeploymentPreventsResurrectionBeforeGenerationUpdate(t *testing.T) {
	storePath := t.TempDir()
	store, err := storelocal.Open(storePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	old := publish(t, store, "a", workflow.Pages{Publish: "public"},
		map[string]string{"public/index.html": "old"})
	expires := store.Now().Add(time.Hour)
	newer := unindexedPublish(t, store, "a", workflow.Pages{Publish: "public"},
		old.Created.Add(time.Second), expires, "new")
	if active, err := List(store, "a", store.Now()); err != nil || len(active) != 1 || active[0].ID != newer.ID {
		t.Fatalf("committed deployment was not selected: %#v, %v", active, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = storelocal.Open(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if active, err := List(store, "a", expires.Add(time.Second)); err != nil || len(active) != 0 {
		t.Fatalf("expired deployment revealed its predecessor: %#v, %v", active, err)
	}
	if err := EnsureGenerations(store, expires.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := store.ExpireRecord(Kind, newer.ID, expires.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := store.Prune(expires.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if active, err := List(store, "a", expires.Add(time.Second)); err != nil || len(active) != 0 {
		t.Fatalf("storage cleanup revealed its predecessor: %#v, %v", active, err)
	}
}

func TestHandlerFollowsGitLabResolution(t *testing.T) {
	store := openStore(t)
	publish(t, store, "a", workflow.Pages{Publish: "public"}, map[string]string{
		"public/index.html":         "home",
		"public/about.html":         "about",
		"public/docs/index.html":    "docs",
		"public/404.html":           "missing",
		"public/app.js":             "plain",
		"public/app.js.gz":          "gzipped",
		"public/data.json":          "{}",
		"public/assets/x/index.htm": "no index.html",
		"public/info.html":          "info page",
		"public/info/details.html":  "details",
	})
	publish(t, store, "a", workflow.Pages{Publish: "out", PathPrefix: "mr-1"}, map[string]string{"out/index.html": "review"})
	handler, err := NewHandler(store, "a", "/project")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		method, path, encoding string
		status                 int
		body, location         string
	}{
		{path: "/project", status: http.StatusFound, location: "/project/"},
		{path: "/project/", status: http.StatusOK, body: "home"},
		{path: "/project/about", status: http.StatusOK, body: "about"},
		{path: "/project/docs", status: http.StatusFound, location: "/project/docs/"},
		{path: "/project/docs/", status: http.StatusOK, body: "docs"},
		{path: "/project/mr-1", status: http.StatusFound, location: "/project/mr-1/"},
		{path: "/project/mr-1/", status: http.StatusOK, body: "review"},
		{path: "/project/mr-1/nope", status: http.StatusNotFound, body: "missing"},
		{path: "/project/assets/x/", status: http.StatusNotFound, body: "missing"},
		{path: "/project/info", status: http.StatusFound, location: "/project/info/"},
		{path: "/project/info/", status: http.StatusNotFound, body: "missing"},
		{path: "/project/../secret", status: http.StatusNotFound},
		{path: "/elsewhere/", status: http.StatusNotFound},
		{path: "/project/app.js", encoding: "br, gzip", status: http.StatusOK, body: "gzipped"},
		{path: "/project/app.js", encoding: "gzip;q=0", status: http.StatusOK, body: "plain"},
		{method: http.MethodPost, path: "/project/", status: http.StatusMethodNotAllowed},
	} {
		method := test.method
		if method == "" {
			method = http.MethodGet
		}
		request := httptest.NewRequest(method, "http://localhost/", nil)
		request.URL.Path = test.path
		if test.encoding != "" {
			request.Header.Set("Accept-Encoding", test.encoding)
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != test.status || test.body != "" && recorder.Body.String() != test.body ||
			recorder.Header().Get("Location") != test.location {
			t.Errorf("%s %s = %d %q location=%q", method, test.path, recorder.Code, recorder.Body.String(), recorder.Header().Get("Location"))
		}
		if test.path == "/project/app.js" && (recorder.Header().Get("Vary") != "Accept-Encoding" ||
			(test.body == "gzipped") != (recorder.Header().Get("Content-Encoding") == "gzip") ||
			!strings.Contains(recorder.Header().Get("Content-Type"), "javascript")) {
			t.Errorf("encoding headers for %q: %#v", test.encoding, recorder.Header())
		}
	}
}

func TestHandlerDoesNotFallBackFromUnreadableReplacement(t *testing.T) {
	store := openStore(t)
	publish(t, store, "a", workflow.Pages{Publish: "public"}, map[string]string{"public/index.html": "old"})
	id, _ := randomID()
	if err := persistGeneration(context.Background(), store, Deployment{
		ID: id, Created: store.Now().Add(time.Second), scope: ScopeDigest("a"),
	}); err != nil {
		t.Fatal(err)
	}
	metadata := []byte(`{"version":1,"scope_digest":"` + ScopeDigest("a") + `","publish":"public","run_id":"r","job":"j","attempt":1,"files":1,"bytes":3}`)
	if _, err := storage.Publish(store, storage.Record{Version: 1, Kind: Kind, ID: id, Created: store.Now().Add(time.Second), Metadata: metadata},
		strings.NewReader("not a zip")); err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(store, "a", "/")
	if err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "http://localhost/", nil))
	if recorder.Code != http.StatusNotFound || strings.Contains(recorder.Body.String(), "old") {
		t.Fatalf("served %d %q from a replaced deployment", recorder.Code, recorder.Body.String())
	}
}

func TestCanceledLoadDoesNotHideDeployments(t *testing.T) {
	store := openStore(t)
	publish(t, store, "a", workflow.Pages{Publish: "public"}, map[string]string{"public/index.html": "home"})
	handler, err := NewHandler(store, "a", "/")
	if err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := handler.Deployments(canceled); err == nil {
		t.Fatal("canceled load succeeded")
	}
	if deployments, err := handler.Deployments(context.Background()); err != nil || len(deployments) != 1 {
		t.Fatalf("deployments after canceled load = %v, %v", deployments, err)
	}
}

func TestOpenRejectsUnsafeArchives(t *testing.T) {
	store := openStore(t)
	for _, name := range []string{"../escape", "/abs", "a//b", "dir/"} {
		var archive bytes.Buffer
		writer := zip.NewWriter(&archive)
		if _, err := writer.Create(name); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		id, _ := randomID()
		metadata := []byte(`{"version":1,"scope_digest":"` + ScopeDigest("a") + `","publish":"public","run_id":"r","job":"j","attempt":1,"files":1,"bytes":0}`)
		record, err := storage.Publish(store, storage.Record{Version: 1, Kind: Kind, ID: id, Created: store.Now(), Metadata: metadata}, &archive)
		if err != nil {
			t.Fatal(err)
		}
		deployment, err := decode(record, "a")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Open(context.Background(), store, deployment); err == nil {
			t.Errorf("accepted archive entry %q", name)
		}
	}
}

func TestNormalizeBasePath(t *testing.T) {
	for input, want := range map[string]string{"": "/", "/": "/", "/a": "/a/", "/a/b/": "/a/b/"} {
		if got, err := NormalizeBasePath(input); err != nil || got != want {
			t.Errorf("NormalizeBasePath(%q) = %q, %v", input, got, err)
		}
	}
	for _, input := range []string{"a", "/../x", "/a/./b", "/a?b", "/a%2f"} {
		if _, err := NormalizeBasePath(input); err == nil {
			t.Errorf("accepted base path %q", input)
		}
	}
}

type oversizedSnapshot struct{ snapshot }

func (oversizedSnapshot) Size(string) (int64, bool) { return MaxSiteBytes/2 + 1, true }

func TestPublishRejectsSitesBeyondTheSiteLimit(t *testing.T) {
	source := oversizedSnapshot{snapshot{identity: artifact.Identity{RunID: "run", JobID: "pages", Attempt: 1},
		files: map[string]string{"public/a.bin": "a", "public/b.bin": "b", "other.bin": "c"}}}
	_, err := Publish(context.Background(), openStore(t), "a", source, workflow.Pages{Publish: "public"})
	if err == nil || !strings.Contains(err.Error(), "site limit") {
		t.Fatalf("oversized site error = %v", err)
	}
}

func TestPublishUsesConfiguredSiteLimit(t *testing.T) {
	source := oversizedSnapshot{snapshot{identity: artifact.Identity{RunID: "run", JobID: "pages", Attempt: 1},
		files: map[string]string{"public/a.bin": "a", "public/b.bin": "b"}}}
	_, err := PublishWithLimit(context.Background(), openStore(t), "a", source, workflow.Pages{Publish: "public"}, MaxSiteBytes+2)
	if err != nil {
		t.Fatalf("publish site within configured limit: %v", err)
	}
}

type linkedSnapshot struct{ snapshot }

func (linkedSnapshot) Symlink(name string) bool { return strings.HasSuffix(name, "link.html") }

func TestPublishOmitsSymbolicLinks(t *testing.T) {
	source := linkedSnapshot{snapshot{identity: artifact.Identity{RunID: "run", JobID: "pages", Attempt: 1},
		files: map[string]string{"public/index.html": "home", "public/link.html": "index.html"}}}
	deployment, err := Publish(context.Background(), openStore(t), "a", source, workflow.Pages{Publish: "public"})
	if err != nil || deployment.Files != 1 {
		t.Fatalf("deployment = %+v, %v", deployment, err)
	}
}
