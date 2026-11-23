package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func commandHelp(cmd *cobra.Command) string {
	cmd.InitDefaultHelpFlag()
	description := cmd.Long
	if description == "" {
		description = cmd.Short
	}
	usage := cmd.UsageString()
	if cmd.Annotations["workflow-help"] == "true" {
		usage = workflowUsage(cmd)
	}
	if description == "" {
		return usage
	}
	return description + "\n\n" + usage
}

func workflowUsage(cmd *cobra.Command) string {
	groups := []struct {
		title string
		names []string
	}{
		{"Workflow flags", []string{"file", "frontend", "backend", "runners", "offline", "env", "commit", "submodule-host"}},
		{"Artifact flags", []string{"artifact-source", "artifact-url", "artifact-token-env", "artifact-token-ref", "artifact-host", "record-project-artifacts", "artifact-from"}},
		{"Registry flags", []string{"registry", "registry-image", "registry-user-env", "registry-password-env"}},
		{"GitLab flags", []string{"shell", "gitlab-url", "source-host", "project-workspace", "remote-project", "gitlab-token-env", "gitlab-template-ref", "input", "job-input", "ref", "mr", "event", "changed-path", "compare-to-changes", "no-git-context"}},
		{"Secret flags", []string{"secret-provider", "secret-env", "secret-grant", "child-secret-grant"}},
		{"Selection flags", []string{"stage", "job-pattern", "job-regex", "exclude", "from", "until", "explain"}},
		{"Run flags", []string{"verbose", "detach", "concurrency", "approve", "retry-from", "require-clean", "grace-period", "isolation", "workspace-seed", "keep-failed-workspaces", "supersession-ref", "supersession-commit", "no-supersession"}},
	}
	var result strings.Builder
	fmt.Fprintf(&result, "Usage:\n  %s\n", cmd.UseLine())
	if cmd.Example != "" {
		fmt.Fprintf(&result, "\nExamples:\n%s\n", cmd.Example)
	}
	used := make(map[string]bool)
	for _, group := range groups {
		flags := pflag.NewFlagSet(group.title, pflag.ContinueOnError)
		for _, name := range group.names {
			if flag := cmd.LocalNonPersistentFlags().Lookup(name); flag != nil {
				flags.AddFlag(flag)
				used[name] = true
			}
		}
		if flags.HasAvailableFlags() {
			fmt.Fprintf(&result, "\n%s:\n%s", group.title, flags.FlagUsages())
		}
	}
	other := pflag.NewFlagSet("Other flags", pflag.ContinueOnError)
	cmd.LocalNonPersistentFlags().VisitAll(func(flag *pflag.Flag) {
		if !used[flag.Name] {
			other.AddFlag(flag)
		}
	})
	if other.HasAvailableFlags() {
		fmt.Fprintf(&result, "\nOther flags:\n%s", other.FlagUsages())
	}
	if inherited := cmd.InheritedFlags(); inherited.HasAvailableFlags() {
		fmt.Fprintf(&result, "\nGlobal Flags:\n%s", inherited.FlagUsages())
	}
	return result.String()
}
