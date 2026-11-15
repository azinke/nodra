// Package env implements an explicitly mapped environment-backed provider.
package env

import (
	"context"
	"fmt"
	"os"

	"github.com/azinke/nodra/pkg/secret"
)

type Provider struct {
	mappings map[secret.Ref]string
	lookup   func(string) (string, bool)
}

// New constructs a provider from a fixed reference-to-variable allowlist.
func New(mappings map[secret.Ref]string, lookup func(string) (string, bool)) (*Provider, error) {
	copyOfMappings := make(map[secret.Ref]string, len(mappings))
	usedNames := make(map[string]secret.Ref, len(mappings))
	for ref, name := range mappings {
		if err := ref.Validate(); err != nil {
			return nil, err
		}
		if !secret.ValidEnvName(name) {
			return nil, fmt.Errorf("%w: invalid environment variable name for %s/%s", secret.ErrInvalid, ref.Scope, ref.Name)
		}
		if previous, exists := usedNames[name]; exists {
			return nil, fmt.Errorf("%w: environment variable %q is mapped to both %s/%s and %s/%s",
				secret.ErrInvalid, name, previous.Scope, previous.Name, ref.Scope, ref.Name)
		}
		usedNames[name] = ref
		copyOfMappings[ref] = name
	}
	if lookup == nil {
		lookup = os.LookupEnv
	}
	return &Provider{mappings: copyOfMappings, lookup: lookup}, nil
}

// Resolve reads only the environment variable mapped to ref.
func (provider *Provider) Resolve(ctx context.Context, ref secret.Ref) (secret.Value, error) {
	if err := ctx.Err(); err != nil {
		return secret.Value{}, err
	}
	if err := ref.Validate(); err != nil {
		return secret.Value{}, err
	}
	name, exists := provider.mappings[ref]
	if !exists {
		return secret.Value{}, fmt.Errorf("%w: %s/%s", secret.ErrNotFound, ref.Scope, ref.Name)
	}
	value, present := provider.lookup(name)
	if !present {
		return secret.Value{}, fmt.Errorf("%w: %s/%s", secret.ErrNotFound, ref.Scope, ref.Name)
	}
	secretValue, err := secret.NewValue([]byte(value))
	if err != nil {
		return secret.Value{}, fmt.Errorf("%w: %s/%s is mapped to an empty variable", secret.ErrInvalid, ref.Scope, ref.Name)
	}
	return secretValue, nil
}
