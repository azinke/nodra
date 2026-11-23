package gitlab_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	frontend "github.com/azinke/nodra/pkg/frontend/gitlab"
)

func TestExplainPreservesExcludedJobsAndVisitedRules(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `excluded:
  image: "$REGISTRY/$$LITERAL"
  script: echo test
  rules:
    - if: $MISSING
      exists: [unused]
    - if: $MISSING == "repeat"
    - when: never
included:
  image: "$IMAGE"
  script: echo okay
  rules:
    - if: $PRESENT
      variables: {IMAGE: alpine}
    - when: never
`)
	request := engine.LoadRequest{File: ".gitlab-ci.yml", Workspace: root, Offline: true, Explain: true, Variables: map[string]string{"PRESENT": "private-value"}}
	result, err := (frontend.Frontend{}).Load(context.Background(), request)
	if err != nil || len(result.Diagnostics) > 0 {
		t.Fatalf("load: %v %#v", err, result.Diagnostics)
	}
	if len(result.Explanations) != 2 {
		t.Fatalf("explanations: %#v", result.Explanations)
	}
	excluded, included := result.Explanations[0], result.Explanations[1]
	if excluded.Included || excluded.JobID != "excluded" || !reflect.DeepEqual(excluded.MissingVariables, []string{"MISSING", "REGISTRY"}) || len(excluded.Rules) != 3 || excluded.Rules[0].Matched || excluded.Rules[1].Matched || !excluded.Rules[2].Matched || excluded.Rules[2].When != "never" || len(excluded.Rules[0].Conditions) != 1 {
		t.Fatalf("excluded trace: %#v", excluded)
	}
	if !included.Included || len(included.Rules) != 1 || included.Rules[0].When != "on_success" || len(included.MissingVariables) != 0 {
		t.Fatalf("included trace: %#v", included)
	}
	request.Explain = false
	ordinary, err := (frontend.Frontend{}).Load(context.Background(), request)
	if err != nil || len(ordinary.Explanations) != 0 || !reflect.DeepEqual(ordinary.Workflow.Jobs(), result.Workflow.Jobs()) {
		t.Fatalf("explanation changed workflow: %v", err)
	}
}

func TestExplainUsesImageExpansionContext(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", `workflow:
  rules:
    - if: $WORKFLOW_DISABLED
      when: never
    - if: $PRESENT
job:
  environment: {name: review}
  image:
    name: "${REGISTRY}alpine:$CI_ENVIRONMENT_NAME${EMPTY}${UNSET}"
  script: echo okay
  rules:
    - if: $PRESENT
      variables: {REGISTRY: "private-registry.example/"}
`)
	request := engine.LoadRequest{File: ".gitlab-ci.yml", Workspace: root, Offline: true, Explain: true, Variables: map[string]string{"PRESENT": "private-value", "EMPTY": ""}}
	result, err := (frontend.Frontend{}).Load(context.Background(), request)
	if err != nil || len(result.Diagnostics) != 0 || len(result.Explanations) != 2 {
		t.Fatalf("load: %v %#v", err, result)
	}
	if jobs := result.Workflow.Jobs(); len(jobs) != 1 || jobs[0].Action.Image != "private-registry.example/alpine:review" {
		t.Fatalf("expanded image: %#v", jobs)
	}
	pipeline, job := result.Explanations[0], result.Explanations[1]
	if !pipeline.Included || len(pipeline.Rules) != 2 || pipeline.Rules[0].When != "" || pipeline.Rules[1].When != "always" {
		t.Fatalf("workflow trace: %#v", pipeline)
	}
	if !job.Included || !reflect.DeepEqual(job.MissingVariables, []string{"UNSET"}) {
		t.Fatalf("job trace: %#v", job)
	}
	encoded, err := json.Marshal(result.Explanations)
	if err != nil || strings.Contains(string(encoded), "private-") {
		t.Fatalf("unexpected explanation JSON: %s (error: %v)", encoded, err)
	}
}

func TestExplainWorkflowExclusionSurvivesDiagnostics(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", "workflow:\n  rules:\n    - if: $UNKNOWN\njob:\n  script: true\n")
	result, err := (frontend.Frontend{}).Load(context.Background(), engine.LoadRequest{File: ".gitlab-ci.yml", Workspace: root, Explain: true})
	if err != nil || len(result.Diagnostics) == 0 || len(result.Explanations) != 1 || result.Explanations[0].Included || !reflect.DeepEqual(result.Explanations[0].MissingVariables, []string{"UNKNOWN"}) {
		t.Fatalf("workflow exclusion lost: %v %#v", err, result)
	}
	if explanation := result.Explanations[0]; explanation.Reason != "no workflow rule matched" || len(explanation.Rules) != 1 || explanation.Rules[0].Matched || explanation.Rules[0].When != "" {
		t.Fatalf("unexpected workflow rule trace: %#v", explanation)
	}
}

func BenchmarkExplainMissingVariables(b *testing.B) {
	for _, count := range []int{5000, 20000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			root := b.TempDir()
			var source strings.Builder
			source.WriteString("test:\n  script: echo ok\n  rules:\n")
			for i := range count {
				fmt.Fprintf(&source, "    - if: $MISSING_%d\n", i)
			}
			source.WriteString("    - when: always\n")
			if err := os.WriteFile(filepath.Join(root, ".gitlab-ci.yml"), []byte(source.String()), 0600); err != nil {
				b.Fatal(err)
			}
			request := engine.LoadRequest{Workspace: root, File: ".gitlab-ci.yml", Offline: true, Explain: true}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				result, err := (frontend.Frontend{}).Load(context.Background(), request)
				if err != nil || len(result.Diagnostics) != 0 || len(result.Explanations) != 1 ||
					len(result.Explanations[0].MissingVariables) != count {
					b.Fatalf("unexpected trace: %v, %v", err, result.Diagnostics)
				}
			}
		})
	}
}
