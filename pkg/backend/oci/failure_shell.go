package oci

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const failureMarker = "/nodra-failed-command"

const failureWrapper = `
"$@" </dev/null
status=$?
if [ "$status" -ne 0 ] && printf '%s\n' "$status" > /nodra-failed-command; then
    IFS= read -r unused
fi
exit "$status"
`

type failureShell struct {
	path    string
	input   *os.File
	release *os.File
	shell   string
	wait    time.Duration
}

func newFailureShell(shell string, wait time.Duration) (*failureShell, error) {
	dir, err := os.MkdirTemp("", "nod-oci-debug-")
	if err != nil {
		return nil, err
	}
	marker := filepath.Join(dir, "status")
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		return nil, errors.Join(err, os.RemoveAll(dir))
	}
	// Arbitrary image users must be able to write the marker through its
	// bind mount. The host-only parent directory stays private.
	if err := os.Chmod(marker, 0666); err != nil {
		return nil, errors.Join(err, os.RemoveAll(dir))
	}
	input, release, err := os.Pipe()
	if err != nil {
		return nil, errors.Join(err, os.RemoveAll(dir))
	}
	return &failureShell{marker, input, release, shell, wait}, nil
}

func (debug *failureShell) failed() bool {
	info, err := os.Lstat(debug.path)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

func (debug *failureShell) close() error {
	_ = debug.input.Close()
	_ = debug.release.Close()
	return os.RemoveAll(filepath.Dir(debug.path))
}

func (debug *failureShell) arguments(args []string, jobArgs []string, image string, relabel bool) []string {
	mount := []string{"--mount", "type=bind,source=" + debug.path + ",target=" + failureMarker}
	if relabel && !strings.Contains(debug.path, ":") {
		mount = []string{"--volume", debug.path + ":" + failureMarker + ":z"}
	}
	args = append(args, "--interactive")
	args = append(args, mount...)
	args = append(args, "--entrypoint", debug.shell, image, "-c", failureWrapper, "nodra-failure-shell")
	return append(args, jobArgs...)
}

func failureShellNotice(output io.Writer, attemptID string, wait time.Duration) {
	if output != nil {
		_, _ = fmt.Fprintf(output, "Command failed. Open F3 or nod debug %.8s within %s. Exit the shell to continue.\n", attemptID, wait)
	}
}
