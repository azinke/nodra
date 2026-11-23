package engine

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestRedactionPrefixMatchesCompleteText(t *testing.T) {
	for _, test := range []struct {
		name    string
		secrets []string
		field   string
	}{
		{name: "long match at boundary", secrets: []string{"XZ", "XZ" + strings.Repeat("k", 3000)}, field: "123XZ" + strings.Repeat("k", 3000) + " abc"},
		{name: "overlapping matches", secrets: []string{"YZZZ", "YY", "ZZZ"}, field: "start YYZZZ end"},
		{name: "leading and trailing whitespace", secrets: []string{" hidden ", "tail\u2002"}, field: "\u2002   hidden   tail\u2002 "},
		{name: "whitespace only secret", secrets: []string{"\u2002\u2002"}, field: "literal        \u2002\u2002   "},
		{name: "unicode trim", secrets: []string{"hidden"}, field: "\u2002initial\u3000\u3000"},
		{name: "binary match in leading whitespace", secrets: []string{"\x82"}, field: " \u2002initial"},
		{name: "unicode middle", secrets: []string{"βeta"}, field: "\u2002a éβeta\u3000Z"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var registry redactions
			for _, value := range test.secrets {
				registry.add([]byte(value))
			}
			want := strings.TrimSpace(registry.text(test.field))
			for limit := 1; limit <= len(want)+1; limit++ {
				if got := registry.textPrefix(test.field, limit); got != want[:min(limit, len(want))] {
					t.Fatalf("limit %d: got %q, want %q", limit, got, want[:min(limit, len(want))])
				}
			}
		})
	}
}

func TestJUnitSummarySurvivesFailureAndRedactsSecrets(t *testing.T) {
	prefix := strings.Repeat("x", 2042)
	boundary := prefix + "credential-1"
	multibyte := strings.Repeat("y", 2047)
	report := fmt.Sprintf(`<testsuite>
<testcase classname="credential-1" name="credential-1"><failure message="credential-1"/></testcase>
<testcase classname="%[1]s" name="%[1]s"><failure message="%[1]s"/></testcase>
<testcase name="%[2]sé"><failure>%[3]screden<![CDATA[tial-1]]></failure></testcase>
</testsuite>`, boundary, multibyte, prefix)
	backend := scriptBackend{scripts: map[string]func(string, int) (int, error){"tests": func(root string, _ int) (int, error) {
		writeFile(t, root, "report.xml", report)
		writeFile(t, root, "broken.xml", `invalid XML`)
		return 1, nil
	}}}
	files := newMemoryFiles()
	runner, err := New(Options{Backends: map[string]Backend{"fake": backend}, Workspaces: newFakeWorkspaces(t), Files: files, Secrets: &testSecrets{}})
	if err != nil {
		t.Fatal(err)
	}
	graph := newWorkflow(t, workflow.Job{ID: "tests", Action: workflow.Command{Path: "tests"}, Secrets: map[string]string{"credential": "TOKEN"}, Artifacts: &workflow.ArtifactSpec{
		Paths: []string{"report.xml"}, When: artifact.Always, Reports: []artifact.Report{{Type: "junit", Paths: []string{"*.xml"}}},
	}})
	planned, err := runner.Plan(context.Background(), PlanRequest{Workflow: graph, Backend: "fake", SecretGrants: []SecretGrant{{JobID: "tests", Binding: "credential", Ref: secret.Ref{Scope: "default", Name: "credential"}}}})
	if err != nil || planned.Plan == nil {
		t.Fatalf("plan: %v %#v", err, planned.Diagnostics)
	}
	result, err := runner.Run(context.Background(), planned.Plan, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	job := result.Jobs[0]
	if job.Status != StatusFailed || job.Tests == nil || job.Tests.Tests != 3 || job.Tests.Failed != 3 || len(job.Attempts) != 1 || job.Attempts[0].Tests == nil {
		t.Fatalf("JUnit summary lost: %#v", job)
	}
	want := []TestFailure{
		{Class: "[REDACTED]", Name: "[REDACTED]", Message: "[REDACTED]"},
		{Class: prefix + "[REDAC", Name: prefix + "[REDAC", Message: prefix + "[REDAC"},
		{Name: multibyte, Message: prefix + "[REDAC"},
	}
	for _, summary := range []*TestSummary{job.Tests, job.Attempts[0].Tests} {
		if len(summary.Failures) != len(want) {
			t.Fatalf("retained %d failures, want %d", len(summary.Failures), len(want))
		}
		for index, failure := range summary.Failures {
			if failure != want[index] || !utf8.ValidString(failure.Name) {
				t.Errorf("failure %d has incorrect redaction or truncation", index)
			}
		}
	}
	if len(result.Diagnostics) == 0 || !strings.Contains(result.Diagnostics[0].Message, "JUnit summary") {
		t.Fatalf("invalid report warning missing: %#v", result.Diagnostics)
	}
	identity := JobIdentity{RunID: result.ID, JobID: "tests", Attempt: 1}
	if string(files.artifacts[identity]["report.xml"]) != report {
		t.Error("published JUnit artifact differs from the original XML")
	}
}
