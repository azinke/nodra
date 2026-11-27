package oci

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestRegistryTemporaryRootRejectsExposedLocations(t *testing.T) {
	for _, mode := range []string{"workspace", "isolated-workspace", "bind-mount", "symlink-temp", "symlink-mount", "filesystem-root", "relative", "writable", "no-safe-fallback"} {
		t.Run(mode, func(t *testing.T) {
			backend, workspace := registryTestBackend(t, "docker")
			operatorTemp := backend.runtimeEnv["TMPDIR"]
			ctx := context.Background()
			switch mode {
			case "workspace", "no-safe-fallback":
				backend.runtimeEnv["TMPDIR"] = workspace
				backend.runtimeEnv["XDG_RUNTIME_DIR"] = operatorTemp
			case "isolated-workspace":
				ctx = context.WithValue(ctx, registryWorkspaceKey{}, operatorTemp)
			case "bind-mount":
				backend.mounts = []Mount{{Source: operatorTemp, Target: "/cache"}}
			case "symlink-temp":
				link := filepath.Join(operatorTemp, "workspace-link")
				if err := os.Symlink(workspace, link); err != nil {
					t.Fatal(err)
				}
				backend.runtimeEnv["TMPDIR"] = link
			case "symlink-mount":
				link := filepath.Join(workspace, "temp-link")
				if err := os.Symlink(operatorTemp, link); err != nil {
					t.Fatal(err)
				}
				backend.mounts = []Mount{{Source: link, Target: "/cache"}}
			case "filesystem-root":
				backend.mounts = []Mount{{Source: "/", Target: "/host"}}
			case "relative":
				backend.runtimeEnv["TMPDIR"] = "."
			case "writable":
				if err := os.Chmod(operatorTemp, 0777); err != nil {
					t.Fatal(err)
				}
			}
			credential := testRegistryCredential(t)
			backend.registryCredentials = func(context.Context, string) (RegistryCredential, bool, error) {
				return credential, true, nil
			}
			err := backend.pullWithCredentials(ctx, backend.runtime, "registry.example/image",
				[]string{"pull", "registry.example/image"}, environmentList(backend.runtimeEnv), nil)
			if err == nil || !strings.Contains(err.Error(), "outside all workspaces and bind-mount sources") {
				t.Fatalf("unsafe temporary root accepted: %v", err)
			}
			if calls := registryCalls(t, workspace); len(calls) != 0 {
				t.Fatalf("unsafe authentication reached runtime: %+v", calls)
			}
			for _, root := range []string{operatorTemp, workspace} {
				entries, err := filepath.Glob(filepath.Join(root, ".nodra-registry-*"))
				if err != nil || len(entries) != 0 {
					t.Fatalf("unsafe credential directories = %q, %v", entries, err)
				}
			}
		})
	}
}

func TestRegistryTemporaryRootSelection(t *testing.T) {
	for _, mode := range []string{"operator-tmpdir", "operator-xdg", "system-temp", "system-temp-mounted", "system-temp-workspace", "safe-symlink"} {
		t.Run(mode, func(t *testing.T) {
			backend, workspace := registryTestBackend(t, "docker")
			operatorTemp := backend.runtimeEnv["TMPDIR"]
			switch mode {
			case "operator-xdg":
				delete(backend.runtimeEnv, "TMPDIR")
				backend.runtimeEnv["XDG_RUNTIME_DIR"] = operatorTemp
			case "system-temp", "system-temp-mounted", "system-temp-workspace":
				delete(backend.runtimeEnv, "TMPDIR")
				t.Setenv("TMPDIR", operatorTemp)
				if mode == "system-temp-mounted" {
					backend.mounts = []Mount{{Source: operatorTemp, Target: "/tmp"}}
				}
				if mode == "system-temp-workspace" {
					t.Setenv("TMPDIR", workspace)
				}
			case "safe-symlink":
				link := filepath.Join(workspace, "safe-temp-link")
				if err := os.Symlink(operatorTemp, link); err != nil {
					t.Fatal(err)
				}
				backend.runtimeEnv["TMPDIR"] = link
			}
			root, err := backend.registryTempRoot(context.Background())
			if mode == "system-temp-mounted" || mode == "system-temp-workspace" {
				if err == nil {
					t.Fatalf("unsafe system temporary root accepted: %s", root)
				}
				return
			}
			if err != nil || root != operatorTemp {
				t.Fatalf("temporary root = %q, %v, want %q", root, err, operatorTemp)
			}
		})
	}
}

