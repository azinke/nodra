package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/azinke/nodra/internal/cli/settings"
	"github.com/azinke/nodra/pkg/secret"
)

type fakeSecretStore struct {
	values     map[secret.Ref]secret.Value
	resolveN   int
	setN       int
	removeN    int
	setFailure error
}

func newFakeSecretStore() *fakeSecretStore {
	return &fakeSecretStore{values: make(map[secret.Ref]secret.Value)}
}

func (store *fakeSecretStore) Resolve(_ context.Context, ref secret.Ref) (secret.Value, error) {
	store.resolveN++
	value, exists := store.values[ref]
	if !exists {
		return secret.Value{}, secret.ErrNotFound
	}
	return value, nil
}

func (store *fakeSecretStore) Set(_ context.Context, ref secret.Ref, value secret.Value) error {
	store.setN++
	if store.setFailure != nil {
		return store.setFailure
	}
	store.values[ref] = value
	return nil
}

func (store *fakeSecretStore) Remove(_ context.Context, ref secret.Ref) error {
	store.removeN++
	if _, exists := store.values[ref]; !exists {
		return secret.ErrNotFound
	}
	delete(store.values, ref)
	return nil
}

func secretInvocation(t *testing.T, store secret.Store, stdin io.Reader, userConfig string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := Execute(context.Background(), args, Options{
		Dir: filepath.Dir(userConfig), UserConfig: userConfig,
		Stdin: stdin, Stdout: &stdout, Stderr: &stderr, SecretStore: store,
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	return code, stdout.String(), stderr.String()
}

func TestSecretSetAndListDoNotRevealValuesOrReadStoreForList(t *testing.T) {
	userConfig := filepath.Join(t.TempDir(), "config.yaml")
	store := newFakeSecretStore()
	code, output, stderr := secretInvocation(t, store, strings.NewReader("private-credential"),
		userConfig, "secret", "set", "token", "--stdin", "--yes", "--format", "json")
	if code != 0 {
		t.Fatalf("set failed: code=%d output=%s stderr=%s", code, output, stderr)
	}
	if strings.Contains(output+stderr, "private-credential") {
		t.Fatalf("set output leaked the secret: %s %s", output, stderr)
	}
	if store.setN != 1 || string(store.values[secret.Ref{Scope: "default", Name: "token"}].Reveal()) != "private-credential" {
		t.Fatal("secret was not stored")
	}
	previousResolveCount := store.resolveN
	code, output, stderr = secretInvocation(t, store, strings.NewReader(""),
		userConfig, "secret", "list", "--format", "json")
	if code != 0 {
		t.Fatalf("list failed: code=%d output=%s stderr=%s", code, output, stderr)
	}
	if store.resolveN != previousResolveCount {
		t.Fatal("list contacted the secret store")
	}
	if strings.Contains(output+stderr, "private-credential") {
		t.Fatalf("list output leaked the secret: %s %s", output, stderr)
	}
	var document struct {
		Data struct {
			Secrets []struct {
				Name string `json:"name"`
			} `json:"secrets"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(output), &document); err != nil {
		t.Fatal(err)
	}
	if len(document.Data.Secrets) != 1 || document.Data.Secrets[0].Name != "token" {
		t.Fatalf("unexpected inventory output: %s", output)
	}
}

func TestSecretCommandsTextResults(t *testing.T) {
	userConfig := filepath.Join(t.TempDir(), "config.yaml")
	store := newFakeSecretStore()
	for _, test := range []struct {
		args  []string
		input string
	}{
		{[]string{"secret", "set", "token", "--scope", "deploy", "--stdin", "--yes"}, "private-credential"},
		{[]string{"secret", "ls", "--scope", "deploy"}, ""},
		{[]string{"secret", "rm", "token", "--scope", "deploy", "--yes"}, ""},
	} {
		code, output, stderr := secretInvocation(t, store, strings.NewReader(test.input), userConfig, test.args...)
		if code != 0 || stderr != "" || json.Valid([]byte(output)) ||
			!strings.Contains(output, "deploy") || !strings.Contains(output, "token") ||
			strings.Contains(output, "private-credential") {
			t.Fatalf("%v: code=%d output=%s stderr=%s", test.args, code, output, stderr)
		}
	}
	if store.setN != 1 || store.removeN != 1 || store.resolveN != 0 || len(store.values) != 0 {
		t.Fatalf("text formatting changed store access: %+v", store)
	}
}

func TestSecretListAliasPreservesScopeAndReporting(t *testing.T) {
	dir := t.TempDir()
	userConfig := filepath.Join(dir, "config.yaml")
	for _, ref := range []secret.Ref{
		{Scope: "release", Name: "token"},
		{Scope: "default", Name: "other"},
	} {
		if err := settings.UpdateSecretInventory(userConfig, dir, ref, true); err != nil {
			t.Fatal(err)
		}
	}
	store := newFakeSecretStore()
	code, want, stderr := secretInvocation(t, store, nil, userConfig, "secret", "list", "--scope", "release", "--format", "json")
	if code != 0 || stderr != "" {
		t.Fatalf("secret list: code=%d stdout=%s stderr=%s", code, want, stderr)
	}
	code, got, stderr := secretInvocation(t, store, nil, userConfig, "secret", "ls", "--scope", "release", "--format", "json")
	if code != 0 || stderr != "" || got != want {
		t.Fatalf("secret ls differs from list: code=%d stdout=%s stderr=%s; want %s", code, got, stderr, want)
	}
	if doc := document(t, got, code); doc["command"] != "nod secret list" {
		t.Fatalf("alias changed canonical command reporting: %v", doc)
	}
	if !strings.Contains(got, `"name":"token"`) || strings.Contains(got, `"name":"other"`) || store.resolveN != 0 {
		t.Fatalf("alias did not preserve scoped inventory listing: %s", got)
	}
}

func TestSecretCommandsRequireExplicitNoninteractiveConsent(t *testing.T) {
	userConfig := filepath.Join(t.TempDir(), "config.yaml")
	store := newFakeSecretStore()
	code, output, _ := secretInvocation(t, store, strings.NewReader("credential"),
		userConfig, "secret", "set", "token", "--stdin", "--format", "json")
	if code != 2 || store.setN != 0 || strings.Contains(output, "credential") {
		t.Fatalf("set without --yes was not rejected safely: code=%d output=%s", code, output)
	}
	code, output, _ = secretInvocation(t, store, strings.NewReader(""),
		userConfig, "secret", "remove", "token", "--format", "json")
	if code != 2 || store.removeN != 0 {
		t.Fatalf("remove without --yes was not rejected: code=%d output=%s", code, output)
	}
}

func TestSecretRemoveClearsStaleInventoryAndCanBeRepeated(t *testing.T) {
	userConfig := filepath.Join(t.TempDir(), "config.yaml")
	ref := secret.Ref{Scope: "default", Name: "stale"}
	if err := settings.UpdateSecretInventory(userConfig, filepath.Dir(userConfig), ref, true); err != nil {
		t.Fatal(err)
	}
	store := newFakeSecretStore()
	for i, command := range []string{"remove", "rm"} {
		code, output, stderr := secretInvocation(t, store, strings.NewReader(""),
			userConfig, "secret", command, "stale", "--yes", "--format", "json")
		if code != 0 {
			t.Fatalf("remove attempt %d failed: code=%d output=%s stderr=%s", i+1, code, output, stderr)
		}
	}
	refs, err := settings.ReadSecretInventory(userConfig, filepath.Dir(userConfig))
	if err != nil || len(refs) != 0 {
		t.Fatalf("stale inventory was not cleared: %v, %v", refs, err)
	}
}

func TestSecretRemoveAliasPreservesConsentScopeAndReporting(t *testing.T) {
	userConfig := filepath.Join(t.TempDir(), "config.yaml")
	store := newFakeSecretStore()
	code, output, stderr := secretInvocation(t, store, strings.NewReader("credential"),
		userConfig, "secret", "set", "token", "--scope", "release", "--stdin", "--yes", "--format", "json")
	if code != 0 {
		t.Fatalf("set failed: code=%d output=%s stderr=%s", code, output, stderr)
	}
	code, output, stderr = secretInvocation(t, store, strings.NewReader(""),
		userConfig, "secret", "rm", "token", "--scope", "release", "--format", "json")
	if code != 2 || store.removeN != 0 {
		t.Fatalf("rm bypassed consent: code=%d output=%s stderr=%s", code, output, stderr)
	}
	code, output, stderr = secretInvocation(t, store, strings.NewReader(""),
		userConfig, "secret", "rm", "token", "--scope", "release", "--yes", "--format", "json")
	if code != 0 || store.removeN != 1 {
		t.Fatalf("rm failed: code=%d output=%s stderr=%s", code, output, stderr)
	}
	result := document(t, output, code)
	if result["command"] != "nod secret remove" {
		t.Fatalf("alias changed canonical command reporting: %v", result)
	}
	if _, exists := store.values[secret.Ref{Scope: "release", Name: "token"}]; exists {
		t.Fatal("rm did not remove the scoped credential")
	}
	refs, err := settings.ReadSecretInventory(userConfig, filepath.Dir(userConfig))
	if err != nil || len(refs) != 0 {
		t.Fatalf("rm did not update inventory: %v, %v", refs, err)
	}
}

func TestSecretSetReportsPartialInventoryFailureWithoutValue(t *testing.T) {
	dir := t.TempDir()
	userConfig := filepath.Join(dir, "config.yaml")
	if err := os.Mkdir(filepath.Join(dir, ".nod-secrets.json"), 0700); err != nil {
		t.Fatal(err)
	}
	store := newFakeSecretStore()
	code, output, stderr := secretInvocation(t, store, strings.NewReader("private-credential"),
		userConfig, "secret", "set", "token", "--stdin", "--yes", "--format", "json")
	if code != 3 || store.setN != 1 || !strings.Contains(output, "repeat the same set command") {
		t.Fatalf("partial update was not actionable: code=%d output=%s stderr=%s", code, output, stderr)
	}
	if strings.Contains(output+stderr, "private-credential") {
		t.Fatalf("partial failure leaked the secret: %s %s", output, stderr)
	}
}

func TestSecretStoreErrorsAreSanitized(t *testing.T) {
	for _, test := range []struct {
		err  error
		code int
	}{
		{errors.New("backend included private-credential in error"), 3},
		{fmt.Errorf("%w: private-credential", context.Canceled), 130},
		{fmt.Errorf("%w: private-credential", context.DeadlineExceeded), 130},
	} {
		userConfig := filepath.Join(t.TempDir(), "config.yaml")
		store := newFakeSecretStore()
		store.setFailure = test.err
		code, output, stderr := secretInvocation(t, store, strings.NewReader("private-credential"),
			userConfig, "secret", "set", "token", "--stdin", "--yes", "--format", "json")
		if code != test.code || strings.Contains(output+stderr, "private-credential") {
			t.Fatalf("store error leaked secret bytes: code=%d output=%s stderr=%s", code, output, stderr)
		}
	}
}
