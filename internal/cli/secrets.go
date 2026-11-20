package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/internal/cli/ui"
	"github.com/azinke/nodra/pkg/secret"
	secretkeyring "github.com/azinke/nodra/pkg/secret/keyring"
	"github.com/spf13/cobra"
)

const maxSecretInputBytes = 1 << 20

func (app *application) secretCommand() *cobra.Command {
	command := &cobra.Command{Use: "secret", Short: "Manage secrets in the OS keyring"}
	set := &cobra.Command{
		Use: "set NAME", Short: "Store a secret value without exposing it in arguments or output",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return app.secretSet(cmd, args[0]) },
	}
	set.Flags().String("scope", "default", "Secret scope")
	set.Flags().Bool("stdin", false, "Read the secret value from standard input")
	set.Flags().Bool("yes", false, "Confirm overwrite and permit non-interactive input")
	list := &cobra.Command{
		Use: "list", Short: "List inventoried secret identifiers without reading the keyring",
		Aliases: []string{"ls"},
		Args:    cobra.NoArgs,
		RunE:    func(cmd *cobra.Command, _ []string) error { return app.secretList(cmd) },
	}
	list.Flags().String("scope", "default", "Secret scope")
	remove := &cobra.Command{
		Use: "remove NAME", Short: "Remove a secret value from the OS keyring",
		Aliases: []string{"rm"},
		Args:    cobra.ExactArgs(1),
		RunE:    func(cmd *cobra.Command, args []string) error { return app.secretRemove(cmd, args[0]) },
	}
	remove.Flags().String("scope", "default", "Secret scope")
	remove.Flags().Bool("yes", false, "Confirm removal and permit non-interactive operation")
	command.AddCommand(set, list, remove)
	return command
}

func (app *application) secretSet(cmd *cobra.Command, name string) error {
	effective, err := app.configure(cmd)
	if err != nil {
		return err
	}
	scope, _ := cmd.Flags().GetString("scope")
	ref := secret.Ref{Scope: scope, Name: name}
	if err := ref.Validate(); err != nil {
		return app.failure(err, true)
	}
	fromStdin, _ := cmd.Flags().GetBool("stdin")
	yes, _ := cmd.Flags().GetBool("yes")
	nonInteractive := effective.Settings.NonInteractive || !ui.IsTerminalInput(app.options.Stdin)
	if nonInteractive && (!fromStdin || !yes) {
		return app.failure(fmt.Errorf("%w: non-interactive secret set requires --stdin and --yes", secret.ErrInvalid), true)
	}

	if !yes {
		confirmed, confirmErr := ui.Confirm(
			fmt.Sprintf("Store or overwrite secret %s/%s? [y/N] ", ref.Scope, ref.Name),
			app.options.Stdin, app.options.Stderr,
		)
		if confirmErr != nil {
			return app.failure(confirmErr, false)
		}
		if !confirmed {
			app.outcome.Data = map[string]any{"scope": ref.Scope, "name": ref.Name, "stored": false}
			return nil
		}
	}

	var input []byte
	if fromStdin {
		if app.options.Stdin == nil {
			return app.failure(fmt.Errorf("%w: standard input is unavailable", secret.ErrInvalid), true)
		}
		input, err = io.ReadAll(io.LimitReader(app.options.Stdin, maxSecretInputBytes+1))
		if err == nil && len(input) > maxSecretInputBytes {
			err = fmt.Errorf("%w: secret input exceeds %d bytes", secret.ErrInvalid, maxSecretInputBytes)
		}
	} else {
		input, err = ui.ReadSecret("Secret value: ", app.options.Stdin, app.options.Stderr)
	}
	if err != nil {
		return app.failure(err, errors.Is(err, secret.ErrInvalid))
	}
	value, err := secret.NewValue(input)
	clear(input)
	if err != nil {
		return app.failure(err, true)
	}
	store, err := app.secretStore()
	if err != nil {
		return app.failure(err, false)
	}
	if err := store.Set(cmd.Context(), ref, value); err != nil {
		return app.failure(safeStoreError("store", ref, err), errors.Is(err, secret.ErrInvalid))
	}
	if err := settings.UpdateSecretInventory(app.options.UserConfig, app.options.Dir, ref, true); err != nil {
		return app.failure(fmt.Errorf(
			"secret %s/%s was stored but its identifier inventory was not updated; repeat the same set command to repair it: %w",
			ref.Scope, ref.Name, err,
		), false)
	}
	app.outcome.Data = map[string]any{"scope": ref.Scope, "name": ref.Name, "stored": true}
	return nil
}

