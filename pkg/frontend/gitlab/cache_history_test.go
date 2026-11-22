package gitlab_test

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/frontend/gitlab"
)

func TestCacheFilesCommitsUsesTypedSourceHistory(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `job:
  script: echo ok
  cache:
    paths: [cache/]
    key:
      prefix: deps
      files_commits: [base.txt, missing.txt]
`)
	commits := []string{strings.Repeat("a", 40)}
	history := func(_ context.Context, sourceRoot string, paths []string) ([]string, error) {
		if sourceRoot != canonicalPath(t, root) || !reflect.DeepEqual(paths, []string{"base.txt", "missing.txt"}) {
			t.Fatalf("source callback arguments: %q %q", sourceRoot, paths)
		}
		return commits, nil
	}
	load := func(frontend gitlab.Frontend) engine.LoadResult {
		t.Helper()
		result, err := frontend.Load(context.Background(), engine.LoadRequest{File: filepath.Join(root, ".gitlab-ci.yml"), Workspace: root})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	first := load(gitlab.Frontend{GitHistory: history})
	if len(first.Diagnostics) != 0 {
		t.Fatalf("diagnostics: %#v", first.Diagnostics)
	}
	job, _ := first.Workflow.Job("job")
	initial := job.Caches[0].Key
	commits = []string{strings.Repeat("b", 40)}
	second := load(gitlab.Frontend{GitHistory: history})
	job, _ = second.Workflow.Job("job")
	if job.Caches[0].Key == initial || !strings.HasPrefix(job.Caches[0].Key, "deps-") {
		t.Fatalf("cache history key did not change: %q", job.Caches[0].Key)
	}
	commits = nil
	fallback := load(gitlab.Frontend{GitHistory: history})
	job, _ = fallback.Workflow.Job("job")
	if job.Caches[0].Key != "deps-default" {
		t.Fatalf("fallback key: %q", job.Caches[0].Key)
	}
	for _, frontend := range []gitlab.Frontend{
		{},
		{GitHistory: func(context.Context, string, []string) ([]string, error) { return nil, errors.New("history missing") }},
		{GitHistory: func(context.Context, string, []string) ([]string, error) { return []string{"invalid"}, nil }},
	} {
		result := load(frontend)
		if len(result.Diagnostics) == 0 || !strings.Contains(result.Diagnostics[0].Message, "files_commits") {
			t.Fatalf("missing/invalid history should be diagnosed: %#v", result.Diagnostics)
		}
	}
	write(t, root, ".gitlab-ci.yml", "job:\n  script: echo ok\n  cache:\n    paths: [cache/]\n    key: {files: [a], files_commits: [b]}\n")
	result := load(gitlab.Frontend{GitHistory: history})
	if len(result.Diagnostics) == 0 || !strings.Contains(result.Diagnostics[0].Message, "cannot combine") {
		t.Fatalf("exclusive key kinds: %#v", result.Diagnostics)
	}
}
