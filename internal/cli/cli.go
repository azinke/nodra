// Package cli provides the single command frontend for nod.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/azinke/nodra/internal/cli/logs"
	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/pkg/artifact"
	"github.com/azinke/nodra/pkg/backend/local"
	ocibackend "github.com/azinke/nodra/pkg/backend/oci"
	"github.com/azinke/nodra/pkg/engine"
	gitlabfrontend "github.com/azinke/nodra/pkg/frontend/gitlab"
	jsonfrontend "github.com/azinke/nodra/pkg/frontend/json"
	"github.com/azinke/nodra/pkg/liveattach"
	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/transfer"
	"github.com/azinke/nodra/pkg/workflow"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"gopkg.in/yaml.v3"
)

type Options struct {
	Stdin      io.Reader
	Stdout     io.Writer
	Stderr     io.Writer
	Dir        string
	UserConfig string
	LookupEnv  func(string) (string, bool)
	// Frontends replaces the default bindings; registration is per invocation.
	Frontends    map[string]engine.Frontend
	SecretStore  secret.Store
	watchChanges []string
}

type application struct {
	options       Options
	outcome       ui.Outcome
	reporter      *ui.Reporter
	root          *cobra.Command
	failureFormat string
	forcedFormat  bool
	cancel        context.CancelFunc
	// securityOptions are the --security-opt values of the current command.
	securityOptions   []string
	attach            *liveattach.Server
	notify            string
	failureShell      string
	failureShellWait  time.Duration
	keepAttachedShell bool
}

// Execute owns parsing and reporting, returning a process-independent exit code.
func Execute(ctx context.Context, args []string, options Options) int {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if options.Stdout == nil {
		options.Stdout = io.Discard
	}
	if options.Stderr == nil {
		options.Stderr = io.Discard
	}
	if options.LookupEnv == nil {
		options.LookupEnv = os.LookupEnv
	}
	app := &application{options: options, outcome: ui.Outcome{Version: 1, Command: "nod"}, cancel: cancel}
	// Cobra can reject an unknown command before parsing persistent flags.
	// Resolve only the reporting format independently so that failure is JSON too.
	failureFormat := "text"
	if value, present := options.LookupEnv("NOD_FORMAT"); present {
		failureFormat = value
		app.forcedFormat = true
	}
	for i := 0; i < len(args) && args[i] != "--"; i++ {
		if args[i] == "--format" && i+1 < len(args) {
			i++
			failureFormat = args[i]
			app.forcedFormat = true
		} else if strings.HasPrefix(args[i], "--format=") {
			failureFormat = strings.TrimPrefix(args[i], "--format=")
			app.forcedFormat = true
		}
	}
	app.failureFormat = failureFormat
	app.root = app.commands()
	app.root.InitDefaultHelpFlag()
	app.root.SetArgs(args)
	app.root.SetOut(options.Stdout)
	app.root.SetErr(options.Stderr)
	app.root.SetHelpFunc(func(cmd *cobra.Command, _ []string) {
		app.outcome.Command = cmd.CommandPath()
		app.outcome.Data = map[string]string{"help": commandHelp(cmd)}
	})
	cmd, err := app.root.ExecuteContextC(ctx)
	if cmd != nil {
		app.outcome.Command = cmd.CommandPath()
	}
	if err != nil {
		app.outcome.Error = err.Error()
		if app.outcome.ExitCode == 0 {
			app.outcome.ExitCode = 2
		}
	}
	if app.reporter == nil {
		// Parsing may fail before settings are available. Explicit output flags
		// still govern the one failure document.
		format := failureFormat
		if format != "json" {
			format = "text"
		}
		app.reporter, err = ui.New(ui.Options{Stdout: options.Stdout, Stderr: options.Stderr, Format: format})
		if err != nil {
			return 3
		}
	}
	if err := errors.Join(app.reporter.Finish(app.outcome), app.reporter.Close()); err != nil {
		return 3
	}
	if result, ok := app.outcome.Data.(engine.RunResult); ok && app.notify != "" {
		app.notifyRun(app.notify, result)
	}
	return app.outcome.ExitCode
}

