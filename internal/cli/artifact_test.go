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
	"time"

	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/storage"
	storelocal "github.com/azinke/nodra/pkg/storage/local"
)

func runArtifactJob(t *testing.T, dir string, publish bool) engine.RunResult {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("artifact workspace capture requires Linux or Windows")
	}
	artifacts := ""
	if publish {
		artifacts = `,"artifacts":{"paths":["bin/","out/"]}`
	}
	source := fmt.Sprintf(`{"version":1,"jobs":[{"id":"build","command":%s%s}]}`, testCommand(t, "artifacts"), artifacts)
	if err := os.WriteFile(filepath.Join(dir, "nod.workflow.json"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := logInvocation(t, dir, "run", "--format", "json")
	if code != 0 || !onlyCommandPreviews(stderr) {
		t.Fatalf("run: %d %q %q", code, stdout, stderr)
	}
	var result struct {
		Data engine.RunResult `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatal(err)
	}
	return result.Data
}

func TestArtifactLimitWarningAppearsUnderFailedJob(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("artifact workspace capture requires Linux or Windows")
	}
	dir := t.TempDir()
	source := fmt.Sprintf(`{"version":1,"jobs":[{"id":"build","command":%s,"artifacts":{"paths":["bin/","out/"]}}]}`, testCommand(t, "artifacts"))
	for name, content := range map[string]string{
		"nod.workflow.json": source,
		".nod.yaml":         "version: 1\nartifact_max_total_size: 20B\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	code, stdout, stderr := logInvocation(t, dir, "run")
	jobAt := strings.Index(stdout, "build  Failed")
	warningAt := strings.Index(stdout, "! warning: publish artifacts: artifact limit exceeded")
	if code != 1 || jobAt < 0 || warningAt <= jobAt ||
		!strings.Contains(stdout, "exceeds the total limit of 20 bytes") ||
		strings.Contains(stderr, "[run.warning] (build): publish artifacts: artifact limit exceeded") {
		t.Fatalf("run: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestArtifactExtractRestoresPathsAndRejectsConflicts(t *testing.T) {
	dir := t.TempDir()
	run := runArtifactJob(t, dir, true)
	id := run.Jobs[0].Attempts[0].ID
	if err := os.Remove(filepath.Join(dir, "nod.workflow.json")); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	code, stdout, stderr := logInvocation(t, dir, "artifact", "extract", id[:8],
		"--workspace", other, "--output", "extracted", "--format", "json")
	if code != 0 || stderr != "" {
		t.Fatalf("extract: %d %q %q", code, stdout, stderr)
	}
	var result struct {
		Data ui.ArtifactExtraction `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(dir, "extracted")
	if result.Data.ID != id || result.Data.Output != destination || len(result.Data.Files) != 2 {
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
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(destination, "bin", "tool"))
		if err != nil || info.Mode().Perm() != 0o755 {
			t.Fatalf("executable mode lost: %v, %v", info, err)
		}
	}
	target := filepath.Join(destination, "out", "nested", "result.txt")
	if err := os.WriteFile(target, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	code, stdout, _ = logInvocation(t, dir, "artifact", "extract", id, "--output", destination, "--format", "json")
	if code != 2 || !strings.Contains(stdout, "already exists") {
		t.Fatalf("conflicting extraction: %d %s", code, stdout)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "keep" {
		t.Fatalf("overwrote a file without --force: %q, %v", data, err)
	}
	code, stdout, stderr = logInvocation(t, dir, "artifact", "extract", id, "--output", destination, "--force")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "Extracted 2 artifact file(s) to "+destination) {
		t.Fatalf("forced extraction: %d %q %q", code, stdout, stderr)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "out/nested/result.txt\n" {
		t.Fatalf("forced extraction did not restore content: %q, %v", data, err)
	}
}

func TestArtifactListAndLSAlias(t *testing.T) {
	dir := t.TempDir()
	runArtifactJob(t, dir, false)
	code, stdout, stderr := logInvocation(t, dir, "artifact", "list", "--format", "json")
	if code != 0 || stderr != "" {
		t.Fatalf("list without artifacts: %d %q %q", code, stdout, stderr)
	}
	var result struct {
		Data ui.ArtifactList `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Data.Artifacts) != 0 {
		t.Fatalf("listed unpublished artifacts: %+v", result.Data.Artifacts)
	}
	code, stdout, stderr = logInvocation(t, dir, "artifact", "list")
	if code != 0 || stderr != "" || stdout != "No retained job artifacts\n" {
		t.Fatalf("empty text list: %d %q %q", code, stdout, stderr)
	}

	run := runArtifactJob(t, dir, true)
	code, want, stderr := logInvocation(t, dir, "artifact", "list", "--format", "json")
	if code != 0 || stderr != "" {
		t.Fatalf("list: %d %q %q", code, want, stderr)
	}
	if err := json.Unmarshal([]byte(want), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Data.Artifacts) != 1 {
		t.Fatalf("unexpected artifact list: %+v", result.Data.Artifacts)
	}
	item := result.Data.Artifacts[0]
	if item.ID != run.Jobs[0].Attempts[0].ID || item.Job != "build" || item.RunID != run.ID ||
		item.Attempt != 1 || item.Files != 2 || item.Bytes <= 0 {
		t.Fatalf("incorrect artifact summary: %+v", item)
	}
	code, stdout, stderr = logInvocation(t, dir, "artifact", "list")
	if code != 0 || stderr != "" || !strings.Contains(stdout, item.ID+"  build #1  2 file(s),") {
		t.Fatalf("text list: %d %q %q", code, stdout, stderr)
	}
	code, got, stderr := logInvocation(t, dir, "artifact", "ls", "--format", "json")
	if code != 0 || stderr != "" || got != want {
		t.Fatalf("artifact ls differs from list: code=%d stdout=%s stderr=%s; want %s", code, got, stderr, want)
	}
	if doc := document(t, got, code); doc["command"] != "nod artifact list" {
		t.Fatalf("alias changed canonical command reporting: %v", doc)
	}
}

func TestArtifactExtractMissingExpiredAndCorrupt(t *testing.T) {
	t.Run("missing and invalid", func(t *testing.T) {
		dir := t.TempDir()
		run := runArtifactJob(t, dir, false)
		id := run.Jobs[0].Attempts[0].ID
		for _, args := range [][]string{
			{}, {id}, {id, "--output", ""}, {"../outside", "--output", "extracted"},
			{"abcdef01", "--output", "extracted"}, {id, "--output", "extracted"},
		} {
			code, stdout, _ := logInvocation(t, dir, append([]string{"artifact", "extract", "--format", "json"}, args...)...)
			if code != 2 {
				t.Fatalf("extract %v: %d %s", args, code, stdout)
			}
			document(t, stdout, code)
		}
		if _, err := os.Stat(filepath.Join(dir, "extracted")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("failed lookup created a destination: %v", err)
		}
	})
	for _, kind := range []string{"artifacts", "artifactfiles"} {
		t.Run("corrupt "+kind, func(t *testing.T) {
			dir := t.TempDir()
			run := runArtifactJob(t, dir, true)
			store, err := storelocal.Open(filepath.Join(dir, "state"))
			if err != nil {
				t.Fatal(err)
			}
			records, err := store.List(kind, time.Now())
			if err != nil || len(records) == 0 {
				t.Fatalf("%s records: %v, %v", kind, records, err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			blob := records[0].Blob
			if err := os.WriteFile(filepath.Join(dir, "state", "store", "blobs", blob[:2], blob[2:]), []byte("corrupt"), 0600); err != nil {
				t.Fatal(err)
			}
			code, stdout, _ := logInvocation(t, dir, "artifact", "extract", run.Jobs[0].Attempts[0].ID,
				"--output", "extracted", "--format", "json")
			if code != 3 {
				t.Fatalf("corrupt artifacts extracted: %d %s", code, stdout)
			}
			document(t, stdout, code)
		})
	}

	t.Run("expired", func(t *testing.T) {
		dir := t.TempDir()
		run := runArtifactJob(t, dir, true)
		store, err := storelocal.Open(filepath.Join(dir, "state"))
		if err != nil {
			t.Fatal(err)
		}
		records, err := store.List("artifacts", time.Now())
		if err != nil || len(records) != 1 {
			t.Fatalf("artifact records: %v, %v", records, err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		records[0].Created = time.Now().Add(-48 * time.Hour)
		expireStoredRecord(t, filepath.Join(dir, "state"), records[0], time.Now().Add(-time.Hour))
		code, stdout, _ := logInvocation(t, dir, "artifact", "extract", run.Jobs[0].Attempts[0].ID, "--output", "extracted", "--format", "json")
		if code != 2 || !strings.Contains(stdout, storage.ErrNotFound.Error()) {
			t.Fatalf("expired artifacts extracted: %d %s", code, stdout)
		}
	})
}

func TestArtifactExtractChildPipelineAttempt(t *testing.T) {
	dir := t.TempDir()
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("artifact workspace capture requires Linux or Windows")
	}
	source := fmt.Sprintf(`{"version":1,"jobs":[{"id":"bridge","trigger":{"strategy":"mirror","workflow":{
		"version":1,"jobs":[{"id":"build","command":%s,"artifacts":{"paths":["bin/","out/"]}}]
	}}}]}`, testCommand(t, "artifacts"))
	if err := os.WriteFile(filepath.Join(dir, "nod.workflow.json"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := logInvocation(t, dir, "run", "--format", "json")
	if code != 0 || !onlyCommandPreviews(stderr) {
		t.Fatalf("run child: %d %q %q", code, stdout, stderr)
	}
	var result struct {
		Data engine.RunResult `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Data.Children) != 1 || len(result.Data.Children[0].Jobs) != 1 {
		t.Fatalf("missing child result: %s", stdout)
	}
	id := result.Data.Children[0].Jobs[0].Attempts[0].ID
	code, stdout, stderr = logInvocation(t, dir, "artifact", "extract", id, "--output", "child-artifacts")
	if code != 0 || stderr != "" {
		t.Fatalf("extract child: %d %q %q", code, stdout, stderr)
	}
	data, err := os.ReadFile(filepath.Join(dir, "child-artifacts", "out", "nested", "result.txt"))
	if err != nil || string(data) != "out/nested/result.txt\n" {
		t.Fatalf("child artifact: %q, %v", data, err)
	}
}
