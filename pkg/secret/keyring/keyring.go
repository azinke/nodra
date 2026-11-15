// Package keyring adapts native operating-system credential stores to secret.Store.
package keyring

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/azinke/nodra/pkg/secret"
	native "github.com/zalando/go-keyring"
)

type backend interface {
	Get(string, string) (string, error)
	Set(string, string, string) error
	Delete(string, string) error
}

type nativeBackend struct{}

func (nativeBackend) Get(service, account string) (string, error) {
	return native.Get(service, account)
}

func (nativeBackend) Set(service, account, value string) error {
	return native.Set(service, account, value)
}

func (nativeBackend) Delete(service, account string) error {
	return native.Delete(service, account)
}

// Provider stores references in the OS credential service "nod".
type Provider struct {
	store backend
}

// New constructs a provider for the native platform credential service. The
// library connects only when an operation is requested; it never falls back
// to files, environment variables, or another backend.
func New() (*Provider, error) {
	switch runtime.GOOS {
	case "darwin", "windows", "linux":
	default:
		return nil, fmt.Errorf("%w: no native keyring adapter for %s", secret.ErrUnavailable, runtime.GOOS)
	}
	return &Provider{store: nativeBackend{}}, nil
}

// Resolve fetches a reference from the native keyring.
func (provider *Provider) Resolve(ctx context.Context, ref secret.Ref) (secret.Value, error) {
	if err := ctx.Err(); err != nil {
		return secret.Value{}, err
	}
	if err := ref.Validate(); err != nil {
		return secret.Value{}, err
	}
	data, err := provider.store.Get("nod", keyFor(ref))
	if err != nil {
		return secret.Value{}, providerError("read", ref, err)
	}
	value, err := secret.NewValue([]byte(data))
	if err != nil {
		return secret.Value{}, fmt.Errorf("%w: %s/%s contains an empty value", secret.ErrInvalid, ref.Scope, ref.Name)
	}
	return value, nil
}

// Set writes value to the native keyring.
func (provider *Provider) Set(ctx context.Context, ref secret.Ref, value secret.Value) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ref.Validate(); err != nil {
		return err
	}
	bytes := value.Reveal()
	if len(bytes) == 0 {
		return fmt.Errorf("%w: secret value must not be empty", secret.ErrInvalid)
	}
	if err := provider.store.Set("nod", keyFor(ref), string(bytes)); err != nil {
		return providerError("store", ref, err)
	}
	return nil
}

// Remove deletes a reference from the native keyring.
func (provider *Provider) Remove(ctx context.Context, ref secret.Ref) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ref.Validate(); err != nil {
		return err
	}
	if err := provider.store.Delete("nod", keyFor(ref)); err != nil {
		return providerError("remove", ref, err)
	}
	return nil
}

func keyFor(ref secret.Ref) string {
	encode := base64.RawURLEncoding.EncodeToString
	return "v1:" + encode([]byte(ref.Scope)) + ":" + encode([]byte(ref.Name))
}

func providerError(operation string, ref secret.Ref, err error) error {
	subject := "native keyring"
	if ref.Scope != "" || ref.Name != "" {
		subject = ref.Scope + "/" + ref.Name
	}
	if errors.Is(err, native.ErrNotFound) {
		return fmt.Errorf("%w: %s", secret.ErrNotFound, subject)
	}
	if errors.Is(err, native.ErrSetDataTooBig) {
		return fmt.Errorf("%w: secret value is too large for the platform credential service", secret.ErrInvalid)
	}
	message := strings.ToLower(err.Error())
	if errors.Is(err, os.ErrPermission) || strings.Contains(message, "permission denied") ||
		strings.Contains(message, "access denied") || strings.Contains(message, "not authorized") {
		return fmt.Errorf("%w: %s %s; check access to the platform credential service", secret.ErrAccess, operation, subject)
	}
	return fmt.Errorf("%w: %s %s; check that the platform credential service is available and unlocked", secret.ErrUnavailable, operation, subject)
}