func (app *application) commands() *cobra.Command {
	root := &cobra.Command{
		Use: "nod", Short: "Validate, plan, and run local or OCI-backed workflows",
		Long:         "Nodra loads provider-neutral JSON or supported GitLab CI YAML. Local commands and OCI containers run with caller-controlled permissions, without sandboxing.",
		Example:      "  nod validate --file nod.workflow.json\n  nod validate --frontend gitlab --file .gitlab-ci.yml\n  nod plan test --format json\n  nod run test --concurrency 4\n  nod config show",
		SilenceUsage: true, SilenceErrors: true,
	}
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetHelpCommand(&cobra.Command{
		Use: "help [COMMAND...]", Short: "Show command help and quick examples",
		RunE: func(_ *cobra.Command, args []string) error {
			target, _, err := root.Find(args)
			if err != nil {
				return app.failure(err, true)
			}
			return target.Help()
		},
	})
	flags := root.PersistentFlags()
	flags.String("config", "", "Replace project settings with this YAML file")
	flags.String("workspace", "", "Workspace root (default current directory)")
	flags.String("format", "text", "Result format: text or json")
	flags.Bool("quiet", false, "Disable progress; retain errors and job output")
	flags.Bool("no-color", false, "Disable colors")
	flags.Bool("non-interactive", false, "Forbid prompts (ordinary commands never prompt)")
	flags.String("storage-root", "", "Private content-addressed storage root")
	root.Flags().Bool("version", false, "Show application and result schema versions")
	descriptions := map[string]string{
		"validate": "Validate a workflow without running jobs",
		"plan":     "Plan a workflow and its selected jobs",
		"run":      "Run a workflow or selected jobs",
		"graph":    "Display a current workflow or stored run graph",
		"pull":     "Prefetch images for selected jobs",
	}
	for _, operation := range []string{"validate", "plan", "run", "graph", "pull"} {
		operation := operation
		use := operation + " [JOB-NAME...]"
		args := cobra.ArbitraryArgs
		if operation == "validate" {
			use = operation
			args = cobra.NoArgs
		}
		if operation == "graph" {
			use, args = "graph [RUN-ID]", cobra.MaximumNArgs(1)
		}
		cmd := &cobra.Command{
			Use: use, Short: descriptions[operation], Args: args,
			Annotations: map[string]string{"workflow-help": "true"},
			Example:     "  nod " + operation + " --file nod.workflow.json --format json",
			RunE: func(cmd *cobra.Command, jobs []string) error {
				if operation == "graph" && len(jobs) > 0 {
					return app.storedGraph(cmd, jobs[0])
				}
				if operation == "run" {
					watch, _ := cmd.Flags().GetBool("watch")
					if watch {
						return app.watchRun(cmd, jobs)
					}
				}
				return app.workflowCommand(cmd, operation, jobs)
			},
		}
		if operation == "graph" {
			cmd.Long = "Display the current workflow graph without running jobs. " +
				"With a RUN-ID, display the stored run graph instead; workflow flags do not affect it."
			cmd.Example += "\n  nod graph 8cff"
		}
		cmd.Flags().String("file", "", "Workflow input file (not settings)")
		cmd.Flags().String("frontend", "", "Workflow frontend (json or gitlab)")
		cmd.Flags().String("shell", "sh", "GitLab script shell executable")
		cmd.Flags().String("backend", "", "Execution backend (local)")
		cmd.Flags().String("runners", "", "Explicit trusted runner profile YAML file")
		cmd.Flags().String("gitlab-url", "https://gitlab.com", "GitLab HTTPS instance URL (does not grant source trust)")
		cmd.Flags().StringArray("source-host", nil, "Explicitly trust an HTTPS configuration source host (repeatable)")
		cmd.Flags().StringArray("project-workspace", nil, "Trust a local checkout for project triggers: PROJECT=PATH (repeatable)")
		cmd.Flags().String("gitlab-token-env", "", "Environment variable holding the GitLab source credential")
		cmd.Flags().String("gitlab-template-ref", "", "Pinned GitLab commit SHA for bundled CI templates")
		cmd.Flags().String("pages-url", "http://localhost:8080/", "Base local Pages URL for CI_PAGES_URL (match nod pages serve)")
		cmd.Flags().Bool("offline", false, "Forbid source fetching (JSON always reads only local input)")
		cmd.Flags().String("secret-provider", "", "Secret provider: keyring or env (no fallback)")
		cmd.Flags().StringArray("secret-env", nil, "Map an approved reference: SCOPE/NAME=ENV_VAR (repeatable)")
		cmd.Flags().StringArray("secret-grant", nil, "Approve a job binding: JOB/BINDING=SCOPE/NAME (repeatable)")
		cmd.Flags().StringArray("child-secret-grant", nil, "Approve a direct child binding: TRIGGER/JOB/BINDING=SCOPE/NAME (repeatable)")
		cmd.Flags().StringArray("env", nil, "Non-secret runtime variable NAME=VALUE (repeatable)")
		cmd.Flags().StringArray("input", nil, "GitLab pipeline input NAME=YAML_VALUE (repeatable)")
		cmd.Flags().StringArray("job-input", nil, "GitLab job input JOB/NAME=YAML_VALUE (repeatable)")
		cmd.Flags().String("ref", "", "GitLab ref for context-dependent rules")
		cmd.Flags().String("mr", "", "Simulate a GitLab merge request against this local target branch ref")
		cmd.Flags().String("event", "", "GitLab event source for context-dependent rules")
		cmd.Flags().StringArray("changed-path", nil, "Changed repository path for rules:changes (repeatable)")
		cmd.Flags().StringArray("compare-to-changes", nil, "Changed path for a compare_to ref: REF=PATH (repeatable)")
		cmd.Flags().Bool("no-git-context", false, "Do not derive GitLab pipeline source or commit variables from local Git metadata")
		cmd.Flags().Bool("pages", false, "Deploy the sites of succeeded Pages jobs to local storage for nod pages serve")
		cmd.Flags().String("commit", "", "Load and execute files from this local Git commit or ref")
		if operation == "plan" {
			cmd.Flags().String("explain", "", "Explain GitLab rule decisions for this job (or * for all)")
		}
		if operation == "plan" || operation == "run" || operation == "pull" {
			cmd.Flags().StringArray("stage", nil, "Select all jobs in this stage (repeatable)")
			cmd.Flags().StringArray("job-pattern", nil, "Select job IDs by glob (repeatable)")
			cmd.Flags().StringArray("job-regex", nil, "Select job IDs by regular expression (repeatable)")
			cmd.Flags().StringArray("exclude", nil, "Exclude a job ID from selection (repeatable)")
			cmd.Flags().StringArray("from", nil, "Select jobs reachable from this job (repeatable)")
			cmd.Flags().StringArray("until", nil, "Select predecessors of this job, including itself (repeatable)")
		}
		if operation == "run" {
			cmd.Flags().BoolP("verbose", "v", false, "Stream all job output permanently instead of animating a bounded tail")
			cmd.Flags().String("attach-shell", "", "Absolute executable path for the F3 job shell (defaults to the job platform's shell)")
			cmd.Flags().Bool("shell-on-failure", false, "Pause a failing command while its job environment is available for a shell")
			cmd.Flags().Bool("keep-attached-shell", true, "Keep the job environment available until open job shells exit")
			cmd.Flags().Duration("failure-shell-wait", 5*time.Minute, "Maximum pause for --shell-on-failure")
			cmd.Flags().Int("concurrency", 0, "Maximum parallel jobs; 0 uses GOMAXPROCS")
			cmd.Flags().StringArray("approve", nil, "Explicitly approve manual jobs (repeatable)")
			cmd.Flags().Bool("watch", false, "Rerun on workspace changes until interrupted")
			cmd.Flags().Duration("watch-interval", 500*time.Millisecond, "Polling interval for workspace changes")
			cmd.Flags().Bool("watch-content", false, "Hash watched file contents each poll (more I/O)")
			cmd.Flags().String("notify", "", "Notify on completion: bell or desktop")
			cmd.Flags().Bool("staged", false, "Run the staged Git index instead of working files")
			cmd.Flags().String("reuse-from", "", "Reuse compatible jobs from this retained run")
			cmd.Flags().StringArray("rerun", nil, "Rerun this job while reusing other jobs (repeatable)")
			cmd.Flags().Bool("no-deps", false, "Rerun only named jobs and reuse dependencies from --reuse-from")
			cmd.Flags().Bool("retry", false, "Retry failed and manual jobs from the latest matching run")
			cmd.Flags().String("retry-from", "", "Retry failed and manual jobs from this run ID")
			cmd.Flags().String("supersession-ref", "", "Explicit local ref for newer-run cancellation")
			cmd.Flags().String("supersession-commit", "", "Explicit local commit for newer-run cancellation")
			cmd.Flags().Bool("no-supersession", false, "Do not notify older runs of this invocation's newer commit")
			cmd.Flags().Bool("require-clean", false, "Require committed HEAD and no staged, unstaged or untracked non-ignored files")
			cmd.Flags().String("grace-period", "", "Termination grace period, e.g. 2s")
			cmd.Flags().String("isolation", "", "Job workspaces: isolated (private copy per attempt) or shared")
			cmd.Flags().String("workspace-seed", "", "Isolated workspace content: copy, git (tracked and unignored files) or empty")
			cmd.Flags().Bool("keep-failed-workspaces", false, "Keep workspaces of failed attempts for inspection")
			cmd.Flags().StringArray("security-opt", nil, "Security option for every job and service container, e.g. label=disable (repeatable)")
		}
		root.AddCommand(cmd)
	}
	config := &cobra.Command{Use: "config", Short: "Inspect or update non-secret settings"}
	show := &cobra.Command{
		Use: "show", Short: "Show effective settings", Args: cobra.NoArgs,
		Example: "  nod config show --format json\n  nod config show --show-origin",
		RunE: func(cmd *cobra.Command, _ []string) error {
			effective, err := app.configure(cmd)
			if err == nil {
				showOrigin, err := cmd.Flags().GetBool("show-origin")
				if err != nil {
					return app.failure(err, true)
				}
				result := ui.ConfigShow{Settings: effective.Settings}
				if showOrigin {
					result.Sources = &effective.Sources
				}
				app.outcome.Data = result
			}
			return err
		},
	}
	show.Flags().Bool("show-origin", false, "Include field origins")
	config.AddCommand(show, &cobra.Command{
		Use: "set KEY VALUE", Short: "Atomically update user settings, never project settings", Args: cobra.ExactArgs(2),
		Example: "  nod config set concurrency 4\n  nod config set storage.root /private/nod\n  nod config set artifact_max_files 20000",
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := app.configure(cmd); err != nil {
				return err
			}
			effective, err := settings.SetEffective(app.settingsOptions(cmd), args[0], args[1])
			if err != nil {
				return app.failure(err, settings.IsInvalid(err))
			}
			isEffective, value, safe := effective.UserSettingResult(args[0])
			result := ui.ConfigSet{Key: args[0], Value: args[1], Updated: "user", Effective: isEffective}
			if !isEffective && safe {
				result.EffectiveValue = &value
			}
			app.outcome.Data = result
			return nil
		},
	})
	config.AddCommand(&cobra.Command{
		Use: "remove KEY", Aliases: []string{"rm"},
		Short: "Remove a setting from the user configuration",
		Args:  cobra.ExactArgs(1),
		Example: "  nod config remove concurrency\n" +
			"  nod config rm environment.MODE\n" +
			"  nod config rm storage.root",
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := app.configure(cmd); err != nil {
				return err
			}
			removed, err := settings.RemoveEffective(app.settingsOptions(cmd), args[0])
			if err != nil {
				return app.failure(err, settings.IsInvalid(err))
			}
			app.outcome.Data = ui.ConfigRemoved{Key: args[0], Removed: removed}
			return nil
		},
	})
	root.AddCommand(app.secretCommand())
	root.AddCommand(app.logCommand())
	root.AddCommand(app.artifactCommand())
	root.AddCommand(app.cacheCommand())
	root.AddCommand(app.storageCommand())
	root.AddCommand(app.pagesCommand())
	root.AddCommand(app.inspectCommand())
	root.AddCommand(app.runsCommand())
	root.AddCommand(app.shellCommand(), app.hooksCommand(), app.doctorCommand(), app.initCommand(), app.gitlabLintCommand())
	root.AddCommand(app.workspaceCommand())
	root.AddCommand(app.runnersCommand())
	root.AddCommand(config, &cobra.Command{
		Use: "version", Short: "Show application and result schema versions", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return app.version(cmd)
		},
	})
	root.RunE = func(cmd *cobra.Command, _ []string) error {
		version, err := cmd.Flags().GetBool("version")
		if err != nil {
			return app.failure(err, true)
		}
		if version {
			return app.version(cmd)
		}
		return cmd.Help()
	}
	return root
}

