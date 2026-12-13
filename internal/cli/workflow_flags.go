package cli

import (
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

var gitLabOnlyWorkflowFlags = []string{
	"shell", "input", "job-input", "ref", "mr", "event", "changed-path", "compare-to-changes",
	"gitlab-max-source-files", "gitlab-max-extends-depth", "source-host", "gitlab-token-env", "gitlab-template-ref", "pages-url",
}

// workflowFlagRequested treats an explicit false as opting out of a boolean
// mode, while retaining empty strings for operands that require validation.
func workflowFlagRequested(flag *pflag.Flag) bool {
	return flag != nil && flag.Changed && (flag.Value.Type() != "bool" || flag.Value.String() == "true")
}

func addWorkflowFlags(cmd *cobra.Command, operation string) {
	flags := cmd.Flags()
	if operation != "reap" {
		flags.String("file", "", "Workflow input file (not settings)")
		flags.String("frontend", "", "Workflow frontend (json or gitlab)")
		flags.StringArray("remote-project", nil, "Authorize a GitLab project checkout for triggers: GROUP/PROJECT (repeatable)")
	}
	flags.String("shell", "", "GitLab script shell override (default: bash on host, auto-detected in OCI images)")
	flags.String("backend", "", "Execution backend (local)")
	flags.String("runners", "", "Explicit trusted runner profile YAML file")
	flags.String("gitlab-url", "", "Home GitLab HTTPS instance URL, trusted for sources (default from gitlab.url, else https://gitlab.com)")
	flags.Int("gitlab-max-source-files", 0, "Maximum GitLab source-file loads (default from gitlab.max_source_files, else 512)")
	flags.Int("gitlab-max-extends-depth", 0, "Maximum GitLab extends links per job (default from gitlab.max_extends_depth, else 32)")
	flags.StringArray("source-host", nil, "Trust an additional GitLab configuration host (repeatable)")
	flags.StringArray("project-workspace", nil, "Trust a local checkout for project triggers: PROJECT=PATH (repeatable)")
	addArtifactSourceFlags(cmd)
	flags.String("gitlab-token-env", "", "Environment variable holding the GitLab source credential")
	flags.String("gitlab-template-ref", "", "Pinned GitLab commit SHA for bundled CI templates")
	flags.String("pages-url", "http://localhost:8080/", "Base local Pages URL for CI_PAGES_URL (match nod pages serve)")
	flags.String("registry", "", "OCI registry host and port reachable from jobs")
	flags.String("registry-image", "", "OCI repository path for the registry image variables")
	flags.String("registry-user-env", "", "Operator environment variable holding the registry username")
	flags.String("registry-password-env", "", "Operator environment variable holding the registry password")
	flags.Bool("offline", false, "Disable remote sources and artifact downloads")
	flags.String("secret-provider", "", "Secret provider: keyring or env (no fallback)")
	flags.StringArray("secret-env", nil, "Map an approved reference: SCOPE/NAME=ENV_VAR (repeatable)")
	flags.StringArray("secret-grant", nil, "Grant a secret, injecting undeclared bindings: JOB/BINDING=SCOPE/NAME (JOB may be *, repeatable)")
	flags.StringArray("child-secret-grant", nil, "Grant a direct child secret: TRIGGER/JOB/BINDING=SCOPE/NAME (JOB may be *, repeatable)")
	flags.StringArray("env", nil, "Non-secret runtime variable NAME=VALUE (repeatable)")
	flags.StringArray("input", nil, "GitLab pipeline input NAME=YAML_VALUE (repeatable)")
	flags.StringArray("job-input", nil, "GitLab job input JOB/NAME=YAML_VALUE (repeatable)")
	flags.String("ref", "", "GitLab ref for context-dependent rules")
	flags.String("mr", "", "Simulate a GitLab merge request against this local target branch ref")
	flags.String("event", "", "GitLab event source for context-dependent rules")
	flags.StringArray("changed-path", nil, "Changed repository path for rules:changes (repeatable)")
	flags.StringArray("compare-to-changes", nil, "Changed path for a compare_to ref: REF=PATH (repeatable)")
	flags.Bool("no-git-context", false, "Do not derive GitLab pipeline source or commit variables from local Git metadata")
	flags.Bool("pages", false, "Deploy the sites of succeeded Pages jobs to local storage for nod pages serve")
	flags.String("commit", "", "Load and execute files from this local Git commit or ref")
	flags.StringArray("submodule-host", nil, "Trust an HTTPS host for pinned snapshot submodules (repeatable)")
	if operation == "plan" {
		flags.Bool("names", false, "List planned job names and stages only")
		flags.String("explain", "", "Explain GitLab rule decisions for this job (or * for all)")
		flags.Bool("merged", false, "Print merged source configuration")
	}
	if operation == "graph" {
		cmd.PersistentFlags().BoolP("verbose", "v", false, "Show all warnings")
	}
	if operation == "plan" || operation == "run" || operation == "pull" {
		flags.StringArray("stage", nil, "Select all jobs in this stage (repeatable)")
		flags.StringArray("job-pattern", nil, "Select job IDs by glob (repeatable)")
		flags.StringArray("job-regex", nil, "Select job IDs by regular expression (repeatable)")
		flags.StringArray("exclude", nil, "Exclude a job ID from selection (repeatable)")
		flags.StringArray("from", nil, "Select jobs reachable from this job (repeatable)")
		flags.StringArray("until", nil, "Select predecessors of this job, including itself (repeatable)")
	}
	if operation == "run" || operation == "stop" || operation == "reap" {
		flags.String("artifact-from", "", "Replay project artifacts recorded by a completed run in this workspace")
		flags.Int("concurrency", 0, "Maximum parallel jobs; 0 uses GOMAXPROCS")
		flags.Bool("staged", false, "Run the staged Git index instead of working files")
		flags.Bool("require-clean", false, "Require committed HEAD and no staged, unstaged or untracked non-ignored files")
		flags.String("grace-period", "", "Termination grace period, e.g. 2s")
		flags.String("isolation", "", "Job workspaces: isolated (private copy per attempt) or shared")
		flags.String("workspace-seed", "", "Isolated workspace content: copy, git (tracked and unignored files) or empty")
		flags.Bool("keep-failed-workspaces", false, "Keep workspaces of failed attempts for inspection")
		flags.StringArray("security-opt", nil, "Security option for every job and service container, e.g. label=disable (repeatable)")
	}
	if operation == "run" || operation == "stop" {
		addVariableFlags(cmd)
		flags.Bool("publish", false, "Emulate release and generic package publication locally")
		flags.BoolP("detach", "d", false, "Start a background run and return its ID")
		flags.Bool("record-project-artifacts", false, "Retain exact project artifact inputs from this run for replay")
		flags.BoolP("verbose", "v", false, "Stream all job output permanently and show all warnings")
		flags.String("attach-shell", "", "Absolute executable path for the F3 job shell (defaults to the job platform's shell)")
		flags.Bool("shell-on-failure", false, "Pause a failing command while its job environment is available for a shell")
		flags.Bool("keep-attached-shell", true, "Keep the job environment available until open job shells exit")
		flags.Duration("failure-shell-wait", 5*time.Minute, "Maximum pause for --shell-on-failure")
		flags.String("notify", "", "Notify on completion: bell or desktop")
	}
	if operation == "validate" || operation == "plan" || operation == "run" ||
		operation == "pull" || operation == "stop" || operation == "graph" {
		flags.String("warnings", "summary", "Warning output: summary or all")
	}
	if operation == "run" {
		flags.Bool("simulate", false, "Exercise scheduling and artifact flow without running jobs")
		flags.StringArray("approve", nil, "Explicitly approve manual jobs (repeatable)")
		flags.Bool("watch", false, "Rerun on workspace changes until interrupted")
		flags.Duration("watch-interval", 500*time.Millisecond, "Polling interval for workspace changes")
		flags.Bool("watch-content", false, "Hash watched file contents each poll (more I/O)")
		flags.String("reuse-from", "", "Reuse compatible jobs from this retained run")
		flags.StringArray("rerun", nil, "Rerun this job while reusing other jobs (repeatable)")
		flags.Bool("no-deps", false, "Rerun only named jobs and reuse dependencies from --reuse-from")
		flags.Bool("retry", false, "Retry failed and manual jobs from the latest matching run")
		flags.String("retry-from", "", "Retry failed and manual jobs from this run ID")
		flags.String("supersession-ref", "", "Explicit local ref for newer-run cancellation")
		flags.String("supersession-commit", "", "Explicit local commit for newer-run cancellation")
		flags.Bool("no-supersession", false, "Do not notify older runs of this invocation's newer commit")
	}
}
