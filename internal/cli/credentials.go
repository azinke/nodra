package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/pkg/backend/oci"
	"github.com/azinke/nodra/pkg/secret"
)

func (app *application) resolveCredential(ctx context.Context, source settings.CredentialSource, label string) (secret.Value, error) {
	if err := ctx.Err(); err != nil {
		return secret.Value{}, err
	}
	if err := source.Validate(); err != nil {
		return secret.Value{}, err
	}
	if source.Env != "" {
		text, present := app.options.LookupEnv(source.Env)
		if !present || text == "" {
			return secret.Value{}, fmt.Errorf("%s environment variable is unset or empty", label)
		}
		if len(text) > 10000 || strings.ContainsAny(text, "\x00\r\n") {
			return secret.Value{}, fmt.Errorf("%s environment variable contains an invalid credential", label)
		}
		return secret.NewValue([]byte(text))
	}
	scope, name, _ := strings.Cut(source.Ref, "/")
	ref := secret.Ref{Scope: scope, Name: name}
	store, err := app.secretStore()
	if err != nil {
		return secret.Value{}, safeStoreError("read", ref, err)
	}
	value, err := store.Resolve(ctx, ref)
	if err != nil {
		return secret.Value{}, safeStoreError("read", ref, err)
	}
	buffer := value.Reveal()
	defer clear(buffer)
	if len(buffer) == 0 || len(buffer) > 10000 || strings.ContainsAny(string(buffer), "\x00\r\n") {
		return secret.Value{}, fmt.Errorf("%s keyring reference contains an invalid credential", label)
	}
	return value, nil
}

func (app *application) registryPullCredentials(s settings.Settings) oci.RegistryCredentialProvider {
	hasRegistry := false
	for _, binding := range s.Credentials {
		if binding.Registry != nil {
			hasRegistry = true
			break
		}
	}
	if !hasRegistry {
		return nil
	}
	return func(ctx context.Context, host string) (oci.RegistryCredential, bool, error) {
		binding := s.Credentials[host].Registry
		if binding == nil {
			return oci.RegistryCredential{}, false, nil
		}
		username, err := app.resolveCredential(ctx, binding.Username, "registry username")
		if err != nil {
			return oci.RegistryCredential{}, true, err
		}
		password, err := app.resolveCredential(ctx, binding.Password, "registry password")
		if err != nil {
			return oci.RegistryCredential{}, true, err
		}
		return oci.RegistryCredential{Username: username, Password: password}, true, nil
	}
}

func registryWorkspaceRoots(s settings.Settings) []string {
	if s.Isolation == "shared" {
		return nil
	}
	return []string{scratchRoot(s)}
}
