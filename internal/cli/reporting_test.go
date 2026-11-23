package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestHelpAndArgumentErrorsUseProjectFormat(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".nod.yaml"), []byte("version: 1\nformat: json\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"run", "--help"}, 0, `"help"`},
		{[]string{"help", "run"}, 0, `"help"`},
		{[]string{"run", "--hlep"}, 2, "unknown flag"},
		{[]string{"run", "--help", "--format=yaml"}, 2, "unsupported format"},
		{[]string{"config", "unknown"}, 2, "unknown command"},
		{[]string{"help", "run", "unknown"}, 2, "unknown command"},
	} {
		t.Run(strings.Join(test.args, " "), func(t *testing.T) {
			code, stdout, stderr := configInvocation(t, dir, filepath.Join(dir, "user.yaml"), nil, test.args...)
			if code != test.code || stderr != "" || !strings.Contains(stdout, test.want) {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
			}
			document(t, stdout, code)
		})
	}
}

func TestVersionAndCompletionWorkWithBrokenConfiguration(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	if err := os.WriteFile(user, []byte("version: 1\nconcurrency: -1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := configInvocation(t, dir, user, nil, "version", "--format=json")
	if code != 0 || stderr != "" || !strings.Contains(stdout, `"application_version"`) {
		t.Fatalf("version exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	code, stdout, stderr = configInvocation(t, dir, user, map[string]string{"NOD_FORMAT": "json"}, "completion", "bash", "--format=text")
	if code != 0 || stderr != "" || !strings.HasPrefix(stdout, "# bash completion") {
		t.Fatalf("completion exit=%d stdout prefix=%q stderr=%q", code, stdout[:min(len(stdout), 80)], stderr)
	}
}

func TestInvalidSavedCommandOptionKeepsConfiguredFormat(t *testing.T) {
	for _, test := range []struct{ format, config string }{
		{"json", "user"},
		{"jsonl", "project"},
	} {
		t.Run(test.config, func(t *testing.T) {
			dir := t.TempDir()
			user := filepath.Join(dir, "user.yaml")
			userContent := "version: 1\ncommands: {run: {notify: invalid}}\n"
			if test.config == "user" {
				userContent += "format: " + test.format + "\n"
			} else {
				if err := os.WriteFile(filepath.Join(dir, ".nod.yaml"), []byte("version: 1\nformat: "+test.format+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(user, []byte(userContent), 0600); err != nil {
				t.Fatal(err)
			}
			code, stdout, stderr := configInvocation(t, dir, user, nil, "run", "--simulate")
			if code != 2 || stderr != "" {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout, stderr)
			}
			result := document(t, stdout, code)
			if !strings.Contains(stdout, "commands.run.notify") || (result["type"] == "result") != (test.format == "jsonl") {
				t.Fatalf("unexpected %s result: %s", test.format, stdout)
			}
		})
	}
}

func TestShellCompletionProtocolAndConfigKeys(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	for _, test := range []struct {
		args       []string
		want, omit string
	}{
		{[]string{cobra.ShellCompRequestCmd, "run", "--frontend", "g"}, "gitlab\n", `"exit_code"`},
		{[]string{cobra.ShellCompNoDescRequestCmd, "lint", "--frontend", ""}, "gitlab\n", "json\n"},
		{[]string{cobra.ShellCompNoDescRequestCmd, "run", "--format", "json"}, "jsonl\n", `"exit_code"`},
		{[]string{cobra.ShellCompRequestCmd, "config", "set", "commands.run."}, "commands.run.verbose\n", "commands.run.simulate\n"},
		{[]string{cobra.ShellCompRequestCmd, "config", "set", "commands.run.notify", "b"}, "bell\n", "desktop\n"},
		{[]string{cobra.ShellCompRequestCmd, "config", "remove", "commands.run.v"}, "commands.run.verbose\n", `"exit_code"`},
	} {
		code, stdout, stderr := configInvocation(t, dir, user, map[string]string{"NOD_FORMAT": "jsonl"}, test.args...)
		if code != 0 || !strings.Contains(stdout, test.want) || strings.Contains(stdout, test.omit) || !strings.HasSuffix(stdout, ":4\n") {
			t.Fatalf("%v exit=%d stdout=%q stderr=%q", test.args, code, stdout, stderr)
		}
	}
}

func TestInvocationOnlyCommandOptionsAndOneShotBypass(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	if err := os.WriteFile(user, []byte("version: 1\nquiet: true\ncommands: {run: {verbose: true}}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	invoke := func(wantCode int, want string, args ...string) string {
		t.Helper()
		code, stdout, stderr := configInvocation(t, dir, user, nil, append(args, "--format=json")...)
		if code != wantCode || stderr != "" || !strings.Contains(stdout, want) {
			t.Fatalf("%v exit=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
		return stdout
	}
	invoke(2, "commands.run.simulate", "config", "set", "commands.run.simulate", "true")
	invoke(2, "commands.run.gitlab-url", "config", "set", "commands.run.gitlab-url", "https://gitlab.example")
	invoke(2, "commands.artifact.extract.force", "config", "set", "commands.artifact.extract.force", "true")
	invoke(0, `"run.verbose":true`, "config", "show")
	if stdout := invoke(0, `"quiet":true`, "config", "show", "--no-command-defaults"); strings.Contains(stdout, `"run.verbose"`) {
		t.Fatalf("one-shot bypass loaded saved command options: %s", stdout)
	}
}
