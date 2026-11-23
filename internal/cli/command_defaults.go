package cli

import (
	"fmt"
	"strings"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func sharedFlagSetting(name string) string {
	switch name {
	case "workspace", "file", "frontend", "backend", "concurrency", "offline", "format", "quiet", "no-color", "non-interactive", "grace-period", "secret-provider",
		"isolation", "workspace-seed", "keep-failed-workspaces", "no-git-context", "pages", "artifact-source", "artifact-url", "artifact-token-env", "artifact-token-ref":
		return strings.ReplaceAll(name, "-", "_")
	case "storage-root":
		return "storage.root"
	case "artifact-host":
		return "artifact_hosts"
	default:
		return ""
	}
}

func commandFlagKey(path string, flag *pflag.Flag) string {
	if flag.Hidden || flag.Deprecated != "" || sharedFlagSetting(flag.Name) != "" {
		return ""
	}
	switch flag.Name {
	case "config", "help", "version":
		return ""
	case "approve", "confirm-stopped", "protected-ref", "stdin", "yes":
		// These options record consent or opt-in for an individual invocation.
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

func commandFlagTypes(root *cobra.Command) map[string]string {
	types := make(map[string]string)
	var register func(*cobra.Command)
	register = func(cmd *cobra.Command) {
		if cmd.Hidden {
			return
		}
		if cmd.Runnable() {
			visitCommandFlags(cmd, func(key string, flag *pflag.Flag) {
				types[key] = flag.Value.Type()
			})
		}
		for _, child := range cmd.Commands() {
			register(child)
		}
	}
	register(root)
	return types
}

func (app *application) applyCommandDefaults(cmd *cobra.Command, args []string) error {
	flags := cmd.Flags()
	if flags.Changed("generation") || flags.Changed("timer-generation") {
		// Timer workers use the options selected for the deployment and replay.
		return nil
	}
	if cmd.Name() == "run" {
		skip, _ := flags.GetBool(skipCommandDefaultsFlag)
		if skip || legacyHookRun(app.options.arguments) {
			return nil
		}
	}

	type option struct {
		key  string
		flag *pflag.Flag
	}
	var defaults []option
	storedGraph := cmd.Name() == "graph" && len(args) > 0
	visitCommandFlags(cmd, func(key string, flag *pflag.Flag) {
		// Stored graphs ignore workflow defaults and warn about explicit flags.
		if storedGraph && strings.HasPrefix(key, settings.CommandPrefix+commandFlagPath(cmd)) {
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
	}
	return nil
}
