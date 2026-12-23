package transfer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/storage"
	storagelocal "github.com/azinke/nodra/pkg/storage/local"
	"github.com/azinke/nodra/pkg/workflow"
)

func newFiles(t *testing.T, scope string) *Files {
	t.Helper()
	store, err := storagelocal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	files, err := New(store, scope, artifact.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func write(t *testing.T, root, name, content string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func requireArtifactWorkspaceCapture(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("artifact workspace capture requires Linux or Windows")
	}
}

func TestArtifactsRoundTripBetweenWorkspaces(t *testing.T) {
	requireArtifactWorkspaceCapture(t)
	ctx := context.Background()
	files := newFiles(t, "scope")
	producer, consumer := t.TempDir(), t.TempDir()
	write(t, producer, "out/app", "binary", 0o755)
	write(t, producer, "out/debug.log", "noise", 0o644)
	write(t, producer, "src/main.go", "package main", 0o644)
	identity := engine.JobIdentity{RunID: "run", JobID: "build", Attempt: 1}

	published, err := files.PublishArtifacts(ctx, identity, workflow.ArtifactSpec{Paths: []string{"out/"}, Exclude: []string{"**/*.log"}}, producer)
	if err != nil || !published {
		t.Fatalf("publish = %v, %v", published, err)
	}
	if err := files.RestoreArtifacts(ctx, identity, consumer); err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(consumer, "out", "app")
	if data, err := os.ReadFile(app); err != nil || string(data) != "binary" {
		t.Fatalf("restored app = %q, %v", data, err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(app)
		if err != nil || info.Mode()&0o100 == 0 {
			t.Fatalf("restored app mode = %v, %v", info, err)
		}
	}
	for _, name := range []string{"out/debug.log", "src/main.go"} {
		if _, err := os.Stat(filepath.Join(consumer, filepath.FromSlash(name))); !os.IsNotExist(err) {
			t.Fatalf("%s was transferred: %v", name, err)
		}
	}
	empty, err := files.PublishArtifacts(ctx, engine.JobIdentity{RunID: "run", JobID: "lint", Attempt: 1}, workflow.ArtifactSpec{Paths: []string{"missing/"}}, producer)
	if err != nil || empty {
		t.Fatalf("publish without files = %v, %v", empty, err)
	}
}

func TestDotenvReportsPublishWithoutArtifactPaths(t *testing.T) {
	requireArtifactWorkspaceCapture(t)
	ctx := context.Background()
	files := newFiles(t, "scope")
	producer, consumer := t.TempDir(), t.TempDir()
	write(t, producer, "reports/build.env", "VERSION=2.4\n", 0o644)
	write(t, producer, "reports/other.txt", "not a report", 0o644)
	identity := engine.JobIdentity{RunID: "run", JobID: "build", Attempt: 1}

	published, err := files.PublishArtifacts(ctx, identity, workflow.ArtifactSpec{
		DotenvReports: []string{"reports/*.env"}, Exclude: []string{"reports/*.env"},
	}, producer)
	if err != nil || !published {
		t.Fatalf("publish dotenv report = %v, %v", published, err)
	}

	if err := files.RestoreArtifacts(ctx, identity, consumer); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(consumer, "reports", "build.env")); err != nil || string(data) != "VERSION=2.4\n" {
		t.Fatalf("dotenv report = %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(consumer, "reports", "other.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unselected report file was transferred: %v", err)
	}
}

func TestOpaqueReportsPreserveFilesMetadataAndRetention(t *testing.T) {
	requireArtifactWorkspaceCapture(t)
	ctx := context.Background()
	files := newFiles(t, "scope")
	root := t.TempDir()
	// Deliberately malformed contents: collecting reports must not parse them.
	write(t, root, "reports/test.xml", "not XML", 0o644)
	write(t, root, "reports/coverage.xml", "also not XML", 0o644)
	write(t, root, "reports/ignored.txt", "ordinary excluded file", 0o644)
	public := false
	duration := 48 * time.Hour
	spec := workflow.ArtifactSpec{
		Paths: []string{"reports"}, Exclude: []string{"reports/**"},
		Reports: []artifact.Report{
			{Type: "junit", Paths: []string{"reports/test.xml", "reports/*.xml"}},
			{Type: "coverage_report", Format: "jacoco", Paths: []string{"reports/coverage.xml"}},
		},
		Name: "bundle", ExposeAs: "Tests", Access: "maintainer", Public: &public, ExpireIn: &duration,
	}
	job := engine.JobIdentity{RunID: "run", JobID: "build", Attempt: 1}
	published, err := files.PublishArtifacts(ctx, job, spec, root)
	if err != nil || !published {
		t.Fatalf("publish = %v, %v", published, err)
	}
	stored, err := artifact.Load(ctx, files.store, files.scope, identity(job))
	if err != nil {
		t.Fatal(err)
	}
	want := artifact.Metadata{Name: "bundle", ExposeAs: "Tests", Access: "maintainer", Public: &public,
		Reports: []artifact.Report{
			{Type: "junit", Paths: []string{"reports/coverage.xml", "reports/test.xml"}},
			{Type: "coverage_report", Format: "jacoco", Paths: []string{"reports/coverage.xml"}},
		}}
	if !reflect.DeepEqual(stored.Metadata(), want) ||
		!reflect.DeepEqual(stored.Paths(), []string{"reports/coverage.xml", "reports/test.xml"}) {
		t.Fatalf("stored report metadata = %#v, paths = %v", stored.Metadata(), stored.Paths())
	}
	records, err := files.store.(*storagelocal.Store).List("artifacts", time.Now())
	if err != nil || len(records) != 1 || records[0].Expires.Sub(records[0].Created) != duration {
		t.Fatalf("retention = %+v, %v", records, err)
	}
	metadata := stored.Metadata()
	metadata.Reports[0].Paths[0] = "changed"
	*metadata.Public = true
	if !reflect.DeepEqual(stored.Metadata(), want) {
		t.Fatal("stored metadata is mutable")
	}
}

func TestCachesAreScoped(t *testing.T) {
	ctx := context.Background()
	store, err := storagelocal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	mine, err := New(store, "mine", artifact.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	other, err := New(store, "other", artifact.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	source, target := t.TempDir(), t.TempDir()
	write(t, source, ".deps/lib", "cached", 0o644)
	if err := mine.SaveCache(ctx, workflow.CacheSpec{Key: "deps", Paths: []string{".deps/"}}, source); err != nil {
		t.Fatal(err)
	}
	if found, err := other.RestoreCache(ctx, "deps", target); err != nil || found {
		t.Fatalf("other scope restore = %v, %v", found, err)
	}
	if found, err := mine.RestoreCache(ctx, "deps", target); err != nil || !found {
		t.Fatalf("restore = %v, %v", found, err)
	}
	if data, err := os.ReadFile(filepath.Join(target, ".deps", "lib")); err != nil || string(data) != "cached" {
		t.Fatalf("restored = %q, %v", data, err)
	}
	if _, err := New(store, "", artifact.DefaultLimits()); err == nil {
		t.Fatal("accepted an empty scope")
	}
}

func TestPublishArtifactsEnforcesConfiguredLimits(t *testing.T) {
	requireArtifactWorkspaceCapture(t)
	ctx := context.Background()
	store, err := storagelocal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	producer := t.TempDir()
	for i := range 300 {
		write(t, producer, fmt.Sprintf("site/%03d.html", i), "page", 0o644)
	}
	write(t, producer, "big/a", "12345678", 0o644)
	write(t, producer, "big/b", "12345678", 0o644)
	spec := func(path string) workflow.ArtifactSpec { return workflow.ArtifactSpec{Paths: []string{path}} }
	for i, test := range []struct {
		limits artifact.Limits
		path   string
		hint   string
	}{
		{artifact.DefaultLimits(), "site/", ""},
		{artifact.Limits{Files: 299, FileBytes: 1 << 20, TotalBytes: 1 << 20}, "site/", "raise artifact_max_files"},
		{artifact.Limits{Files: 2, FileBytes: 7, TotalBytes: 1 << 20}, "big/", "raise artifact_max_file_size"},
		{artifact.Limits{Files: 2, FileBytes: 8, TotalBytes: 15}, "big/", "raise artifact_max_total_size"},
		{artifact.Limits{Files: 2, FileBytes: 8, TotalBytes: 16}, "big/", ""},
	} {
		files, err := New(store, "scope", test.limits)
		if err != nil {
			t.Fatal(err)
		}
		published, err := files.PublishArtifacts(ctx, engine.JobIdentity{RunID: "run", JobID: "job", Attempt: i + 1}, spec(test.path), producer)
		ok := test.hint == ""
		if ok != (err == nil && published) || !ok && (!errors.Is(err, artifact.ErrLimit) || !strings.Contains(err.Error(), test.hint)) {
			t.Errorf("%d: publish %s with %+v = %v, %v", i, test.path, test.limits, published, err)
		}
	}
	if _, err := New(store, "scope", artifact.Limits{Files: artifact.MaxFiles + 1, FileBytes: 1, TotalBytes: 1}); err == nil {
		t.Error("accepted limits above the ceiling")
	}
}

// writeLinks creates one link that can be stored and two that cannot.
func writeLinks(t *testing.T, root string) {
	t.Helper()
	write(t, root, "out/app", "binary", 0o755)
	for name, target := range map[string]string{
		"out/current": "app", "out/escape": "../../x", "out/root": filepath.Join(root, "out", "app"),
	} {
		if err := os.Symlink(filepath.FromSlash(target), filepath.Join(root, filepath.FromSlash(name))); err != nil {
			t.Skipf("symbolic links unavailable: %v", err)
		}
	}
}

// checkLinks verifies the restored links and the warning of writeLinks.
func checkLinks(t *testing.T, root string, warning error) {
	t.Helper()
	const want = `some entries were skipped: "out/escape" is a symbolic link that is absolute or may leave the workspace (links skipped: 2)`
	if !errors.Is(warning, engine.ErrEntriesSkipped) || warning.Error() != want {
		t.Errorf("warning = %v, want %s", warning, want)
	}
	if target, err := os.Readlink(filepath.Join(root, "out", "current")); err != nil || target != "app" {
		t.Errorf("restored link -> %q, %v", target, err)
	}
	for _, name := range []string{"escape", "root"} {
		if _, err := os.Lstat(filepath.Join(root, "out", name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("restored %s: %v", name, err)
		}
	}
}

func TestArtifactsKeepLinksAndReportSkippedOnes(t *testing.T) {
	requireArtifactWorkspaceCapture(t)
	ctx := context.Background()
	files := newFiles(t, "scope")
	producer := t.TempDir()
	writeLinks(t, producer)
	for name, spec := range map[string]workflow.ArtifactSpec{
		"paths":     {Paths: []string{"out/"}},
		"untracked": {Untracked: true},
	} {
		job := engine.JobIdentity{RunID: "run", JobID: name, Attempt: 1}
		published, warning := files.PublishArtifacts(ctx, job, spec, producer)
		if !published {
			t.Fatalf("%s: publish = %v", name, warning)
		}
		consumer := t.TempDir()
		if err := files.RestoreArtifacts(ctx, job, consumer); err != nil {
			t.Fatal(err)
		}
		checkLinks(t, consumer, warning)
		if _, err := files.ReadArtifact(ctx, job, "out/current", 1<<10); err == nil || !strings.Contains(err.Error(), "symbolic link") {
			t.Errorf("%s: read link as a child source = %v", name, err)
		}
	}
	// Reports contain regular files only.
	job := engine.JobIdentity{RunID: "run", JobID: "report", Attempt: 1}
	if published, err := files.PublishArtifacts(ctx, job, workflow.ArtifactSpec{DotenvReports: []string{"out/current"}}, producer); published || err != nil {
		t.Errorf("publish link as a report = %v, %v", published, err)
	}
	job.JobID = "unsafe"
	if published, err := files.PublishArtifacts(ctx, job, workflow.ArtifactSpec{Paths: []string{"out/root"}}, producer); published || !errors.Is(err, engine.ErrEntriesSkipped) {
		t.Errorf("publish only a skipped link = %v, %v", published, err)
	}
}

func TestCachesKeepLinksAndReportSkippedOnes(t *testing.T) {
	ctx := context.Background()
	files := newFiles(t, "scope")
	source, target := t.TempDir(), t.TempDir()
	writeLinks(t, source)
	warning := files.SaveCache(ctx, workflow.CacheSpec{Key: "deps", Paths: []string{"out/"}}, source)
	if found, err := files.RestoreCache(ctx, "deps", target); err != nil || !found {
		t.Fatalf("restore = %v, %v", found, err)
	}
	checkLinks(t, target, warning)
}

func TestCacheLimitNamesSetting(t *testing.T) {
	ctx := context.Background()
	store, err := storagelocal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	open := func(limit int64) *Files {
		t.Helper()
		files, err := NewWithLimits(store, "scope", artifact.DefaultLimits(), 1<<20, limit)
		if err != nil {
			t.Fatal(err)
		}
		return files
	}
	source, target := t.TempDir(), t.TempDir()
	write(t, source, "deps/lib", strings.Repeat("x", 8<<10), 0o644)
	spec := workflow.CacheSpec{Key: "deps", Paths: []string{"deps/"}}
	check := func(operation string, err error) {
		t.Helper()
		if !errors.Is(err, storage.ErrCacheTooLarge) || !strings.Contains(err.Error(), "raise cache_max_size") {
			t.Errorf("%s = %v", operation, err)
		}
	}
	check("save", open(4<<10).SaveCache(ctx, spec, source))
	if err := open(64<<10).SaveCache(ctx, spec, source); err != nil {
		t.Fatal(err)
	}
	_, err = open(4<<10).RestoreCache(ctx, "deps", target)
	check("restore", err)
	if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
		t.Errorf("rejected cache wrote %v, %v", entries, err)
	}
	if hint := CacheLimitHint(storage.ErrCacheTooLarge, storage.MaxCacheBytesCeiling); !strings.Contains(hint, "hard ceiling") {
		t.Errorf("hint at the ceiling = %q", hint)
	}
	if _, err := NewWithLimits(store, "scope", artifact.DefaultLimits(), 1<<20, storage.MaxCacheBytesCeiling+1); err == nil {
		t.Error("accepted a cache limit above the ceiling")
	}
}

func TestUntrackedFilesAndArtifactExcludes(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("ignored/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "out"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "out", "keep.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "out", "skip.log"), []byte("skip"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "ignored"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "ignored", "hidden.txt"), []byte("hidden"), 0o600); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("git", "-C", root, "init", "-q")
	if err := command.Run(); err != nil {
		t.Skipf("git unavailable: %v", err)
	}

	untracked, err := untrackedFiles(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	got, err := mergeArtifactFiles(context.Background(), nil, untracked, []string{"**/*.log"}, 100)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{".gitignore", "out/keep.txt"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("untracked selection = %v, want %v (all = %v)", got, want, untracked)
	}
}