func (app *application) configure(cmd *cobra.Command) (settings.Effective, error) {
	effective, err := settings.Load(app.settingsOptions(cmd))
	if err != nil {
		format := effective.Settings.Format
		if app.forcedFormat {
			format = app.failureFormat
		}
		if format == "text" || format == "json" {
			var reportErr error
			app.reporter, reportErr = ui.New(ui.Options{
				Stdout: app.options.Stdout, Stderr: app.options.Stderr, Format: format,
			})
			if reportErr != nil {
				return effective, app.failure(errors.Join(err, reportErr), false)
			}
		}
		return effective, app.failure(err, settings.IsInvalid(err))
	}
	s := effective.Settings
	var verbose bool
	var input io.Reader
	if cmd.Name() == "run" {
		if !s.NonInteractive {
			input = app.options.Stdin
		}
		verbose, err = cmd.Flags().GetBool("verbose")
		if err != nil {
			return effective, app.failure(err, true)
		}
	}
	app.reporter, err = ui.New(ui.Options{
		Stdout: app.options.Stdout, Stderr: app.options.Stderr, Format: s.Format,
		Quiet: s.Quiet, NoColor: s.NoColor, Verbose: verbose,
		Terminal: ui.IsTerminal(app.options.Stdout) && ui.IsTerminal(app.options.Stderr),
		Stdin:    input, Cancel: app.cancel,
	})
	if err != nil {
		return effective, app.failure(err, false)
	}
	return effective, nil
}

