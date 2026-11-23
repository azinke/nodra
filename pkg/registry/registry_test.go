package registry

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestRegistryEndpointAndVolumeArguments(t *testing.T) {
	runtime, err := filepath.Abs("oci")
	if err != nil {
		t.Fatal(err)
	}
	options, err := checkedOptions(Options{Runtime: runtime, Listen: "localhost:5001", Volume: "example-images", Offline: true})
	if err != nil || options.Listen != "127.0.0.1:5001" {
		t.Fatalf("options = %+v, %v", options, err)
	}
	want := []string{"run", "--rm", "--init", "--name", "registry", "--publish", "127.0.0.1:5001:5000",
		"--mount", "type=volume,source=example-images,target=/var/lib/registry", "--pull=never", DefaultImage}
	if args := containerArguments(options, "registry"); !reflect.DeepEqual(args, want) {
		t.Fatalf("registry container args = %q, want %q", args, want)
	}
	for _, address := range []string{"0.0.0.0:5000", "example.test:5000", "127.0.0.1:0", "localhost:65536", "http://localhost:5000"} {
		if _, err := checkedOptions(Options{Runtime: runtime, Listen: address}); !errors.Is(err, ErrInvalidOptions) {
			t.Errorf("server address %q = %v", address, err)
		}
	}
}

func TestRegistryServePublishesReadyAddressAndCleansUp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake OCI runtime uses a POSIX shell")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("loopback listener unavailable: %v", err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/" {
			t.Errorf("probe path = %s", r.URL.Path)
		}
		w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
		_, _ = w.Write([]byte("{}"))
	})}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()

	dir := t.TempDir()
	executable := filepath.Join(dir, "runtime")
	trace := filepath.Join(dir, "trace")
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
case "$1" in
  run) exec /bin/sleep 20 ;;
  inspect) printf 'true\n' ;;
esac
`, trace)
	if err := os.WriteFile(executable, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var address string
	if err := Serve(ctx, Options{
		Runtime: executable, Listen: listener.Addr().String(), Ready: func(endpoint string) {
			address = endpoint
			cancel()
		},
	}); err != nil {
		t.Fatal(err)
	}
	output, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	calls := strings.Split(strings.TrimSpace(string(output)), "\n")
	if address != listener.Addr().String() || len(calls) != 3 || !strings.Contains(calls[0], "--publish "+address+":5000") ||
		!strings.HasPrefix(calls[1], "inspect ") || !strings.HasPrefix(calls[2], "rm --force nodra-registry-") {
		t.Fatalf("registry address = %q, calls = %q", address, calls)
	}
}

func TestRegistryImageReferenceValidatesRepository(t *testing.T) {
	ref, err := ImageReference("Registry:005000", "group/project-images")
	if err != nil || ref != "registry:5000/group/project-images" {
		t.Fatalf("image reference = %q, %v", ref, err)
	}
	for _, repo := range []string{"", "Group/project", "local/../project", "project:tag", "project@digest", "group//repo"} {
		if _, err := ImageReference("[::1]:5000", repo); !errors.Is(err, ErrInvalidOptions) {
			t.Errorf("repository %q = %v", repo, err)
		}
	}
}
