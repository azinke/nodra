package settings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"

	"github.com/azinke/nodra/pkg/secret"
)

const secretInventoryName = ".nod-secrets.json"

type inventoryEntry struct {
	Scope string `json:"scope"`
	Name  string `json:"name"`
}

// ReadSecretInventory returns the identifier-only inventory beside the user
// configuration. It does not access a secret provider or create files.
func ReadSecretInventory(userConfig, dir string) ([]secret.Ref, error) {
	path, err := secretInventoryPath(userConfig, dir)
	if err != nil {
		return nil, err
	}
	entries, err := readSecretInventory(path)
	if err != nil {
		return nil, err
	}
	refs := make([]secret.Ref, len(entries))
	for i, entry := range entries {
		refs[i] = secret.Ref{Scope: entry.Scope, Name: entry.Name}
	}
	return refs, nil
}

// UpdateSecretInventory atomically adds or removes one reference while holding
// the same cross-process lock used for user configuration updates.
func UpdateSecretInventory(userConfig, dir string, ref secret.Ref, present bool) (err error) {
	if err := ref.Validate(); err != nil {
		return err
	}
	configPath, err := userConfigPath(userConfig, dir)
	if err != nil {
		return err
	}
	path := filepath.Join(filepath.Dir(configPath), secretInventoryName)
	unlock, err := lockUserConfig(configPath)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unlock()) }()

	entries, err := readSecretInventory(path)
	if err != nil {
		return err
	}
	if entries == nil {
		entries = []inventoryEntry{}
	}
	index := -1
	for i, entry := range entries {
		if entry.Scope == ref.Scope && entry.Name == ref.Name {
			index = i
			break
		}
	}
	if present && index < 0 {
		entries = append(entries, inventoryEntry{Scope: ref.Scope, Name: ref.Name})
	}
	if !present && index >= 0 {
		entries = append(entries[:index], entries[index+1:]...)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Scope == entries[j].Scope {
			return entries[i].Name < entries[j].Name
		}
		return entries[i].Scope < entries[j].Scope
	})
	encoded, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return fmt.Errorf("encode secret identifier inventory: %w", err)
	}
	encoded = append(encoded, '\n')
	return atomicWrite(path, encoded)
}

func secretInventoryPath(userConfig, dir string) (string, error) {
	configPath, err := userConfigPath(userConfig, dir)
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(configPath), secretInventoryName), nil
}

func readSecretInventory(path string) ([]inventoryEntry, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("inspect secret identifier inventory: %w", err)
	}
	// Windows uses directory ACLs; writable files report 0666 regardless of privacy.
	if !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return nil, fmt.Errorf("secret identifier inventory must be a private regular file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read secret identifier inventory: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var entries []inventoryEntry
	if err := decoder.Decode(&entries); err != nil {
		return nil, fmt.Errorf("parse secret identifier inventory: %w", err)
	}
	if entries == nil {
		return nil, fmt.Errorf("secret identifier inventory must be a JSON array")
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, fmt.Errorf("secret identifier inventory must contain one JSON value")
		}
		return nil, fmt.Errorf("parse secret identifier inventory: %w", err)
	}
	seen := make(map[secret.Ref]struct{}, len(entries))
	for _, entry := range entries {
		ref := secret.Ref{Scope: entry.Scope, Name: entry.Name}
		if err := ref.Validate(); err != nil {
			return nil, fmt.Errorf("invalid secret identifier inventory: %w", err)
		}
		if _, exists := seen[ref]; exists {
			return nil, fmt.Errorf("secret identifier inventory contains a duplicate reference")
		}
		seen[ref] = struct{}{}
	}
	return entries, nil
}
