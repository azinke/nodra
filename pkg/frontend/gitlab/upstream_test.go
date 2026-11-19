package gitlab_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

const runID = "0123456789abcdef0123456789abcdef"

func loadUpstream(t *testing.T, root string) engine.LoadResult {
	t.Helper()
	return loadWithRequest(t, root, engine.LoadRequest{RunID: runID})
}

const upstreamRoot = `stages: [build, trigger]
producer:
  stage: build
  script: [echo]
  artifacts: {paths: [out]}
matrix:
  stage: build
  parallel: 2
  script: [echo]
variants:
  stage: build
  parallel: {matrix: [{V: [a, b]}]}
  script: [echo]
excluded:
  stage: build
  rules: [{when: never}]
  script: [echo]
late:
  stage: trigger
  script: [echo]
child:
  stage: trigger
  variables: {ROOT_ID: $CI_PIPELINE_ID}
  trigger: {include: child.yml, strategy: depend}
`

func TestNeedsPipelineReferencesAncestorPipelines(t *testing.T) {
	root := t.TempDir()
	write(t, root, ".gitlab-ci.yml", upstreamRoot)
	write(t, root, "child.yml", `stages: [build, test, trigger]
mid:
  stage: build
  needs: [{pipeline: $ROOT_ID, job: producer}]
  script: [echo]
local:
  stage: build
  script: [echo]
artifact-only:
  stage: test
  needs: [{pipeline: $ROOT_ID, job: producer}]
  script: [echo]
mixed:
  stage: test
  needs: [local, {pipeline: $ROOT_ID, job: producer}]
  script: [echo]
grandchild:
  stage: trigger
  variables: {ROOT_ID: $ROOT_ID, CHILD_ID: $CI_PIPELINE_ID}
  trigger: {include: grandchild.yml, strategy: depend}
`)
	write(t, root, "grandchild.yml", `leaf:
  needs:
    - {pipeline: $ROOT_ID, job: producer}
    - {pipeline: $CHILD_ID, job: mid}
    - {pipeline: $ROOT_ID, job: missing, optional: true}
  script: [echo]
`)
	result := loadUpstream(t, root)
	for _, diagnostic := range result.Diagnostics {
		if diagnostic.Severity == workflow.SeverityError {
			t.Fatal(result.Diagnostics)
		}
	}
	trigger, _ := result.Workflow.Job("child")
	mid, _ := trigger.Trigger.Workflow.Job("mid")
	if len(mid.Dependencies) != 0 || mid.Artifacts == nil ||
		len(mid.Artifacts.Upstream) != 1 || mid.Artifacts.Upstream[0] != (workflow.UpstreamProducer{RunID: runID, JobID: "producer"}) {
		t.Fatalf("mid upstream = %#v, dependencies = %v", mid.Artifacts, mid.Dependencies)
	}
	// A list of only needs:pipeline:job entries acts like needs: [], without stage barriers.
	if only, _ := trigger.Trigger.Workflow.Job("artifact-only"); len(only.Dependencies) != 0 {
		t.Fatalf("artifact-only dependencies = %v", only.Dependencies)
	}
	mixed, _ := trigger.Trigger.Workflow.Job("mixed")
	if len(mixed.Dependencies) != 1 || mixed.Dependencies[0].JobID != "local" || mixed.Artifacts == nil ||
		len(mixed.Artifacts.Upstream) != 1 || mixed.Artifacts.Upstream[0] != (workflow.UpstreamProducer{RunID: runID, JobID: "producer"}) {
		t.Fatalf("mixed dependencies = %v, artifacts = %#v", mixed.Dependencies, mixed.Artifacts)
	}
	nested, _ := trigger.Trigger.Workflow.Job("grandchild")
	leaf, _ := nested.Trigger.Workflow.Job("leaf")
	want := []workflow.UpstreamProducer{
		{RunID: runID, JobID: "producer"},
		{RunID: trigger.Trigger.RunID, JobID: "mid"},
		{RunID: runID, JobID: "missing", Optional: true},
	}
	if leaf.Artifacts == nil || len(leaf.Artifacts.Upstream) != len(want) {
		t.Fatalf("leaf upstream = %#v", leaf.Artifacts)
	}
	for index := range want {
		if leaf.Artifacts.Upstream[index] != want[index] {
			t.Fatalf("leaf upstream[%d] = %#v, want %#v", index, leaf.Artifacts.Upstream[index], want[index])
		}
	}
}

