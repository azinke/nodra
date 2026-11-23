package oci

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const failureMarker = "/nodra-failed-command"

const failureWrapper = `
"$@" </dev/null
nodra_exit_code=$?
if [ "$nodra_exit_code" -ne 0 ] && printf '%s\n' "$nodra_exit_code" > /nodra-failed-command; then
    IFS= read -r unused
fi
exit "$nodra_exit_code"
`

const retentionWrapper = `
nodra_exit_code=0
(exec "$@") </dev/null || nodra_exit_code=$?
if printf '%s\n' "$nodra_exit_code" > /nodra-failed-command; then
    IFS= read -r unused
fi
exit "$nodra_exit_code"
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
	if debug.wait <= 0 {
		return false
	}
	status, finished := debug.status()
	return finished && status != 0
}

func (debug *failureShell) status() (int, bool) {
	info, err := os.Lstat(debug.path)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 2 || info.Size() > 4 {
		return 0, false
	}
	file, err := os.Open(debug.path)
	if err != nil {
		return 0, false
	}
	defer file.Close()
	var data [5]byte
	n, err := io.ReadFull(file, data[:])
	if err != io.ErrUnexpectedEOF || n < 2 || data[n-1] != '\n' {
		return 0, false
	}
	status, err := strconv.Atoi(string(data[:n-1]))
	return status, err == nil && status >= 0 && status <= 255
}

func (debug *failureShell) close() error {
	_ = debug.input.Close()
	_ = debug.release.Close()
	return os.RemoveAll(filepath.Dir(debug.path))
}

func (debug *failureShell) arguments(args []string, jobArgs []string, image string, relabel, keepAttached bool) []string {
	mount := []string{"--mount", "type=bind,source=" + debug.path + ",target=" + failureMarker}
	if relabel && !strings.Contains(debug.path, ":") {
		mount = []string{"--volume", debug.path + ":" + failureMarker + ":z"}
	}
	args = append(args, "--interactive")
	args = append(args, mount...)
	wrapper := failureWrapper
	if keepAttached {
		wrapper = retentionWrapper
	}
	args = append(args, "--entrypoint", debug.shell, image, "-c", wrapper, "nodra-shell-wrapper")
	return append(args, jobArgs...)
}

func failureShellNotice(output io.Writer, attemptID string, wait time.Duration) {
	if output != nil {
		_, _ = fmt.Fprintf(output, "Command failed. Open F3 or nod debug %.8s within %s. Exit the shell to continue.\n", attemptID, wait)
	}
}
