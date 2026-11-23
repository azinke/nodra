package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigRemoveObsoleteCommandDefault(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	config := "version: 1\nformat: json\ncommands: {run: {verbose: true, old-option: true}}\n"
	if err := os.WriteFile(user, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := configInvocation(t, dir, user, nil, "version")
	if code != 2 || !strings.Contains(stderr, "commands.run.old-option") {
		t.Fatalf("obsolete default did not block loading: code=%d stderr=%s", code, stderr)
	}
	code, output, stderr := configInvocation(t, dir, user, nil, "config", "remove", "commands.run.old-option")
	if code != 0 || stderr != "" {
		t.Fatalf("remove obsolete default: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
	if result := document(t, output, 0)["data"].(map[string]any); result["removed"] != true {
		t.Fatalf("expected removal: %v", result)
	}
	code, output, stderr = configInvocation(t, dir, user, nil, "config", "show")
	if code != 0 || !strings.Contains(output, `"run.verbose":true`) || strings.Contains(output, "old-option") {
		t.Fatalf("configuration after repair: code=%d stdout=%s stderr=%s", code, output, stderr)
	}

	for _, key := range []string{"commands.run.old-option", "commands.run"} {
		code, output, stderr = configInvocation(t, dir, user, nil, "config", "remove", key)
		if code != 2 || !strings.Contains(output, "unknown setting") || stderr != "" {
			t.Fatalf("remove unknown key %q: code=%d stdout=%s stderr=%s", key, code, output, stderr)
		}
	}
}

func TestConfigRemoveObsoleteCommandDefaultValidatesCandidate(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	config := "version: 1\nformat: json\ncommands: {run: {old-option: true}}\n"
	if err := os.WriteFile(user, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(dir, ".nod.yaml")
	if err := os.WriteFile(project, []byte("version: 1\nunknown: true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	code, output, stderr := configInvocation(t, dir, user, nil, "config", "remove", "commands.run.old-option")
	if code != 2 || !strings.Contains(output, ".nod.yaml") || stderr != "" {
		t.Fatalf("candidate validation: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
	data, err := os.ReadFile(user)
	if err != nil || string(data) != config {
		t.Fatalf("failed repair changed user config: %q, %v", data, err)
	}
}

func TestConfigRemoveAllCommandDefaultsRecoversMultipleObsoleteKeys(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	config := "version: 1\nformat: json\nquiet: true\ncommands: {run: {first-old: true, second-old: true}}\n"
	if err := os.WriteFile(user, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	code, output, stderr := configInvocation(t, dir, user, nil,
		"config", "remove", "commands.run.first-old", "--format=json")
	if code != 2 || !strings.Contains(output, "commands.run.second-old") || stderr != "" {
		t.Fatalf("remove one obsolete default: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
	code, output, stderr = configInvocation(t, dir, user, nil, "config", "remove", "commands")
	if code != 0 || stderr != "" {
		t.Fatalf("remove command map: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
	if result := document(t, output, 0)["data"].(map[string]any); result["removed"] != true {
		t.Fatalf("expected removal: %v", result)
	}
	data, err := os.ReadFile(user)
	if err != nil || strings.Contains(string(data), "commands:") || !strings.Contains(string(data), "quiet: true") {
		t.Fatalf("configuration after command map repair: %q, %v", data, err)
	}
}
