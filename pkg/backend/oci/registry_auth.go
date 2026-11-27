package oci

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/azinke/nodra/pkg/secret"
)

// RegistryCredential is an operator-owned registry login, never a job binding.
type RegistryCredential struct {
	Username secret.Value
	Password secret.Value
}

// RegistryCredentialProvider looks up an exact canonical registry host.
type RegistryCredentialProvider func(context.Context, string) (RegistryCredential, bool, error)

type registryTarget struct {
	runtime string
	host    string
	key     string
}

func imageRegistryTarget(kind, image string) registryTarget {
	target := registryTarget{runtime: kind}
	if kind == "podman" {
		image = strings.TrimPrefix(image, "docker://")
	}
	first, _, slash := strings.Cut(image, "/")
	host := strings.ToLower(first)
	if !slash || !strings.ContainsAny(host, ".:") && host != "localhost" {
		if kind != "podman" {
			target.host, target.key = "docker.io", "docker.io"
		}
		// Podman resolves short names via aliases and search registries. Only
		// request a mapped credential when the image names its registry.
		return target
	}
	target.host, target.key = host, first
	switch host {
	case "index.docker.io", "registry-1.docker.io":
		target.host = "docker.io"
	}
	return target
}

func runtimeRegistryKind(path string) string {
	switch strings.TrimSuffix(strings.ToLower(filepath.Base(path)), ".exe") {
	case "docker":
		return "docker"
	case "podman", "podman-remote":
		return "podman"
	default:
		return ""
	}
}

func (backend *Backend) imageRegistryTarget(runtimePath, image string) registryTarget {
	kind := ""
	if resolved, err := filepath.EvalSymlinks(runtimePath); err == nil {
		kind = runtimeRegistryKind(resolved)
	}
	if kind == "" {
		kind = runtimeRegistryKind(runtimePath)
	}
	if kind == "" {
		// Execute uses the resolved executable, which can have a custom
		// basename even when the operator selected Docker or Podman.
		if requested, err := backend.runtimePath(); err == nil {
			kind = runtimeRegistryKind(requested)
		}
	}
	return imageRegistryTarget(kind, image)
}

