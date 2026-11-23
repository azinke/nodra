package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/spf13/cobra"
)

const gitHookRunPrefix = "run --non-interactive --no-supersession --isolation isolated --workspace-seed git --workspace"
const skipCommandDefaultsFlag = "no-command-defaults"

// Older installed hooks lack the explicit opt-out. Match the generated command
// so updates do not change the jobs or execution mode of those hooks.
func legacyHookRun(args []string) bool {
	prefix := strings.Fields(gitHookRunPrefix)
	if len(args) <= len(prefix) || !slices.Equal(args[:len(prefix)], prefix) {
		return false
	}
	snapshot := args[len(prefix)+1:] // Skip the workspace argument.
	return len(snapshot) >= 2 && snapshot[0] == "--staged" && snapshot[1] == "--" ||
		len(snapshot) >= 3 && snapshot[0] == "--commit" && snapshot[2] == "--"
}

func (app *application) hooksCommand() *cobra.Command {
	root := &cobra.Command{Use: "hooks", Short: "Manage optional Git hooks"}
	install := &cobra.Command{
		Use: "install pre-commit|pre-push [JOB...]", Short: "Install a hook without replacing an existing hook", Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			effective, err := app.configure(cmd)
			if err != nil {
				return err
			}
			kind := args[0]
			if kind != "pre-commit" && kind != "pre-push" {
				return app.failure(errors.New("hook must be pre-commit or pre-push"), true)
			}
			source := effective.Settings.Workspace
			ctx := cmd.Context()
			top, err := localContextGit(ctx, source, "rev-parse", "--show-toplevel")
			if err != nil {
				return app.failure(err, true)
			}
			top = strings.TrimSuffix(top, "\n")
			output, configErr := localContextGit(ctx, top, "config", "--get", "core.hooksPath")
			var missing *exec.ExitError
			if configErr == nil {
				return app.failure(fmt.Errorf("core.hooksPath is configured (%s); use that hook manager to invoke nod", safeRunField(strings.TrimSpace(output))), true)
			}
			if ctx.Err() != nil || !errors.As(configErr, &missing) || missing.ExitCode() != 1 {
				return app.failure(errors.Join(ctx.Err(), configErr), false)
			}
			directory, err := localContextGit(ctx, top, "rev-parse", "--path-format=absolute", "--git-path", "hooks")
			if err != nil {
				return app.failure(err, true)
			}
			directory = strings.TrimSuffix(directory, "\n")
			if err := os.MkdirAll(directory, 0755); err != nil {
				return app.failure(err, false)
			}
			var jobs strings.Builder
			for _, job := range args[1:] {
				jobs.WriteString(" '")
				jobs.WriteString(strings.ReplaceAll(job, "'", "'\"'\"'"))
				jobs.WriteByte('\'')
			}
			command := "nod " + gitHookRunPrefix + " \"$root\" --" + skipCommandDefaultsFlag
			prologue := "#!/bin/sh\nset -eu\nroot=$(git rev-parse --show-toplevel)\n"
			script := prologue + "exec " + command + " --staged --" + jobs.String() + "\n"
			if kind == "pre-push" {
				script = prologue + "seen=''\nwhile read -r local_ref local_oid remote_ref remote_oid; do\n" +
					"  case \"$local_oid\" in *[!0]*) ;; *) continue ;; esac\n" +
					"  commit=$(git rev-parse --verify --quiet \"$local_oid^{commit}\") || continue\n" +
					"  case \" $seen \" in *\" $commit \"*) continue ;; esac\n" +
					"  seen=\"$seen $commit\"\n" +
					"  " + command + " --commit \"$commit\" --" + jobs.String() + " </dev/null\n" +
					"done\n"
			}
			path := filepath.Join(directory, kind)
			mode := os.FileMode(0755)
			if runtime.GOOS == "windows" {
				mode = 0644
			}
			out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
			if err != nil {
				return app.failure(fmt.Errorf("install hook %s: %w", path, err), errors.Is(err, os.ErrExist))
			}
			_, writeErr := out.WriteString(script)
			if err := errors.Join(writeErr, out.Close()); err != nil {
				return app.failure(errors.Join(err, os.Remove(path)), false)
			}
			app.outcome.Data = ui.TextResult{Data: map[string]string{"path": path}, Write: func(w io.Writer) error {
				_, err := fmt.Fprintln(w, "Installed", safeRunField(path))
				return err
			}}
			return nil
		},
	}
	root.AddCommand(install)
	return root
}
