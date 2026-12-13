package cli

import (
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func configureCommandHelp(root *cobra.Command) {
	groups := []struct {
		id       string
		title    string
		commands []string
	}{
		{"workflow", "Work with workflows:", []string{"validate", "plan", "run", "graph", "pull", "lint"}},
		{"control", "Control and inspect runs:", []string{"ps", "cancel", "approve", "shell", "runs", "inspect", "log", "artifact", "cache"}},
		{"services", "Manage environments and services:", []string{"env", "pages", "publish", "registry"}},
		{"administration", "Set up and maintain Nodra:", []string{"init", "doctor", "config", "runners", "secret", "hooks", "storage", "workspace", "completion", "version", "help"}},
	}
	for _, group := range groups {
		root.AddGroup(&cobra.Group{ID: group.id, Title: group.title})
		for _, cmd := range root.Commands() {
			if slices.Contains(group.commands, cmd.Name()) {
				cmd.GroupID = group.id
			}
		}
	}
	root.SetHelpCommandGroupID("administration")
	root.Example = "  nod validate\n  nod plan test\n  nod run test --concurrency 4\n  nod runs"
	for _, cmd := range root.Commands() {
		switch cmd.Name() {
		case "validate":
			cmd.Example = "  nod validate\n  nod validate --file ci/pipeline.yml --frontend gitlab"
		case "plan":
			cmd.Example = "  nod plan test\n  nod plan --names\n  nod plan --stage build --format json"
		case "run":
			cmd.Example = "  nod run test\n  nod run --stage test --concurrency 4\n  nod run test --watch"
		case "graph":
			cmd.Example = "  nod graph\n  nod graph 8cff"
		case "pull":
			cmd.Example = "  nod pull\n  nod pull test"
		}
	}
	setFlagHelp(root.PersistentFlags(), map[string]string{
		"config":       "Load project settings from `FILE` relative to the invocation directory",
		"workspace":    "Use `DIR` as the workspace root (default current directory)",
		"format":       "Use result format `FORMAT` (text, json, or jsonl)",
		"storage-root": "Use `DIR` for retained runs and content, relative to the invocation directory",
	})
	configureWorkflowFlagHelp(root)
}

func setFlagHelp(flags *pflag.FlagSet, descriptions map[string]string) {
	for name, description := range descriptions {
		if flag := flags.Lookup(name); flag != nil {
			flag.Usage = description
		}
	}
}

func commandHelp(cmd *cobra.Command) string {
	cmd.InitDefaultHelpFlag()
	description := cmd.Long
	if description == "" {
		description = cmd.Short
	}
	var usage string
	if cmd.Annotations["workflow-help"] == "true" {
		usage = workflowUsage(cmd)
	} else {
		usage = cmd.UsageString()
	}
	if description == "" {
		return usage
	}
	return description + "\n\n" + usage
}

func configureWorkflowFlagHelp(root *cobra.Command) {
	descriptions := map[string]string{
		"file":              "Load workflow from `FILE` relative to the invocation directory",
		"frontend":          "Use workflow `FORMAT` (json or gitlab)",
		"stage":             "Select jobs in `STAGE` (repeatable)",
		"runners":           "Load trusted runner profiles from `FILE` relative to the workspace. Use --runners= to disable",
		"project-workspace": "Trust a checkout for `PROJECT=PATH` relative to the parent workspace (repeatable)",
		"vars":              "Load private variables from `FILE` relative to the workspace (repeatable, highest precedence first)",
		"backend":           "Use execution `BACKEND` (local, shell/NAME, or oci/NAME)",
		"job-pattern":       "Select jobs matching `GLOB` (repeatable)",
		"job-regex":         "Select jobs matching `REGEX` (repeatable)",
		"exclude":           "Exclude `JOB` from selection (repeatable)",
		"from":              "Select `JOB` and the jobs reachable from it (repeatable)",
		"until":             "Select `JOB` and its predecessors (repeatable)",
		"explain":           "Explain GitLab rules for `JOB` (quote '*' for all)",
		"env":               "Set non-secret variable `NAME=VALUE` (repeatable)",
		"input":             "Set GitLab pipeline input `NAME=YAML_VALUE` (repeatable)",
		"job-input":         "Set GitLab job input `JOB/NAME=YAML_VALUE` (repeatable)",
		"commit":            "Load the workflow and source tree from Git `REVISION`",
		"artifact-from":     "Replay project artifacts recorded by `RUN-ID` in this workspace",
		"retry-from":        "Retry failed and manual jobs from `RUN-ID`",
		"reuse-from":        "Reuse compatible results from `RUN-ID`",
		"rerun":             "Rerun `JOB` while reusing other jobs (repeatable)",
		"approve":           "Explicitly approve manual `JOB` (repeatable)",
		"attach-shell":      "Use the absolute `EXECUTABLE` path for the F3 job shell",
		"concurrency":       "Run at most `JOBS` in parallel (0 uses GOMAXPROCS)",
		"warnings":          "Show warning counts or all warning details",
	}
	var configure func(*cobra.Command)
	configure = func(cmd *cobra.Command) {
		if cmd.Annotations["workflow-help"] == "true" {
			setFlagHelp(cmd.LocalNonPersistentFlags(), descriptions)
		}
		for _, child := range cmd.Commands() {
			configure(child)
		}
	}
	configure(root)
}

func workflowUsage(cmd *cobra.Command) string {
	localFlags := cmd.LocalNonPersistentFlags()
	groups := []struct {
		title string
		names []string
	}{
		{"Common flags", []string{"file", "frontend", "stage", "concurrency", "verbose", "warnings", "offline", "help"}},
		{"Plan output", []string{"names"}},
		{"Job selection", []string{"job-pattern", "job-regex", "exclude", "from", "until"}},
		{"GitLab inspection", []string{"explain", "merged"}},
		{"Run controls", []string{"approve", "detach", "simulate", "notify", "wait"}},
		{"Watch mode", []string{"watch", "watch-interval", "watch-content"}},
		{"Retry and reuse", []string{"retry", "retry-from", "reuse-from", "rerun", "no-deps"}},
		{"Job debugging", []string{"attach-shell", "shell-on-failure", "keep-attached-shell", "failure-shell-wait"}},
		{"Runners and workspaces", []string{"backend", "runners", "security-opt", "grace-period", "isolation", "workspace-seed", "keep-failed-workspaces"}},
		{"Git snapshots", []string{"commit", "staged", "require-clean", "submodule-host"}},
		{"Run supersession", []string{"supersession-ref", "supersession-commit", "no-supersession"}},
		{"GitLab context", []string{"shell", "input", "job-input", "ref", "mr", "event", "changed-path", "compare-to-changes", "no-git-context"}},
		{"GitLab sources and projects", []string{"gitlab-url", "gitlab-max-source-files", "gitlab-max-extends-depth", "source-host", "project-workspace", "remote-project", "gitlab-token-env", "gitlab-template-ref"}},
		{"Variables and secrets", []string{"env", "vars", "vars-from", "vars-url", "vars-token-env", "vars-group", "vars-instance", "protected-ref", "secret-provider", "secret-env", "secret-grant", "child-secret-grant"}},
		{"Project artifacts", []string{"artifact-source", "artifact-url", "artifact-token-env", "artifact-token-ref", "artifact-host", "record-project-artifacts", "artifact-from"}},
		{"OCI registry", []string{"registry", "registry-image", "registry-user-env", "registry-password-env"}},
		{"Pages and publication", []string{"pages", "pages-url", "publish"}},
	}
	var result strings.Builder
	fmt.Fprintf(&result, "Usage:\n  %s\n", cmd.UseLine())
	if cmd.Example != "" {
		fmt.Fprintf(&result, "\nExamples:\n%s\n", cmd.Example)
	}
	used := make(map[string]bool)
	inherited := cmd.InheritedFlags()
	for index, group := range groups {
		flags := pflag.NewFlagSet(group.title, pflag.ContinueOnError)
		for _, name := range group.names {
			if flag := localFlags.Lookup(name); flag != nil {
				flags.AddFlag(flag)
				used[name] = true
			}
		}
		if flags.HasAvailableFlags() {
			fmt.Fprintf(&result, "\n%s:\n%s", group.title, flags.FlagUsages())
		}
		if index == 0 && inherited.HasAvailableFlags() {
			fmt.Fprintf(&result, "\nGlobal Flags:\n%s", inherited.FlagUsages())
		}
	}
	other := pflag.NewFlagSet("Other flags", pflag.ContinueOnError)
	localFlags.VisitAll(func(flag *pflag.Flag) {
		if !used[flag.Name] {
			other.AddFlag(flag)
		}
	})
	if other.HasAvailableFlags() {
		fmt.Fprintf(&result, "\nOther flags:\n%s", other.FlagUsages())
	}
	return result.String()
}
