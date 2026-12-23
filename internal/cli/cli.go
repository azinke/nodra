// Package cli provides the single command frontend for nod.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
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
	"github.com/azinke/nodra/pkg/backend/simulate"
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
	Frontends          map[string]engine.Frontend
	SecretStore        secret.Store
	watchChanges       []string
	replayedSavedFlags map[string]bool
	arguments          []string
	detachedRunID      string
}

type application struct {
	options        Options
	outcome        ui.Outcome
	reporter       *ui.Reporter
	root           *cobra.Command
	commandFlags   map[string]string
	commandChoices map[string][]string
	savedFlags     map[string]bool
	loadedSettings *settings.Effective
	cancel         context.CancelFunc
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
	var workerDiagnostics io.Writer
	if len(args) >= 3 && args[0] == detachedWorkerCommand && workflow.ValidRunID(args[1]) {
		options.detachedRunID, args = args[1], args[2:]
		workerDiagnostics = options.Stderr
		options.Stdout, options.Stderr = io.Discard, io.Discard
	}
	options.arguments = slices.Clone(args)
	if options.Stdout == nil {
		options.Stdout = io.Discard
	}
	if options.Stderr == nil {
		options.Stderr = io.Discard
	}
	if options.LookupEnv == nil {
		options.LookupEnv = os.LookupEnv
	}
	savedFlags := maps.Clone(options.replayedSavedFlags)
	options.replayedSavedFlags = nil
	app := &application{options: options, outcome: ui.Outcome{Version: 1, Command: "nod"}, savedFlags: savedFlags, cancel: cancel}
	app.root = app.commands()
	app.root.InitDefaultHelpFlag()
	app.root.SetArgs(args)
	app.root.SetOut(options.Stdout)
	app.root.SetErr(options.Stderr)
	app.root.SetHelpFunc(func(cmd *cobra.Command, _ []string) {
		app.outcome.Command = cmd.CommandPath()
		if err := validateExplicitFormat(cmd); err != nil {
			app.outcome.ExitCode = 2
			app.outcome.Error = err.Error()
			return
		}
		app.outcome.Data = map[string]string{"help": commandHelp(cmd)}
	})
	cmd, err := app.root.ExecuteContextC(ctx)
	if cmd != nil && cmd.Name() == cobra.ShellCompRequestCmd {
		// Cobra writes its own shell protocol, including a final directive line.
		if err != nil {
			fmt.Fprintln(options.Stderr, err)
			return 2
		}
		return 0
	}
	if cmd != nil {
		app.outcome.Command = cmd.CommandPath()
	}
	if err != nil {
		app.outcome.Error = err.Error()
		if app.outcome.ExitCode == 0 {
			app.outcome.ExitCode = 2
		}
	}
	if workerDiagnostics != nil {
		writeWorkerPreflightFailure(workerDiagnostics, app.outcome)
	}
	if app.reporter == nil {
		app.reporter, err = app.newReportingOnlyReporter(app.reportingSettings(cmd))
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
		SilenceUsage: true, SilenceErrors: true,
	}
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetHelpCommand(&cobra.Command{
		Use: "help [COMMAND...]", Short: "Show command help and quick examples",
		RunE: func(_ *cobra.Command, args []string) error {
			target, remaining, err := root.Find(args)
			if err != nil {
				return app.failure(err, true)
			}
			if err := cobra.NoArgs(target, remaining); err != nil {
				return app.failure(err, true)
			}
			return target.Help()
		},
	})
	flags := root.PersistentFlags()
	flags.String("config", "", "Replace project settings with this YAML file")
	flags.String("workspace", "", "Workspace root (default current directory)")
	flags.String("format", "text", "Result format: text, json, or jsonl")
	flags.Bool("quiet", false, "Disable progress; retain errors and job output")
	flags.Bool("no-color", false, "Disable colors")
	flags.Bool("non-interactive", false, "Forbid prompts (ordinary commands never prompt)")
	flags.String("storage-root", "", "Private content-addressed storage root")
	flags.Bool(skipCommandDefaultsFlag, false, "Ignore saved command options for this invocation")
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
			RunE: func(cmd *cobra.Command, jobs []string) error {
				if operation == "graph" && len(jobs) > 0 {
					return app.storedGraph(cmd, jobs[0])
				}
				if operation == "run" {
					watch, _ := cmd.Flags().GetBool("watch")
					if watch {
						if detach, _ := cmd.Flags().GetBool("detach"); detach {
							return app.failure(errors.New("--detach cannot be combined with --watch"), true)
						}
						return app.watchRun(cmd, jobs)
					}
					if err := app.validateWatchOptions(cmd); err != nil {
						return app.failure(err, true)
					}
				}
				return app.workflowCommand(cmd, operation, jobs, environmentStopRequest{})
			},
		}
		if operation == "graph" {
			cmd.Long = "Display the current workflow graph without running jobs. " +
				"With a RUN-ID, display the stored run graph instead; workflow flags do not affect it."
		}
		addWorkflowFlags(cmd, operation)
		root.AddCommand(cmd)
	}
	root.AddCommand(app.environmentCommand())
	root.AddCommand(app.runControlCommands()...)
	root.AddCommand(app.completionCommand())
	config := &cobra.Command{Use: "config", Short: "Inspect or update non-secret settings"}
	config.PersistentFlags().Bool("user", false, "Use the user settings without project or environment overrides")
	show := &cobra.Command{
		Use: "list", Aliases: []string{"ls", "show"}, Short: "List effective settings", Args: cobra.NoArgs,
		Example: "  nod config list --format json\n  nod config list --show-origin",
		RunE: func(cmd *cobra.Command, _ []string) error {
			effective, err := app.configure(cmd)
			if err == nil {
				showOrigin, err := cmd.Flags().GetBool("show-origin")
				if err != nil {
					return app.failure(err, true)
				}
				userOnly, _ := cmd.Flags().GetBool("user")
				result := ui.ConfigShow{Settings: effective.Settings, UserOnly: userOnly}
				if showOrigin {
					result.Sources = &effective.Sources
					result.Files = effective.Files
					result.EnvironmentSources = effective.EnvironmentSources()
				}
				app.outcome.Data = result
			}
			return err
		},
	}
	show.Flags().Bool("show-origin", false, "Include field origins")
	config.AddCommand(show, &cobra.Command{
		Use: "set KEY VALUE", Short: "Atomically update user settings, never project settings", Args: cobra.ExactArgs(2),
		Example: "  nod config set concurrency 4\n  nod config set commands.run.verbose true\n  nod config set commands.pages.serve.listen 127.0.0.1:9000",
		RunE: func(cmd *cobra.Command, args []string) error {
			opts := app.settingsOptions(cmd)
			if err := app.configureConfigEdit(opts); err != nil {
				return err
			}
			effective, err := settings.SetEffective(opts, args[0], args[1])
			if err != nil {
				return app.failure(err, settings.IsInvalid(err))
			}
			isEffective, value, safe := effective.UserSettingResult(args[0])
			result := ui.ConfigSet{Key: args[0], Value: args[1], Updated: "user", Effective: isEffective, UserOnly: opts.UserOnly}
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
			"  nod config rm storage_root",
		RunE: func(cmd *cobra.Command, args []string) error {
			opts := app.settingsOptions(cmd)
			if err := app.configureConfigEdit(opts); err != nil {
				return err
			}
			removed, _, err := settings.RemoveWithSettings(opts, args[0])
			if err != nil {
				return app.failure(err, settings.IsInvalid(err))
			}
			app.outcome.Data = ui.ConfigRemoved{Key: args[0], Removed: removed, UserOnly: opts.UserOnly}
			return nil
		},
	})
	config.AddCommand(app.configCredentialCommand())
	root.AddCommand(app.secretCommand())
	root.AddCommand(app.logCommand())
	root.AddCommand(app.artifactCommand())
	root.AddCommand(app.cacheCommand())
	root.AddCommand(app.storageCommand())
	root.AddCommand(app.pagesCommand())
	root.AddCommand(app.registryCommand())
	root.AddCommand(app.publishCommand())
	root.AddCommand(app.inspectCommand())
	root.AddCommand(app.runsCommand())
	root.AddCommand(app.shellCommand(), app.hooksCommand(), app.doctorCommand(), app.initCommand(), app.lintCommand())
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
	configureNamespaces(root)
	configureCommandHelp(root)
	app.registerCommandFlags(root)
	app.registerCompletions(root)
	root.PersistentPreRunE = app.applyCommandDefaults
	return root
}

