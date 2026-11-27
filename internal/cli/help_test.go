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
		{[]string{"--help"}, []string{"without sandboxing", "Work with workflows:", "Control and inspect runs:", "Manage environments and services:", "Set up and maintain Nodra:", "nod plan test"}},
		{[]string{"help", "graph"}, []string{"current workflow", "stored", "Common flags:", "GitLab context:", "Variables and secrets:", "--env", "--help"}},
		{[]string{"run", "--help"}, []string{"[JOB-NAME...]", "--file FILE", "--runners FILE", "Common flags:", "--concurrency", "Global Flags:", "Watch mode:", "Retry and reuse:", "Job debugging:"}},
		{[]string{"log", "show", "--help"}, []string{"ATTEMPT-ID"}},
		{[]string{"artifact", "extract", "--help"}, []string{"ATTEMPT-ID"}},
		{[]string{"cache", "extract", "--help"}, []string{"KEY", "--output", "--force"}},
		{[]string{"storage", "stats", "--help"}, []string{"Reports records", "migrate"}},
		{[]string{"storage", "prune", "--help"}, []string{"expired records", "Pages sites that have expired or been replaced", "restrict cleanup to specific record kinds", "--older-than", "--dry-run", "--kind"}},
		{[]string{"cache", "remove", "--help"}, []string{"KEY", "--yes"}},
		{[]string{"inspect", "--help"}, []string{"ATTEMPT-ID"}},
		{[]string{"pages", "ls", "--help"}, []string{"list", "ls", "Pages"}},
		{[]string{"secret", "ls", "--help"}, []string{"list", "ls", "--scope"}},
		{[]string{"runners", "ls", "--help"}, []string{"list", "ls", "--runners"}},
		{[]string{"config", "show", "--help"}, []string{"list", "ls", "show", "--show-origin"}},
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

func TestWorkflowHelpGroupsEveryPublicFlag(t *testing.T) {
	for _, path := range [][]string{{"validate"}, {"plan"}, {"run"}, {"graph"}, {"pull"}, {"env", "stop"}, {"env", "reap"}} {
		t.Run(strings.Join(path, " "), func(t *testing.T) {
			code, stdout, stderr := invocation(t, "", append(path, "--help")...)
			if code != 0 || stderr != "" {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
			}
			if strings.Contains(stdout, "Other flags:") {
				t.Errorf("help contains an ungrouped flag:\n%s", stdout)
			}
			common := strings.Index(stdout, "Common flags:")
			global := strings.Index(stdout, "Global Flags:")
			if common == -1 || global < common {
				t.Errorf("common and global flags out of order:\n%s", stdout)
			}
		})
	}
}

func TestObjectGroupsDoNotOfferPrune(t *testing.T) {
	for _, group := range []string{"artifact", "cache", "log", "pages"} {
		t.Run(group, func(t *testing.T) {
			code, stdout, stderr := invocation(t, "", group, "prune", "--format=json")
			if code != 2 || stderr != "" || !strings.Contains(stdout, `unknown command \"prune\"`) {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
			}
		})
	}
}

func TestListAliasesRejectArguments(t *testing.T) {
	for _, parent := range []string{"config", "pages", "secret", "runners"} {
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
