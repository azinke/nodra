package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestJUnitSummarySurvivesFailureAndRedactsSecrets(t *testing.T) {
	backend := scriptBackend{scripts: map[string]func(string, int) (int, error){"tests": func(root string, _ int) (int, error) {
		writeFile(t, root, "report.xml", `<testsuite><testcase classname="credential-1" name="credential-1"><failure message="credential-1"/></testcase></testsuite>`)
		writeFile(t, root, "broken.xml", `invalid XML`)
		return 1, nil
	}}}
	runner, err := New(Options{Backends: map[string]Backend{"fake": backend}, Workspaces: newFakeWorkspaces(t), Files: newMemoryFiles(), Secrets: &testSecrets{}})
	if err != nil {
		t.Fatal(err)
	}
	graph := newWorkflow(t, workflow.Job{ID: "tests", Action: workflow.Command{Path: "tests"}, Secrets: map[string]string{"credential": "TOKEN"}, Artifacts: &workflow.ArtifactSpec{Reports: []artifact.Report{{Type: "junit", Paths: []string{"*.xml"}}}}})
	planned, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "fake", SecretGrants: []SecretGrant{{JobID: "tests", Binding: "credential", Ref: secret.Ref{Scope: "default", Name: "credential"}}}})
	if err != nil || planned.Plan == nil {
		t.Fatalf("plan: %v %#v", err, planned.Diagnostics)
	}
	result, err := runner.Run(context.Background(), planned.Plan, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	job := result.Jobs[0]
	if job.Status != StatusFailed || job.Tests == nil || job.Tests.Tests != 1 || job.Tests.Failed != 1 || len(job.Attempts) != 1 || job.Attempts[0].Tests == nil {
		t.Fatalf("JUnit summary lost: %#v", job)
	}
	for _, failure := range job.Tests.Failures {
		if strings.Contains(failure.Class+failure.Name+failure.Message, "credential-1") {
			t.Fatal("secret leaked in structured test summary")
		}
	}
	if len(result.Diagnostics) == 0 || !strings.Contains(result.Diagnostics[0].Message, "JUnit summary") {
		t.Fatalf("invalid report warning missing: %#v", result.Diagnostics)
	}
}
