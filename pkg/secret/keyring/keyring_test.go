package keyring

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/secret"
	native "github.com/zalando/go-keyring"
)

type memoryKeyring struct {
	items  map[string]string
	getErr error
	setErr error
	delErr error
}

func (store *memoryKeyring) Get(service, key string) (string, error) {
	if store.getErr != nil {
		return "", store.getErr
	}
	item, ok := store.items[service+"\x00"+key]
	if !ok {
		return "", native.ErrNotFound
	}
	return item, nil
}

func (store *memoryKeyring) Set(service, key, value string) error {
	if store.setErr != nil {
		return store.setErr
	}
	store.items[service+"\x00"+key] = value
	return nil
}

func (store *memoryKeyring) Delete(service, key string) error {
	if store.delErr != nil {
		return store.delErr
	}
	mapKey := service + "\x00" + key
	if _, ok := store.items[mapKey]; !ok {
		return native.ErrNotFound
	}
	delete(store.items, mapKey)
	return nil
}

func TestProviderStoreLifecycleAndCollisionSafeReferences(t *testing.T) {
	store := &memoryKeyring{items: make(map[string]string)}
	provider := &Provider{store: store}
	first := secret.Ref{Scope: "a", Name: "b:c"}
	second := secret.Ref{Scope: "a:b", Name: "c"}
	if keyFor(first) == keyFor(second) {
		t.Fatal("distinct references share a key")
	}
	value, err := secret.NewValue([]byte("credential"))
	if err != nil {
		t.Fatal(err)
	}
	if err := provider.Set(context.Background(), first, value); err != nil {
		t.Fatal(err)
	}
	resolved, err := provider.Resolve(context.Background(), first)
	if err != nil || string(resolved.Reveal()) != "credential" {
		t.Fatalf("Resolve = %q, %v", resolved.Reveal(), err)
	}
	if err := provider.Remove(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Resolve(context.Background(), first); !errors.Is(err, secret.ErrNotFound) {
		t.Fatalf("missing key error = %v", err)
	}
}

func TestProviderErrorsAreTypedAndDoNotIncludeBackendText(t *testing.T) {
	provider := &Provider{store: &memoryKeyring{
		items:  make(map[string]string),
		setErr: errors.New("backend echoed actual-secret-value"),
	}}
	value, err := secret.NewValue([]byte("credential"))
	if err != nil {
		t.Fatal(err)
	}
	err = provider.Set(context.Background(), secret.Ref{Scope: "default", Name: "token"}, value)
	if !errors.Is(err, secret.ErrUnavailable) || strings.Contains(err.Error(), "actual-secret-value") {
		t.Fatalf("Set error leaked backend detail or lacked type: %v", err)
	}
	store := provider.store.(*memoryKeyring)
	store.getErr = native.ErrNotFound
	if _, err := provider.Resolve(context.Background(), secret.Ref{Scope: "default", Name: "token"}); !errors.Is(err, secret.ErrNotFound) {
		t.Fatalf("missing key error = %v", err)
	}
}

func TestProviderHonorsCanceledContextAndInvalidReferences(t *testing.T) {
	provider := &Provider{store: &memoryKeyring{items: make(map[string]string)}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := provider.Resolve(ctx, secret.Ref{Scope: "default", Name: "token"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Resolve error = %v", err)
	}
	if err := provider.Remove(context.Background(), secret.Ref{}); !errors.Is(err, secret.ErrInvalid) {
		t.Fatalf("invalid Remove error = %v", err)
	}
}
