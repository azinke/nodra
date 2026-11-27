package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCommandDefaultsRejectImplicitTrust(t *testing.T) {
	for _, test := range []struct {
		name, key, value, yaml, diagnostic string
	}{
		{"relative runner profile", "commands.runners.list.runners", "profile.yaml",
			"runners: {list: {runners: profile.yaml}}", "requires an absolute path"},
		{"relative checkout", "commands.run.project-workspace", `["group/project=checkout"]`,
			"run: {project-workspace: [group/project=checkout]}", "with an absolute path"},
		{"protected ref", "commands.run.protected-ref", "true",
			"run: {protected-ref: true}", "unknown setting"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			user := filepath.Join(dir, "user.yaml")
			code, _, stderr := configInvocation(t, dir, user, nil, "config", "set", test.key, test.value)
			if code != 2 || !strings.Contains(stderr, test.key) || !strings.Contains(stderr, test.diagnostic) {
				t.Fatalf("set exit=%d stderr=%s", code, stderr)
			}
			if _, err := os.Stat(user); !os.IsNotExist(err) {
				t.Fatalf("rejected default created a configuration: %v", err)
			}
			if err := os.WriteFile(user, []byte("version: 1\ncommands:\n  "+test.yaml+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			code, _, stderr = configInvocation(t, dir, user, nil, "config", "list")
			if code != 2 || !strings.Contains(stderr, test.key) || !strings.Contains(stderr, test.diagnostic) {
				t.Fatalf("show exit=%d stderr=%s", code, stderr)
			}
		})
	}
}

func TestCommandDefaultsUseFixedRunnerPath(t *testing.T) {
	dir, workspace := t.TempDir(), t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	profile := filepath.Join(dir, "profile.yaml")
	for path, name := range map[string]string{
		profile: "saved", filepath.Join(workspace, "profile.yaml"): "explicit",
	} {
		if err := os.WriteFile(path, []byte("runners: {"+name+": {executor: shell, concurrency: 1}}\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	invoke := func(args ...string) string {
		t.Helper()
		code, output, stderr := configInvocation(t, workspace, user, nil, args...)
		if code != 0 {
			t.Fatalf("%v exit=%d output=%s stderr=%s", args, code, output, stderr)
		}
		return output
	}
	invoke("config", "set", "commands.runners.list.runners", profile)
	project, err := json.Marshal([]string{"group/project=" + workspace})
	if err != nil {
		t.Fatal(err)
	}
	invoke("config", "set", "commands.run.project-workspace", string(project))
	if output := invoke("runners", "list", "--format=json"); !strings.Contains(output, `"name":"saved"`) {
		t.Fatalf("saved runner profile was ignored: %s", output)
	}
	if output := invoke("runners", "list", "--format=json", "--runners=profile.yaml"); !strings.Contains(output, `"name":"explicit"`) {
		t.Fatalf("explicit relative runner profile was ignored: %s", output)
	}
	invoke("config", "set", "commands.runners.list.runners", "")
	if output := invoke("runners", "list", "--format=json"); !strings.Contains(output, `"runners":[]`) {
		t.Fatalf("saved empty value did not disable runner profiles: %s", output)
	}
}