func (app *application) loadSettings(cmd *cobra.Command) (settings.Effective, error) {
	if app.loadedSettings != nil {
		return *app.loadedSettings, nil
	}
	effective, err := settings.Load(app.settingsOptions(cmd))
	if err != nil {
		// Execute resolves the reporting format independently of invalid settings.
		return effective, app.failure(err, settings.IsInvalid(err))
	}
	app.loadedSettings = &effective
	return effective, nil
}

func (app *application) configure(cmd *cobra.Command) (settings.Effective, error) {
	effective, err := app.loadSettings(cmd)
	if err != nil {
		return effective, err
	}
	s := effective.Settings
	var verbose bool
	var input io.Reader
	runReport := cmd.Name() == "run" || cmd.Annotations["run-report"] == "true"
	if runReport {
		if !s.NonInteractive {
			input = app.options.Stdin
		}
	}
	if cmd.Flags().Lookup("verbose") != nil {
		verbose, err = cmd.Flags().GetBool("verbose")
		if err != nil {
			return effective, app.failure(err, true)
		}
	}
	warningMode := ui.WarningMode("")
	if flag := cmd.Flags().Lookup("warnings"); flag != nil {
		value, err := cmd.Flags().GetString("warnings")
		if err != nil {
			return effective, app.failure(err, true)
		}
		switch mode := ui.WarningMode(value); mode {
		case ui.WarningModeSummary, ui.WarningModeAll:
			warningMode = mode
		default:
			return effective, app.failure(fmt.Errorf("unsupported --warnings mode %q (expected summary or all)", value), true)
		}
		if !flag.Changed && verbose {
			warningMode = ui.WarningModeAll
		}
	}
	app.reporter, err = ui.New(ui.Options{
		Stdout: app.options.Stdout, Stderr: app.options.Stderr, Format: s.Format,
		Quiet: s.Quiet, NoColor: s.NoColor, Verbose: verbose, WarningMode: warningMode,
		FilterNotices: runReport || cmd.Name() == "graph",
		Terminal:      ui.IsTerminal(app.options.Stdout) && ui.IsTerminal(app.options.Stderr),
		Stdin:         input, Cancel: app.cancel,
	})
	if err != nil {
		return effective, app.failure(err, false)
	}
	return effective, nil
}

