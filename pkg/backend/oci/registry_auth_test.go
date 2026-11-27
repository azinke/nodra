package oci

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/workflow"
)

type registryRuntimeCall struct {
	Args         []string
	Environment  []string
	AuthFile     string
	Config       json.RawMessage
	Directory    uint32
	File         uint32
	ContextFiles map[string]string
	ContextModes map[string]uint32
}

// The fake runtime is a copy of this test binary.
func handleRegistryTestRuntime() (bool, int) {
	executable, err := os.Executable()
	if err != nil || !strings.HasPrefix(filepath.Base(executable), "nodra-auth-runtime") {
		return false, 0
	}
	root := os.Getenv("HOME")
	call := registryRuntimeCall{Args: os.Args[1:], Environment: os.Environ()}
	if directory := os.Getenv("DOCKER_CONFIG"); directory != "" {
		call.AuthFile = filepath.Join(directory, "config.json")
		call.ContextFiles = make(map[string]string)
		call.ContextModes = make(map[string]uint32)
		if err := filepath.WalkDir(directory, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			relative, err := filepath.Rel(directory, path)
			if err != nil {
				return err
			}
			if relative == "." || relative == "config.json" {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			call.ContextModes[relative] = uint32(info.Mode().Perm())
			if !entry.IsDir() {
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				call.ContextFiles[relative] = string(data)
			}
			return nil
		}); err != nil {
			return true, 94
		}
	}
	if filename := os.Getenv("REGISTRY_AUTH_FILE"); filename != "" {
		call.AuthFile = filename
	}
	if call.AuthFile != "" {
		call.Config, _ = os.ReadFile(call.AuthFile)
		if info, err := os.Stat(call.AuthFile); err == nil {
			call.File = uint32(info.Mode().Perm())
		}
		if info, err := os.Stat(filepath.Dir(call.AuthFile)); err == nil {
			call.Directory = uint32(info.Mode().Perm())
		}
	}
	trace, err := os.OpenFile(filepath.Join(root, "calls"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return true, 90
	}
	err = json.NewEncoder(trace).Encode(call)
	err = errors.Join(err, trace.Close())
	if err != nil {
		return true, 91
	}
	if len(call.Args) == 0 {
		return true, 92
	}
	switch call.Args[0] {
	case "image":
		if _, err := os.Stat(filepath.Join(root, "present")); err != nil {
			return true, 1
		}
		fmt.Println(`{"Os":"linux","Architecture":"amd64"}`)
	case "pull":
		if len(call.Config) > 0 {
			var config struct {
				Auths map[string]struct{ Auth string }
			}
			if json.Unmarshal(call.Config, &config) != nil {
				return true, 93
			}
			for _, value := range config.Auths {
				login, _ := base64.StdEncoding.DecodeString(value.Auth)
				username, password, _ := strings.Cut(string(login), ":")
				// Deliberately echo credentials in separate writes.
				for _, text := range []string{username, password, string(login), value.Auth} {
					for _, b := range []byte(text) {
						_, _ = os.Stderr.Write([]byte{b})
					}
					fmt.Fprintln(os.Stderr)
				}
				break
			}
		}
		if _, err := os.Stat(filepath.Join(root, "fail")); err == nil {
			return true, 2
		}
	case "inspect":
		fmt.Println(`[{"State":{"Status":"running"},"Config":{},"NetworkSettings":{}}]`)
	}
	return true, 0
}

func registryTestBackend(t *testing.T, kind string) (*Backend, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("test runtime uses executable symlinks")
	}
	root, err := os.MkdirTemp(".", "registry-auth-test-")
	if err != nil {
		t.Fatal(err)
	}
	root, err = filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	tempRoot, err := os.MkdirTemp(".", "registry-auth-temp-")
	if err != nil {
		t.Fatal(err)
	}
	tempRoot, err = filepath.Abs(tempRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(tempRoot); err != nil {
			t.Error(err)
		}
	})
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.Open(executable)
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(root, "nodra-auth-runtime")
	target, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		source.Close()
		t.Fatal(err)
	}
	_, copyErr := io.Copy(target, source)
	if err := errors.Join(copyErr, target.Close(), source.Close()); err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(root, "runtime-launcher")
	script := "#!/bin/sh\nGORACE=atexit_sleep_ms=0 " + shellCommand(workflow.Command{Path: destination}) + " \"$@\"\n"
	if err := os.WriteFile(launcher, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	requested := filepath.Join(root, kind)
	if err := os.Symlink(launcher, requested); err != nil {
		t.Fatal(err)
	}
	backend, err := New(&localBackend{}, Options{
		Workspace: root, Runtime: requested, RequireImage: true,
		RuntimeEnvironment: map[string]string{"HOME": root, "TMPDIR": tempRoot},
	})
	if err != nil {
		t.Fatal(err)
	}
	return backend, root
}

