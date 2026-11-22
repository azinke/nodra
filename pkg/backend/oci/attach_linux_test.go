//go:build linux

package oci

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	localbackend "github.com/azinke/nodra/pkg/backend/local"
	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/liveattach"
	"github.com/azinke/nodra/pkg/secret"
	"github.com/azinke/nodra/pkg/secretfiles"
	"github.com/azinke/nodra/pkg/workflow"
)

func TestDockerAttachmentBoundsDisconnectedDescendantsToJob(t *testing.T) {
	if os.Getenv("NODRA_TEST_OCI_ATTACH") != "1" {
		t.Skip("set NODRA_TEST_OCI_ATTACH=1 for offline Docker validation")
	}
	runtimePath, err := exec.LookPath("docker")
	if err != nil {
		t.Fatal(err)
	}
	if err := exec.Command(runtimePath, "image", "inspect", "alpine:3.20").Run(); err != nil {
		t.Fatal("offline fixture alpine:3.20 is unavailable")
	}
	root, err := os.MkdirTemp(".", "attach-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	root, _ = filepath.Abs(root)
	server, err := liveattach.NewServer(filepath.Join(root, "ipc"))
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	host, err := localbackend.New(localbackend.Options{Workspace: root, Attach: server})
	if err != nil {
		t.Fatal(err)
	}
	backend, err := New(host, Options{Attach: server, Workspace: root, Runtime: runtimePath, Offline: true, RequireImage: true})
	if err != nil {
		t.Fatal(err)
	}
	token, _ := secret.NewValue([]byte("granted-docker-token"))
	fileToken, _ := secret.NewValue([]byte("approved-file-token"))
	files, err := secretfiles.New(map[string]secret.Value{"FILE_TOKEN": fileToken}, []string{"FILE_TOKEN"})
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	hostSecretPath := files.Paths()["FILE_TOKEN"]
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	identity := engine.JobIdentity{RunID: "attach-test", JobID: "image", Attempt: 1}
	done := make(chan error, 1)
	var logs bytes.Buffer
	go func() {
		result, err := backend.Execute(ctx, engine.JobInvocation{
			Identity: identity, Secrets: map[string]secret.Value{"TOKEN": token}, SecretFilePaths: files.Paths(),
			Job: workflow.Job{ID: "image", SecretFiles: []string{"FILE_TOKEN"}, Action: workflow.Command{
				Image: "alpine:3.20", Path: "sh",
				Args: []string{"-c", "while [ ! -f release ]; do sleep 0.01; done; printf completed > artifact"},
			}},
		}, engine.JobOutput{Stdout: &logs})
		if err == nil && result.ExitCode != 0 {
			err = errors.New("OCI job failed")
		}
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
			t.Fatal("OCI job not published")
		}
		time.Sleep(10 * time.Millisecond)
	}
	containerBytes, err := exec.Command(runtimePath, "ps", "--quiet", "--filter", "label=nod.run="+identity.RunID).Output()
	if err != nil {
		t.Fatal(err)
	}
	container := strings.TrimSpace(string(containerBytes))
	input, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer writer.Close()
	writer.Write([]byte(`printf 'CHECK:%s\n' "$TOKEN"; cat "$FILE_TOKEN"; printf '\n'
export PREVIOUS_SESSION=old
env -i sh -c 'trap "" HUP; exec sleep 50' & echo $! > cleared.pid
su nobody -s /bin/sh -c 'trap "" HUP; exec env -i sleep 50' & echo $! > nonroot.pid
touch ready; sleep 50
`))
	shellCtx, stopShell := context.WithCancel(ctx)
	shellDone := make(chan error, 1)
	var output bytes.Buffer
	go func() {
		shellDone <- liveattach.AttachIdentity(shellCtx, filepath.Join(root, "ipc"), identity, "", input, &output, nil)
	}()
	for {
		if _, err := os.Stat(filepath.Join(root, "ready")); err == nil {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("container shell did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stopShell()
	if err := <-shellDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("disconnect: %v", err)
	}
	if !strings.Contains(output.String(), "CHECK:granted-docker-token") || !strings.Contains(output.String(), "approved-file-token") {
		t.Fatalf("approved shell bindings: %q", output.String())
	}
	select {
	case err := <-done:
		t.Fatalf("disconnect ended healthy job: %v", err)
	default:
	}
	// Environment-cleared and non-root descendants may survive disconnect.
	// Neither requires /proc/environ access for the container lifetime boundary.
	processes, err := exec.CommandContext(ctx, runtimePath, "exec", container, "ps", "-o", "pid,user,args").Output()
	if err != nil || !strings.Contains(string(processes), "nobody") || !strings.Contains(string(processes), "sleep 50") {
		t.Fatalf("descendant fixtures did not survive disconnect: %v %s", err, processes)
	}
	var fresh bytes.Buffer
	if err := liveattach.AttachIdentity(ctx, filepath.Join(root, "ipc"), identity, "",
		strings.NewReader("printf 'FRESH:%s\\n' \"${PREVIOUS_SESSION-unset}\"; touch release; sleep 50\n"), &fresh, nil); err != nil {
		t.Fatalf("fresh attachment / ordinary completion: %v %q", err, fresh.String())
	}
	if !strings.Contains(fresh.String(), "FRESH:unset") || !strings.Contains(fresh.String(), "Job attempt finished") {
		t.Fatalf("fresh shell state / completion: %q", fresh.String())
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// Execute must finish container removal before the engine can capture an
	// artifact or remove the attempt's approved file-backed secret bindings.
	if err := exec.Command(runtimePath, "inspect", container).Run(); err == nil {
		t.Fatal("job container survived backend return")
	}
	artifact, err := os.ReadFile(filepath.Join(root, "artifact"))
	if err != nil || string(artifact) != "completed" {
		t.Fatalf("artifact after cleanup: %q %v", artifact, err)
	}
	if err := files.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(hostSecretPath); !os.IsNotExist(err) {
		t.Fatalf("attempt-owned file secret survived owner cleanup: %v", err)
	}
	attempts, err := liveattach.List(ctx, filepath.Join(root, "ipc"))
	if err != nil || len(attempts) != 0 {
		t.Fatalf("secret-bearing attachment capability survived job: %v %v", attempts, err)
	}
	if logs.Len() != 0 {
		t.Fatalf("attachment entered job logs: %q", logs.String())
	}
}