func (app *application) settingsOptions(cmd *cobra.Command) settings.Options {
	overrides := make(map[string]string)
	cmd.Flags().Visit(func(flag *pflag.Flag) {
		switch flag.Name {
		case "workspace", "file", "frontend", "backend", "concurrency", "offline", "format", "quiet", "no-color", "non-interactive", "storage-root", "grace-period", "secret-provider",
			"isolation", "workspace-seed", "keep-failed-workspaces", "no-git-context", "pages":
			key := strings.ReplaceAll(flag.Name, "-", "_")
			if flag.Name == "storage-root" {
				key = "storage.root"
			}
			overrides[key] = flag.Value.String()
		}
	})
	configPath, _ := cmd.Flags().GetString("config")
	return settings.Options{
		Dir: app.options.Dir, UserConfig: app.options.UserConfig, ProjectConfig: configPath,
		ExplicitConfig: cmd.Flags().Changed("config"), LookupEnv: app.options.LookupEnv, Overrides: overrides,
	}
}

func (app *application) failure(err error, invalid bool) error {
	app.outcome.ExitCode = 3
	if invalid {
		app.outcome.ExitCode = 2
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		app.outcome.ExitCode = 130
	}
	return err
}

type plannedJob = ui.PlannedJob

func (app *application) workflowCommand(cmd *cobra.Command, operation string, selected []string) (resultErr error) {
	effective, err := app.configure(cmd)
	if err != nil {
		return err
	}
	s := effective.Settings
	if operation == "run" {
		if err := app.reporter.StartPreparation(); err != nil {
			return app.failure(err, false)
		}
	}
	projectSettings := s
	commit, _ := cmd.Flags().GetString("commit")
	staged, _ := cmd.Flags().GetBool("staged")
	var snapshot gitSnapshot
	if cmd.Flags().Changed("commit") || staged {
		if commit == "" && !staged || commit != "" && staged || s.Isolation != "isolated" || s.WorkspaceSeed == "empty" {
			return app.failure(errors.New("use one non-empty --commit or --staged with isolated, seeded workspaces"), true)
		}
		if cmd.Flags().Changed("ref") || cmd.Flags().Changed("mr") || staged && cmd.Flags().Changed("require-clean") {
			return app.failure(errors.New("Git snapshot execution is incompatible with --ref, --mr and staged --require-clean"), true)
		}
		snapshot, err = newGitSnapshot(cmd.Context(), s.Workspace, commit, staged)
		if err != nil {
			return app.failure(err, true)
		}
		defer func() {
			if err := os.RemoveAll(filepath.Dir(snapshot.root)); err != nil {
				resultErr = app.failure(errors.Join(resultErr, err), false)
			}
		}()
		s, err = snapshotSettings(s, snapshot)
		if err != nil {
			return app.failure(err, true)
		}
	}
	if operation == "pull" && s.Offline {
		return app.failure(errors.New("pull requires online mode"), true)
	}
	explain, _ := cmd.Flags().GetString("explain")
	if cmd.Flags().Changed("explain") && (explain == "" || s.Frontend != "gitlab") {
		return app.failure(errors.New("--explain requires a job ID or * and the GitLab frontend"), true)
	}
	notify, _ := cmd.Flags().GetString("notify")
	if notify != "" && notify != "bell" && notify != "desktop" {
		return app.failure(errors.New("--notify expects bell or desktop"), true)
	}
	attachShell := ""
	keepShellExplicit := false
	attachPlatform := runtime.GOOS == "linux" || runtime.GOOS == "darwin" || runtime.GOOS == "windows"
	if operation == "run" {
		attachShell, err = cmd.Flags().GetString("attach-shell")
		if err != nil {
			return app.failure(err, true)
		}
		if cmd.Flags().Changed("attach-shell") {
			if err := liveattach.ValidateShell(attachShell); err != nil {
				return app.failure(fmt.Errorf("--attach-shell: %w", err), true)
			}
		}
		hold, _ := cmd.Flags().GetBool("shell-on-failure")
		app.keepAttachedShell, _ = cmd.Flags().GetBool("keep-attached-shell")
		keepShellExplicit = app.keepAttachedShell && cmd.Flags().Changed("keep-attached-shell")
		if keepShellExplicit && liveattach.ValidateShellForBackend(attachShell, "oci") == nil {
			app.failureShell = attachShell
		}
		if cmd.Flags().Changed("failure-shell-wait") && !hold {
			return app.failure(errors.New("--failure-shell-wait requires --shell-on-failure"), true)
		}
		if hold {
			wait, _ := cmd.Flags().GetDuration("failure-shell-wait")
			if !attachPlatform || s.NonInteractive || s.Format != "text" || wait <= 0 || wait > time.Hour {
				return app.failure(errors.New("--shell-on-failure requires an attachment-capable platform, interactive text mode and a positive wait up to one hour"), true)
			}
			app.failureShellWait = wait
			if liveattach.ValidateShellForBackend(attachShell, "oci") == nil {
				app.failureShell = attachShell
			}
		}
	}
	if flag := cmd.Flags().Lookup("security-opt"); flag != nil {
		app.securityOptions, _ = cmd.Flags().GetStringArray("security-opt")
	}
	runnerFile, err := app.runnerFile(cmd)
	if err != nil {
		return app.failure(err, true)
	}
	// Runner profiles are trusted invocation inputs. Freeze the path against
	// the original workspace before using it for both loading and hashing.
	if runnerFile != "" && !filepath.IsAbs(runnerFile) {
		runnerFile = filepath.Join(projectSettings.Workspace, runnerFile)
	}
	runnerConfig, err := loadRunners(projectSettings.Workspace, runnerFile)
	if err != nil {
		return app.failure(err, true)
	}
	allocator, err := app.resourceAllocator(runnerConfig)
	if err != nil {
		return app.failure(err, false)
	}
	provider, grants, environment, err := app.runtimeBindings(cmd, s)
	if err != nil {
		return app.failure(err, true)
	}
	childGrants, err := childSecretGrants(cmd)
	if err != nil {
		return app.failure(err, true)
	}
	if s.Frontend == "json" {
		for _, name := range []string{"input", "job-input", "ref", "mr", "event", "changed-path", "compare-to-changes", "gitlab-url", "source-host", "gitlab-token-env", "gitlab-template-ref", "pages-url"} {
			if cmd.Flags().Changed(name) {
				return app.failure(fmt.Errorf("--%s is only supported by compatible source frontends", name), true)
			}
		}
	}
	if cmd.Flags().Changed("mr") && s.Frontend != "gitlab" {
		return app.failure(errors.New("--mr is only supported by the GitLab frontend"), true)
	}
	projects, err := projectWorkspaces(cmd, projectSettings)
	if err != nil {
		return app.failure(err, true)
	}
	if operation == "run" {
		requireClean, err := cmd.Flags().GetBool("require-clean")
		if err != nil {
			return app.failure(err, true)
		}
		if requireClean {
			if err := requireCleanWorkspace(cmd.Context(), projectSettings.Workspace); err != nil {
				return app.failure(err, true)
			}
			names := make([]string, 0, len(projects))
			for name := range projects {
				names = append(names, name)
			}
			slices.Sort(names)
			for _, name := range names {
				if err := requireCleanWorkspace(cmd.Context(), projects[name].Directory); err != nil {
					return app.failure(fmt.Errorf("project %q: %w", name, err), true)
				}
			}
		}
	}
	frontends := app.options.Frontends
	if frontends == nil {
		shell, err := cmd.Flags().GetString("shell")
		if err != nil {
			return app.failure(fmt.Errorf("read shell option: %w", err), true)
		}
		var resolver gitlabfrontend.SourceResolver
		if s.Frontend == "gitlab" {
			resolver, err = app.sourceResolver(cmd, s)
			if err != nil {
				return app.failure(err, true)
			}
		}
		frontends = map[string]engine.Frontend{
			"json": jsonfrontend.Frontend{}, "gitlab": gitlabfrontend.Frontend{Shell: shell, Resolver: resolver, GitHistory: localGitFileCommits, Projects: projects},
		}
	}
	frontend, exists := frontends[s.Frontend]
	if !exists || frontend == nil {
		return app.failure(fmt.Errorf("frontend %q is not configured", s.Frontend), true)
	}
	inputs, err := parseInputs(cmd)
	if err != nil {
		return app.failure(err, true)
	}
	jobInputs, err := parseJobInputs(cmd)
	if err != nil {
		return app.failure(err, true)
	}
	invocationContext, err := parseInvocationContext(cmd)
	if err != nil {
		return app.failure(err, true)
	}
	if s.Frontend == "gitlab" && !cmd.Flags().Changed("changed-path") {
		if staged {
			invocationContext.ChangedPaths = snapshot.changed
		}
		if app.options.watchChanges != nil {
			invocationContext.ChangedPaths = app.options.watchChanges
		}
	}
	runID, err := engine.NewRunID()
	if err != nil {
		return app.failure(err, false)
	}
	var predefined map[string]string
	if s.Frontend == "gitlab" {
		mrTarget, err := cmd.Flags().GetString("mr")
		if err != nil {
			return app.failure(fmt.Errorf("read MR target: %w", err), true)
		}
		if cmd.Flags().Changed("mr") && (mrTarget == "" || s.NoGitContext) {
			return app.failure(errors.New("--mr requires a non-empty target and local Git context (incompatible with --no-git-context)"), true)
		}
		pagesURL, err := cmd.Flags().GetString("pages-url")
		if err != nil {
			return app.failure(fmt.Errorf("read Pages URL: %w", err), true)
		}
		predefined, err = localPagesVariables(pagesURL)
		if err != nil {
			return app.failure(err, true)
		}
		if !s.NoGitContext {
			dir := s.Workspace
			if dir == "" {
				dir = filepath.Dir(s.File)
			}
			request := newGitContextRequest(dir, environment, invocationContext)
			variables := snapshot.contextVariables(cmd.Context(), request)
			if cmd.Flags().Changed("mr") {
				variables, invocationContext, err = localMRContext(cmd.Context(), request, mrTarget, invocationContext)
				if err != nil {
					return app.failure(err, true)
				}
			}
			for key, value := range variables {
				predefined[key] = value
			}
		}
	}
	loaded, err := frontend.Load(cmd.Context(), engine.LoadRequest{
		File: s.File, Workspace: s.Workspace, Offline: s.Offline, Variables: environment,
		Predefined: predefined, Inputs: inputs, JobInputs: jobInputs, Context: invocationContext, RunID: runID, Explain: explain != "",
	})
	if err != nil {
		return app.failure(err, false)
	}
	app.outcome.Diagnostics = append(app.outcome.Diagnostics, loaded.Diagnostics...)
	var explanations []engine.JobExplanation
	if explain != "" {
		found := explain == "*"
		for _, item := range loaded.Explanations {
			if item.JobID == "" || item.JobID == explain || explain == "*" {
				explanations = append(explanations, item)
			}
			found = found || item.JobID == explain
		}
		app.outcome.Data = ui.PlanResult{Explanations: explanations, Sources: loaded.Sources}
		if !found && !diagnosticErrors(app.outcome.Diagnostics) {
			return app.failure(fmt.Errorf("job %q has no GitLab rule decision in this workflow", explain), true)
		}
	}
	if diagnosticErrors(app.outcome.Diagnostics) {
		app.outcome.ExitCode = 2
		return nil
	}
	if operation == "run" && (attachPlatform || keepShellExplicit) {
		app.attach, err = liveattach.NewServer("")
		if err != nil {
			if keepShellExplicit {
				return app.failure(fmt.Errorf("initialize --keep-attached-shell: %w", err), false)
			}
			if app.failureShellWait > 0 {
				return app.failure(fmt.Errorf("initialize failure shell: %w", err), false)
			}
			app.outcome.Diagnostics = append(app.outcome.Diagnostics, workflow.Diagnostic{
				Severity: workflow.SeverityWarning, Code: "cli.shell.unavailable",
				Message: "live shells are unavailable: " + err.Error(),
			})
		} else {
			defer func() {
				if err := app.attach.Close(); err != nil {
					resultErr = app.failure(errors.Join(resultErr, fmt.Errorf("close live shells: %w", err)), false)
				}
			}()
			app.reporter.SetShellHandler(func(ctx context.Context, identity engine.JobIdentity) error {
				return app.withShellTerminal(func() error {
					return app.attach.AttachIdentity(ctx, identity, attachShell, app.options.Stdin, app.options.Stdout, app.options.Stderr)
				})
			})
		}
	}
	backends, hasOCI, err := app.executionBackends(s, environment, runnerConfig)
	if err != nil {
		return app.failure(err, false)
	}
	poolRoot := ""
	if allocator != nil {
		poolRoot, err = app.runnerStateRoot()
		if err != nil {
			return app.failure(err, false)
		}
	}
	workspaces, err := workspaceProvider(s, loaded.Workflow, hasOCI, poolRoot)
	if err != nil {
		return app.failure(err, false)
	}
	if item, ok := sharedWorkspaceWarning(s); ok && operation == "run" {
		app.outcome.Diagnostics = append(app.outcome.Diagnostics, item)
	}
	runnerOptions := engine.Options{
		Backends: backends, Events: app.reporter, Output: app.reporter.Output,
		Secrets: provider, Workspaces: workspaces, Runners: runnerConfig.profiles(),
		RunnerAllocator: allocator, Deployments: engine.NewLocalDeployments(), Pages: s.Pages,
	}
	runnerOptions.ChildLoader = loaded.ChildLoader
	runnerOptions.ChildWorkspaces, err = childWorkspaceBindings(cmd.Context(), s, projects, hasOCI, poolRoot, nil)
	if err != nil {
		return app.failure(err, false)
	}
	if sources, ok := workspaces.(engine.SourcePreparer); ok && s.WorkspaceSeed != "empty" {
		runnerOptions.Sources = sources
	}
	runner, err := engine.New(runnerOptions)
	if err != nil {
		return app.failure(err, false)
	}
	identity := projectSettings.File
	if !filepath.IsAbs(identity) {
		identity = filepath.Join(projectSettings.Workspace, identity)
	}
	if canonical, err := filepath.EvalSymlinks(identity); err == nil {
		identity = canonical
	}
	planRequest, err := selectionRequest(cmd, engine.PlanRequest{
		Workflow: loaded.Workflow, Jobs: selected, Backend: s.Backend, SecretGrants: grants,
		WorkflowIdentity: identity, ChildSecretGrants: childGrants,
	})
	if err != nil {
		return app.failure(err, true)
	}
	planned, err := runner.Plan(cmd.Context(), planRequest)
	addDiagnostics := func(items []workflow.Diagnostic) {
		for _, item := range items {
			if item.Code == "plan.pages.disabled" {
				item.Message += "; use nod run --pages to deploy it locally for nod pages serve"
				if slices.Contains(app.outcome.Diagnostics, item) {
					continue
				}
			}
			app.outcome.Diagnostics = append(app.outcome.Diagnostics, item)
		}
	}
	addDiagnostics(planned.Diagnostics)
	if err != nil {
		return app.failure(err, false)
	}
	if diagnosticErrors(app.outcome.Diagnostics) {
		app.outcome.ExitCode = 2
		return nil
	}
	if operation == "validate" {
		data := ui.ValidationResult{
			Valid: true, Jobs: loaded.Workflow.Len(), Sources: loaded.Sources,
			Name: loaded.Workflow.Name(), Variables: loaded.Workflow.Variables(),
		}
		app.outcome.Data = data
		return nil
	}
	if operation == "plan" {
		jobs := make([]plannedJob, 0, len(planned.Plan.Jobs()))
		for _, job := range planned.Plan.Jobs() {
			entry := plannedJob{Job: job.Job(), Backend: job.Backend(), Runner: job.Runner()}
			if job.BlockedReason() != "" {
				entry.Status = engine.StatusBlocked
				entry.BlockedReason = job.BlockedReason()
			}
			if runnerConfig != nil {
				profile := runnerConfig.Runners[job.Runner()]
				entry.Executor, entry.Pool = profile.Executor, profile.Pool
			}
			jobs = append(jobs, entry)
		}
		data := ui.PlanResult{
			Jobs: jobs, Sources: loaded.Sources, Explanations: explanations,
			Name: planned.Plan.Name(), Variables: planned.Plan.Variables(),
		}
		app.outcome.Data = data
		return nil
	}
	if operation == "graph" {
		return app.currentGraph(planned.Plan)
	}
	if operation == "pull" {
		return app.pullImages(cmd.Context(), planned.Plan, backends, runnerOptions.Runners)
	}
	reuseFrom, rerun, err := reuseOptions(cmd, planRequest)
	if err != nil {
		return app.failure(err, true)
	}
	supersessionRef, err := cmd.Flags().GetString("supersession-ref")
	if err != nil {
		return app.failure(err, true)
	}
	supersessionCommit, err := cmd.Flags().GetString("supersession-commit")
	if err != nil {
		return app.failure(err, true)
	}
	noSupersession, err := cmd.Flags().GetBool("no-supersession")
	if err != nil {
		return app.failure(err, true)
	}
	if supersessionRef == "" {
		supersessionRef = environment["CI_COMMIT_REF_NAME"]
		if supersessionRef == "" {
			supersessionRef = invocationContext.Ref
		}
		if supersessionRef == "" {
			supersessionRef = predefined["CI_COMMIT_REF_NAME"]
		}
	}
	if supersessionCommit == "" {
		supersessionCommit = environment["CI_COMMIT_SHA"]
		if supersessionCommit == "" {
			supersessionCommit = predefined["CI_COMMIT_SHA"]
		}
	}
	if snapshot.root != "" && !cmd.Flags().Changed("supersession-commit") {
		supersessionCommit = snapshot.commit
		if snapshot.commit == "" && !cmd.Flags().Changed("supersession-ref") {
			// An unborn staged branch has rule context but no coordination commit.
			supersessionRef = ""
		}
	}
	coordinator, coordinationScope, supersession, err := app.localRunCoordination(cmd.Context(), projectSettings.Workspace,
		engine.SupersessionContext{Ref: supersessionRef, Commit: supersessionCommit})
	if err != nil {
		return app.failure(err, true)
	}
	if (cmd.Flags().Changed("supersession-ref") || cmd.Flags().Changed("supersession-commit")) &&
		(supersession.Ref == "" || supersession.Commit == "") {
		return app.failure(errors.New("explicit local coordination requires both a ref and a commit outside Git"), true)
	}
	noSupersession = noSupersession || snapshot.root != ""
	supersession.NewCommit = !noSupersession && supersession.Ref != "" && supersession.Commit != ""
	if runtime.GOOS != "linux" {
		app.outcome.Diagnostics = append(app.outcome.Diagnostics, workflow.Diagnostic{
			Severity: workflow.SeverityWarning, Code: "local.coordination.process_only",
			Message: "shared local coordination requires Linux; resource groups and new-commit notifications are limited to this process",
		})
	}
	if err := app.reporter.SetPlan(planned.Plan); err != nil {
		return app.failure(err, false)
	}
	store, releaseRun, err := app.openRunStore(s.StorageRoot)
	if err != nil {
		return app.failure(err, false)
	}
	retryRequested, err := cmd.Flags().GetBool("retry")
	if err != nil {
		return app.failure(errors.Join(fmt.Errorf("read retry option: %w", err), releaseRun(), store.Close()), true)
	}
	retryFrom, err := cmd.Flags().GetString("retry-from")
	if err != nil {
		return app.failure(errors.Join(fmt.Errorf("read retry source: %w", err), releaseRun(), store.Close()), true)
	}
	shell, err := cmd.Flags().GetString("shell")
	if err != nil {
		return app.failure(errors.Join(fmt.Errorf("read shell option: %w", err), releaseRun(), store.Close()), true)
	}
	var retry *engine.RetryState
	retryOf := ""
	if reuseFrom != "" && (retryRequested || retryFrom != "") {
		return app.failure(errors.Join(errors.New("--reuse-from is incompatible with --retry and --retry-from"), releaseRun(), store.Close()), true)
	}
	fingerprintPlan := planned.Plan
	if reuseFrom != "" {
		fingerprintPlan, err = reuseFingerprintPlan(cmd.Context(), runner, planRequest, store, reuseFrom)
		if err != nil {
			return app.failure(errors.Join(err, releaseRun(), store.Close()), true)
		}
	}
	if snapshot.root != "" {
		loaded.Sources = snapshot.rebaseSources(loaded.Sources, projectSettings.Workspace)
	}
	workspaceHash := "git:" + snapshot.tree
	if snapshot.root == "" {
		workspaceHash, err = workspaceDigest(cmd.Context(), s.Workspace, s.StorageRoot, scratchRoot(s), poolRoot)
		if err != nil {
			err = fmt.Errorf("fingerprint workspace for retry validation: %w", err)
		}
	}
	var projectHashes map[string]string
	if err == nil && len(projects) > 0 {
		projectHashes, err = mappedWorkspaceDigests(cmd.Context(), projects, s.StorageRoot, scratchRoot(s), poolRoot)
	}
	fingerprintFor := func(plan *engine.Plan) (string, error) {
		return executionFingerprint(
			cmd.Context(), store, storeScope(projectSettings), s.Frontend, identity, s.File, loaded, plan,
			environment, predefined, app.executionEnvironment(s, environment),
			inputs, jobInputs, invocationContext, runnerConfig, grants, childGrants, runID, shell,
			runnerFile, workspaceHash, app.securityOptions, s, projectHashes,
		)
	}
	var fingerprint, sourceFingerprint string
	if err == nil {
		fingerprint, err = fingerprintFor(planned.Plan)
	}
	sourceFingerprint = fingerprint
	if err == nil && fingerprintPlan != planned.Plan {
		sourceFingerprint, err = fingerprintFor(fingerprintPlan)
	}
	if err != nil {
		if retryRequested || retryFrom != "" || reuseFrom != "" {
			return app.failure(errors.Join(err, releaseRun(), store.Close()), false)
		}
		app.outcome.Diagnostics = append(app.outcome.Diagnostics, workflow.Diagnostic{
			Severity: workflow.SeverityWarning, Code: "retry.fingerprint.unavailable",
			Message: "retry validation is unavailable for this run: " + err.Error(),
		})
		fingerprint = ""
	}
	approved, _ := cmd.Flags().GetStringArray("approve")
	if retryRequested || retryFrom != "" || reuseFrom != "" {
		sourceID := retryFrom
		if reuseFrom != "" {
			sourceID = reuseFrom
		}
		source, err := selectRetrySourceWithApprovals(
			store, sourceID, storeScope(projectSettings), projectSettings.Workspace, s.Frontend, identity, sourceFingerprint, reuseFrom != "", approved,
		)
		if err != nil {
			return app.failure(errors.Join(err, releaseRun(), store.Close()), true)
		}
		if reuseFrom != "" {
			retry, err = reuseState(source, planned.Plan, rerun)
		} else {
			retry, err = retryState(source, approved)
		}
		if err != nil {
			return app.failure(errors.Join(err, releaseRun(), store.Close()), true)
		}
		retryOf = source.ID
		if s.Isolation == "shared" {
			for _, job := range retry.Jobs {
				if job.Status == engine.StatusSuccess || job.Status == engine.StatusReused {
					app.outcome.Diagnostics = append(app.outcome.Diagnostics, workflow.Diagnostic{
						Severity: workflow.SeverityWarning, Code: "retry.shared_workspace",
						Message: "reused jobs do not restore shared workspace outputs; use a fresh run if those outputs are needed",
					})
					break
				}
			}
		}
	}
	recorder := logs.New(store, app.reporter, app.reporter.Output, app.reporter.LogReady)
	recorder.SetPlan(planned.Plan)
	recorder.SetArtifactScope(storeScope(projectSettings))
	workflowName := ""
	if s.File != "" {
		workflowName = filepath.Base(s.File)
	}
	recorder.SetRunContext(projectSettings.Workspace, workflowName)
	recorder.SetRetryContext(s.Frontend, identity, fingerprint, retryOf)
	files, err := transfer.NewWithPagesLimit(store, storeScope(projectSettings), artifact.Limits{Files: s.ArtifactMaxFiles, FileBytes: s.ArtifactMaxFileSize, TotalBytes: s.ArtifactMaxTotalSize}, s.PagesMaxSiteSize)
	if err != nil {
		return app.failure(errors.Join(err, recorder.Close(), releaseRun(), store.Close()), false)
	}
	runnerOptions.Events, runnerOptions.Output, runnerOptions.Files = recorder, recorder.Output, files
	runnerOptions.ChildWorkspaces, err = childWorkspaceBindings(cmd.Context(), s, projects, hasOCI, poolRoot, store)
	if err != nil {
		return app.failure(errors.Join(err, recorder.Close(), releaseRun(), store.Close()), false)
	}
	runner, err = engine.New(runnerOptions)
	if err != nil {
		return app.failure(errors.Join(err, recorder.Close(), releaseRun(), store.Close()), false)
	}
	result, err := runner.Run(cmd.Context(), planned.Plan, engine.RunOptions{
		RunID: runID, Concurrency: s.Concurrency, ApprovedManualJobs: approved, Retry: retry,
		Coordinator: coordinator, CoordinationScope: coordinationScope, Supersession: supersession,
		SuppressSupersession: noSupersession,
	})
	if app.attach != nil {
		select {
		case attachErr := <-app.attach.Errors():
			app.outcome.Diagnostics = append(app.outcome.Diagnostics, workflow.Diagnostic{
				Severity: workflow.SeverityWarning, Code: "cli.shell.unavailable",
				Message: "live shells were unavailable for at least one attempt: " + attachErr.Error(),
			})
		default:
		}
	}
	var saveErr error
	if result.ID != "" {
		saveErr = recorder.SaveRun(result)
	}
	// Retire and prune superseded Pages records after releasing this run's lease.
	err = errors.Join(err, saveErr, recorder.Close(), releaseRun(), removeSupersededPages(store, s.Pages), store.Close())
	app.outcome.Data = result
	app.notify = notify
	addDiagnostics(result.Diagnostics)
	if err != nil {
		return app.failure(err, errors.Is(err, secret.ErrNotFound) || errors.Is(err, secret.ErrInvalid))
	}
	switch {
	case diagnosticErrors(result.Diagnostics):
		app.outcome.ExitCode = 2
	case result.Outcome == engine.OutcomeCanceled:
		app.outcome.ExitCode = 130
	case result.Outcome != engine.OutcomeSuccess:
		app.outcome.ExitCode = 1
	}
	return nil
}

