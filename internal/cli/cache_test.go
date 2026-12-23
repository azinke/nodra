package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/pkg/storage"
)

func TestCacheExtractRestoresKeyAndRejectsConflicts(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("cache workspace capture requires Linux or Windows")
	}
	dir := t.TempDir()
	source := fmt.Sprintf(`{"version":1,"jobs":[{"id":"build","command":%s,"caches":[{"key":"deps","paths":["bin/","out/"]}]}]}`,
		testCommand(t, "artifacts"))
	if err := os.WriteFile(filepath.Join(dir, "nod.workflow.json"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	if code, stdout, stderr := logInvocation(t, dir, "run", "--format", "json"); code != 0 || !onlyCommandPreviews(stderr) {
		t.Fatalf("run: %d %q %q", code, stdout, stderr)
	}
	code, stdout, stderr := logInvocation(t, dir, "cache", "extract", "deps", "--output", "extracted", "--format", "json")
	if code != 0 || stderr != "" {
		t.Fatalf("extract: %d %q %q", code, stdout, stderr)
	}
	var result struct {
		Data ui.CacheExtraction `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(dir, "extracted")
	if result.Data.Key != "deps" || result.Data.Output != destination || len(result.Data.Files) != 2 {
		t.Fatalf("incorrect extraction result: %s", stdout)
	}
	for _, name := range []string{"bin/tool", "out/nested/result.txt"} {
		if !slices.Contains(result.Data.Files, name) {
			t.Fatalf("missing extracted path %q: %v", name, result.Data.Files)
		}
		data, err := os.ReadFile(filepath.Join(destination, filepath.FromSlash(name)))
		if err != nil || string(data) != name+"\n" {
			t.Fatalf("extracted %s: %q, %v", name, data, err)
		}
	}
	target := filepath.Join(destination, "out", "nested", "result.txt")
	if err := os.WriteFile(target, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	code, stdout, _ = logInvocation(t, dir, "cache", "extract", "deps", "--output", destination, "--format", "json")
	if code != 2 || !strings.Contains(stdout, "already exists") {
		t.Fatalf("conflicting extraction: %d %s", code, stdout)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "keep" {
		t.Fatalf("overwrote a file without --force: %q, %v", data, err)
	}
	code, stdout, stderr = logInvocation(t, dir, "cache", "extract", "deps", "--output", destination, "--force")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "Extracted 2 cache file(s) to "+destination) {
		t.Fatalf("forced extraction: %d %q %q", code, stdout, stderr)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "out/nested/result.txt\n" {
		t.Fatalf("forced extraction did not restore content: %q, %v", data, err)
	}

	config := filepath.Join(dir, "user.yaml")
	if err := os.WriteFile(config, []byte("version: 1\ncache_max_size: 1KiB\n"), 0600); err != nil {
		t.Fatal(err)
	}
	code, stdout, _ = logInvocation(t, dir, "cache", "extract", "deps", "--output", "limited", "--format", "json")
	if code != 3 || !strings.Contains(stdout, "raise cache_max_size") {
		t.Fatalf("extraction beyond the limit: %d %s", code, stdout)
	}
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}

	other := t.TempDir()
	for _, args := range [][]string{
		{}, {"deps"}, {"missing", "--output", "absent"}, {"../bad", "--output", "absent"},
		{"deps", "--workspace", other, "--output", "absent"},
	} {
		code, stdout, _ := logInvocation(t, dir, append([]string{"cache", "extract", "--format", "json"}, args...)...)
		if code != 2 {
			t.Fatalf("extract %v: %d %s", args, code, stdout)
		}
		document(t, stdout, code)
	}
	if _, err := os.Stat(filepath.Join(dir, "absent")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed lookup created a destination: %v", err)
	}
	if code, stdout, _ := logInvocation(t, dir, "cache", "extract", "missing", "--output", "absent", "--format", "json"); !strings.Contains(stdout, storage.ErrNotFound.Error()) {
		t.Fatalf("miss not reported: %d %s", code, stdout)
	}
}
