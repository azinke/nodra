package cli

import (
	"strings"
	"testing"
)

func TestShellRequiresInteractiveTerminal(t *testing.T) {
	for _, args := range [][]string{
		{"shell", "1234"},
		{"shell", "1234", "--non-interactive"},
		{"shell", "1234", "--format", "json"},
	} {
		code, stdout, stderr := invocation(t, "", args...)
		if code != 2 || !strings.Contains(stdout+stderr, "requires interactive terminal") {
			t.Fatalf("shell %v: code %d, stdout %q, stderr %q", args, code, stdout, stderr)
		}
	}
}

func TestRunRejectsInvalidAttachShell(t *testing.T) {
	for _, path := range []string{"relative", ""} {
		code, stdout, stderr := invocation(t, "", "run", "--attach-shell", path)
		if code != 2 || !strings.Contains(stdout+stderr, "absolute") || !strings.Contains(stdout+stderr, "--attach-shell") {
			t.Fatalf("attach shell %q: code %d, stdout %q, stderr %q", path, code, stdout, stderr)
		}
	}
}
