package cli

import (
	"bytes"
	"io"

	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/spf13/cobra"
)

func (app *application) completionCommand() *cobra.Command {
	return &cobra.Command{
		Use:       "completion SHELL",
		Short:     "Generate shell completions",
		ValidArgs: []string{"bash", "zsh", "fish", "powershell"},
		Args:      cobra.MatchAll(cobra.ExactArgs(1), cobra.OnlyValidArgs),
		Example:   "  source <(nod completion bash)",
		RunE: func(cmd *cobra.Command, args []string) error {
			effective, err := app.configure(cmd)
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
			if effective.Settings.Format == "text" {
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
