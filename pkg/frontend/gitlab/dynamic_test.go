package gitlab_test

import (
	"context"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestDynamicChildDefersCompilationAndChecksAncestorArtifacts(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `generate:
  script: echo generate
  artifacts:
    paths: [child.yml, marker]
bridge:
  needs: [generate]
  variables:
    PARENT: $CI_PIPELINE_ID
  trigger:
    include:
      - artifact: child.yml
        job: generate
    strategy: mirror
`)
	parentID := strings.Repeat("a", 32)
	result := loadWithRequest(t, root, engine.LoadRequest{RunID: parentID})
	if result.Workflow.Len() != 2 || result.ChildLoader == nil {
		t.Fatalf("dynamic parent: %#v", result.Diagnostics)
	}
	bridge, _ := result.Workflow.Job("bridge")
	if bridge.Trigger.Workflow != nil || bridge.Trigger.Source == nil {
		t.Fatal("dynamic child was not deferred")
	}
	child, err := result.ChildLoader.LoadChild(context.Background(), *bridge.Trigger.Source, bridge.Trigger.RunID, []engine.ChildSourceFile{
		{Source: bridge.Trigger.Source.Artifacts[0], Data: []byte(`child:
  needs:
    - pipeline: $PARENT
      job: generate
  script: cat marker
`)},
	})
	if err != nil || child.Workflow.Len() != 1 {
		t.Fatalf("child=%#v err=%v", child.Diagnostics, err)
	}
	job, _ := child.Workflow.Job("child")
	if job.Artifacts == nil || len(job.Artifacts.Upstream) != 1 || job.Artifacts.Upstream[0].RunID != parentID {
		t.Fatalf("ancestor artifacts were lost: %#v", job.Artifacts)
	}
}

func TestDynamicChildRejectsUnorderedAndInvalidSources(t *testing.T) {
	for _, source := range []string{
		"artifact: child.yml\n        job: missing",
		"artifact: ../child.yml\n        job: generate",
	} {
		t.Run(source, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", `generate:
  script: echo generate
  artifacts:
    paths: [child.yml]
bridge:
  trigger:
    include:
      - `+source+"\n")
			result := load(t, root, ".gitlab-ci.yml")
			found := false
			for _, item := range result.Diagnostics {
				found = found || item.Severity == workflow.SeverityError
			}
			if !found {
				t.Fatalf("accepted invalid child source: %#v", result)
			}
		})
	}
}
