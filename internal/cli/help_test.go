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
		{[]string{"inspect", "--help"}, []string{"ATTEMPT-ID"}},
		{[]string{"log", "prune", "--help"}, []string{"prunes automatically", "not limited to log records"}},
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
