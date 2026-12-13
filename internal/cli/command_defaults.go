package cli

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func sharedFlagSetting(name string) string {
	switch name {
	case "workspace", "file", "frontend", "backend", "concurrency", "offline", "format", "quiet", "no-color", "non-interactive", "grace-period", "secret-provider",
		"isolation", "workspace-seed", "keep-failed-workspaces", "pages", "storage-root", "artifact-source", "artifact-url", "artifact-token-env", "artifact-token-ref":
		return strings.ReplaceAll(name, "-", "_")
	case "gitlab-url":
		return "gitlab.url"
	case "gitlab-max-source-files":
		return "gitlab.max_source_files"
	case "gitlab-max-extends-depth":
		return "gitlab.max_extends_depth"
	case "no-git-context":
		return "gitlab.no_git_context"
	case "artifact-host":
		return "artifact_hosts"
	case "source-host":
		return "gitlab.source_hosts"
	default:
		return ""
	}
}

func commandFlagKey(path string, flag *pflag.Flag) string {
	if path == "runners.add." && flag.Name == "interactive" {
		return ""
	}
	if path == "config.credential.set." && flag.Name == "env" {
		return ""
	}
	if flag.Hidden || flag.Deprecated != "" || sharedFlagSetting(flag.Name) != "" || !canSaveCommandFlag(flag.Name) {
		return ""
	}
	if slices.Contains(gitLabOnlyWorkflowFlags, flag.Name) && path != "lint." && path != "shell." {
		return ""
	}
	return settings.CommandPrefix + path + flag.Name
}

func commandFlagPath(cmd *cobra.Command) string {
	if parent := cmd.Parent(); parent != nil {
		return commandFlagPath(parent) + cmd.Name() + "."
	}
	return ""
}

func visitCommandFlags(cmd *cobra.Command, visit func(string, *pflag.Flag)) {
	path := commandFlagPath(cmd)
	cmd.LocalFlags().VisitAll(func(flag *pflag.Flag) {
		if key := commandFlagKey(path, flag); key != "" {
			visit(key, flag)
		}
	})
	cmd.InheritedFlags().VisitAll(func(flag *pflag.Flag) {
		for parent := cmd.Parent(); parent != nil; parent = parent.Parent() {
			if parent.PersistentFlags().Lookup(flag.Name) == flag {
				if key := commandFlagKey(commandFlagPath(parent), flag); key != "" {
					visit(key, flag)
				}
				return
			}
		}
	})
}

func canSaveCommandFlag(name string) bool {
	switch name {
	case "all", "attach-shell", "base-path", "cert", "dry-run", "failure-shell-wait", "https", "image", "interactive",
		"keep-attached-shell", "key", "limit", "listen", "notify", "output", "probe-runtime", "runtime", "scope", "shell",
		"shell-on-failure", "show-origin", "token-env", "verbose", "volume", "watch-content", "watch-interval",
		"exclude", "from", "job-pattern", "job-regex", "stage", "until", "env", "input", "job-input",
		"gitlab-token-env", "gitlab-template-ref", "remote-project", "project-workspace", "project",
		"submodule-host", "runners", "security-opt", "pages-url", "registry", "registry-image", "registry-user-env", "registry-password-env",
		"secret-env", "secret-grant", "child-secret-grant", "vars", "vars-from", "vars-group", "vars-instance", "vars-token-env", "vars-url",
		"kind", "older-than", "no-supersession", "require-clean":
		return true
	default:
		return false
	}
}

func validateSavedCommandValue(key string, value any) error {
	text, ok := value.(string)
	if !ok {
		return nil
	}
	name := key[strings.LastIndexByte(key, '.')+1:]
	switch name {
	case "older-than":
		_, err := parseOlderThan(text)
		return err
	case "watch-interval":
		duration, _ := time.ParseDuration(text)
		return validateWatchInterval(duration)
	}
	return nil
}

func (app *application) registerCommandFlags(root *cobra.Command) {
	app.commandFlags = make(map[string]string)
	app.commandChoices = make(map[string][]string)
	var register func(*cobra.Command)
	register = func(cmd *cobra.Command) {
		if cmd.Hidden {
			return
		}
		if cmd.Runnable() {
			visitCommandFlags(cmd, func(key string, flag *pflag.Flag) {
				app.commandFlags[key] = flag.Value.Type()
				if choices := flagChoices(cmd, flag.Name); len(choices) > 0 {
					app.commandChoices[key] = choices
				}
			})
		}
		for _, child := range cmd.Commands() {
			register(child)
		}
	}
	register(root)
}

func skipCommandDefaults(cmd *cobra.Command) bool {
	flags := cmd.Flags()
	skip, _ := flags.GetBool(skipCommandDefaultsFlag)
	// Timer workers and installed hooks replay their own invocation options.
	return skip || flags.Changed("generation") || flags.Changed("timer-generation")
}

func (app *application) explicitFlag(cmd *cobra.Command, name string) bool {
	flag := cmd.Flags().Lookup(name)
	return flag != nil && flag.Changed && !app.savedFlags[name]
}

func (app *application) applyCommandDefaults(cmd *cobra.Command, args []string) error {
	flags := cmd.Flags()
	if skipCommandDefaults(cmd) {
		return nil
	}

	type option struct {
		key  string
		flag *pflag.Flag
	}
	var defaults []option
	storedGraph := cmd.Name() == "graph" && len(args) > 0
	if storedGraph {
		cmd.Annotations["stored-graph"] = "true"
	}
	visitCommandFlags(cmd, func(key string, flag *pflag.Flag) {
		// Stored graphs ignore workflow defaults and warn about explicit flags.
		if storedGraph && flag.Name != "verbose" && strings.HasPrefix(key, settings.CommandPrefix+commandFlagPath(cmd)) {
			return
		}
		if !flag.Changed && app.commandFlags[key] != "" {
			defaults = append(defaults, option{key, flag})
		}
	})
	if len(defaults) == 0 {
		return nil
	}
	effective, err := app.loadSettings(cmd)
	if err != nil {
		return err
	}
	for _, option := range defaults {
		flag := option.flag
		value, ok := effective.Settings.CommandDefaults[strings.TrimPrefix(option.key, settings.CommandPrefix)]
		if !ok {
			continue
		}
		if list, ok := value.([]string); ok {
			// Record the option in pflag's set of supplied flags, then replace
			// the placeholder with the original elements, including any commas.
			err = flags.Set(flag.Name, "")
			if err == nil {
				err = flag.Value.(pflag.SliceValue).Replace(list)
			}
		} else {
			err = flags.Set(flag.Name, fmt.Sprint(value))
		}
		if err != nil {
			return app.failure(fmt.Errorf("apply %s: %w", option.key, err), true)
		}
		if app.savedFlags == nil {
			app.savedFlags = make(map[string]bool)
		}
		app.savedFlags[flag.Name] = true
	}
	return nil
}