func (app *application) openFailureShell(ctx context.Context, identity engine.JobIdentity) {
	if app.reporter != nil {
		app.reporter.OpenFailureShell(ctx, identity)
	}
}

// executionBackend builds the local backend, wrapped by the OCI backend for
// frontends whose jobs may name images.
func (app *application) executionBackend(s settings.Settings, environment map[string]string) (engine.Backend, error) {
	baseEnv := app.executionEnvironment(s, environment)
	localBackend, err := local.New(local.Options{
		Workspace: s.Workspace, GracePeriod: s.GracePeriod, Environment: baseEnv, Isolated: s.Isolation != "shared",
		RejectImages: s.Frontend == "json", Attach: app.attach, KeepAttachedShell: app.keepAttachedShell, FailureShellWait: app.failureShellWait, OnFailureShell: app.openFailureShell,
	})
	if err != nil {
		return nil, err
	}
	if s.Frontend != "gitlab" {
		return localBackend, nil
	}
	return ocibackend.New(localBackend, ocibackend.Options{
		Workspace: s.Workspace, Environment: baseEnv, Offline: s.Offline, SecurityOptions: app.securityOptions,
		Attach: app.attach, KeepAttachedShell: app.keepAttachedShell, FailureShell: app.failureShell, FailureShellWait: app.failureShellWait, OnFailureShell: app.openFailureShell,
	})
}

