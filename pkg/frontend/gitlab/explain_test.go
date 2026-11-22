package gitlab_test

import (
	"context"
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
	if excluded.Included || excluded.JobID != "excluded" || !reflect.DeepEqual(excluded.MissingVariables, []string{"MISSING", "REGISTRY"}) || len(excluded.Rules) != 3 || excluded.Rules[0].Matched || excluded.Rules[1].Matched || !excluded.Rules[2].Matched || len(excluded.Rules[0].Conditions) != 1 {
		t.Fatalf("excluded trace: %#v", excluded)
	}
	if !included.Included || len(included.Rules) != 1 || len(included.MissingVariables) != 0 {
		t.Fatalf("included trace: %#v", included)
	}
	request.Explain = false
	ordinary, err := (frontend.Frontend{}).Load(context.Background(), request)
	if err != nil || len(ordinary.Explanations) != 0 || !reflect.DeepEqual(ordinary.Workflow.Jobs(), result.Workflow.Jobs()) {
		t.Fatalf("explanation changed workflow: %v", err)
	}
}

func TestExplainWorkflowExclusionSurvivesDiagnostics(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", "workflow:\n  rules:\n    - if: $UNKNOWN\njob:\n  script: true\n")
	result, err := (frontend.Frontend{}).Load(context.Background(), engine.LoadRequest{File: ".gitlab-ci.yml", Workspace: root, Explain: true})
	if err != nil || len(result.Diagnostics) == 0 || len(result.Explanations) != 1 || result.Explanations[0].Included || !reflect.DeepEqual(result.Explanations[0].MissingVariables, []string{"UNKNOWN"}) {
		t.Fatalf("workflow exclusion lost: %v %#v", err, result)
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