func TestRegistryAuthOutsideInvocationAndConfiguredMounts(t *testing.T) {
	for _, kind := range []string{"docker", "podman"} {
		t.Run(kind, func(t *testing.T) {
			backend, workspace := registryTestBackend(t, kind)
			isolated := filepath.Join(workspace, "isolated")
			bind := filepath.Join(workspace, "cache")
			for _, directory := range []string{isolated, bind} {
				if err := os.Mkdir(directory, 0700); err != nil {
					t.Fatal(err)
				}
			}
			backend.mounts = []Mount{{Source: bind, Target: "/cache"}}
			credential := testRegistryCredential(t)
			backend.registryCredentials = func(context.Context, string) (RegistryCredential, bool, error) {
				return credential, true, nil
			}
			job := workflow.Job{ID: "auth", Action: workflow.Command{Path: "true", Image: "registry.example/image"},
				Services: []workflow.Service{{Image: "registry.example/service"}}}
			result, err := backend.Execute(context.Background(), engine.JobInvocation{Job: job, Workspace: isolated}, engine.JobOutput{})
			if err != nil || result.FailureKind != "" {
				t.Fatalf("execute = %+v, %v", result, err)
			}
			pulls := 0
			for _, call := range registryCalls(t, workspace) {
				if call.Args[0] != "pull" {
					continue
				}
				pulls++
				for _, exposed := range []string{workspace, isolated, bind} {
					relative, err := filepath.Rel(exposed, call.AuthFile)
					if err != nil || relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
						t.Fatalf("auth path %s exposed through %s", call.AuthFile, exposed)
					}
				}
				if _, err := os.Stat(filepath.Dir(call.AuthFile)); !os.IsNotExist(err) {
					t.Fatalf("authentication files not removed: %v", err)
				}
			}
			if pulls != 2 {
				t.Fatalf("authenticated job/service pulls = %d", pulls)
			}
		})
	}
}

func TestRegistryFutureWorkspaceExclusions(t *testing.T) {
	for _, mode := range []string{"missing-workspace", "missing-mount", "missing-declared-root", "symlink-ancestor", "dangling-symlink"} {
		t.Run(mode, func(t *testing.T) {
			backend, workspace := registryTestBackend(t, "docker")
			operatorTemp := backend.runtimeEnv["TMPDIR"]
			future := filepath.Join(workspace, "future", "jobs")
			source, expected := future, future
			switch mode {
			case "missing-workspace":
				backend.workspace = future
			case "missing-mount":
				backend.mounts = []Mount{{Source: future, Target: "/cache"}}
			case "missing-declared-root":
				backend.registryWorkspaceRoots = []string{future}
			case "symlink-ancestor":
				link := filepath.Join(workspace, "temp-link")
				if err := os.Symlink(operatorTemp, link); err != nil {
					t.Fatal(err)
				}
				source = filepath.Join(link, "future", "jobs")
				expected = filepath.Join(operatorTemp, "future", "jobs")
				backend.registryWorkspaceRoots = []string{source}
			case "dangling-symlink":
				link := filepath.Join(workspace, "future-link")
				expected = filepath.Join(operatorTemp, "future", "jobs")
				if err := os.Symlink(expected, link); err != nil {
					t.Fatal(err)
				}
				source = filepath.Join(link, "children")
				expected = filepath.Join(expected, "children")
				backend.registryWorkspaceRoots = []string{source}
			}
			resolved, err := resolveRegistryExclusion(source)
			if err != nil || resolved != expected {
				t.Fatalf("future exclusion = %q, %v, want %q", resolved, err, expected)
			}
			root, err := backend.registryTempRoot(context.Background())
			if err != nil || root != operatorTemp {
				t.Fatalf("missing workspace/mount rejected safe temp: %q, %v", root, err)
			}
		})
	}
}