func (app *application) executionEnvironment(s settings.Settings, environment map[string]string) map[string]string {
	baseEnv := make(map[string]string)
	if path, present := app.options.LookupEnv("PATH"); present {
		baseEnv["PATH"] = path
	}
	if s.Frontend == "gitlab" {
		// The frontend applies pipeline variables and child forwarding per job.
		environment = nil
	}
	for name, value := range environment {
		for existing := range baseEnv {
			if strings.EqualFold(name, existing) {
				delete(baseEnv, existing)
			}
		}
		baseEnv[name] = value
	}
	return baseEnv
}

func parseInputs(cmd *cobra.Command) (map[string]any, error) {
	values, err := cmd.Flags().GetStringArray("input")
	if err != nil {
		return nil, fmt.Errorf("read input flags: %w", err)
	}
	result := make(map[string]any, len(values))
	for _, entry := range values {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("input %q must be NAME=YAML_VALUE", entry)
		}
		if _, duplicate := result[name]; duplicate {
			return nil, fmt.Errorf("input %q was provided more than once", name)
		}
		var decoded any
		if err := yaml.Unmarshal([]byte(value), &decoded); err != nil {
			return nil, fmt.Errorf("parse input %q: %w", name, err)
		}
		result[name] = decoded
	}
	return result, nil
}

