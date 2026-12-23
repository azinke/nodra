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

// The runtime exits with a status from runtimeFailureExitCode to
// commandNotFoundExitCode when it cannot create or start a container. Container
// commands can also exit with them.
const (
	runtimeFailureExitCode  = 125
	commandNotFoundExitCode = 127
)

const failureMarker = "/nodra-failed-command"
const failureScript = "/nodra-job-script"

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
	script  string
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
	return &failureShell{path: marker, input: input, release: release, shell: shell, wait: wait}, nil
}

func (debug *failureShell) stageScript(script string, keepAttached bool) error {
	file := filepath.Join(filepath.Dir(debug.path), "script")
	if err := os.WriteFile(file, []byte(script), 0600); err != nil {
		return err
	}
	if err := os.Chmod(file, 0o444); err != nil {
		return err
	}
	debug.script = file
	// Leave the host pipe open for the release signal. The small wrapper is
	// sent through the image entrypoint's stdin; the child shell receives
	// the full script through the read-only mount.
	_, err := debug.release.WriteString(failureStdinWrapper(keepAttached))
	return err
}

func failureStdinWrapper(keepAttached bool) string {
	// Parse the whole wrapper before executing its read, so it can only
	// consume the release signal and never a line of the wrapper itself.
	wrapper := "{\n" + failureWrapperText(keepAttached) + "}\n"
	wrapper = strings.Replace(wrapper, `"$@"`, `"$0"`, 1)
	return strings.Replace(wrapper, "/dev/null", failureScript, 1)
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

// runtimeFailed reports whether exitCode comes from the runtime rather than the
// job command. The wrapper records every failed command before it exits, so a
// missing record means the command did not run. Without a wrapper the two
// cannot be told apart.
func (debug *failureShell) runtimeFailed(exitCode int) bool {
	if debug == nil || exitCode < runtimeFailureExitCode || exitCode > commandNotFoundExitCode {
		return false
	}
	_, finished := debug.status()
	return !finished
}

func (debug *failureShell) close() error {
	_ = debug.input.Close()
	_ = debug.release.Close()
	return os.RemoveAll(filepath.Dir(debug.path))
}

func (debug *failureShell) arguments(args []string, jobArgs []string, image string, relabel, keepAttached bool) []string {
	args = debug.mounts(args, relabel)
	args = append(args, "--entrypoint", debug.shell, image, "-c", failureWrapperText(keepAttached), "nodra-shell-wrapper")
	return append(args, jobArgs...)
}

func (debug *failureShell) mounts(args []string, relabel bool) []string {
	mount := []string{"--mount", "type=bind,source=" + debug.path + ",target=" + failureMarker}
	if relabel && !strings.Contains(debug.path, ":") {
		mount = []string{"--volume", debug.path + ":" + failureMarker + ":z"}
	}
	args = append(args, "--interactive")
	args = append(args, mount...)
	if debug.script != "" {
		if relabel && !strings.Contains(debug.script, ":") {
			args = append(args, "--volume", debug.script+":"+failureScript+":ro,z")
		} else {
			args = append(args, "--mount", "type=bind,source="+debug.script+",target="+failureScript+",readonly")
		}
	}
	return args
}

func failureWrapperText(keepAttached bool) string {
	if keepAttached {
		return retentionWrapper
	}
	return failureWrapper
}

func failureShellNotice(output io.Writer, attemptID string, wait time.Duration) {
	if output != nil {
		_, _ = fmt.Fprintf(output, "Command failed. Open F3 or nod debug %.8s within %s. Exit the shell to continue.\n", attemptID, wait)
	}
}