func TestNeedsPipelineRejectsInvalidReferences(t *testing.T) {
	for _, test := range []struct {
		name, child, code, message string
	}{
		{"missing", `{pipeline: $ROOT_ID, job: nope}`, "gitlab.needs.missing", `"nope"`},
		{"excluded", `{pipeline: $ROOT_ID, job: excluded}`, "gitlab.needs.excluded", `"excluded"`},
		{"not ordered", `{pipeline: $ROOT_ID, job: late}`, "gitlab.needs.order", `trigger job "child"`},
		{"parallel base", `{pipeline: $ROOT_ID, job: matrix}`, "gitlab.needs.invalid", "runs in parallel"},
		{"parallel instance", `{pipeline: $ROOT_ID, job: "matrix 1/2"}`, "gitlab.needs.invalid", "runs in parallel"},
		{"matrix instance", `{pipeline: $ROOT_ID, job: "variants: [a]"}`, "gitlab.needs.invalid", "runs in parallel"},
		{"current pipeline", `{pipeline: $CI_PIPELINE_ID, job: other}`, "gitlab.needs.invalid", "current pipeline"},
		{"not ancestor", `{pipeline: "424242", job: producer}`, "gitlab.needs.invalid", "ancestor"},
		{"artifacts false", `{pipeline: $ROOT_ID, job: producer, artifacts: false}`, "gitlab.needs.invalid", "artifacts"},
		{"no job", `{pipeline: $ROOT_ID}`, "gitlab.needs.invalid", "not supported"},
		{"empty", `{pipeline: $UNSET, job: producer}`, "gitlab.needs.invalid", `"$UNSET" expands to an empty`},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", upstreamRoot)
			write(t, root, "child.yml", "other:\n  script: [echo]\nconsumer:\n  needs: ["+test.child+"]\n  script: [echo]\n")
			assertUpstreamDiagnostic(t, loadUpstream(t, root), "child.yml", test.code, test.message)
		})
	}
	t.Run("root pipeline", func(t *testing.T) {
		root := t.TempDir()
		write(t, root, ".gitlab-ci.yml", "consumer:\n  needs: [{pipeline: \"1\", job: other}]\n  script: [echo]\n")
		assertUpstreamDiagnostic(t, loadUpstream(t, root), ".gitlab-ci.yml", "gitlab.needs.invalid", "ancestor pipeline")
	})
	t.Run("trigger job", func(t *testing.T) {
		root := t.TempDir()
		write(t, root, ".gitlab-ci.yml", upstreamRoot)
		write(t, root, "child.yml", "consumer:\n  needs: [{pipeline: $ROOT_ID, job: producer}]\n  trigger: {include: leaf.yml}\n")
		write(t, root, "leaf.yml", "leaf:\n  script: [echo]\n")
		assertUpstreamDiagnostic(t, loadUpstream(t, root), "child.yml", "gitlab.needs.invalid", "trigger jobs")
	})
	for name, config := range map[string]string{
		"unique override":    upstreamRoot,
		"forwarded override": strings.Replace(upstreamRoot, "strategy: depend", "forward: {pipeline_variables: true}", 1),
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, ".gitlab-ci.yml", config)
			write(t, root, "child.yml", "consumer:\n  needs: [{pipeline: $ROOT_ID, job: producer}]\n  script: [echo]\n")
			result := loadWithRequest(t, root, engine.LoadRequest{RunID: runID, Variables: map[string]string{"CI_PIPELINE_ID": "42"}})
			assertUpstreamDiagnostic(t, result, "child.yml", "gitlab.needs.invalid", "explicitly set CI_PIPELINE_ID")
		})
	}
	t.Run("trigger names child error", func(t *testing.T) {
		root := t.TempDir()
		write(t, root, ".gitlab-ci.yml", upstreamRoot)
		write(t, root, "child.yml", "consumer:\n  needs: [{pipeline: \"424242\", job: producer}]\n  script: [echo]\n")
		for _, diagnostic := range loadUpstream(t, root).Diagnostics {
			if diagnostic.Code == "gitlab.job.invalid" && diagnostic.JobID == "child" {
				if !strings.Contains(diagnostic.Message, `invalid: consumer: needs:pipeline "424242"`) {
					t.Fatalf("roll-up = %q", diagnostic.Message)
				}
				return
			}
		}
		t.Fatal("missing roll-up diagnostic for the trigger job")
	})
	t.Run("dependencies", func(t *testing.T) {
		root := t.TempDir()
		write(t, root, ".gitlab-ci.yml", upstreamRoot)
		write(t, root, "child.yml", "consumer:\n  needs: [{pipeline: $ROOT_ID, job: producer}]\n  dependencies: []\n  script: [echo]\n")
		assertUpstreamDiagnostic(t, loadUpstream(t, root), "child.yml", "gitlab.dependencies.invalid", "needs:pipeline:job")
	})
}

func assertUpstreamDiagnostic(t *testing.T, result engine.LoadResult, file, code, message string) {
	t.Helper()
	for _, diagnostic := range result.Diagnostics {
		if diagnostic.Code == code && strings.Contains(diagnostic.Message, message) {
			if diagnostic.JobID != "consumer" || filepath.Base(diagnostic.Source) != file || diagnostic.Line == 0 {
				t.Fatalf("diagnostic not located at the consumer: %#v", diagnostic)
			}
			return
		}
	}
	t.Fatalf("missing %s %q in %#v", code, message, result.Diagnostics)
}