func (app *application) secretList(cmd *cobra.Command) error {
	if _, err := app.configure(cmd); err != nil {
		return err
	}
	scope, _ := cmd.Flags().GetString("scope")
	if err := (secret.Ref{Scope: scope, Name: "inventory-check"}).Validate(); err != nil {
		return app.failure(err, true)
	}
	refs, err := settings.ReadSecretInventory(app.options.UserConfig, app.options.Dir)
	if err != nil {
		return app.failure(err, false)
	}
	type identifier struct {
		Name string `json:"name"`
	}
	listed := make([]identifier, 0)
	for _, ref := range refs {
		if ref.Scope == scope {
			listed = append(listed, identifier{Name: ref.Name})
		}
	}
	sort.Slice(listed, func(i, j int) bool { return listed[i].Name < listed[j].Name })
	app.outcome.Data = map[string]any{"scope": scope, "secrets": listed}
	return nil
}

func (app *application) secretRemove(cmd *cobra.Command, name string) error {
	effective, err := app.configure(cmd)
	if err != nil {
		return err
	}
	scope, _ := cmd.Flags().GetString("scope")
	ref := secret.Ref{Scope: scope, Name: name}
	if err := ref.Validate(); err != nil {
		return app.failure(err, true)
	}
	yes, _ := cmd.Flags().GetBool("yes")
	nonInteractive := effective.Settings.NonInteractive || !ui.IsTerminalInput(app.options.Stdin)
	if nonInteractive && !yes {
		return app.failure(fmt.Errorf("%w: non-interactive secret remove requires --yes", secret.ErrInvalid), true)
	}
	if !yes {
		confirmed, err := ui.Confirm(
			fmt.Sprintf("Remove secret %s/%s? [y/N] ", ref.Scope, ref.Name),
			app.options.Stdin, app.options.Stderr,
		)
		if err != nil {
			return app.failure(err, false)
		}
		if !confirmed {
			app.outcome.Data = map[string]any{"scope": ref.Scope, "name": ref.Name, "removed": false}
			return nil
		}
	}
	store, err := app.secretStore()
	if err != nil {
		return app.failure(err, false)
	}
	removeErr := store.Remove(cmd.Context(), ref)
	if removeErr != nil && !errors.Is(removeErr, secret.ErrNotFound) {
		return app.failure(safeStoreError("remove", ref, removeErr), errors.Is(removeErr, secret.ErrInvalid))
	}
	if err := settings.UpdateSecretInventory(app.options.UserConfig, app.options.Dir, ref, false); err != nil {
		return app.failure(fmt.Errorf(
			"keyring removal for secret %s/%s may have completed but its identifier inventory was not updated; repeat the remove command to repair it: %w",
			ref.Scope, ref.Name, err,
		), false)
	}
	app.outcome.Data = map[string]any{"scope": ref.Scope, "name": ref.Name, "removed": true}
	return nil
}

func (app *application) secretStore() (secret.Store, error) {
	if app.options.SecretStore != nil {
		return app.options.SecretStore, nil
	}
	store, err := secretkeyring.New()
	if err != nil {
		return nil, err
	}
	return store, nil
}

func safeStoreError(operation string, ref secret.Ref, err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	switch {
	case errors.Is(err, secret.ErrInvalid):
		return fmt.Errorf("%w: cannot %s secret %s/%s", secret.ErrInvalid, operation, ref.Scope, ref.Name)
	case errors.Is(err, secret.ErrNotFound):
		return fmt.Errorf("%w: cannot %s secret %s/%s because it is not present", secret.ErrNotFound, operation, ref.Scope, ref.Name)
	case errors.Is(err, secret.ErrAccess):
		return fmt.Errorf("%w: cannot %s secret %s/%s; check access to the OS keyring", secret.ErrAccess, operation, ref.Scope, ref.Name)
	default:
		return fmt.Errorf("%w: cannot %s secret %s/%s; check that the OS keyring is available and unlocked", secret.ErrUnavailable, operation, ref.Scope, ref.Name)
	}
}
