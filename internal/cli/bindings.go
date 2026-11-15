package cli

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/secret"
	envsecret "github.com/azinke/nodra/pkg/secret/env"
	"github.com/azinke/nodra/pkg/secret/keyring"
	"github.com/spf13/cobra"
)

type keyringProvider struct {
	once     sync.Once
	provider secret.Provider
	err      error
}

func (p *keyringProvider) Resolve(ctx context.Context, ref secret.Ref) (secret.Value, error) {
	if err := ctx.Err(); err != nil {
		return secret.Value{}, err
	}
	p.once.Do(func() {
		p.provider, p.err = keyring.New()
	})
	if p.err != nil {
		return secret.Value{}, p.err
	}
	return p.provider.Resolve(ctx, ref)
}

func reference(text string) (secret.Ref, error) {
	scope, name, ok := strings.Cut(text, "/")
	ref := secret.Ref{Scope: scope, Name: name}
	if !ok {
		return secret.Ref{}, fmt.Errorf("reference must be SCOPE/NAME")
	}
	return ref, ref.Validate()
}

func bindingOverrides(cmd *cobra.Command, flag string, original map[string]string) (map[string]string, error) {
	result := make(map[string]string, len(original))
	for key, value := range original {
		result[key] = value
	}
	entries, err := cmd.Flags().GetStringArray(flag)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	for _, entry := range entries {
		key, value, found := strings.Cut(entry, "=")
		if !found || seen[key] {
			return nil, fmt.Errorf("--%s needs unique NAME=VALUE entries", flag)
		}
		seen[key] = true
		result[key] = value
	}
	return result, nil
}

func (app *application) runtimeBindings(cmd *cobra.Command, s settings.Settings) (secret.Provider, []engine.SecretGrant, map[string]string, error) {
	environment, err := bindingOverrides(cmd, "env", s.Environment)
	if err != nil {
		return nil, nil, nil, err
	}
	seen := make(map[string]bool)
	for name, value := range environment {
		canonical := strings.ToUpper(name)
		if !secret.ValidEnvName(name) || strings.ContainsRune(value, 0) || seen[canonical] {
			return nil, nil, nil, fmt.Errorf("runtime environment requires valid, case-insensitively unique names and NUL-free values")
		}
		seen[canonical] = true
	}
	mappings, err := bindingOverrides(cmd, "secret-env", s.SecretEnv)
	if err != nil {
		return nil, nil, nil, err
	}
	allowed := make(map[secret.Ref]string, len(mappings))
	for name, variable := range mappings {
		ref, err := reference(name)
		if err != nil || !secret.ValidEnvName(variable) {
			return nil, nil, nil, fmt.Errorf("secret environment mappings must be SCOPE/NAME=ENV_VAR")
		}
		allowed[ref] = variable
	}
	bindings, err := bindingOverrides(cmd, "secret-grant", s.SecretGrants)
	if err != nil {
		return nil, nil, nil, err
	}
	grants := make([]engine.SecretGrant, 0, len(bindings))
	for binding, target := range bindings {
		job, err := reference(binding)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("secret grants must be JOB/BINDING=SCOPE/NAME")
		}
		ref, err := reference(target)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("secret grants must be JOB/BINDING=SCOPE/NAME")
		}
		grants = append(grants, engine.SecretGrant{JobID: job.Scope, Binding: job.Name, Ref: ref})
	}
	var provider secret.Provider
	if s.SecretProvider == "env" {
		provider, err = envsecret.New(allowed, app.options.LookupEnv)
	} else if app.options.SecretStore != nil {
		provider = app.options.SecretStore
	} else {
		provider = &keyringProvider{}
	}
	return provider, grants, environment, err
}
