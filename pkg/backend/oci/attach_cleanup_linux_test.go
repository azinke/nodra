//go:build linux

package oci

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	localbackend "github.com/azinke/nodra/pkg/backend/local"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/liveattach"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestLegacySharedWorkspaceRequiresContainerCleanupAfterAttachment(t *testing.T) {
	for _, attached := range []bool{false, true} {
		t.Run(fmt.Sprint(attached), func(t *testing.T) {
			root, err := os.MkdirTemp(".", "attach-test-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(root)
			root, _ = filepath.Abs(root)
			runtimePath := filepath.Join(root, "runtime")
			script := fmt.Sprintf(`#!/bin/sh
case "$1" in
run) while [ ! -f %q ]; do /bin/sleep 0.01; done ;;
inspect) echo true ;;
exec) exit 0 ;;
rm) echo removal-failed >&2; exit 1 ;;
esac
`, filepath.Join(root, "release"))
			if err := os.WriteFile(runtimePath, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			server, err := liveattach.NewServer(filepath.Join(root, "ipc"))
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			host, err := localbackend.New(localbackend.Options{Workspace: root})
			if err != nil {
				t.Fatal(err)
			}
			backend, err := New(host, Options{Workspace: root, Runtime: runtimePath, Attach: server})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			identity := engine.JobIdentity{RunID: "run", JobID: "image", Attempt: 1}
			done := make(chan error, 1)
			go func() {
				_, err := backend.Execute(ctx, engine.JobInvocation{
					Identity: identity,
					Job:      workflow.Job{ID: "image", Action: workflow.Command{Image: "fixture", Path: "sh"}},
				}, engine.JobOutput{})
				done <- err
			}()
			for {
				attempts, err := liveattach.List(ctx, filepath.Join(root, "ipc"))
				if err != nil {
					t.Fatal(err)
				}
				if len(attempts) == 1 {
					break
				}
				if ctx.Err() != nil {
					t.Fatal("attempt not registered")
				}
				time.Sleep(5 * time.Millisecond)
			}
			if attached {
				if err := liveattach.AttachIdentity(ctx, filepath.Join(root, "ipc"), identity, "", nil, nil, nil); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(root, "release"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			err = <-done
			if attached && !errors.Is(err, engine.ErrWorkspaceBusy) {
				t.Fatalf("attached shell may survive cleanup: %v", err)
			}
			if !attached && err != nil {
				t.Fatalf("legacy execution without attachment changed: %v", err)
			}
		})
	}
}