func TestPrefetchRejectsDeclaredWorkspaceRootBeforeAuthFiles(t *testing.T) {
	for _, mode := range []string{"declared-root", "symlink-root", "symlink-temp"} {
		t.Run(mode, func(t *testing.T) {
			original, workspace := registryTestBackend(t, "docker")
			operatorTemp := original.runtimeEnv["TMPDIR"]
			exclusion := operatorTemp
			if mode != "declared-root" {
				link := filepath.Join(workspace, "isolated-root-link")
				if err := os.Symlink(operatorTemp, link); err != nil {
					t.Fatal(err)
				}
				if mode == "symlink-root" {
					exclusion = link
				} else {
					original.runtimeEnv["TMPDIR"] = link
				}
			}
			resolutions := 0
			credential := testRegistryCredential(t)
			roots := []string{exclusion}
			backend, err := New(&localBackend{}, Options{
				Workspace: workspace, Runtime: original.runtime, RequireImage: true,
				RuntimeEnvironment: original.runtimeEnv, RegistryWorkspaceRoots: roots,
				RegistryCredentials: func(context.Context, string) (RegistryCredential, bool, error) {
					resolutions++
					return credential, true, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			// Changing the caller's slice must not remove the backend exclusion.
			roots[0] = workspace
			job := workflow.Job{Action: workflow.Command{Image: "registry.example/image"}}
			pulled, err := backend.Prefetch(context.Background(), job, nil)
			if err == nil || !strings.Contains(err.Error(), "outside all workspaces and bind-mount sources") || len(pulled) != 0 || resolutions != 1 {
				t.Fatalf("unsafe prefetch = %v, %v, credential resolutions=%d", pulled, err, resolutions)
			}
			if calls := registryCalls(t, workspace); len(calls) != 0 {
				t.Fatalf("unsafe prefetch started runtime: %+v", calls)
			}
			entries, err := filepath.Glob(filepath.Join(operatorTemp, ".nodra-registry-*"))
			if err != nil || len(entries) != 0 {
				t.Fatalf("unsafe prefetch created authentication files: %q, %v", entries, err)
			}
		})
	}
}

func TestUnmappedPrefetchPreservesNativePullWithUnsafeTemp(t *testing.T) {
	backend, workspace := registryTestBackend(t, "docker")
	backend.runtimeEnv["TMPDIR"] = workspace
	backend.registryWorkspaceRoots = []string{workspace}
	resolutions := 0
	backend.registryCredentials = func(_ context.Context, host string) (RegistryCredential, bool, error) {
		resolutions++
		return RegistryCredential{}, host == "different.registry.example", nil
	}
	image := "unmapped.registry.example/image"
	job := workflow.Job{Action: workflow.Command{Image: image}}
	pulled, err := backend.Prefetch(context.Background(), job, nil)
	if err != nil || len(pulled) != 1 || resolutions != 1 {
		t.Fatalf("native prefetch = %v, %v, provider calls=%d", pulled, err, resolutions)
	}
	calls := registryCalls(t, workspace)
	if len(calls) != 1 || calls[0].AuthFile != "" || strings.Join(calls[0].Args, " ") != "pull -- "+image {
		t.Fatalf("native pull changed: %+v", calls)
	}
	if dockerEnvironmentValue(calls[0].Environment, "TMPDIR") != workspace {
		t.Fatalf("native client environment changed: %q", calls[0].Environment)
	}
	entries, err := filepath.Glob(filepath.Join(workspace, ".nodra-registry-*"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("native prefetch created auth files: %q, %v", entries, err)
	}
}