func registryCalls(t *testing.T, root string) []registryRuntimeCall {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "calls"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var calls []registryRuntimeCall
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		var call registryRuntimeCall
		if err := json.Unmarshal(scanner.Bytes(), &call); err != nil {
			t.Fatal(err)
		}
		calls = append(calls, call)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return calls
}

func testRegistryCredential(t *testing.T) RegistryCredential {
	t.Helper()
	username, err := secret.NewValue([]byte("registry-user"))
	if err != nil {
		t.Fatal(err)
	}
	password, err := secret.NewValue([]byte("registry-password"))
	if err != nil {
		t.Fatal(err)
	}
	return RegistryCredential{Username: username, Password: password}
}

func TestImageRegistryTarget(t *testing.T) {
	for _, test := range []struct{ kind, image, host, key string }{
		{"docker", "alpine:latest", "docker.io", "docker.io"},
		{"docker", "team/image", "docker.io", "docker.io"},
		{"podman", "alpine:latest", "", ""},
		{"podman", "team/image", "", ""},
		{"podman", "docker://team/image", "", ""},
		{"podman", "docker://registry.example:5443/team/image", "registry.example:5443", "registry.example:5443"},
		{"podman", "REGISTRY.EXAMPLE:5443/team/image", "registry.example:5443", "REGISTRY.EXAMPLE:5443"},
		{"podman", "localhost/team/image", "localhost", "localhost"},
		{"docker", "index.docker.io/library/image", "docker.io", "index.docker.io"},
		{"podman", "registry-1.docker.io/library/image", "docker.io", "registry-1.docker.io"},
		{"docker", "index.docker.io:443/image", "index.docker.io:443", "index.docker.io:443"},
		{"podman", "evil.registry.example/image", "evil.registry.example", "evil.registry.example"},
	} {
		if got := imageRegistryTarget(test.kind, test.image); got.host != test.host || got.key != test.key {
			t.Errorf("%s image %q: target=%+v, want host=%q key=%q", test.kind, test.image, got, test.host, test.key)
		}
	}
}

func TestPodmanShortNamePrefetchUsesNativeAuth(t *testing.T) {
	backend, root := registryTestBackend(t, "podman")
	backend.registryCredentials = func(context.Context, string) (RegistryCredential, bool, error) {
		t.Fatal("looked up a credential for a Podman short name")
		return RegistryCredential{}, false, nil
	}
	image := "team/image:latest"
	pulls, err := backend.Prefetch(t.Context(), workflow.Job{Action: workflow.Command{Image: image}}, nil)
	if err != nil || len(pulls) != 1 {
		t.Fatalf("prefetch short name = %+v, %v", pulls, err)
	}
	calls := registryCalls(t, root)
	if len(calls) != 1 || calls[0].AuthFile != "" || !slices.Equal(calls[0].Args, []string{"pull", "--", image}) {
		t.Fatalf("unexpected native pull: %+v", calls)
	}
}

