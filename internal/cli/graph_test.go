package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/storage"
)

func TestGraphResolvesCurrentPlanWithoutRunningAndReplaysStoredRun(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nod.workflow.json")
	source := fmt.Sprintf(`{"version":1,"jobs":[
		{"id":"build","command":%s},
		{"id":"test","dependencies":[{"job":"build","condition":"success"}],"command":%s}
	]}`, testCommand(t, "output"), testCommand(t, "output"))
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := logInvocation(t, dir, "graph")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "Waiting") ||
		!strings.Contains(stdout, "│") || strings.Contains(stdout, "tool-output") || strings.Contains(stdout, "Run ") {
		t.Fatalf("current graph: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	code, stdout, stderr = logInvocation(t, dir, "run", "--format", "json")
	if code != 0 {
		t.Fatalf("run: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	var result struct {
		Data engine.RunResult `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{result.Data.ID[:2], result.Data.ID[:3], result.Data.ID} {
		code, stdout, stderr = logInvocation(t, dir, "graph", prefix)
		if code != 0 || stderr != "" || strings.Count(stdout, "Done") != 2 || !strings.Contains(stdout, "│") ||
			strings.Contains(stdout, "exit 0") || strings.Contains(stdout, "log:") {
			t.Fatalf("stored graph %s: code=%d stdout=%q stderr=%q", prefix, code, stdout, stderr)
		}
		for _, job := range result.Data.Jobs {
			last := job.Attempts[len(job.Attempts)-1]
			if !strings.Contains(stdout, " · id "+last.ID[:8]) {
				t.Errorf("stored graph omits job ID %s: %q", last.ID, stdout)
			}
		}
	}
	code, stdout, stderr = logInvocation(t, dir, "graph", result.Data.ID[:2], "--format", "json")
	if code != 0 {
		t.Fatalf("JSON graph: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	var snapshot struct {
		Data storage.RunSnapshot `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.Data.ID != result.Data.ID || snapshot.Data.Result == nil || len(snapshot.Data.Plan.Jobs) != 2 ||
		strings.Contains(stdout, `"command":{`) || strings.Contains(stdout, "NODRA_CLI_HELPER") {
		t.Fatalf("invalid or sensitive stored graph: %s", stdout)
	}
}

func TestGraphIDFailuresAndInteractiveLogRequireTerminal(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{
		{"graph", "a"},
		{"graph", "zz"},
		{"graph", "abcd"},
		{"log", "show", "ab", "--interactive"},
		{"log", "show", "ab", "--interactive", "--format", "json"},
	} {
		code, stdout, stderr := logInvocation(t, dir, args...)
		if code != 2 || stdout == "" && stderr == "" {
			t.Fatalf("%v: code=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}
}
