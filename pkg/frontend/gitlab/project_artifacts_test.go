package gitlab

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestProjectArtifactNeedsExpandWithoutLocalEdges(t *testing.T) {
	jobs, _, diagnostics := lowerKeywordFixture(t, `
stages: [build, test]
build:
  stage: build
  script: echo build
consume:
  stage: test
  script: echo consume
  needs:
    - project: $PROJECT
      ref: $TARGET
      job: $PRODUCER
      artifacts: true
`, map[string]string{"PROJECT": "group/producer", "TARGET": "feature/a", "PRODUCER": "build job"}, engine.InvocationContext{})
	if len(diagnostics) != 0 || len(jobs) != 2 {
		t.Fatalf("jobs=%#v diagnostics=%#v", jobs, diagnostics)
	}
	consumer := jobs[1]
	want := []workflow.ProjectArtifact{{Project: "group/producer", Ref: "feature/a", JobID: "build job"}}
	if len(consumer.Dependencies) != 0 || consumer.Artifacts == nil || !reflect.DeepEqual(consumer.Artifacts.Projects, want) {
		t.Fatalf("consumer = %#v", consumer)
	}
	if !slices.Contains(consumer.Artifacts.DotenvProtected, "TARGET") {
		t.Fatalf("supplied pipeline variables are not protected: %v", consumer.Artifacts.DotenvProtected)
	}
}

func TestProjectArtifactNeedsRejectInvalidCombinations(t *testing.T) {
	for _, test := range []struct {
		need, want string
	}{
		{`{project: group/build, job: produce, ref: main}`, "artifacts: true"},
		{`{project: group/build, job: produce, ref: main, artifacts: false}`, "artifacts: true"},
		{`{project: group/build, job: produce, artifacts: true}`, "ref"},
		{`{project: group/build, job: produce, ref: main, artifacts: true, parallel: {}}`, "needs:parallel"},
		{`{project: group/build, job: produce, ref: main, artifacts: true, pipeline: pipeline}`, "needs:pipeline"},
		{`{job: produce, ref: main}`, "needs:ref"},
		{`{project: https://example.test/group/build, job: produce, ref: main, artifacts: true}`, "full project path"},
	} {
		t.Run(test.need, func(t *testing.T) {
			_, _, diagnostics := lowerKeywordFixture(t, "consume:\n  script: echo consume\n  needs: ["+test.need+"]\n", nil, engine.InvocationContext{})
			if len(diagnostics) != 1 || diagnostics[0].Code != "gitlab.needs.invalid" || !strings.Contains(diagnostics[0].Message, test.want) {
				t.Fatalf("want %s, got %#v", test.want, diagnostics)
			}
		})
	}
}

func TestProjectArtifactNeedsEnforceGitLabLimit(t *testing.T) {
	const externalNeed = `  - {project: group/build, job: produce, ref: main, artifacts: true}` + "\n"
	_, _, diagnostics := lowerKeywordFixture(t, "consume:\n  script: echo consume\n  needs:\n"+strings.Repeat(externalNeed, 6), nil, engine.InvocationContext{})
	if len(diagnostics) != 1 || diagnostics[0].Code != "gitlab.needs.invalid" || !strings.Contains(diagnostics[0].Message, "up to 5 project artifact references") {
		t.Fatalf("want a GitLab-specific limit error, got %#v", diagnostics)
	}
}