func TestMappedLegacyPullsIsolateOperatorEnvironment(t *testing.T) {
	for _, kind := range []string{"docker", "podman"} {
		t.Run(kind, func(t *testing.T) {
			backend, root := registryTestBackend(t, kind)
			backend.requireImage = false
			credential := testRegistryCredential(t)
			backend.registryCredentials = func(_ context.Context, host string) (RegistryCredential, bool, error) {
				return credential, host == "registry.example", nil
			}
			job := workflow.Job{
				ID: "mapped", Action: workflow.Command{Image: "registry.example/image", Path: "true", Env: map[string]string{
					"DOCKER_HOST": "unix:///job-defined.sock", "CONTAINER_HOST": "unix:///job-defined.sock",
					"CONTAINERS_REGISTRIES_CONF": "/job-defined.conf", "LD_PRELOAD": "/job-defined.so",
				}},
				Services: []workflow.Service{{Image: "registry.example/service", Variables: map[string]string{"DOCKER_CONTEXT": "job-defined"}}},
			}
			pulls, err := backend.Prefetch(t.Context(), job, nil)
			if err != nil || len(pulls) != 2 {
				t.Fatalf("prefetch = %+v, %v", pulls, err)
			}
			result, err := backend.Execute(t.Context(), engine.JobInvocation{Job: job}, engine.JobOutput{})
			if err != nil || result.ExitCode != 0 || result.FailureKind != "" {
				t.Fatalf("execute = %+v, %v", result, err)
			}
			pulled, ran := 0, 0
			for _, call := range registryCalls(t, root) {
				if strings.Contains(strings.Join(call.Environment, "\n"), "job-defined") {
					t.Fatalf("workflow variable reached the host client for %q", call.Args)
				}
				if call.Args[0] == "pull" && call.AuthFile != "" {
					pulled++
				}
				if call.Args[0] == "run" && slices.Contains(call.Args, "DOCKER_HOST=unix:///job-defined.sock") {
					ran++
				}
			}
			if pulled != 4 || ran != 2 {
				t.Fatalf("authenticated pulls=%d, runs preserving job variables=%d", pulled, ran)
			}
		})
	}
}

