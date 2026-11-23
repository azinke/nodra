package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
)

func TestJSONLinesEventsAndOutcome(t *testing.T) {
	var stdout, stderr bytes.Buffer
	reporter, err := New(Options{Stdout: &stdout, Stderr: &stderr, Format: "jsonl"})
	if err != nil {
		t.Fatal(err)
	}
	defer reporter.Close()
	event := engine.Event{
		RunID: "child", ParentRunID: "parent", ParentJobID: "trigger", Sequence: 7,
		Type: engine.EventJobAttemptFinished, JobID: "test", Attempt: 2,
		Status: engine.StatusSuccess, Message: "internal detail", ArtifactScope: "private scope",
	}
	if err := reporter.Emit(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	var emitted runEvent
	if err := json.Unmarshal(stdout.Bytes(), &emitted); err != nil {
		t.Fatal(err)
	}
	if emitted.Sequence != 7 || emitted.ParentJobID != "trigger" || emitted.ExitCode == nil || *emitted.ExitCode != 0 {
		t.Fatalf("unexpected live event: %+v", emitted)
	}
	if strings.Contains(stdout.String(), "private scope") || strings.Contains(stdout.String(), "internal detail") {
		t.Fatalf("internal fields reached stdout: %s", &stdout)
	}
	if err := reporter.Finish(Outcome{Version: 1, Command: "nod run"}); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(stdout.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected event and result: %s", &stdout)
	}
	var result struct {
		Type string `json:"type"`
		Outcome
	}
	if err := json.Unmarshal([]byte(lines[1]), &result); err != nil {
		t.Fatal(err)
	}
	if result.Type != "result" || result.Command != "nod run" || stderr.Len() != 0 {
		t.Fatalf("unexpected result or stderr: %+v %q", result, &stderr)
	}
}