func (app *application) settingsOptions(cmd *cobra.Command) settings.Options {
	overrides := make(map[string]string)
	cmd.Flags().Visit(func(flag *pflag.Flag) {
		if cmd.Annotations["stored-graph"] == "true" && cmd.LocalNonPersistentFlags().Lookup(flag.Name) == flag {
			return
		}
		key := sharedFlagSetting(flag.Name)
		switch key {
		case "":
		case "artifact_hosts", "gitlab.source_hosts":
			hosts, _ := cmd.Flags().GetStringArray(flag.Name)
			encoded, _ := json.Marshal(hosts)
			overrides[key] = string(encoded)
		default:
			overrides[key] = flag.Value.String()
		}
	})
	configPath, _ := cmd.Flags().GetString("config")
	userOnly, _ := cmd.Flags().GetBool("user")
	var frontends map[string]bool
	if cmd.Name() == "doctor" || cmd.Name() == "init" ||
		(cmd.Parent() != nil && (cmd.Parent().Name() == "config" ||
			cmd.Parent().Parent() != nil && cmd.Parent().Parent().Name() == "config")) {
		frontends = map[string]bool{"gitlab": true, "json": true}
		if app.options.Frontends != nil {
			frontends = make(map[string]bool, len(app.options.Frontends))
			for name, frontend := range app.options.Frontends {
				frontends[name] = frontend != nil
			}
		}
	}
	return settings.Options{
		Dir: app.options.Dir, UserConfig: app.options.UserConfig, ProjectConfig: configPath,
		ExplicitConfig: cmd.Flags().Changed("config"), LookupEnv: app.options.LookupEnv, Overrides: overrides,
		CommandFlags: app.commandFlags, CommandChoices: app.commandChoices, ValidateCommandValue: validateSavedCommandValue,
		Frontends: frontends, UserOnly: userOnly, SkipCommandDefaults: skipCommandDefaults(cmd),
		SkipWorkflowDiscovery: cmd.Name() == "lint",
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

func (app *application) workflowCommand(cmd *cobra.Command, operation string, selected []string, stop environmentStopRequest) (resultErr error) {
	effective, err := app.configure(cmd)
	if err != nil {
		return err
	}
	s := effective.Settings
	simulated, _ := cmd.Flags().GetBool("simulate")
	if simulated {
		s, err = simulationSettings(cmd, s)
		if err != nil {
			return app.failure(err, true)
		}
		effective.Settings = s
	}
	if operation == "run" {
		if detach, _ := cmd.Flags().GetBool("detach"); detach && app.options.detachedRunID == "" {
			return app.startDetached(cmd, s)
		}
		if err := app.reporter.StartPreparation(); err != nil {
			return app.failure(err, false)
		}
	}
	projectSettings := s
	commit, _ := cmd.Flags().GetString("commit")
	staged, _ := cmd.Flags().GetBool("staged")
	var requireClean bool
	if operation == "run" {
		requireClean, err = cmd.Flags().GetBool("require-clean")
		if err != nil {
			return app.failure(err, true)
		}
	}
	submoduleHosts, _ := cmd.Flags().GetStringArray("submodule-host")
	if len(submoduleHosts) != 0 && !cmd.Flags().Changed("commit") && !staged {
		return app.failure(errors.New("--submodule-host requires --commit or --staged"), true)
	}
	submoduleNetwork, err := newSubmoduleRemote(submoduleHosts, s.Offline)
	if err != nil {
		return app.failure(err, true)
	}
	var snapshot gitSnapshot
	if cmd.Flags().Changed("commit") || staged {
		if commit == "" && !staged || commit != "" && staged || s.Isolation != "isolated" || s.WorkspaceSeed == "empty" {
			return app.failure(errors.New("use one non-empty --commit or --staged with isolated, seeded workspaces"), true)
		}
		if cmd.Flags().Changed("ref") || cmd.Flags().Changed("mr") || staged && requireClean {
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
		if err := effective.DiscoverWorkflow(snapshot.root); err != nil {
			return app.failure(err, true)
		}
		s = effective.Settings
		projectSettings = s
		s, err = snapshotSettings(s, snapshot)
		if err != nil {
			return app.failure(err, true)
		}
	}
	if operation == "pull" && s.Offline {
		return app.failure(errors.New("pull requires online mode"), true)
	}
	explain, _ := cmd.Flags().GetString("explain")
	merged, _ := cmd.Flags().GetBool("merged")
	namesOnly, _ := cmd.Flags().GetBool("names")
	if namesOnly && (merged || explain != "") {
		return app.failure(errors.New("--names cannot be combined with --merged or --explain"), true)
	}
	if merged && (len(selected) > 0 || hasJobSelectionFlags(cmd) || explain != "") {
		return app.failure(errors.New("--merged prints the full workflow and cannot be combined with job selection or --explain"), true)
	}
	if cmd.Flags().Changed("explain") && (explain == "" || s.Frontend != "gitlab") {
		return app.failure(errors.New("--explain requires a job ID or * and the GitLab frontend"), true)
	}
	notify, _ := cmd.Flags().GetString("notify")
	if !slices.Contains(flagChoices(cmd, "notify"), notify) {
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
		if app.explicitFlag(cmd, "failure-shell-wait") && !hold {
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
	var allocator engine.RunnerAllocator
	if !simulated {
		allocator, err = app.resourceAllocator(runnerConfig)
		if err != nil {
			return app.failure(err, false)
		}
	}
	provider, grants, environment, err := app.runtimeBindings(cmd, s)
	if err != nil {
		return app.failure(err, true)
	}
	var privateVariables engine.VariableProvider
	var variableIdentity *variableSourceIdentity
	if !simulated {
		privateVariables, variableIdentity, err = app.runtimeVariables(cmd, projectSettings, effective)
		if err != nil {
			return app.failure(err, true)
		}
	}
	var publications *localPublish
	publicationEndpoint := ""
	publish, _ := cmd.Flags().GetBool("publish")
	if publish {
		if s.Frontend != "gitlab" || app.options.Frontends != nil {
			return app.failure(errors.New("--publish requires the built-in GitLab frontend"), true)
		}
		if simulated {
			publicationEndpoint = "http://127.0.0.1:1/api/v4"
		} else {
			publications, err = startLocalPublish(projectSettings, "127.0.0.1:0", "")
			if err != nil {
				return app.failure(err, false)
			}
			defer func() {
				if err := publications.Close(); err != nil {
					resultErr = app.failure(errors.Join(resultErr, err), false)
				}
			}()
			publicationEndpoint = publications.endpoint
			privateVariables = publishVariables{source: privateVariables, value: publications.secret}
		}
	}
	childGrants, err := childSecretGrants(cmd)
	if err != nil {
		return app.failure(err, true)
	}
	if s.Frontend == "json" {
		for _, name := range gitLabOnlyWorkflowFlags {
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
	if variableIdentity != nil {
		for _, file := range variableIdentity.Files {
			for _, project := range projects {
				if err := validatePrivateVariablePath(file.Path, project.Directory); err != nil {
					return app.failure(err, true)
				}
			}
		}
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
	frontends := app.options.Frontends
	var projectArtifacts engine.ProjectArtifactRestorer
	var artifactConfig *projectArtifactConfig
	if !simulated || cmd.Flags().Changed("remote-project") {
		projectArtifacts, artifactConfig, err = app.projectArtifacts(cmd, effective)
		if err != nil {
			return app.failure(err, true)
		}
	}
	remoteCheckouts, err := remoteProjects(cmd, s, projectArtifacts)
	if err != nil {
		return app.failure(err, true)
	}
	var checkoutProject gitlabfrontend.ProjectCheckout
	if remoteCheckouts != nil {
		defer func() { resultErr = errors.Join(resultErr, remoteCheckouts.close()) }()
		checkoutProject = remoteCheckouts.checkout
	}
	var resolver gitlabfrontend.SourceResolver
	if s.Frontend == "gitlab" && frontends == nil {
		resolver, err = app.sourceResolver(cmd, s, effective)
		if err != nil {
			return app.failure(err, true)
		}
	}
	if frontends == nil {
		shell, err := cmd.Flags().GetString("shell")
		if err != nil {
			return app.failure(fmt.Errorf("read shell option: %w", err), true)
		}
		frontends = map[string]engine.Frontend{
			"json": jsonfrontend.Frontend{}, "gitlab": gitlabfrontend.Frontend{Shell: shell, MaxInputs: s.GitLabMaxInputs, MaxExtendsDepth: s.GitLabMaxExtendsDepth, MaxSourceFiles: s.GitLabMaxSourceFiles, AllowDuplicateKeys: s.GitLabAllowDuplicateKeys, Resolver: resolver, GitHistory: localGitFileCommits, Projects: projects, CheckoutProject: checkoutProject, LocalPublish: publicationEndpoint},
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
	inputSource, err := inputYAML(cmd)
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
	runID := app.options.detachedRunID
	if runID == "" {
		runID, err = engine.NewRunID()
		if err != nil {
			return app.failure(err, false)
		}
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
		if publish {
			predefined["CI_API_V4_URL"] = publicationEndpoint
			predefined["CI_PROJECT_ID"] = "local"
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
			invocationContext.ResolveChanges = localChanges(cmd.Context(), dir, invocationContext, environment, predefined, snapshot.root == "" || staged)
		}
	}
	registryEnv, err := registryVariables(cmd, predefined["CI_PROJECT_PATH"], s.Workspace, s.Frontend == "gitlab")
	if err != nil {
		return app.failure(err, true)
	}
	registryAuth, err := registryCredentials(cmd, len(registryEnv) > 0)
	if err != nil {
		return app.failure(err, true)
	}
	if registryAuth != nil && operation == "run" && !simulated {
		privateVariables = app.registryCredentialProvider(privateVariables, *registryAuth, s.Frontend == "gitlab")
		if variableIdentity == nil {
			variableIdentity = &variableSourceIdentity{}
		}
		variableIdentity.Registry = registryAuth
	}
	for name, value := range registryEnv {
		if s.Frontend == "gitlab" {
			predefined[name] = value
		} else if _, exists := environment[name]; !exists {
			environment[name] = value
		}
	}
	loaded, err := frontend.Load(cmd.Context(), engine.LoadRequest{
		File: s.File, Workspace: s.Workspace, Offline: s.Offline, Variables: environment,
		Predefined: predefined, Inputs: inputs, InputYAML: inputSource, JobInputs: jobInputs, Context: invocationContext, RunID: runID, Explain: explain != "", Merged: merged,
	})
	if err != nil {
		return app.failure(err, false)
	}
	if remoteCheckouts != nil {
		remoteCheckouts.bind(projects, &loaded)
	}
	app.outcome.Diagnostics = append(app.outcome.Diagnostics, loaded.Diagnostics...)
	if merged {
		if diagnosticErrors(app.outcome.Diagnostics) {
			app.outcome.ExitCode = 2
			return nil
		}
		if loaded.Merged == nil {
			return app.failure(errors.New("this frontend does not support merged source output"), true)
		}
		app.outcome.Data = *loaded.Merged
		return nil
	}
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
	if operation == "run" && !simulated && (attachPlatform || keepShellExplicit) {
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
	var backends map[string]engine.Backend
	var hasOCI bool
	var simulatedBackend simulate.Backend
	if simulated {
		simulatedBackend, backends = simulationBackends(loaded.Workflow, runnerConfig, s.Frontend)
		provider, projectArtifacts = simulatedBackend, simulatedBackend
	} else {
		backends, hasOCI, err = app.executionBackends(s, environment, runnerConfig)
		if err != nil {
			return app.failure(err, false)
		}
	}
	poolRoot := ""
	if allocator != nil {
		poolRoot, err = app.runnerStateRoot()
		if err != nil {
			return app.failure(err, false)
		}
	}
	jobSettings := s
	workspaceModel := loaded.Workflow
	containerGitSeed := effective.Sources["workspace_seed"] == "default" && snapshot.root == "" &&
		!simulated && (hasOCI || s.Frontend == "gitlab")
	if simulated {
		jobSettings.WorkspaceSeed = "empty"
		workspaceModel = workflow.Workflow{}
	}
	workspaces, err := workspaceProvider(jobSettings, workspaceModel, hasOCI, poolRoot, containerGitSeed)
	if err != nil {
		return app.failure(err, false)
	}
	if item, ok := sharedWorkspaceWarning(s); ok && operation == "run" {
		app.outcome.Diagnostics = append(app.outcome.Diagnostics, item)
	}
	runnerOptions := engine.Options{
		Backends: backends, Events: app.reporter, Output: app.reporter.Output,
		Secrets: provider, Workspaces: workspaces, Runners: runnerConfig.profiles(),
		RunnerAllocator: allocator, Deployments: &environmentLifecycle{}, Pages: s.Pages,
		ProjectArtifacts: projectArtifacts, Variables: privateVariables,
	}
	if runnerConfig == nil || runnerConfig.FallbackToAuto {
		runnerOptions.FallbackBackend = "local"
	}
	for name := range environment {
		if publications != nil && (name == gitlabfrontend.LocalPublishToken || name == "CI_JOB_TOKEN") {
			continue
		}
		runnerOptions.VariableOverrides = append(runnerOptions.VariableOverrides, name)
	}
	if privateVariables != nil {
		if s.Frontend == "gitlab" {
			runnerOptions.VariableOverrides = append(runnerOptions.VariableOverrides,
				"CI_ENVIRONMENT_ID", "CI_ENVIRONMENT_SLUG", "CI_ENVIRONMENT_URL", "CI_PAGES_URL")
		}
	}
	if publications != nil {
		runnerOptions.CrossProjectVariables = publishVariables{value: publications.secret}
	}
	runnerOptions.PipelineStatuses, _ = projectArtifacts.(engine.PipelineStatusProvider)
	runnerOptions.ChildLoader = loaded.ChildLoader
	runnerOptions.ChildWorkspaces, err = childWorkspaceBindings(cmd.Context(), jobSettings, projects, hasOCI, poolRoot, nil, containerGitSeed)
	if err != nil {
		return app.failure(err, false)
	}
	if simulated {
		runnerOptions.Sources = simulatedBackend
		runnerOptions.Deployments = simulatedBackend
	} else if sources, ok := workspaces.(engine.SourcePreparer); ok && s.WorkspaceSeed != "empty" {
		runnerOptions.Sources = sources
		if snapshot.root != "" {
			seeds := newSnapshotSubmoduleSeeds(cmd.Context(), snapshot, submoduleNetwork)
			defer seeds.Close()
			runnerOptions.Sources = snapshotSources{base: sources, seeds: seeds, gitlab: s.Frontend == "gitlab"}
		}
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
	var stopSource engine.RunSnapshot
	if stop.runID != "" {
		stopSource, err = readEnvironmentStopSource(s.StorageRoot, stop.runID)
		if err != nil {
			return app.failure(fmt.Errorf("read environment stop source: %w", err), true)
		}
		planRequest, err = recordedPlanRequest(planRequest, stopSource)
		if err != nil {
			return app.failure(err, true)
		}
	}
	planned, err := runner.Plan(cmd.Context(), planRequest)
	addDiagnostics := func(items []workflow.Diagnostic) {
		for _, item := range items {
			if item.Code == "plan.capability.unavailable" && s.Frontend == "gitlab" && strings.HasSuffix(item.Message, ": release") {
				item.Message += "; use nod run --publish to publish it to a local emulation of the GitLab API"
			}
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
		if namesOnly {
			jobs := make([]ui.PlannedJobName, 0, len(planned.Plan.Jobs()))
			for _, job := range planned.Plan.Jobs() {
				stage := ""
				if group := job.Job().Group; group != nil {
					stage = group.Name
				}
				jobs = append(jobs, ui.PlannedJobName{Name: job.Job().ID, Stage: stage})
			}
			app.outcome.Data = ui.PlanNamesResult{Jobs: jobs}
			return nil
		}
		jobs := make([]plannedJob, 0, len(planned.Plan.Jobs()))
		for _, job := range planned.Plan.Jobs() {
			entry := plannedJob{Job: job.Job(), Backend: job.Backend(), Runner: job.Runner()}
			if entry.Job.SkipReason != "" {
				entry.Status = engine.StatusSkipped
			} else if job.BlockedReason() != "" {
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
	var reuseFrom string
	var rerun []string
	if stop.runID == "" {
		reuseFrom, rerun, err = reuseOptions(cmd, planRequest)
		if err != nil {
			return app.failure(err, true)
		}
	}
	supersessionRef, _ := cmd.Flags().GetString("supersession-ref")
	supersessionCommit, _ := cmd.Flags().GetString("supersession-commit")
	noSupersession, _ := cmd.Flags().GetBool("no-supersession")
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
	coordinator, coordinationScope := engine.NewCoordinator(), ""
	supersession := engine.SupersessionContext{Ref: supersessionRef, Commit: supersessionCommit}
	if !simulated {
		coordinator, coordinationScope, supersession, err = app.localRunCoordination(cmd.Context(), projectSettings.Workspace, supersession)
		if err != nil {
			return app.failure(err, true)
		}
	}
	if (cmd.Flags().Changed("supersession-ref") || cmd.Flags().Changed("supersession-commit")) &&
		(supersession.Ref == "" || supersession.Commit == "") {
		return app.failure(errors.New("explicit local coordination requires both a ref and a commit outside Git"), true)
	}
	if simulated {
		// Simulations have no coordination scope, so they carry no ref or commit.
		supersession = engine.SupersessionContext{}
	}
	noSupersession = noSupersession || simulated || snapshot.root != "" || stop.runID != ""
	supersession.NewCommit = !noSupersession && supersession.Ref != "" && supersession.Commit != ""
	if runtime.GOOS != "linux" {
		app.outcome.Diagnostics = append(app.outcome.Diagnostics, workflow.Diagnostic{
			Severity: workflow.SeverityWarning, Code: "local.coordination.process_only",
			Message: "shared local coordination requires Linux; resource groups and new-commit notifications are limited to this process",
		})
	}
	store, releaseRun, err := app.openRunStore(s.StorageRoot)
	if err != nil {
		return app.failure(err, false)
	}
	retryRequested, _ := cmd.Flags().GetBool("retry")
	retryFrom, _ := cmd.Flags().GetString("retry-from")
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
	if simulated {
		workspaceHash = "simulation"
	} else if snapshot.root == "" {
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
			runnerFile, workspaceHash, app.securityOptions, s, projectHashes, artifactConfig, variableIdentity, publicationEndpoint, containerGitSeed,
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
		if stop.runID != "" || retryRequested || retryFrom != "" || reuseFrom != "" {
			return app.failure(errors.Join(err, releaseRun(), store.Close()), false)
		}
		app.outcome.Diagnostics = append(app.outcome.Diagnostics, workflow.Diagnostic{
			Severity: workflow.SeverityWarning, Code: "retry.fingerprint.unavailable",
			Message: "retry validation is unavailable for this run: " + err.Error(),
		})
		fingerprint = ""
	}
	approved, _ := cmd.Flags().GetStringArray("approve")
	if stop.runID != "" {
		if err := validateRetrySource(stopSource, storeScope(projectSettings), projectSettings.Workspace, s.Frontend, identity, sourceFingerprint); err != nil {
			return app.failure(errors.Join(err, releaseRun(), store.Close()), true)
		}
		stop, err := fingerprintPlan.PlanEnvironmentStop(stop.name, *stopSource.Result)
		if err != nil {
			return app.failure(errors.Join(err, releaseRun(), store.Close()), true)
		}
		planned.Plan, retry, approved, retryOf = stop.Plan, stop.Options.Retry, stop.Options.ApprovedManualJobs, stopSource.ID
		fingerprint, err = fingerprintFor(planned.Plan)
		if err != nil {
			return app.failure(errors.Join(err, releaseRun(), store.Close()), false)
		}
	} else if retryRequested || retryFrom != "" || reuseFrom != "" {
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
	}
	if retry != nil && s.Isolation == "shared" {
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
	if err := app.reporter.SetPlan(planned.Plan); err != nil {
		return app.failure(errors.Join(err, releaseRun(), store.Close()), false)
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
	files, err := transfer.NewWithLimits(store, storeScope(projectSettings), artifact.Limits{Files: s.ArtifactMaxFiles, FileBytes: s.ArtifactMaxFileSize, TotalBytes: s.ArtifactMaxTotalSize}, s.PagesMaxSiteSize, s.CacheMaxSize)
	if err != nil {
		return app.failure(errors.Join(err, recorder.Close(), releaseRun(), store.Close()), false)
	}
	runnerOptions.Events, runnerOptions.Output, runnerOptions.Files = recorder, recorder.Output, files
	lifecycle := &environmentLifecycle{store: store, scope: storeScope(projectSettings), runID: runID}
	if !simulated {
		runnerOptions.Deployments = lifecycle
	}
	runnerOptions.ProjectArtifacts, err = bindRecordedProjectArtifacts(cmd, store, projectArtifacts, artifactConfig, storeScope(projectSettings), runID, s)
	if err != nil {
		return app.failure(errors.Join(err, recorder.Close(), releaseRun(), store.Close()), true)
	}
	runnerOptions.ChildWorkspaces, err = childWorkspaceBindings(cmd.Context(), jobSettings, projects, hasOCI, poolRoot, store, containerGitSeed)
	if err != nil {
		return app.failure(errors.Join(err, recorder.Close(), releaseRun(), store.Close()), false)
	}
	control, err := app.controlDetachedRun(cmd.Context(), store, runID, planned.Plan)
	if err != nil {
		return app.failure(errors.Join(err, recorder.Close(), releaseRun(), store.Close()), false)
	}
	if control.handle != nil {
		runnerOptions.Events = detachedEventSink{EventSink: recorder, control: control.handle}
	}
	runner, err = engine.New(runnerOptions)
	if err != nil {
		return app.failure(errors.Join(err, control.Close(), recorder.Close(), releaseRun(), store.Close()), false)
	}
	if stop.runID != "" {
		if err := lifecycle.reserveCleanup(cmd.Context(), stop.name, stop.generation, stopSource.ID); err != nil {
			return app.failure(errors.Join(err, control.Close(), recorder.Close(), releaseRun(), store.Close()), errors.Is(err, errEnvironmentTimerStale))
		}
	}
	var interruptedRunsWarning func() (workflow.Diagnostic, bool)
	if !simulated && s.Isolation != "shared" {
		interruptedRunsWarning = app.pruneInterruptedRuns(cmd.Context(), s)
	}
	result, err := runner.Run(cmd.Context(), planned.Plan, engine.RunOptions{
		RunID: runID, Concurrency: s.Concurrency, ApprovedManualJobs: approved, ManualApprovals: control.approvals, Retry: retry,
		Coordinator: coordinator, CoordinationScope: coordinationScope, Supersession: supersession,
		SuppressSupersession: noSupersession,
	})
	result.Simulated = simulated
	if interruptedRunsWarning != nil {
		if item, ok := interruptedRunsWarning(); ok {
			app.outcome.Diagnostics = append(app.outcome.Diagnostics, item)
		}
	}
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
	var timerGenerations []string
	var timerDiagnostics []workflow.Diagnostic
	if !simulated && len(lifecycle.timers) != 0 {
		timerGenerations, timerDiagnostics = planEnvironmentTimers(cmd, lifecycle.timers)
		result.Diagnostics = append(result.Diagnostics, timerDiagnostics...)
	}
	var saveErr error
	if result.ID != "" {
		saveErr = recorder.SaveRun(result, timerDiagnostics...)
	}
	cleanupErr := lifecycle.finishCleanup(result.Outcome == engine.OutcomeSuccess && err == nil && saveErr == nil)
	if saveErr == nil && len(timerGenerations) != 0 {
		if timerErr := app.startEnvironmentTimers(cmd, projectSettings, timerGenerations); timerErr != nil {
			app.outcome.Diagnostics = append(app.outcome.Diagnostics, workflow.Diagnostic{
				Severity: workflow.SeverityWarning, Code: "cli.environment.timer",
				Message: "start environment timer worker: " + timerErr.Error(),
			})
		}
	}
	// Retire and prune superseded Pages records after releasing this run's lease.
	err = errors.Join(err, saveErr, cleanupErr, control.Close(), recorder.Close(), releaseRun(), removeSupersededPages(store, s.Pages), store.Close())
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
	options := ocibackend.Options{
		Workspace: s.Workspace, Environment: baseEnv, Offline: s.Offline, SecurityOptions: app.securityOptions,
		RegistryCredentials:    app.registryPullCredentials(s),
		RegistryWorkspaceRoots: registryWorkspaceRoots(s),
		Attach:                 app.attach, KeepAttachedShell: app.keepAttachedShell, FailureShell: app.failureShell, FailureShellWait: app.failureShellWait, OnFailureShell: app.openFailureShell,
	}
	if options.RegistryCredentials != nil {
		options.RuntimeEnvironment = app.ociRuntimeEnvironment(baseEnv)
	}
	return ocibackend.New(localBackend, options)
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

func inputYAML(cmd *cobra.Command) (map[string]string, error) {
	values, err := cmd.Flags().GetStringArray("input")
	if err != nil {
		return nil, fmt.Errorf("read input flags: %w", err)
	}
	result := make(map[string]string, len(values))
	for _, entry := range values {
		name, value, ok := strings.Cut(entry, "=")
		if ok {
			result[name] = value
		}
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