func TestRegistryCredentialsPullScope(t *testing.T) {
	for _, kind := range []string{"docker", "podman"} {
		for _, mode := range []string{"explicit", "implicit", "default-image", "prefetch", "failure", "prefetch-failure", "service-failure", "hub"} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				backend, root := registryTestBackend(t, kind)
				credential := testRegistryCredential(t)
				host := "registry.example:5000"
				image := "REGISTRY.EXAMPLE:5000/team/image"
				if mode == "hub" {
					host, image = "docker.io", "registry-1.docker.io/library/alpine"
				}
				var hosts []string
				backend.registryCredentials = func(_ context.Context, requested string) (RegistryCredential, bool, error) {
					hosts = append(hosts, requested)
					return credential, requested == host, nil
				}
				action := workflow.Command{Image: image, Path: "true"}
				service := workflow.Service{Image: image}
				if mode == "explicit" || mode == "failure" {
					action.ImageOptions = &workflow.ImageOptions{PullPolicy: []string{"always"}}
					service.PullPolicy = []string{"always"}
				}
				if mode == "service-failure" {
					action.ImageOptions = &workflow.ImageOptions{PullPolicy: []string{"never"}}
					service.PullPolicy = []string{"always"}
					if err := os.WriteFile(filepath.Join(root, "present"), nil, 0600); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "default-image" {
					backend.defaultImage = image
					action.Image = ""
				}
				job := workflow.Job{ID: "auth", Action: action, Services: []workflow.Service{service}}
				failure := strings.Contains(mode, "failure")
				if failure {
					if err := os.WriteFile(filepath.Join(root, "fail"), nil, 0600); err != nil {
						t.Fatal(err)
					}
				}
				var stderr bytes.Buffer
				var records []engine.ContainerRuntime
				if strings.HasPrefix(mode, "prefetch") {
					pulled, err := backend.Prefetch(context.Background(), job, map[string]struct{}{})
					if mode == "prefetch" && (err != nil || len(pulled) != 1) ||
						mode == "prefetch-failure" && (err == nil || len(pulled) != 0) {
						t.Fatalf("prefetch = %v, %v", pulled, err)
					}
					if err != nil && strings.Contains(err.Error(), "registry-password") {
						t.Fatalf("credential leaked in prefetch error: %v", err)
					}
				} else {
					result, err := backend.Execute(context.Background(), engine.JobInvocation{
						Job: job,
						RecordContainerRuntime: func(record engine.ContainerRuntime) error {
							records = append(records, record)
							return nil
						},
					}, engine.JobOutput{Stderr: &stderr})
					if mode == "service-failure" {
						if err == nil || strings.Contains(err.Error(), "registry-password") {
							t.Fatalf("service pull failure = %v", err)
						}
					} else if err != nil || mode != "failure" && (result.ExitCode != 0 || result.FailureKind != "") ||
						mode == "failure" && result.FailureKind != workflow.FailureRunnerSystem {
						t.Fatalf("execute = %+v, %v", result, err)
					}
				}
				calls := registryCalls(t, root)
				pulls, runs := 0, 0
				for _, call := range calls {
					combined := strings.Join(append(slices.Clone(call.Args), call.Environment...), "\n")
					for _, value := range []string{"registry-user", "registry-password", base64.StdEncoding.EncodeToString([]byte("registry-user:registry-password"))} {
						if strings.Contains(combined, value) {
							t.Fatalf("credential leaked in argv/env: %q", combined)
						}
					}
					if call.Args[0] != "pull" {
						if call.AuthFile != "" {
							t.Fatalf("authentication leaked into %q", call.Args)
						}
						if call.Args[0] == "run" {
							runs++
							if !slices.Contains(call.Args, "--pull=never") {
								t.Fatalf("run can implicitly pull: %q", call.Args)
							}
						}
						continue
					}
					pulls++
					if call.Directory != 0700 || call.File != 0600 {
						t.Fatalf("auth permissions = %o/%o", call.Directory, call.File)
					}
					relative, err := filepath.Rel(backend.workspace, call.AuthFile)
					if err != nil || relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
						t.Fatalf("auth file exposed through workspace mount: %s", call.AuthFile)
					}
					if _, err := os.Stat(filepath.Dir(call.AuthFile)); !os.IsNotExist(err) {
						t.Fatalf("auth directory remains: %s, %v", call.AuthFile, err)
					}
					var config struct {
						Auths map[string]struct{ Auth string }
					}
					if err := json.Unmarshal(call.Config, &config); err != nil {
						t.Fatal(err)
					}
					want := base64.StdEncoding.EncodeToString([]byte("registry-user:registry-password"))
					if config.Auths[host].Auth != want {
						t.Fatalf("auth config = %s", call.Config)
					}
					if mode == "hub" && config.Auths["registry-1.docker.io"].Auth != want {
						t.Fatalf("missing explicit Docker Hub registry key: %s", call.Config)
					}
					if kind == "docker" && mode == "hub" && config.Auths["https://index.docker.io/v1/"].Auth != want {
						t.Fatalf("missing Docker Hub native key: %s", call.Config)
					}
					wantVariable := "DOCKER_CONFIG="
					if kind == "podman" {
						wantVariable = "REGISTRY_AUTH_FILE="
					}
					if !slices.ContainsFunc(call.Environment, func(value string) bool { return strings.HasPrefix(value, wantVariable) }) {
						t.Fatalf("missing pull auth environment: %q", call.Environment)
					}
				}
				wantPulls := 2
				if strings.HasPrefix(mode, "prefetch") || failure {
					wantPulls = 1
				}
				if pulls != wantPulls || len(hosts) != wantPulls || !strings.HasPrefix(mode, "prefetch") && !failure && runs != 2 {
					t.Fatalf("pulls=%d, runs=%d, provider hosts=%q", pulls, runs, hosts)
				}
				for _, requested := range hosts {
					if requested != host {
						t.Fatalf("provider host = %q", requested)
					}
				}
				for _, value := range []string{"registry-user", "registry-password", base64.StdEncoding.EncodeToString([]byte("registry-user:registry-password"))} {
					if strings.Contains(stderr.String(), value) {
						t.Fatalf("credential leaked in diagnostics: %q", stderr.String())
					}
				}
				for _, record := range records {
					if len(record.Environment) != 2 || record.Environment["HOME"] != root || record.Environment["TMPDIR"] != backend.runtimeEnv["TMPDIR"] {
						t.Fatalf("credential context recorded: %+v", record)
					}
				}
				entries, err := filepath.Glob(filepath.Join(root, ".nodra-registry-*"))
				if err != nil || len(entries) != 0 {
					t.Fatalf("auth directories remain = %q, %v", entries, err)
				}
			})
		}
	}
}

