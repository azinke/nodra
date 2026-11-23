package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/pkg/liveattach"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

func (app *application) shellCommand() *cobra.Command {
	command := &cobra.Command{
		Use: "shell ATTEMPT-ID", Aliases: []string{"debug"}, Short: "Open a shell in a running job", Args: cobra.ExactArgs(1),
		Example: "  nod shell 1a2b3c4d",
		RunE: func(cmd *cobra.Command, args []string) error {
			effective, err := app.configure(cmd)
			if err != nil {
				return err
			}
			if effective.Settings.NonInteractive || effective.Settings.Format != "text" ||
				!ui.IsTerminal(app.options.Stdin) || !ui.IsTerminal(app.options.Stdout) {
				return app.failure(errors.New("shell requires interactive terminal input and output and text format"), true)
			}
			shell, err := cmd.Flags().GetString("shell")
			if err != nil {
				return app.failure(err, true)
			}
			if cmd.Flags().Changed("shell") {
				if err := liveattach.ValidateShell(shell); err != nil {
					return app.failure(fmt.Errorf("--shell: %w", err), true)
				}
			}
			if err := app.attachShell(cmd.Context(), args[0], shell); err != nil {
				return app.failure(err, errors.Is(err, liveattach.ErrInvalidArgument))
			}
			return nil
		},
	}
	command.Flags().String("shell", "", "Absolute shell executable path (defaults to the job platform's shell)")
	return command
}

func (app *application) attachShell(ctx context.Context, attemptID, shell string) error {
	return app.withShellTerminal(func() error {
		return liveattach.Attach(ctx, "", attemptID, shell, app.options.Stdin, app.options.Stdout, app.options.Stderr)
	})
}

func (app *application) withShellTerminal(attach func() error) (resultErr error) {
	input, ok := app.options.Stdin.(interface{ Fd() uintptr })
	if !ok || !ui.IsTerminal(input) || !ui.IsTerminal(app.options.Stdout) {
		return errors.New("shell requires interactive terminal input and output")
	}
	restoreOutput, err := ui.PrepareShellOutput(app.options.Stdout)
	if err != nil {
		return fmt.Errorf("configure shell terminal output: %w", err)
	}
	if restoreOutput != nil {
		defer func() {
			if err := restoreOutput(); err != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("restore shell terminal output: %w", err))
			}
		}()
	}
	fd := int(input.Fd())
	state, err := term.MakeRaw(fd)
	if err != nil {
		return fmt.Errorf("configure shell terminal: %w", err)
	}
	defer func() {
		if err := term.Restore(fd, state); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("restore shell terminal: %w", err))
		}
	}()
	return attach()
}
