package cli

import (
	"runtime/debug"

	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/spf13/cobra"
)

// buildVersion may be set with -ldflags for release builds.
var buildVersion string

func applicationVersion() string {
	if buildVersion != "" {
		return buildVersion
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "development"
}

func (app *application) version(cmd *cobra.Command) error {
	if _, err := app.configureUtility(cmd); err != nil {
		return err
	}
	app.outcome.Data = ui.VersionResult{
		ApplicationVersion: applicationVersion(),
		SchemaVersion:      1,
	}
	return nil
}
