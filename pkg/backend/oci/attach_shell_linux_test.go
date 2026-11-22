//go:build linux

package oci

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/liveattach"
)

func TestAttachShellBoundsHungProbe(t *testing.T) {
	root, err := os.MkdirTemp(".", "attach-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	root, _ = filepath.Abs(root)
	runtimePath := filepath.Join(root, "runtime")
	if err := os.WriteFile(runtimePath, []byte("#!/bin/sh\nexec /bin/sleep 50\n"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	start := time.Now()
	err = attachShell(ctx, runtimePath, nil, "container", "/workspace", "/bin/bash", nil, nil, nil)
	if !errors.Is(err, liveattach.ErrShellStart) || time.Since(start) > 5*time.Second || ctx.Err() != nil {
		t.Fatalf("hung probe was not independently bounded: %v, elapsed %v, parent %v", err, time.Since(start), ctx.Err())
	}
}

func TestAttachShellProbesRequestedExecutableWithoutSh(t *testing.T) {
	root, err := os.MkdirTemp(".", "attach-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	root, _ = filepath.Abs(root)
	runtimePath := filepath.Join(root, "runtime")
	script := `#!/bin/sh
case "$1" in
inspect) echo true ;;
exec)
  if [ "$2" = container ]; then
    if [ "$3" != /bin/bash ] || [ "$4" != -c ] || [ "$5" != "exit 0" ]; then
      echo "$SECRET" >&2
      exit 1
    fi
  else
    printf 'alternate-shell-ready\n'
  fi
  ;;
esac
`
	if err := os.WriteFile(runtimePath, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var output bytes.Buffer
	environment := []string{"SECRET=never-expose-this"}
	if err := attachShell(ctx, runtimePath, environment, "container", "/workspace", "/bin/bash", nil, &output, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "alternate-shell-ready") {
		t.Fatalf("requested shell did not start: %q", output.String())
	}
	output.Reset()
	err = attachShell(ctx, runtimePath, environment, "container", "/workspace", "/bin/missing", nil, &output, nil)
	if !errors.Is(err, liveattach.ErrShellStart) || strings.Contains(err.Error(), "never-expose-this") || output.Len() != 0 {
		t.Fatalf("probe error/output leaked runtime environment: %v %q", err, output.String())
	}
}
