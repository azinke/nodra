package cli

import (
	"bytes"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func (app *application) completionCommand() *cobra.Command {
	return &cobra.Command{
		Use:       "completion SHELL",
		Short:     "Generate shell completions",
		ValidArgs: []string{"bash", "zsh", "fish", "powershell"},
		Args:      cobra.MatchAll(cobra.ExactArgs(1), cobra.OnlyValidArgs),
		Example:   "  source <(nod completion bash --format=text)",
		RunE: func(cmd *cobra.Command, args []string) error {
			format, err := app.configureUtility(cmd)
			if err != nil {
				return err
			}
			var script bytes.Buffer
			root := cmd.Root()
			switch args[0] {
			case "bash":
				err = root.GenBashCompletionV2(&script, true)
			case "zsh":
				err = root.GenZshCompletion(&script)
			case "fish":
				err = root.GenFishCompletion(&script, true)
			case "powershell":
				err = root.GenPowerShellCompletionWithDesc(&script)
			}
			if err != nil {
				return app.failure(err, false)
			}
			if format == "text" {
				app.outcome.Data = ui.LogContent{Copy: func(output io.Writer) error {
					_, err := script.WriteTo(output)
					return err
				}}
			} else {
				app.outcome.Data = map[string]string{"shell": args[0], "script": script.String()}
			}
			return nil
		},
	}
}

func flagChoices(cmd *cobra.Command, name string) []string {
	if key := sharedFlagSetting(name); key != "" {
		if choices := settings.SettingChoices(key); len(choices) > 0 {
			return choices
		}
	}
	switch name {
	case "backend":
		return []string{"local"}
	case "warnings":
		return []string{"summary", "all"}
	case "notify":
		return []string{"", "bell", "desktop"}
	case "kind":
		if cmd.Name() == "prune" {
			return []string{"log", "run", "artifact", "cache", "pages"}
		}
	}
	return nil
}

func matchingCompletions(choices []string, prefix string) ([]string, cobra.ShellCompDirective) {
	var matches []string
	for _, choice := range choices {
		if choice != "" && strings.HasPrefix(choice, prefix) {
			matches = append(matches, choice)
		}
	}
	return matches, cobra.ShellCompDirectiveNoFileComp
}

func (app *application) registerCompletions(cmd *cobra.Command) {
	cmd.LocalFlags().VisitAll(func(flag *pflag.Flag) {
		if flag.Hidden || flag.Deprecated != "" {
			return
		}
		choices := flagChoices(cmd, flag.Name)
		if flag.Name == "frontend" {
			switch {
			case cmd.Name() == "lint":
				choices = []string{"gitlab"}
			case app.options.Frontends != nil:
				choices = slices.Sorted(maps.Keys(app.options.Frontends))
			}
		}
		if len(choices) > 0 {
			_ = cmd.RegisterFlagCompletionFunc(flag.Name, func(_ *cobra.Command, _ []string, prefix string) ([]string, cobra.ShellCompDirective) {
				return matchingCompletions(choices, prefix)
			})
			return
		}
		switch flag.Name {
		case "config", "file", "runners", "vars", "cert", "key":
			_ = cmd.MarkFlagFilename(flag.Name)
		case "workspace", "storage-root", "output":
			_ = cmd.MarkFlagDirname(flag.Name)
		}
	})
	if cmd.Parent() != nil && cmd.Parent().Name() == "config" && (cmd.Name() == "set" || cmd.Name() == "remove") {
		cmd.ValidArgsFunction = app.completeConfig
	}
	for _, child := range cmd.Commands() {
		app.registerCompletions(child)
	}
}

func (app *application) completeConfig(cmd *cobra.Command, args []string, prefix string) ([]string, cobra.ShellCompDirective) {
	switch len(args) {
	case 0:
		keys := settings.SupportedKeys()
		if cmd.Name() == "remove" {
			keys = append(keys, "commands")
		}
		for key := range app.commandFlags {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		return matchingCompletions(keys, prefix)
	case 1:
		if cmd.Name() == "set" {
			key := args[0]
			if path, found := strings.CutPrefix(key, settings.CommandPrefix); found {
				key = settings.CommandPrefix + strings.ReplaceAll(path, "_", "-")
				if app.commandFlags[key] == "bool" {
					return matchingCompletions([]string{"true", "false"}, prefix)
				}
				return matchingCompletions(app.commandChoices[key], prefix)
			} else {
				return matchingCompletions(settings.SettingChoices(key), prefix)
			}
		}
	}
	return nil, cobra.ShellCompDirectiveNoFileComp
}
