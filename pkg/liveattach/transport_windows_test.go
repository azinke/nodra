//go:build windows

package liveattach

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/azinke/nodra/pkg/engine"
	"golang.org/x/sys/windows"
)

func TestWindowsAttachDiscoveryAndStreaming(t *testing.T) {
	root := filepath.Join(t.TempDir(), "attach")
	server, err := NewServer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	identity := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
	retire, err := server.Register(context.Background(), identity, "local",
		func(_ context.Context, _ string, stdin io.Reader, stdout, _ io.Writer) error {
			_, err := io.Copy(stdout, stdin)
			return err
		})
	if err != nil {
		t.Fatal(err)
	}
	defer retire()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	attempts, err := List(ctx, root)
	if err != nil || len(attempts) != 1 || attempts[0].AttemptID != identity.AttemptID() {
		t.Fatalf("discovery: %v, %v", attempts, err)
	}
	var output bytes.Buffer
	if err := AttachIdentity(ctx, root, identity, "", strings.NewReader("hello\n"), &output, nil); err != nil {
		t.Fatal(err)
	}
	if output.String() != "hello\n" {
		t.Fatalf("output %q", output.String())
	}
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(root)
	if err != nil || len(files) != 0 {
		t.Fatalf("endpoint was not removed: %v, %v", files, err)
	}
}

func TestWindowsAttachDetectsDisconnectWithBackpressuredInput(t *testing.T) {
	root := filepath.Join(t.TempDir(), "attach")
	server, err := NewServer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	identity := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
	cleaned := make(chan struct{})
	retire, err := server.Register(context.Background(), identity, "local",
		func(ctx context.Context, _ string, _ io.Reader, _, _ io.Writer) error {
			<-ctx.Done()
			close(cleaned)
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	defer retire()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dial(ctx, server.path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	shell, err := defaultLocalShell()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(conn, request{Operation: "attach", AttemptID: identity.AttemptID(), Shell: shell}); err != nil {
		t.Fatal(err)
	}
	var reply response
	if err := readJSON(conn, &reply); err != nil || reply.Error != "" {
		t.Fatalf("handshake: %v, %v", reply, err)
	}
	data := bytes.Repeat([]byte{'x'}, maxFrame)
	for i := 0; ; i++ {
		err := writeFrame(conn, 0, data)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			break
		}
		if err != nil || i == 31 {
			t.Fatalf("expected deadline after filling the stdin queue, after %d frames: %v", i, err)
		}
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cleaned:
	case <-ctx.Done():
		t.Fatal("backpressured stdin prevented disconnect cleanup")
	}
	attempts, err := List(ctx, root)
	if err != nil || len(attempts) != 1 {
		t.Fatalf("disconnect retired the foreground job: %v, %v", attempts, err)
	}
}

func TestWindowsAttachRejectsUnprotectedMarker(t *testing.T) {
	root := filepath.Join(t.TempDir(), "attach")
	if err := prepareEndpointDirectory(root); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, "000000000000000000000000.pipe")
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := List(context.Background(), root); err == nil {
		t.Fatal("discovery accepted a marker without the protected DACL")
	}
}

func TestWindowsAttachReclaimsMarkerOnProcessExit(t *testing.T) {
	const rootVariable = "NODRA_WINDOWS_ATTACH_CRASH_ROOT"
	if root := os.Getenv(rootVariable); root != "" {
		server, err := NewServer(root)
		if err != nil {
			t.Fatal(err)
		}
		if err := checkPrivate(server.path, false); err != nil {
			t.Fatal(err)
		}
		os.Exit(9) // Bypass Server.Close.
	}
	root := filepath.Join(t.TempDir(), "attach")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWindowsAttachReclaimsMarkerOnProcessExit$")
	cmd.Env = append(os.Environ(), rootVariable+"="+root)
	output, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 9 {
		t.Fatalf("unclean server exit: %v, %s", err, output)
	}
	files, err := os.ReadDir(root)
	if err != nil || len(files) != 0 {
		t.Fatalf("endpoint survived process exit: %v, %v", files, err)
	}
}

func TestWindowsAttachKernelDeniesLowerIntegrity(t *testing.T) {
	server, err := NewServer(filepath.Join(t.TempDir(), "attach"))
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	identity, err := tokenPipeIdentity(windows.GetCurrentProcessToken())
	if err != nil {
		t.Fatal(err)
	}
	lowSID, err := windows.CreateWellKnownSid(windows.WinLowLabelSid)
	if err != nil {
		t.Fatal(err)
	}
	if identity.integrity == lowSID.String() || identity.integrity == "S-1-16-0" {
		t.Skip("test requires a token above low integrity")
	}
	var processToken windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY, &processToken); err != nil {
		t.Fatal(err)
	}
	defer processToken.Close()
	var lowToken windows.Token
	access := uint32(windows.TOKEN_ADJUST_DEFAULT | windows.TOKEN_QUERY | windows.TOKEN_IMPERSONATE)
	if err := windows.DuplicateTokenEx(processToken, access, nil, windows.SecurityImpersonation, windows.TokenImpersonation, &lowToken); err != nil {
		t.Fatal(err)
	}
	defer lowToken.Close()
	label := windows.Tokenmandatorylabel{Label: windows.SIDAndAttributes{Sid: lowSID, Attributes: windows.SE_GROUP_INTEGRITY}}
	if err := windows.SetTokenInformation(lowToken, windows.TokenIntegrityLevel, (*byte)(unsafe.Pointer(&label)), label.Size()); err != nil {
		t.Fatal(err)
	}
	runtime.KeepAlive(lowSID)
	pipeName, err := windows.UTF16PtrFromString(windowsPipeName(server.path, identity))
	if err != nil {
		t.Fatal(err)
	}
	type result struct{ open, revert error }
	done := make(chan result, 1)
	go func() {
		runtime.LockOSThread()
		if err := windows.SetThreadToken(nil, lowToken); err != nil {
			runtime.UnlockOSThread()
			done <- result{revert: err}
			return
		}
		// A read-only open also must fail. The logon SID still matches.
		deadline := time.Now().Add(time.Second)
		var handle windows.Handle
		var openErr error
		for {
			handle, openErr = windows.CreateFile(pipeName, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING,
				windows.SECURITY_SQOS_PRESENT|windows.SECURITY_ANONYMOUS, 0)
			if !errors.Is(openErr, windows.ERROR_PIPE_BUSY) || time.Now().After(deadline) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if openErr == nil {
			windows.CloseHandle(handle)
		}
		revertErr := windows.RevertToSelf()
		if revertErr == nil {
			runtime.UnlockOSThread()
		}
		// If reverting failed, the runtime discards this still-locked thread.
		done <- result{openErr, revertErr}
	}()
	got := <-done
	if got.revert != nil {
		t.Fatalf("test impersonation: %v", got.revert)
	}
	if !errors.Is(got.open, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("lower integrity pipe open returned %v, want access denied", got.open)
	}
}
