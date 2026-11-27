package oci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"

	"github.com/azinke/nodra/pkg/workflow"
)

func (backend *Backend) commandPlatform(command workflow.Command) string {
	if options := command.ImageOptions; options != nil && options.Platform != "" {
		return normalizeImagePlatform(options.Platform)
	}
	return backend.platform
}

// GitLab accepts architecture-only references such as arm64/v8. The local
// OCI backend runs POSIX images and uses linux when the OS is omitted.
func normalizeImagePlatform(platform string) string {
	parts := strings.Split(strings.ToLower(platform), "/")
	arch := 0
	if len(parts) > 1 {
		switch parts[0] {
		case "386", "i386", "x86", "amd64", "x86_64", "arm", "arm64", "aarch64", "armhf", "armel", "mips", "mips64", "mips64le", "mipsle", "ppc64", "ppc64le", "riscv64", "s390x", "loong64":
		default:
			arch = 1
		}
	}
	switch parts[arch] {
	case "i386", "x86":
		parts[arch] = "386"
	case "x86_64":
		parts[arch] = "amd64"
	case "aarch64":
		parts[arch] = "arm64"
	case "armhf":
		parts[arch] = "arm"
		if arch == len(parts)-1 {
			parts = append(parts, "v7")
		}
	case "armel":
		parts[arch] = "arm"
		if arch == len(parts)-1 {
			parts = append(parts, "v6")
		}
	}
	if arch == 0 {
		return "linux/" + strings.Join(parts, "/")
	}
	return strings.Join(parts, "/")
}

func validImagePlatform(platform string) bool {
	if len(platform) > 255 {
		return false
	}
	parts := strings.Split(normalizeImagePlatform(platform), "/")
	if len(parts) < 2 || len(parts) > 3 {
		return false
	}
	for _, part := range parts {
		if part == "" || strings.HasPrefix(part, "-") || strings.ContainsFunc(part, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-')
		}) {
			return false
		}
	}
	return true
}

func imageShellScript(args []string) (body string, strict, ok bool) {
	if len(args) == 3 && args[0] == "-e" && args[1] == "-c" {
		return args[2], true, true
	}
	if len(args) == 2 && args[0] == "-c" {
		return args[1], false, true
	}
	return "", false, false
}

func stdinShellCommand(body string, strict bool) string {
	// Parse the complete script before giving it an empty stdin. A read
	// inside the job cannot consume subsequent script lines.
	script := ": | eval '" + strings.ReplaceAll(body, "'", "'\"'\"'") + "'\n"
	if strict {
		script = "set -e\n" + script
	}
	return script
}

func imageScriptShell(command workflow.Command) string {
	if command.UseImageShell {
		return "sh"
	}
	return command.Path
}

// Bash invoked as sh may synthesize an unexported SHELL. Ignore that value.
const selectImageShell = `nodra_shell=${SHELL:-}
if [ -n "$nodra_shell" ] && [ -n "${BASH_VERSION:-}" ]; then
    case "$(declare -p SHELL 2>/dev/null)" in
        'declare -x SHELL='*) ;;
        *) nodra_shell= ;;
    esac
fi
case "$nodra_shell" in
    '') nodra_shell=$(command -v bash) || nodra_shell=sh ;;
    -*) printf '%s\n' 'Invalid container SHELL: expected a shell executable' >&2; exit 127 ;;
esac
`

func imageDefaultShellScript(script string) string {
	// Bootstrap via the same stdin and entrypoint as an explicit shell. A
	// quoted heredoc keeps the job script out of argv and out of the bootstrap
	// shell's parser.
	const prefix = "NODRA_JOB_SCRIPT"
	delimiter := prefix
	lines := make(map[string]bool)
	for line := range strings.SplitSeq(script, "\n") {
		if strings.HasPrefix(line, prefix) {
			lines[line] = true
		}
	}
	for i := 1; lines[delimiter]; i++ {
		delimiter = prefix + "_" + strconv.Itoa(i)
	}
	return selectImageShell + "exec \"$nodra_shell\" <<'" + delimiter + "'\n" + script + delimiter + "\n"
}

// pullImage tries configured policies without starting containers. A failure
// to start or run a container is therefore never mistaken for a pull failure.
func pullImage(ctx context.Context, runtimePath, image, platform string, checkPlatform bool, policies []string, environment []string, stderr io.Writer) error {
	return pullImageUsing(ctx, runtimePath, image, platform, checkPlatform, policies, environment, stderr, nil)
}

type imagePuller func(context.Context, []string, []string, io.Writer) error

func pullImageUsing(ctx context.Context, runtimePath, image, platform string, checkPlatform bool, policies []string, environment []string, stderr io.Writer, pull imagePuller) error {
	var failures []error
	for _, policy := range policies {
		present := imagePresent(ctx, runtimePath, image, platform, checkPlatform && policy != "always", environment)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if policy == "never" {
			if present {
				return nil
			}
			failures = append(failures, errors.New("image is not available locally (pull policy never)"))
			continue
		}
		if policy == "if-not-present" && present {
			return nil
		}
		args := []string{"pull"}
		if platform != "" {
			args = append(args, "--platform", platform)
		}
		args = append(args, image)
		var err error
		if pull != nil {
			err = pull(ctx, args, environment, stderr)
		} else {
			err = runImagePull(ctx, runtimePath, args, environment, stderr)
		}
		if err == nil {
			return nil
		} else {
			failures = append(failures, fmt.Errorf("pull policy %s: %w", policy, err))
			var cleanupError registryCleanupError
			var tempError registryTempError
			if errors.As(err, &cleanupError) || errors.As(err, &tempError) {
				return errors.Join(failures...)
			}
		}

		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return errors.Join(failures...)
}

func runImagePull(ctx context.Context, runtimePath string, args, environment []string, stderr io.Writer) error {
	command := exec.CommandContext(ctx, runtimePath, args...)
	configureRunCommand(command)
	command.Env, command.Stderr = environment, stderr
	return command.Run()
}

func imagePresent(ctx context.Context, runtimePath, image, platform string, checkPlatform bool, environment []string) bool {
	args := []string{"image", "inspect"}
	if platform != "" && checkPlatform {
		args = append(args, "--format", "{{json .}}")
	}
	command := exec.CommandContext(ctx, runtimePath, append(args, image)...)
	configureRunCommand(command)
	command.Env = environment
	if platform == "" || !checkPlatform {
		return command.Run() == nil
	}
	data, err := command.Output()
	if err != nil {
		return false
	}
	var info struct{ OS, Architecture, Variant string }
	if json.Unmarshal(data, &info) != nil || info.OS == "" || info.Architecture == "" {
		return false
	}
	host := info.OS + "/" + info.Architecture
	if info.Variant != "" {
		host += "/" + info.Variant
	}
	want := strings.Split(normalizeImagePlatform(platform), "/")
	have := strings.Split(normalizeImagePlatform(host), "/")
	if want[0] != have[0] || want[1] != have[1] {
		return false
	}
	if len(want) < 3 {
		return true
	}
	if len(have) >= 3 {
		return have[2] == want[2]
	}
	return want[1] == "arm64" && want[2] == "v8" || want[1] == "amd64" && want[2] == "v1"
}
