package env

import (
	"context"
	"errors"
	"testing"

	"github.com/azinke/nodra/pkg/secret"
)

func TestResolveUsesOnlyExplicitMapping(t *testing.T) {
	ref := secret.Ref{Scope: "default", Name: "token"}
	calls := 0
	provider, err := New(map[secret.Ref]string{ref: "CI_JOB_TOKEN"}, func(name string) (string, bool) {
		calls++
		if name != "CI_JOB_TOKEN" {
			t.Fatalf("unexpected environment variable lookup %q", name)
		}
		return "secret-value", true
	})
	if err != nil {
		t.Fatal(err)
	}
	value, err := provider.Resolve(context.Background(), ref)
	if err != nil || string(value.Reveal()) != "secret-value" || calls != 1 {
		t.Fatalf("Resolve = %q, %v; lookups %d", value.Reveal(), err, calls)
	}
	if _, err := provider.Resolve(context.Background(), secret.Ref{Scope: "default", Name: "other"}); !errors.Is(err, secret.ErrNotFound) {
		t.Fatalf("unmapped ref error = %v", err)
	}
	if calls != 1 {
		t.Fatalf("unmapped ref performed environment lookup: %d calls", calls)
	}
}

func TestNewRejectsInvalidAndConflictingMappings(t *testing.T) {
	first := secret.Ref{Scope: "default", Name: "first"}
	second := secret.Ref{Scope: "default", Name: "second"}
	for _, mappings := range []map[secret.Ref]string{
		{first: "BAD-NAME"},
		{first: "SHARED", second: "SHARED"},
		{{Scope: "default", Name: "bad/name"}: "GOOD"},
	} {
		if _, err := New(mappings, nil); !errors.Is(err, secret.ErrInvalid) {
			t.Errorf("New(%v) error = %v", mappings, err)
		}
	}
}

func TestResolveMissingEmptyAndCanceled(t *testing.T) {
	ref := secret.Ref{Scope: "default", Name: "token"}
	provider, err := New(map[secret.Ref]string{ref: "TOKEN"}, func(string) (string, bool) {
		return "", true
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Resolve(context.Background(), ref); !errors.Is(err, secret.ErrInvalid) {
		t.Fatalf("empty value error = %v", err)
	}
	provider, err = New(map[secret.Ref]string{ref: "TOKEN"}, func(string) (string, bool) {
		return "", false
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Resolve(context.Background(), ref); !errors.Is(err, secret.ErrNotFound) {
		t.Fatalf("missing value error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := provider.Resolve(ctx, ref); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Resolve error = %v", err)
	}
}