// prepareImage preserves native implicit pulls when no mapping exists. With a
// provider, locally available implicit images are pinned to prevent a later run
// from pulling without the isolated credentials if the image disappears.
func (backend *Backend) prepareImage(ctx context.Context, runtimePath, image, platform string, checkPlatform bool, policies []string, environment []string, stderr io.Writer) (bool, error) {
	if backend.offline {
		return false, nil
	}
	if len(policies) == 0 {
		if backend.registryCredentials == nil {
			return false, nil
		}
		target := backend.imageRegistryTarget(runtimePath, image)
		if target.host == "" {
			return false, nil
		}
		if imagePresent(ctx, runtimePath, image, platform, checkPlatform, environment) {
			return true, nil
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		credential, found, err := backend.registryCredential(ctx, target)
		if err != nil || !found {
			return false, err
		}
		args := []string{"pull"}
		if platform != "" {
			args = append(args, "--platform", platform)
		}
		return true, backend.authenticatedPull(ctx, runtimePath, target, append(args, image), environment, stderr, credential)
	}
	pull := func(ctx context.Context, args, environment []string, stderr io.Writer) error {
		return backend.pullWithCredentials(ctx, runtimePath, image, args, environment, stderr)
	}
	return true, pullImageUsing(ctx, runtimePath, image, platform, checkPlatform, policies, environment, stderr, pull)
}

type registryAuthError struct{ error }
type registryCleanupError struct{ error }
type registryTempError struct{ error }

func (backend *Backend) registryCredential(ctx context.Context, target registryTarget) (RegistryCredential, bool, error) {
	if err := ctx.Err(); err != nil {
		return RegistryCredential{}, false, err
	}
	if backend.registryCredentials == nil || target.host == "" {
		return RegistryCredential{}, false, nil
	}
	credential, found, err := backend.registryCredentials(ctx, target.host)
	if err != nil {
		// A provider error may contain a revealed credential.
		return RegistryCredential{}, false, registryAuthError{errors.Join(
			fmt.Errorf("resolve OCI registry credentials for %q: check the configured username and password references", target.host), ctx.Err())}
	}
	return credential, found, nil
}

func (backend *Backend) pullWithCredentials(ctx context.Context, runtimePath, image string, args, environment []string, stderr io.Writer) error {
	if backend.registryCredentials == nil {
		return runImagePull(ctx, runtimePath, args, environment, stderr)
	}
	target := backend.imageRegistryTarget(runtimePath, image)
	credential, found, err := backend.registryCredential(ctx, target)
	if err != nil {
		return err
	}
	if !found {
		return runImagePull(ctx, runtimePath, args, environment, stderr)
	}
	return backend.authenticatedPull(ctx, runtimePath, target, args, environment, stderr, credential)
}

func (backend *Backend) authenticatedPull(ctx context.Context, runtimePath string, target registryTarget, args, environment []string, stderr io.Writer, credential RegistryCredential) (resultErr error) {
	if target.runtime == "" {
		return registryAuthError{errors.New("registry credentials require a Docker or Podman executable name")}
	}
	userBytes, passwordBytes := credential.Username.Reveal(), credential.Password.Reveal()
	defer clear(userBytes)
	defer clear(passwordBytes)
	username, password := string(userBytes), string(passwordBytes)
	if username == "" || strings.ContainsAny(username, ":\x00\r\n") || password == "" || strings.ContainsAny(password, "\x00\r\n") {
		return registryAuthError{fmt.Errorf("invalid OCI registry credentials for %q: username must not contain a colon and credentials must be nonempty and single-line", target.host)}
	}
	root, err := backend.registryTempRoot(ctx)
	if err != nil {
		return err
	}
	directory, err := os.MkdirTemp(root, ".nodra-registry-")
	if err != nil {
		return registryAuthError{errors.New("create private OCI registry authentication directory")}
	}
	defer func() {
		if err := os.RemoveAll(directory); err != nil {
			resultErr = registryCleanupError{errors.Join(resultErr, errors.New("remove private OCI registry authentication directory"))}
		}
	}()
	if err := os.Chmod(directory, 0700); err != nil {
		return registryAuthError{errors.New("secure OCI registry authentication directory")}
	}
	login := username + ":" + password
	auth := base64.StdEncoding.EncodeToString([]byte(login))
	config := struct {
		CurrentContext string `json:"currentContext,omitempty"`
		Auths          map[string]struct {
			Auth string `json:"auth"`
		} `json:"auths"`
	}{Auths: map[string]struct {
		Auth string `json:"auth"`
	}{target.host: {Auth: auth}, target.key: {Auth: auth}}}
	if target.runtime == "docker" {
		config.CurrentContext, err = preserveDockerContext(directory, environment)
		if err != nil {
			return registryAuthError{err}
		}
	}
	if target.runtime == "docker" && target.host == "docker.io" {
		// Docker's CLI still looks up its official registry by this legacy key.
		config.Auths["https://index.docker.io/v1/"] = config.Auths["docker.io"]
	}
	data, err := json.Marshal(config)
	if err != nil {
		return registryAuthError{errors.New("encode OCI registry authentication")}
	}
	filename := filepath.Join(directory, "config.json")
	if err := os.WriteFile(filename, data, 0600); err != nil {
		return registryAuthError{errors.New("write private OCI registry authentication file")}
	}
	pullEnvironment := append([]string(nil), environment...)
	variable, value := "DOCKER_CONFIG", directory
	if target.runtime == "podman" {
		variable, value = "REGISTRY_AUTH_FILE", filename
	}
	for index := 0; index < len(pullEnvironment); {
		name, _, _ := strings.Cut(pullEnvironment[index], "=")
		if strings.EqualFold(name, variable) {
			pullEnvironment = append(pullEnvironment[:index], pullEnvironment[index+1:]...)
		} else {
			index++
		}
	}
	pullEnvironment = append(pullEnvironment, variable+"="+value)
	if stderr == nil {
		stderr = io.Discard
	}
	patterns := []string{username, password, login, auth}
	for _, text := range []string{username, password} {
		encoded, _ := json.Marshal(text)
		patterns = append(patterns, string(encoded[1:len(encoded)-1]))
	}
	redactor := newRegistryRedactor(stderr, patterns)
	defer func() {
		if err := redactor.Close(); err != nil {
			resultErr = registryAuthError{errors.Join(resultErr, errors.New("write redacted OCI pull diagnostics"))}
		}
	}()
	return runImagePull(ctx, runtimePath, args, pullEnvironment, redactor)
}

// Keep enough trailing bytes to mask secrets split across subprocess writes.
type registryRedactor struct {
	output   io.Writer
	patterns []string
	pending  string
	longest  int
}

func newRegistryRedactor(output io.Writer, patterns []string) *registryRedactor {
	sort.Slice(patterns, func(i, j int) bool { return len(patterns[i]) > len(patterns[j]) })
	result := &registryRedactor{output: output}
	for _, pattern := range patterns {
		if pattern != "" {
			result.patterns = append(result.patterns, pattern)
			result.longest = max(result.longest, len(pattern))
		}
	}
	return result
}

func (writer *registryRedactor) Write(data []byte) (int, error) {
	writer.pending += string(data)
	if err := writer.flush(false); err != nil {
		return 0, errors.New("write redacted OCI pull diagnostics")
	}
	return len(data), nil
}

func (writer *registryRedactor) Close() error { return writer.flush(true) }

func (writer *registryRedactor) flush(final bool) error {
	var output strings.Builder
	for len(writer.pending) > 0 && (final || len(writer.pending) >= writer.longest) {
		matched := false
		for _, pattern := range writer.patterns {
			if strings.HasPrefix(writer.pending, pattern) {
				output.WriteString("[REDACTED]")
				writer.pending = writer.pending[len(pattern):]
				matched = true
				break
			}
		}
		if !matched {
			output.WriteByte(writer.pending[0])
			writer.pending = writer.pending[1:]
		}
	}
	if output.Len() == 0 {
		return nil
	}
	_, err := io.WriteString(writer.output, output.String())
	return err
}
