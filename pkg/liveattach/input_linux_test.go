//go:build linux

package liveattach

import (
	"context"
	"fmt"
	"io"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
	"golang.org/x/sys/unix"
)

func TestTerminalHangupDisconnectsClientWithoutRetiringJob(t *testing.T) {
	root := testDirectory(t)
	server, err := NewServer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	number, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer slave.Close()
	started, disconnected := make(chan bool, 1), make(chan struct{})
	identity := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
	retire, err := server.Register(context.Background(), identity, "local", func(ctx context.Context, _ string, _ io.Reader, _, _ io.Writer) error {
		started <- NonTerminalInput(ctx)
		<-ctx.Done()
		close(disconnected)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer retire()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Attach(ctx, root, identity.AttemptID(), "", slave, nil, nil) }()
	select {
	case nonTerminal := <-started:
		if nonTerminal {
			t.Fatal("terminal input was marked non-terminal")
		}
	case <-ctx.Done():
		t.Fatal("attachment did not start")
	}
	master.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("terminal hangup left a live client stdin reader")
	}
	select {
	case <-disconnected:
	case <-time.After(time.Second):
		t.Fatal("terminal hangup did not disconnect the shell handler")
	}
	if slave.Fd() == ^uintptr(0) {
		t.Fatal("client closed the caller's terminal")
	}
	attempts, err := List(ctx, root)
	if err != nil || len(attempts) != 1 {
		t.Fatalf("terminal hangup retired healthy foreground job: %v %v", attempts, err)
	}
}
