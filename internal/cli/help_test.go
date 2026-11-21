package cli

import (
	"strings"
	"testing"
)

func TestCommandHelpDescriptionsAndWorkflowGroups(t *testing.T) {
	for _, test := range []struct {
		args []string
		want []string
	}{
		{[]string{"--help"}, []string{"without sandboxing", "Available Commands:"}},
		{[]string{"help", "graph"}, []string{"current workflow", "stored", "Workflow flags:", "GitLab flags:", "Secret flags:", "--env", "--help"}},
		{[]string{"run", "--help"}, []string{"[JOB-NAME...]", "Run flags:", "--concurrency", "Global Flags:"}},
		{[]string{"log", "show", "--help"}, []string{"ATTEMPT-ID"}},
		{[]string{"artifact", "extract", "--help"}, []string{"ATTEMPT-ID"}},
		{[]string{"cache", "extract", "--help"}, []string{"KEY", "--output", "--force"}},
		{[]string{"storage", "stats", "--help"}, []string{"Reports records", "migrate"}},
		{[]string{"storage", "prune", "--help"}, []string{"Expired", "--older-than", "--dry-run", "--kind"}},
		{[]string{"artifact", "prune", "--help"}, []string{"fixed kind", "--older-than", "--dry-run"}},
		{[]string{"cache", "prune", "--help"}, []string{"fixed kind", "--older-than", "--dry-run"}},
		{[]string{"cache", "remove", "--help"}, []string{"KEY", "--yes"}},
		{[]string{"inspect", "--help"}, []string{"ATTEMPT-ID"}},
		{[]string{"log", "prune", "--help"}, []string{"Expired", "--older-than", "--dry-run"}},
		{[]string{"pages", "ls", "--help"}, []string{"list", "ls", "Pages"}},
		{[]string{"secret", "ls", "--help"}, []string{"list", "ls", "--scope"}},
		{[]string{"runners", "ls", "--help"}, []string{"list", "ls", "--runners"}},
	} {
		t.Run(strings.Join(test.args, " "), func(t *testing.T) {
			code, stdout, stderr := invocation(t, "", test.args...)
			if code != 0 || stderr != "" {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
			}
			for _, text := range test.want {
				if !strings.Contains(stdout, text) {
					t.Errorf("help missing %q:\n%s", text, stdout)
				}
			}
		})
	}
}

func TestListAliasesRejectArguments(t *testing.T) {
	for _, parent := range []string{"pages", "secret", "runners"} {
		t.Run(parent, func(t *testing.T) {
			code, stdout, stderr := invocation(t, "", parent, "ls", "unexpected", "--format", "json")
			if code != 2 || stderr != "" {
				t.Fatalf("unexpected argument accepted: code=%d stdout=%q stderr=%q", code, stdout, stderr)
			}
			if doc := document(t, stdout, code); doc["command"] != "nod "+parent+" list" {
				t.Fatalf("alias changed canonical command reporting: %v", doc)
			}
		})
	}
}

func TestVersionFlagAndCommand(t *testing.T) {
	for _, args := range [][]string{{"--version", "--format", "json"}, {"version", "--format", "json"}} {
		code, stdout, stderr := invocation(t, "", args...)
		doc := document(t, stdout, code)
		data, ok := doc["data"].(map[string]any)
		if code != 0 || stderr != "" || !ok || data["schema_version"] != float64(1) ||
			data["application_version"] == "" || data["application_version"] == nil {
			t.Fatalf("version %v: code=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}
}