func TestRegistryCredentialsSkippedAndNativeFallback(t *testing.T) {
	for _, mode := range []string{"offline", "never", "cached", "implicit-cached", "no-match", "implicit-no-match", "prefetch-no-match"} {
		t.Run(mode, func(t *testing.T) {
			backend, root := registryTestBackend(t, "docker")
			credential := testRegistryCredential(t)
			resolutions := 0
			backend.registryCredentials = func(context.Context, string) (RegistryCredential, bool, error) {
				resolutions++
				return credential, false, nil
			}
			action := workflow.Command{Image: "registry.example/image", Path: "true"}
			service := workflow.Service{Image: action.Image}
			switch mode {
			case "offline":
				backend.offline = true
				action.ImageOptions = &workflow.ImageOptions{PullPolicy: []string{"always"}}
				service.PullPolicy = []string{"always"}
			case "never", "cached":
				policy := "never"
				if mode == "cached" {
					policy = "if-not-present"
				}
				action.ImageOptions = &workflow.ImageOptions{PullPolicy: []string{policy}}
				service.PullPolicy = []string{policy}
				fallthrough
			case "implicit-cached":
				if err := os.WriteFile(filepath.Join(root, "present"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			case "no-match":
				action.ImageOptions = &workflow.ImageOptions{PullPolicy: []string{"always"}}
				service.PullPolicy = []string{"always"}
			}
			job := workflow.Job{ID: "auth", Action: action, Services: []workflow.Service{service}}
			if mode == "prefetch-no-match" {
				if _, err := backend.Prefetch(context.Background(), job, map[string]struct{}{}); err != nil {
					t.Fatal(err)
				}
			} else if result, err := backend.Execute(context.Background(), engine.JobInvocation{Job: job}, engine.JobOutput{}); err != nil || result.FailureKind != "" {
				t.Fatalf("execute = %+v, %v", result, err)
			}
			wantResolutions := 0
			if mode == "no-match" || mode == "implicit-no-match" {
				wantResolutions = 2
			}
			if mode == "prefetch-no-match" {
				wantResolutions = 1
			}
			if resolutions != wantResolutions {
				t.Fatalf("provider called %d times, want %d", resolutions, wantResolutions)
			}
			pulls := 0
			for _, call := range registryCalls(t, root) {
				if call.AuthFile != "" {
					t.Fatalf("native authentication changed for %q", call.Args)
				}
				if call.Args[0] == "pull" {
					pulls++
				}
				if mode == "implicit-no-match" && call.Args[0] == "run" && slices.Contains(call.Args, "--pull=never") {
					t.Fatalf("native implicit policy changed: %q", call.Args)
				}
			}
			wantPulls := 0
			if mode == "no-match" {
				wantPulls = 2
			}
			if mode == "prefetch-no-match" {
				wantPulls = 1
			}
			if pulls != wantPulls {
				t.Fatalf("pulls=%d, want %d", pulls, wantPulls)
			}
			if mode == "offline" {
				if _, err := backend.Prefetch(context.Background(), job, nil); err == nil || resolutions != 0 {
					t.Fatalf("offline prefetch = %v, provider calls=%d", err, resolutions)
				}
			}
		})
	}
}

func TestRegistryProviderErrorsDoNotRevealCredentials(t *testing.T) {
	backend, _ := registryTestBackend(t, "docker")
	backend.registryCredentials = func(context.Context, string) (RegistryCredential, bool, error) {
		return RegistryCredential{}, false, errors.New("registry-password")
	}
	err := backend.pullWithCredentials(context.Background(), backend.runtime, "image", []string{"pull", "image"}, nil, nil)
	if err == nil || strings.Contains(err.Error(), "registry-password") {
		t.Fatalf("unsafe provider error: %v", err)
	}
}

func TestRegistryNeverMissingAndAuthPreparationErrors(t *testing.T) {
	backend, root := registryTestBackend(t, "docker")
	credential := testRegistryCredential(t)
	resolutions := 0
	backend.registryCredentials = func(context.Context, string) (RegistryCredential, bool, error) {
		resolutions++
		return credential, true, nil
	}
	_, err := backend.prepareImage(context.Background(), backend.runtime, "image", "", true, []string{"never"},
		environmentList(backend.jobClientEnvironment(nil)), nil)
	if err == nil || resolutions != 0 {
		t.Fatalf("never missing = %v, provider calls=%d", err, resolutions)
	}
	backend.runtimeEnv["TMPDIR"] = filepath.Join(root, "registry-password")
	err = backend.pullWithCredentials(context.Background(), backend.runtime, "image", []string{"pull", "image"}, nil, nil)
	if err == nil || strings.Contains(err.Error(), "registry-password") {
		t.Fatalf("unsafe auth writer error: %v", err)
	}
}

func TestRegistryPullFallbackUsesCachedImage(t *testing.T) {
	for _, failure := range []string{"pull", "provider"} {
		t.Run(failure, func(t *testing.T) {
			backend, root := registryTestBackend(t, "docker")
			for _, name := range []string{"present", "fail"} {
				if err := os.WriteFile(filepath.Join(root, name), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			credential := testRegistryCredential(t)
			resolutions := 0
			backend.registryCredentials = func(context.Context, string) (RegistryCredential, bool, error) {
				resolutions++
				if failure == "provider" {
					return RegistryCredential{}, false, errors.New("registry-password")
				}
				return credential, true, nil
			}
			var stderr bytes.Buffer
			managed, err := backend.prepareImage(context.Background(), backend.runtime, "image", "", true,
				[]string{"always", "if-not-present"}, environmentList(backend.jobClientEnvironment(nil)), &stderr)
			if err != nil || !managed || resolutions != 1 {
				t.Fatalf("fallback = %v, %v, provider calls=%d", managed, err, resolutions)
			}
			if strings.Contains(stderr.String(), "registry-password") {
				t.Fatalf("credential leaked: %s", &stderr)
			}
			for _, call := range registryCalls(t, root) {
				if call.AuthFile != "" {
					if _, err := os.Stat(filepath.Dir(call.AuthFile)); !os.IsNotExist(err) {
						t.Fatalf("failed pull auth remains: %v", err)
					}
				}
			}
		})
	}
}

func TestRegistryRedactorSplitWrites(t *testing.T) {
	var output bytes.Buffer
	writer := newRegistryRedactor(&output, []string{"long-secret", "secret"})
	for _, chunk := range []string{"before lo", "ng-", "secret se", "cret after"} {
		if _, err := writer.Write([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if output.String() != "before [REDACTED] [REDACTED] after" {
		t.Fatalf("redacted output = %q", output.String())
	}
}
