//go:build darwin

package local

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func TestDarwinAttachedShellUsesControllingTerminal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var output bytes.Buffer
	input := strings.NewReader("if [ -t 0 ]; then printf 'shell-%s\\n' attached; fi; stty size </dev/tty; exit\n")
	err := RunAttachedCommand(ctx, "/bin/sh", []string{"-i"}, t.TempDir(), []string{"PATH=" + os.Getenv("PATH")}, input, &output, &output)
	if err != nil || ctx.Err() != nil {
		t.Fatalf("attached shell returned %v (context %v), output %q", err, ctx.Err(), output.String())
	}
	if got := output.String(); !strings.Contains(got, "shell-attached") || !strings.Contains(got, "24 80") {
		t.Fatalf("controlling terminal not available, output %q", got)
	}
}
