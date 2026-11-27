package oci

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestMappedDockerPullPreservesContextAndTLS(t *testing.T) {
	for _, mode := range []string{"current-context", "environment-context", "explicit-config", "default-tls", "explicit-cert-path", "host-override", "no-match"} {
		t.Run(mode, func(t *testing.T) {
			backend, root := registryTestBackend(t, "docker")
			native := filepath.Join(root, ".docker")
			if mode == "explicit-config" || mode == "no-match" {
				native = filepath.Join(root, "native-config")
			}
			environment := []string{"HOME=" + root}
			if mode == "explicit-config" || mode == "no-match" {
				environment = append(environment, "DOCKER_CONFIG="+native)
			}
			current, selected := "remote-daemon", "remote-daemon"
			switch mode {
			case "environment-context":
				selected = "environment-daemon"
				environment = append(environment, "DOCKER_CONTEXT="+selected)
			case "default-tls", "explicit-cert-path":
				current, selected = "", ""
				environment = append(environment, "DOCKER_HOST=tcp://remote.example:2376", "DOCKER_TLS_VERIFY=1")
				if mode == "explicit-cert-path" {
					environment = append(environment, "DOCKER_CERT_PATH="+filepath.Join(root, "certificates"))
				}
			case "host-override":
				selected = ""
				environment = append(environment, "DOCKER_HOST=tcp://override.example:2376", "DOCKER_TLS_VERIFY=1")
			}
			nativeConfig := `{"currentContext":"` + current + `","auths":{"native.registry":{"auth":"bmF0aXZlLXVzZXI6bmF0aXZlLXBhc3N3b3Jk"}},"credsStore":"native-helper","credHelpers":{"registry.example":"other-helper"}}`
			expectedFiles := make(map[string]string)
			if selected != "" {
				hash := sha256.Sum256([]byte(selected))
				id := hex.EncodeToString(hash[:])
				expectedFiles[filepath.Join("contexts", "meta", id, "meta.json")] = `{"Name":"` + selected + `","Endpoints":{"docker":{"Host":"tcp://selected.example:2376","SkipTLSVerify":false}}}`
				for _, filename := range []string{"ca.pem", "cert.pem", "key.pem"} {
					expectedFiles[filepath.Join("contexts", "tls", id, "docker", filename)] = "context-" + filename
				}
			}
			if mode == "default-tls" || mode == "host-override" {
				for _, filename := range []string{"ca.pem", "cert.pem", "key.pem"} {
					expectedFiles[filename] = "default-" + filename
				}
			}
			nativeFiles := make(map[string]string)
			for path, data := range expectedFiles {
				nativeFiles[path] = data
			}
			for _, filename := range []string{"ca.pem", "cert.pem", "key.pem"} {
				nativeFiles[filename] = "default-" + filename
			}
			nativeFiles["config.json"] = nativeConfig
			nativeFiles["auth.json"] = "native-registry-secret"
			nativeFiles[filepath.Join("contexts", "unrelated-secret")] = "unrelated-context-secret"
			for relative, data := range nativeFiles {
				target := filepath.Join(native, relative)
				if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(target, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			credential := testRegistryCredential(t)
			backend.registryCredentials = func(context.Context, string) (RegistryCredential, bool, error) {
				return credential, mode != "no-match", nil
			}
			image := "registry.example/image"
			if err := backend.pullWithCredentials(context.Background(), backend.runtime, image,
				[]string{"pull", image}, environment, nil); err != nil {
				t.Fatal(err)
			}
			calls := registryCalls(t, root)
			if len(calls) != 1 {
				t.Fatalf("runtime calls = %+v", calls)
			}
			call := calls[0]
			if mode == "no-match" {
				if call.AuthFile != filepath.Join(native, "config.json") || string(call.Config) != nativeConfig {
					t.Fatalf("native auth/config changed: %+v", call)
				}
			} else {
				var config map[string]json.RawMessage
				if err := json.Unmarshal(call.Config, &config); err != nil {
					t.Fatal(err)
				}
				var preserved string
				if raw := config["currentContext"]; raw != nil {
					if err := json.Unmarshal(raw, &preserved); err != nil {
						t.Fatal(err)
					}
				}
				if preserved != current {
					t.Fatalf("currentContext = %q, want %q", preserved, current)
				}
				for _, key := range []string{"credsStore", "credHelpers"} {
					if _, exists := config[key]; exists {
						t.Fatalf("native credential helper copied: %s", call.Config)
					}
				}
				if strings.Contains(string(call.Config), "native.registry") || strings.Contains(string(call.Config), "native-helper") {
					t.Fatalf("native credentials copied: %s", call.Config)
				}
				if !reflect.DeepEqual(call.ContextFiles, expectedFiles) {
					t.Fatalf("preserved context/TLS files = %#v, want %#v", call.ContextFiles, expectedFiles)
				}
				for path, permissions := range call.ContextModes {
					want := uint32(0700)
					if _, isFile := call.ContextFiles[path]; isFile {
						want = 0600
					}
					if permissions != want {
						t.Fatalf("%s permissions = %o, want %o", path, permissions, want)
					}
				}
				if _, err := os.Stat(filepath.Dir(call.AuthFile)); !os.IsNotExist(err) {
					t.Fatalf("private context/TLS files not removed: %v", err)
				}
				for _, name := range []string{"DOCKER_CONTEXT", "DOCKER_HOST", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH"} {
					if dockerEnvironmentValue(call.Environment, name) != dockerEnvironmentValue(environment, name) {
						t.Fatalf("%s endpoint setting changed", name)
					}
				}
			}
			combined := strings.Join(append(call.Args, call.Environment...), "\n")
			for _, secret := range []string{"registry-user", "registry-password", "context-key.pem", "native-registry-secret"} {
				if strings.Contains(combined, secret) {
					t.Fatalf("credential/TLS content leaked to argv/environment: %q", combined)
				}
			}
			for relative, expected := range nativeFiles {
				data, err := os.ReadFile(filepath.Join(native, relative))
				if err != nil || string(data) != expected {
					t.Fatalf("native file %s mutated: %q, %v", relative, data, err)
				}
			}
		})
	}
}

func TestMappedDockerContextErrorsArePrivateAndFailClosed(t *testing.T) {
	backend, root := registryTestBackend(t, "docker")
	native := filepath.Join(root, ".docker")
	if err := os.Mkdir(native, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(native, "config.json"), []byte(`{"currentContext":"registry-password"}`), 0600); err != nil {
		t.Fatal(err)
	}
	credential := testRegistryCredential(t)
	backend.registryCredentials = func(context.Context, string) (RegistryCredential, bool, error) {
		return credential, true, nil
	}
	err := backend.pullWithCredentials(context.Background(), backend.runtime, "registry.example/image",
		[]string{"pull", "registry.example/image"}, []string{"HOME=" + root}, nil)
	if err == nil || strings.Contains(err.Error(), "registry-password") {
		t.Fatalf("unsafe or missing context error: %v", err)
	}
	if calls := registryCalls(t, root); len(calls) != 0 {
		t.Fatalf("pull reached fallback daemon: %+v", calls)
	}
	entries, err := filepath.Glob(filepath.Join(root, ".nodra-registry-*"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("context failure left private credentials: %q, %v", entries, err)
	}
}
