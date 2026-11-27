package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigRemoveRepairsInvalidCommandDefault(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	config := "version: 1\nformat: json\ncommands: {run: {verbose: [true], notify: bell}}\n"
	if err := os.WriteFile(user, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := configInvocation(t, dir, user, nil, "config", "list", "--format=text")
	if code != 2 || !strings.Contains(stderr, "commands.run.verbose") {
		t.Fatalf("invalid default accepted: code=%d stderr=%s", code, stderr)
	}
	code, output, stderr := configInvocation(t, dir, user, nil, "config", "remove", "commands.run.verbose")
	if code != 0 || stderr != "" {
		t.Fatalf("remove invalid default: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
	if result := document(t, output, 0)["data"].(map[string]any); result["removed"] != true {
		t.Fatalf("expected removal: %v", result)
	}
	code, output, stderr = configInvocation(t, dir, user, nil, "config", "list")
	if code != 0 || !strings.Contains(output, `"run.notify":"bell"`) || strings.Contains(output, "run.verbose") {
		t.Fatalf("configuration after repair: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
}

func TestConfigRemoveCommandDefaultValidatesCandidate(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	config := "version: 1\nformat: json\ncommands: {run: {verbose: true}}\n"
	if err := os.WriteFile(user, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(dir, ".nod.yaml")
	if err := os.WriteFile(project, []byte("version: 1\nunknown: true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	code, output, stderr := configInvocation(t, dir, user, nil, "config", "remove", "commands.run.verbose")
	if code != 2 || !strings.Contains(output, ".nod.yaml") || stderr != "" {
		t.Fatalf("candidate validation: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
	data, err := os.ReadFile(user)
	if err != nil || string(data) != config {
		t.Fatalf("failed repair changed user config: %q, %v", data, err)
	}
}

func TestConfigRemoveAllCommandDefaults(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	config := "version: 1\nformat: json\nquiet: true\ncommands: [invalid]\n"
	if err := os.WriteFile(user, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	code, output, stderr := configInvocation(t, dir, user, nil, "config", "remove", "commands")
	if code != 0 || stderr != "" {
		t.Fatalf("remove command defaults: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
	if result := document(t, output, 0)["data"].(map[string]any); result["removed"] != true {
		t.Fatalf("expected removal: %v", result)
	}
	data, err := os.ReadFile(user)
	if err != nil || strings.Contains(string(data), "commands:") || !strings.Contains(string(data), "quiet: true") {
		t.Fatalf("configuration after command defaults removed: %q, %v", data, err)
	}
}

func TestConfigRemoveRepairsMovedGitLabCommandDefault(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	config := "version: 1\nformat: json\ncommands: {run: {gitlab-url: https://gitlab.example.com, source-host: [a.example], notify: bell}}\n"
	if err := os.WriteFile(user, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := configInvocation(t, dir, user, nil, "config", "list", "--format=text")
	if code != 2 || !strings.Contains(stderr, "is now the setting") {
		t.Fatalf("moved default accepted without hint: code=%d stderr=%s", code, stderr)
	}
	code, output, stderr := configInvocation(t, dir, user, nil, "config", "remove", "commands.run.gitlab-url")
	if code != 0 || stderr != "" {
		t.Fatalf("remove moved default: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
	code, output, stderr = configInvocation(t, dir, user, nil, "config", "remove", "commands.run.source-host")
	if code != 0 || stderr != "" {
		t.Fatalf("remove second moved default: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
	code, output, stderr = configInvocation(t, dir, user, nil, "config", "list")
	if code != 0 || strings.Contains(output, "gitlab-url") || strings.Contains(output, "source-host") || !strings.Contains(output, `"run.notify":"bell"`) {
		t.Fatalf("configuration after repair: code=%d stdout=%s stderr=%s", code, output, stderr)
	}
}
