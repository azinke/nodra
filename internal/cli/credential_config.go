package cli

import (
	"errors"
	"strings"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/spf13/cobra"
)

func (app *application) configCredentialCommand() *cobra.Command {
	command := &cobra.Command{Use: "credential", Short: "Manage host credential references"}
	set := &cobra.Command{
		Use: "set HOST", Short: "Set a GitLab credential reference for one host", Args: cobra.ExactArgs(1),
		Example: "  nod config credential set gitlab.example.com --gitlab-ref default/gitlab-api\n" +
			"  nod config credential set gitlab.example.com --gitlab-env GITLAB_TOKEN",
		RunE: func(cmd *cobra.Command, args []string) error {
			opts := app.settingsOptions(cmd)
			if err := app.configureConfigEdit(opts); err != nil {
				return err
			}
			ref, _ := cmd.Flags().GetString("gitlab-ref")
			env, _ := cmd.Flags().GetString("gitlab-env")
			if (ref == "") == (env == "") {
				return app.failure(errors.New("specify exactly one of --gitlab-ref or --gitlab-env"), true)
			}
			source := settings.CredentialSource{Ref: ref, Env: env}
			_, effective, err := settings.UpdateGitLabCredential(opts, args[0], &source)
			if err != nil {
				return app.failure(err, settings.IsInvalid(err))
			}
			isEffective, _, _ := effective.UserSettingResult("credentials")
			value := "ref:" + ref
			if env != "" {
				value = "env:" + env
			}
			app.outcome.Data = ui.ConfigSet{Key: "credentials." + strings.ToLower(args[0]) + ".gitlab",
				Value: value, Updated: "user", Effective: isEffective, UserOnly: opts.UserOnly}
			return nil
		},
	}
	set.Flags().String("gitlab-ref", "", "OS keyring reference SCOPE/NAME")
	set.Flags().String("gitlab-env", "", "Environment variable holding the GitLab token")
	remove := &cobra.Command{
		Use: "remove HOST", Aliases: []string{"rm"}, Short: "Remove one host's GitLab credential reference", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts := app.settingsOptions(cmd)
			if err := app.configureConfigEdit(opts); err != nil {
				return err
			}
			removed, _, err := settings.UpdateGitLabCredential(opts, args[0], nil)
			if err != nil {
				return app.failure(err, settings.IsInvalid(err))
			}
			app.outcome.Data = ui.ConfigRemoved{Key: "credentials." + strings.ToLower(args[0]) + ".gitlab", Removed: removed, UserOnly: opts.UserOnly}
			return nil
		},
	}
	command.AddCommand(set, remove)
	return command
}