func parseInvocationContext(cmd *cobra.Command) (engine.InvocationContext, error) {
	ref, err := cmd.Flags().GetString("ref")
	if err != nil {
		return engine.InvocationContext{}, fmt.Errorf("read ref flag: %w", err)
	}
	event, err := cmd.Flags().GetString("event")
	if err != nil {
		return engine.InvocationContext{}, fmt.Errorf("read event flag: %w", err)
	}
	changed, err := cmd.Flags().GetStringArray("changed-path")
	if err != nil {
		return engine.InvocationContext{}, fmt.Errorf("read changed-path flags: %w", err)
	}
	var changedPaths []string
	if cmd.Flags().Changed("changed-path") {
		if len(changed) == 1 && changed[0] == "" {
			changedPaths = []string{}
		} else {
			changedPaths = changed
		}
	}
	byRef := make(map[string][]string)
	entries, err := cmd.Flags().GetStringArray("compare-to-changes")
	if err != nil {
		return engine.InvocationContext{}, fmt.Errorf("read compare-to-changes flags: %w", err)
	}
	for _, entry := range entries {
		refName, paths, ok := strings.Cut(entry, "=")
		if !ok || strings.TrimSpace(refName) == "" {
			return engine.InvocationContext{}, fmt.Errorf("compare-to-changes %q must be REF=PATH", entry)
		}
		if paths == "" {
			if _, exists := byRef[refName]; !exists {
				byRef[refName] = []string{}
			}
		} else {
			byRef[refName] = append(byRef[refName], paths)
		}
	}
	if len(entries) == 0 {
		byRef = nil
	}
	return engine.InvocationContext{Ref: ref, Event: event, ChangedPaths: changedPaths, ChangesByRef: byRef}, nil
}

func diagnosticErrors(diagnostics []workflow.Diagnostic) bool {
	for _, item := range diagnostics {
		if item.Severity == workflow.SeverityError {
			return true
		}
	}
	return false
}
