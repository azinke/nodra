package cli

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/spf13/cobra"
)

// reportingSettings also works before Cobra has parsed all flags. Only
// settings that affect reporting or its configuration lookup are needed.
func (app *application) reportingSettings(cmd *cobra.Command) settings.Settings {
	if cmd == nil {
		cmd = app.root
	}
	opts := app.settingsOptions(cmd)
	opts.Overrides = make(map[string]string)
	args := app.options.arguments
	for index := 0; index < len(args) && args[index] != "--"; index++ {
		arg, long := strings.CutPrefix(args[index], "--")
		if !long {
			continue
		}
		name, value, hasValue := strings.Cut(arg, "=")
		flag := cmd.Flag(name)
		if flag == nil {
			continue
		}
		if !hasValue {
			value = flag.NoOptDefVal
			if value == "" {
				if index+1 == len(args) {
					continue
				}
				index++
				value = args[index]
			}
		}
		switch name {
		case "config":
			opts.ProjectConfig, opts.ExplicitConfig = value, true
		case "workspace", "format", "quiet":
			opts.Overrides[name] = value
		case "no-color":
			opts.Overrides["no_color"] = value
		case "user":
			if enabled, err := strconv.ParseBool(value); err == nil {
				opts.UserOnly = enabled
			}
		}
	}
	return app.bestEffortReportingSettings(opts)
}

func (app *application) bestEffortReportingSettings(opts settings.Options) settings.Settings {
	opts.SkipCommandDefaults = true
	effective, _ := settings.Load(opts)
	s := effective.Settings
	// Explicit format and environment still work when settings could not be read.
	if value := opts.Overrides["format"]; settings.ValidFormat(value) {
		s.Format = value
	} else if !opts.UserOnly {
		if value, _ := app.options.LookupEnv("NOD_FORMAT"); settings.ValidFormat(value) {
			s.Format = value
		}
	}
	if !settings.ValidFormat(s.Format) {
		s.Format = "text"
	}
	return s
}

func (app *application) newReportingOnlyReporter(s settings.Settings) (*ui.Reporter, error) {
	return ui.New(ui.Options{
		Stdout: app.options.Stdout, Stderr: app.options.Stderr, Format: s.Format,
		Quiet: s.Quiet, NoColor: s.NoColor,
	})
}

func (app *application) configureConfigEdit(opts settings.Options) error {
	// Use the format in effect before the edit, even if its target needs repair.
	var err error
	app.reporter, err = app.newReportingOnlyReporter(app.bestEffortReportingSettings(opts))
	if err != nil {
		return app.failure(err, false)
	}
	return nil
}

func validateExplicitFormat(cmd *cobra.Command) error {
	if flag := cmd.Flag("format"); flag != nil && flag.Changed && !settings.ValidFormat(flag.Value.String()) {
		return fmt.Errorf("unsupported format %q (expected text, json, or jsonl)", flag.Value.String())
	}
	return nil
}

func (app *application) configureUtility(cmd *cobra.Command) (string, error) {
	if err := validateExplicitFormat(cmd); err != nil {
		return "", app.failure(err, true)
	}
	s := app.reportingSettings(cmd)
	var err error
	app.reporter, err = app.newReportingOnlyReporter(s)
	if err != nil {
		return "", app.failure(err, false)
	}
	return s.Format, nil
}

func configureNamespaces(root *cobra.Command) {
	for _, child := range root.Commands() {
		if child.HasSubCommands() {
			configureNamespaces(child)
			if !child.Runnable() {
				child.Args = cobra.NoArgs
				child.RunE = func(cmd *cobra.Command, _ []string) error { return cmd.Help() }
			}
		}
	}
}
