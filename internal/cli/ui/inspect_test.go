package ui

import (
	"bytes"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestInspectRendersDependencyPoliciesAndSanitizesText(t *testing.T) {
	var stdout bytes.Buffer
	reporter, err := New(Options{Stdout: &stdout})
	if err != nil {
		t.Fatal(err)
	}
	defer reporter.Close()
	content := InspectContent{
		ID: "abcd", RunID: "1234", Status: engine.StatusSuccess,
		Job: engine.JobSnapshot{
			ID: "test\x1b[31m", Backend: "local", Image: "alpine:3.20\x1b[31m", ManualConfirmation: "Confirm\nnow",
			Dependencies: []workflow.Dependency{
				{JobID: "build\x1b[31m"},
				{JobID: "cleanup", Condition: workflow.Always, Optional: true},
				{JobID: "recovery", Condition: workflow.OnFailure, AnyOf: true},
			},
		},
		ArtifactManifestRetained: true,
		Artifacts:                []ArtifactFile{{Path: "out/result.txt", Size: 12}, {Path: "out/latest", Size: 10, Symlink: true}},
	}
	if err := reporter.Finish(Outcome{Version: 1, Command: "nod inspect", Data: content}); err != nil {
		t.Fatal(err)
	}
	got := stdout.String()
	for _, want := range []string{
		"Job: test\n", "Image: alpine:3.20\n", "Confirmation: Confirm now\n",
		"  - build (on success)\n", "  - cleanup (on always, optional)\n", "  - recovery (on failure, any of)\n",
		"Artifacts:\n  - out/result.txt (12 bytes)\n  - out/latest (symbolic link)\n",
		"Extract: nod artifact extract abcd --output DIR\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "\x1b") {
		t.Fatalf("inspection contains terminal escapes: %q", got)
	}
}
