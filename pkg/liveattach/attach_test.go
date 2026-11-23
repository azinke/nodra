//go:build linux || darwin

package liveattach

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/azinke/nodra/pkg/engine"
)

func testDirectory(t *testing.T) string {
	t.Helper()
	// macOS Unix sockets have a 104-byte path limit. Use a short private
	// directory independent of the checkout path and per-test TMPDIR.
	path, err := os.MkdirTemp("/tmp", "nod-att-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(path) })
	return path
}

type testContextReader struct{ *strings.Reader }

func (reader testContextReader) ReadContext(_ context.Context, data []byte) (int, error) {
	return reader.Read(data)
}

func TestNonTerminalInputIndicator(t *testing.T) {
	root := testDirectory(t)
	server, err := NewServer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	identity := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
	observed := make(chan bool, 1)
	retire, err := server.Register(context.Background(), identity, "local",
		func(ctx context.Context, _ string, stdin io.Reader, _, _ io.Writer) error {
			observed <- NonTerminalInput(ctx)
			_, err := io.Copy(io.Discard, stdin)
			return err
		})
	if err != nil {
		t.Fatal(err)
	}
	defer retire()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	writer.Close()
	for _, tc := range []struct {
		name  string
		input io.Reader
	}{
		{"nil", nil},
		{"string", strings.NewReader("input")},
		{"bytes", bytes.NewBufferString("input")},
		{"file pipe", reader},
		{"context reader", testContextReader{strings.NewReader("input")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := Attach(ctx, root, identity.AttemptID(), "", tc.input, nil, nil); err != nil {
				t.Fatal(err)
			}
			if !<-observed {
				t.Fatal("non-terminal input was not marked")
			}
		})
	}
	if NonTerminalInput(context.Background()) {
		t.Fatal("unmarked context reports non-terminal input")
	}
}

func TestLegacyAttachDefaultsToTerminalInput(t *testing.T) {
	server, err := NewServer(testDirectory(t))
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	identity := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
	observed := make(chan bool, 1)
	retire, err := server.Register(context.Background(), identity, "local",
		func(ctx context.Context, _ string, _ io.Reader, _, _ io.Writer) error {
			observed <- NonTerminalInput(ctx)
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	defer retire()
	conn, err := dial(context.Background(), server.path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	legacyRequest := fmt.Sprintf(`{"Operation":"attach","AttemptID":%q,"Shell":"/bin/sh"}`, identity.AttemptID())
	if err := writeFrame(conn, 4, []byte(legacyRequest)); err != nil {
		t.Fatal(err)
	}
	var reply response
	if err := readJSON(conn, &reply); err != nil || reply.Error != "" {
		t.Fatalf("legacy handshake: %v, %v", reply, err)
	}
	if <-observed {
		t.Fatal("legacy client was marked non-terminal")
	}
}

func TestDiscoverySelectionStepsAndCleanup(t *testing.T) {
	root := testDirectory(t)
	server, err := NewServer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	identity := engine.JobIdentity{RunID: "child-run", JobID: "child/job", Attempt: 2}
	handler := func(ctx context.Context, shell string, stdin io.Reader, stdout, stderr io.Writer) error {
		data, err := io.ReadAll(stdin)
		if err == nil {
			_, err = stdout.Write(bytes.ToUpper(data))
		}
		return err
	}
	retire, err := server.Register(context.Background(), identity, "local", handler)
	if err != nil {
		t.Fatal(err)
	}
	attempts, err := List(context.Background(), root)
	if err != nil || len(attempts) != 1 || attempts[0].Identity != identity {
		t.Fatalf("list: %v, %v", attempts, err)
	}
	var output bytes.Buffer
	if err := Attach(context.Background(), root, identity.AttemptID()[:8], "", strings.NewReader("hello"), &output, nil); err != nil {
		t.Fatal(err)
	}
	if output.String() != "HELLO" {
		t.Fatalf("output = %q", output.String())
	}
	retire()
	if err := AttachIdentity(context.Background(), root, identity, "", nil, nil, nil); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("retired attach: %v", err)
	}
	// A later step reuses identity without retaining the previous handler.
	retire, err = server.Register(context.Background(), identity, "oci", handler)
	if err != nil {
		t.Fatal(err)
	}
	retire()
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(root)
	if err != nil || len(files) != 0 {
		t.Fatalf("endpoint cleanup: %v %v", files, err)
	}
}

func TestRetirementAndClientCancellationWaitForHandler(t *testing.T) {
	for _, cancelClient := range []bool{false, true} {
		t.Run(map[bool]string{false: "retire", true: "client-cancel"}[cancelClient], func(t *testing.T) {
			root := testDirectory(t)
			server, err := NewServer(root)
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			started, cleaned := make(chan struct{}), make(chan struct{})
			identity := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
			retire, err := server.Register(context.Background(), identity, "local", func(ctx context.Context, _ string, _ io.Reader, _, _ io.Writer) error {
				close(started)
				<-ctx.Done()
				close(cleaned)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- Attach(ctx, root, identity.AttemptID(), "", strings.NewReader(""), nil, nil) }()
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("handler did not start")
			}
			if cancelClient {
				cancel()
			} else {
				retire()
			}
			select {
			case <-cleaned:
			case <-time.After(2 * time.Second):
				t.Fatal("handler was not cleaned")
			}
			retire()
			<-done
		})
	}
}

func TestSealedRegistrationKeepsCurrentShell(t *testing.T) {
	root := testDirectory(t)
	server, err := NewServer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	identity := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
	started, exitShell := make(chan struct{}), make(chan struct{})
	registration, err := server.RegisterRetainable(ctx, identity, "local", func(ctx context.Context, _ string, _ io.Reader, stdout, _ io.Writer) error {
		close(started)
		select {
		case <-exitShell:
			_, err := io.WriteString(stdout, "shell exited")
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	attached := make(chan error, 1)
	go func() { attached <- AttachIdentity(ctx, root, identity, "", nil, &output, nil) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("shell did not start")
	}
	if !registration.Seal() {
		t.Fatal("seal did not report the current shell")
	}
	if err := AttachIdentity(ctx, root, identity, "", nil, nil, nil); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("sealed registration accepted a new shell: %v", err)
	}
	waited := make(chan error, 1)
	go func() { waited <- registration.Wait() }()
	close(exitShell)
	select {
	case err := <-attached:
		if err != nil || output.String() != "shell exited" {
			t.Fatalf("existing shell closed early: output %q, error %v", output.String(), err)
		}
	case <-ctx.Done():
		t.Fatal("attachment did not exit")
	}
	select {
	case err := <-waited:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("registration did not finish")
	}
}

func TestServerAttachDoesNotDependOnOtherDiscoveryEndpoints(t *testing.T) {
	root := testDirectory(t)
	server, err := NewServer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	identity := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
	retire, err := server.Register(context.Background(), identity, "local", func(_ context.Context, _ string, _ io.Reader, stdout, _ io.Writer) error {
		_, err := io.WriteString(stdout, "attached")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	defer retire()
	if err := os.WriteFile(filepath.Join(root, "broken.sock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := List(ctx, root); err == nil {
		t.Fatal("global discovery unexpectedly accepted the invalid endpoint")
	}
	var output bytes.Buffer
	if err := server.AttachIdentity(ctx, identity, "", nil, &output, nil); err != nil || output.String() != "attached" {
		t.Fatalf("attach via owning server: output %q, error %v", output.String(), err)
	}
}

func TestAttachKeepsLatestQueuedResize(t *testing.T) {
	server, err := NewServer(testDirectory(t))
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	identity := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
	gotSize := make(chan Size, 1)
	retire, err := server.Register(context.Background(), identity, "local", func(ctx context.Context, _ string, stdin io.Reader, _, _ io.Writer) error {
		var data [1]byte
		if _, err := io.ReadFull(stdin, data[:]); err != nil {
			return err
		}
		_, resizes := TerminalSize(ctx)
		// The client sends stdin after both sizes, so the last size is queued.
		select {
		case size := <-resizes:
			gotSize <- size
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer retire()
	conn, err := dial(context.Background(), server.path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(conn, request{Operation: "attach", AttemptID: identity.AttemptID(), Shell: "/bin/sh"}); err != nil {
		t.Fatal(err)
	}
	var reply response
	if err := readJSON(conn, &reply); err != nil || reply.Error != "" {
		t.Fatalf("attach handshake: %v, %q", err, reply.Error)
	}
	latest := Size{Rows: 32, Columns: 120}
	for _, size := range []Size{{Rows: 24, Columns: 80}, latest} {
		data, err := json.Marshal(size)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeFrame(conn, 5, data); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeFrame(conn, 0, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if tag, _, err := readFrame(conn); err != nil || tag != 3 {
		t.Fatalf("completion frame: tag %d, %v", tag, err)
	}
	if size := <-gotSize; size != latest {
		t.Fatalf("received stale size %v, want %v", size, latest)
	}
}

func TestHandlerReturnUnblocksOutputToNonReadingClient(t *testing.T) {
	server, err := NewServer(testDirectory(t))
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	identity := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
	started, release := make(chan struct{}), make(chan struct{})
	copied := make(chan error, 1)
	retire, err := server.Register(context.Background(), identity, "local",
		func(ctx context.Context, _ string, _ io.Reader, stdout, _ io.Writer) error {
			go func() {
				close(started)
				_, err := stdout.Write(bytes.Repeat([]byte("x"), 16*1024*1024))
				copied <- err
			}()
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := dial(context.Background(), server.path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := writeJSON(conn, request{Operation: "attach", AttemptID: identity.AttemptID(), Shell: "/bin/sh"}); err != nil {
		t.Fatal(err)
	}
	var reply response
	if err := readJSON(conn, &reply); err != nil || reply.Error != "" {
		t.Fatalf("handshake: %v, %v", reply, err)
	}
	<-started
	select {
	case err := <-copied:
		t.Fatalf("output did not block: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-copied:
		if err == nil {
			t.Fatal("blocked output unexpectedly completed")
		}
	case <-time.After(completionWriteTimeout + 2*time.Second):
		t.Fatal("output remained blocked after handler returned")
	}
	retired := make(chan error, 1)
	go func() { retired <- retire() }()
	select {
	case err := <-retired:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(completionWriteTimeout + 2*time.Second):
		t.Fatal("retirement remained blocked on final output")
	}
}

func TestCompletionAfterLongCancellationCleanup(t *testing.T) {
	root := testDirectory(t)
	server, err := NewServer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	identity := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
	started := make(chan struct{})
	retire, err := server.Register(context.Background(), identity, "local",
		func(ctx context.Context, _ string, _ io.Reader, _, _ io.Writer) error {
			close(started)
			<-ctx.Done()
			time.Sleep(completionWriteTimeout + 500*time.Millisecond)
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var output bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- Attach(ctx, root, identity.AttemptID(), "", nil, &output, nil) }()
	<-started
	retired := make(chan error, 1)
	go func() { retired <- retire() }()
	if err := <-done; err != nil {
		t.Fatalf("attachment after cleanup: %v", err)
	}
	if !strings.Contains(output.String(), "[Job attempt finished; shell closed.]") {
		t.Fatalf("missing completion notification: %q", output.String())
	}
	if err := <-retired; err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentRetireAndClose(t *testing.T) {
	root := testDirectory(t)
	for range 40 {
		server, err := NewServer(root)
		if err != nil {
			t.Fatal(err)
		}
		identity := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
		started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
		retire, err := server.Register(context.Background(), identity, "local",
			func(ctx context.Context, _ string, _ io.Reader, _, _ io.Writer) error {
				close(started)
				<-ctx.Done()
				close(canceled)
				<-release
				return ErrShellCleanup
			})
		if err != nil {
			t.Fatal(err)
		}
		conn, err := dial(context.Background(), server.path)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeJSON(conn, request{Operation: "attach", AttemptID: identity.AttemptID(), Shell: "/bin/sh"}); err != nil {
			t.Fatal(err)
		}
		var reply response
		if err := readJSON(conn, &reply); err != nil || reply.Error != "" {
			t.Fatalf("handshake: %v, %v", reply, err)
		}
		<-started
		closed := make(chan error, 1)
		go func() { closed <- server.Close() }()
		<-canceled
		retired := make(chan error, 1)
		go func() { retired <- retire() }()
		close(release)
		if err := <-retired; !errors.Is(err, ErrShellCleanup) {
			t.Fatalf("retire: %v", err)
		}
		<-closed
		conn.Close()
	}
}

func TestAttachHandshakeCancellationAndErrors(t *testing.T) {
	for _, mode := range []string{"cancel", "eof", "server-error"} {
		t.Run(mode, func(t *testing.T) {
			root := testDirectory(t)
			listener, err := net.Listen("unix", filepath.Join(root, "test.sock"))
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			if err := os.Chmod(listener.Addr().String(), 0600); err != nil {
				t.Fatal(err)
			}
			identity := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
			ready := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				var req request
				if readJSON(conn, &req) != nil {
					conn.Close()
					return
				}
				writeJSON(conn, response{Attempts: []Attempt{{Identity: identity, AttemptID: identity.AttemptID()}}})
				conn.Close()
				conn, err = listener.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				if readJSON(conn, &req) != nil {
					return
				}
				close(ready)
				switch mode {
				case "cancel":
					io.Copy(io.Discard, conn)
				case "server-error":
					writeJSON(conn, response{Error: "handshake rejected"})
				}
			}()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			go func() {
				result <- Attach(ctx, root, identity.AttemptID(), "", nil, nil, nil)
			}()
			<-ready
			if mode == "cancel" {
				cancel()
			}
			select {
			case err := <-result:
				switch mode {
				case "cancel":
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("canceled handshake: %v", err)
					}
				case "eof":
					if !errors.Is(err, io.EOF) {
						t.Fatalf("handshake EOF: %v", err)
					}
				case "server-error":
					if err == nil || err.Error() != "handshake rejected" {
						t.Fatalf("handshake rejection: %v", err)
					}
				}
			case <-time.After(time.Second):
				t.Fatal("handshake did not return promptly")
			}
			<-done
		})
	}
}

func TestCompletedSessionJoinsInputWithoutClosingCallerFile(t *testing.T) {
	root := testDirectory(t)
	server, err := NewServer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	identity := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
	retire, err := server.Register(context.Background(), identity, "local", func(context.Context, string, io.Reader, io.Writer, io.Writer) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer retire()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := Attach(ctx, root, identity.AttemptID(), "", reader, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("viewer")); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 6)
	if _, err := io.ReadFull(reader, data); err != nil || string(data) != "viewer" {
		t.Fatalf("input stolen or closed: %q %v", data, err)
	}
}

func TestBackpressuredInputDisconnectDoesNotRetireJob(t *testing.T) {
	server, err := NewServer(testDirectory(t))
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	identity := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
	cleaned := make(chan struct{})
	retire, err := server.Register(context.Background(), identity, "oci",
		func(ctx context.Context, _ string, _ io.Reader, _, _ io.Writer) error {
			// Model a PTY that no longer consumes any input.
			<-ctx.Done()
			close(cleaned)
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	defer retire()
	conn, err := dial(context.Background(), server.path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := writeJSON(conn, request{Operation: "attach", AttemptID: identity.AttemptID(), Shell: "/bin/sh"}); err != nil {
		t.Fatal(err)
	}
	var reply response
	if err := readJSON(conn, &reply); err != nil || reply.Error != "" {
		t.Fatalf("handshake: %v %v", reply, err)
	}
	// Fill the bounded queue and leave its socket reader backpressured too.
	conn.SetWriteDeadline(time.Now().Add(time.Second))
	for range 10 {
		if err := writeFrame(conn, 0, bytes.Repeat([]byte("x"), maxFrame)); err != nil {
			t.Fatal(err)
		}
	}
	conn.Close()
	select {
	case <-cleaned:
	case <-time.After(time.Second):
		t.Fatal("backpressured stdin prevented disconnect cleanup")
	}
	server.mu.Lock()
	stillRunning := server.entries[identity.AttemptID()] != nil
	server.mu.Unlock()
	if !stillRunning {
		t.Fatal("client disconnect retired the foreground job")
	}
}

func TestDuplicateInputEOFRejectsWithoutCrashingServer(t *testing.T) {
	server, err := NewServer(testDirectory(t))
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
	conn, err := dial(context.Background(), server.path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	writeJSON(conn, request{Operation: "attach", AttemptID: identity.AttemptID(), Shell: "/bin/sh"})
	var reply response
	if err := readJSON(conn, &reply); err != nil {
		t.Fatal(err)
	}
	writeFrame(conn, 3, nil)
	writeFrame(conn, 3, nil)
	select {
	case <-cleaned:
	case <-time.After(time.Second):
		t.Fatal("duplicate EOF was not rejected")
	}
	if _, err := List(context.Background(), filepath.Dir(server.path)); err != nil {
		t.Fatalf("server no longer responds: %v", err)
	}
}

func TestLargeInputBurstBackpressuresWithoutDisconnecting(t *testing.T) {
	root := testDirectory(t)
	server, err := NewServer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	identity := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
	payload := bytes.Repeat([]byte("burst"), 4*maxFrame)
	retire, err := server.Register(context.Background(), identity, "local",
		func(ctx context.Context, _ string, stdin io.Reader, stdout, _ io.Writer) error {
			// Force the delivery queue to fill before consuming any input.
			time.Sleep(100 * time.Millisecond)
			data, err := io.ReadAll(stdin)
			if err != nil {
				return err
			}
			if !bytes.Equal(data, payload) {
				return errors.New("input was truncated")
			}
			_, err = stdout.Write([]byte("complete"))
			return err
		})
	if err != nil {
		t.Fatal(err)
	}
	defer retire()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var output bytes.Buffer
	if err := Attach(ctx, root, identity.AttemptID(), "", bytes.NewReader(payload), &output, nil); err != nil {
		t.Fatalf("valid burst disconnected: %v", err)
	}
	if output.String() != "complete" {
		t.Fatalf("input burst result: %q", output.String())
	}
}

func TestCanceledRegistrationDoesNotWarn(t *testing.T) {
	server, err := NewServer(testDirectory(t))
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = server.Register(ctx, engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}, "local",
		func(context.Context, string, io.Reader, io.Writer, io.Writer) error { return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled registration: %v", err)
	}
	select {
	case err := <-server.Errors():
		t.Fatalf("normal cancellation produced warning: %v", err)
	default:
	}
}

func TestSessionStartErrorsAreActionableAndSanitized(t *testing.T) {
	root := testDirectory(t)
	server, err := NewServer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	identity := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
	retire, err := server.Register(context.Background(), identity, "local", func(context.Context, string, io.Reader, io.Writer, io.Writer) error { return ErrShellStart })
	if err != nil {
		t.Fatal(err)
	}
	defer retire()
	if err := Attach(context.Background(), root, identity.AttemptID(), "", nil, nil, nil); err == nil || errors.Is(err, ErrInvalidArgument) || err.Error() != ErrShellStart.Error() {
		t.Fatalf("error = %v", err)
	}
}

func TestAmbiguousPrefixAcrossServersAndPrivateEndpoints(t *testing.T) {
	root := testDirectory(t)
	first, err := NewServer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := NewServer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	firstID := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
	secondID := firstID
	for secondID.Attempt++; secondID.AttemptID()[0] != firstID.AttemptID()[0]; secondID.Attempt++ {
	}
	handler := func(context.Context, string, io.Reader, io.Writer, io.Writer) error { return nil }
	retire, err := first.Register(context.Background(), firstID, "local", handler)
	if err != nil {
		t.Fatal(err)
	}
	defer retire()
	retire2, err := second.Register(context.Background(), secondID, "local", handler)
	if err != nil {
		t.Fatal(err)
	}
	defer retire2()
	if err := Attach(context.Background(), root, firstID.AttemptID()[:1], "", nil, nil, nil); !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("prefix: %v", err)
	}
	files, _ := os.ReadDir(root)
	for _, file := range files {
		info, _ := os.Lstat(filepath.Join(root, file.Name()))
		if info.Mode().Perm() != 0600 {
			t.Fatalf("socket permissions = %v", info.Mode())
		}
	}
	os.Chmod(root, 0755)
	if _, err := NewServer(root); err == nil {
		t.Fatal("accepted public endpoint directory")
	}
}

func TestLargeDiscoveryAndAttachment(t *testing.T) {
	root := testDirectory(t)
	server, err := NewServer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	const count = 800
	var target engine.JobIdentity
	for i := range count {
		identity := engine.JobIdentity{RunID: "large-run", JobID: fmt.Sprintf("job-%04d", i), Attempt: 1}
		if i == count-1 {
			target = identity
		}
		_, err := server.Register(context.Background(), identity, "local",
			func(_ context.Context, _ string, _ io.Reader, stdout, _ io.Writer) error {
				_, err := io.WriteString(stdout, "attached")
				return err
			})
		if err != nil {
			t.Fatal(err)
		}
	}
	attempts, err := List(context.Background(), root)
	if err != nil || len(attempts) != count {
		t.Fatalf("list returned %d attempts, %v", len(attempts), err)
	}
	data, err := json.Marshal(response{Attempts: attempts})
	if err != nil || len(data) <= maxFrame {
		t.Fatalf("test collection did not exceed frame limit: %d bytes, %v", len(data), err)
	}
	var output bytes.Buffer
	if err := AttachIdentity(context.Background(), root, target, "", nil, &output, nil); err != nil || output.String() != "attached" {
		t.Fatalf("attach: output %q, error %v", output.String(), err)
	}
}

func TestDiscoveryRejectsUnboundedStream(t *testing.T) {
	identity := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
	attempts := make([]Attempt, 200)
	for i := range attempts {
		attempts[i] = Attempt{Identity: identity, AttemptID: identity.AttemptID()}
	}
	entriesFrame, err := json.Marshal(response{Streaming: true, Attempts: attempts})
	if err != nil {
		t.Fatal(err)
	}
	paddingFrame := []byte(`{"Streaming":true,"padding":"` + strings.Repeat("x", maxFrame-100) + `"}`)
	for _, tc := range []struct {
		name, message string
		frame         []byte
	}{
		{"attempts", "maximum attempt count", entriesFrame},
		{"bytes", "maximum response size", paddingFrame},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := testDirectory(t)
			listener, err := net.Listen("unix", filepath.Join(root, "test.sock"))
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			if err := os.Chmod(listener.Addr().String(), 0600); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				var req request
				if readJSON(conn, &req) != nil {
					return
				}
				for writeFrame(conn, 4, tc.frame) == nil {
				}
			}()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			attempts, err := List(ctx, root)
			<-done
			if err == nil || !strings.Contains(err.Error(), tc.message) || len(attempts) != 0 {
				t.Fatalf("unbounded stream: %d attempts, %v", len(attempts), err)
			}
		})
	}
}

func TestDiscoveryBudgetSharedAcrossEndpoints(t *testing.T) {
	identity := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
	budget := discoveryBudget{bytes: 10000, attempts: 1}
	for i := range 2 {
		client, server := net.Pipe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer server.Close()
			var req request
			if readJSON(server, &req) == nil {
				writeJSON(server, response{Attempts: []Attempt{{Identity: identity, AttemptID: identity.AttemptID()}}})
			}
		}()
		found, err := listEndpoint(client, &budget)
		client.Close()
		<-done
		if i == 0 && (err != nil || len(found) != 1) {
			t.Fatalf("first endpoint: %v, %v", found, err)
		}
		if i == 1 && (err == nil || !strings.Contains(err.Error(), "maximum attempt count") || len(found) != 0) {
			t.Fatalf("second endpoint: %v, %v", found, err)
		}
	}
}

func TestInvalidAttemptClassification(t *testing.T) {
	root := testDirectory(t)
	for _, tc := range []struct {
		name, prefix, shell string
		unavailable         bool
	}{
		{"empty", "", "", false},
		{"long", strings.Repeat("a", 65), "", false},
		{"non-hex", "zz", "", false},
		{"relative shell", "a", "bin/sh", false},
		{"invalid shell", "a", "/bin/\nsh", false},
		{"no match", "a", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := Attach(context.Background(), root, tc.prefix, tc.shell, nil, nil, nil)
			if !errors.Is(err, ErrInvalidArgument) || errors.Is(err, ErrUnavailable) != tc.unavailable {
				t.Fatalf("classification: %v", err)
			}
		})
	}
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	if err := Attach(context.Background(), root, "a", "", reader, nil, nil); err == nil || errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("stdin error classification: %v", err)
	}
}

func TestValidateShell(t *testing.T) {
	for _, tc := range []struct {
		shell string
		valid bool
	}{
		{"/bin/sh", true},
		{"", false},
		{"bin/sh", false},
		{"/bin/\x00sh", false},
		{"/bin/\rsh", false},
		{"/bin/\nsh", false},
	} {
		err := ValidateShell(tc.shell)
		if tc.valid && err != nil || !tc.valid && !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("ValidateShell(%q) = %v", tc.shell, err)
		}
	}
}

func TestDiscoveryProtocolFailuresAndLegacyResponse(t *testing.T) {
	identity := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
	for _, tc := range []struct {
		name    string
		respond func(net.Conn)
		wantErr bool
	}{
		{"legacy", func(conn net.Conn) {
			writeJSON(conn, response{Attempts: []Attempt{{Identity: identity, AttemptID: identity.AttemptID()}}})
		}, false},
		{"server error", func(conn net.Conn) {
			writeJSON(conn, response{Error: "list failed"})
		}, true},
		{"truncated stream", func(conn net.Conn) {
			writeJSON(conn, response{Streaming: true, Attempts: []Attempt{{Identity: identity, AttemptID: identity.AttemptID()}}})
		}, true},
		{"invalid identity", func(conn net.Conn) {
			writeJSON(conn, response{Attempts: []Attempt{{Identity: identity, AttemptID: "incorrect"}}})
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := testDirectory(t)
			listener, err := net.Listen("unix", filepath.Join(root, "test.sock"))
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			if err := os.Chmod(listener.Addr().String(), 0600); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				var req request
				if readJSON(conn, &req) == nil {
					tc.respond(conn)
				}
			}()
			attempts, err := List(context.Background(), root)
			<-done
			if tc.wantErr {
				if err == nil || len(attempts) != 0 {
					t.Fatalf("expected discovery failure, got %v, %v", attempts, err)
				}
			} else if err != nil || len(attempts) != 1 || attempts[0].Identity != identity {
				t.Fatalf("legacy response: %v, %v", attempts, err)
			}
		})
	}
}

func TestOversizedAttemptReportsDiscoveryFailure(t *testing.T) {
	root := testDirectory(t)
	server, err := NewServer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	identity := engine.JobIdentity{RunID: "run", JobID: strings.Repeat("x", maxFrame), Attempt: 1}
	_, err = server.Register(context.Background(), identity, "local",
		func(context.Context, string, io.Reader, io.Writer, io.Writer) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if attempts, err := List(context.Background(), root); err == nil || !strings.Contains(err.Error(), "attempt exceeds maximum frame size") || len(attempts) != 0 {
		t.Fatalf("oversized attempt: %v, %v", attempts, err)
	}
	conn, err := dial(context.Background(), server.path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := writeJSON(conn, request{Operation: "list"}); err != nil {
		t.Fatal(err)
	}
	var reply response
	if err := readJSON(conn, &reply); err != nil || reply.Error == "" {
		t.Fatalf("legacy oversized list: %v, %v", reply, err)
	}
}

func TestIncompleteDiscoveryCannotSelectPrefix(t *testing.T) {
	root := testDirectory(t)
	server, err := NewServer(root)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	identity := engine.JobIdentity{RunID: "run", JobID: "job", Attempt: 1}
	called := make(chan struct{}, 1)
	_, err = server.Register(context.Background(), identity, "local",
		func(context.Context, string, io.Reader, io.Writer, io.Writer) error {
			called <- struct{}{}
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", filepath.Join(root, "zzz.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := os.Chmod(listener.Addr().String(), 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var req request
		if readJSON(conn, &req) == nil {
			writeJSON(conn, response{Streaming: true})
		}
	}()
	err = Attach(context.Background(), root, identity.AttemptID(), "", nil, nil, nil)
	<-done
	if err == nil || errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("incomplete discovery: %v", err)
	}
	select {
	case <-called:
		t.Fatal("attached despite incomplete discovery")
	default:
	}
}

func TestDiscoveryCancellationInterruptsStream(t *testing.T) {
	root := testDirectory(t)
	listener, err := net.Listen("unix", filepath.Join(root, "test.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := os.Chmod(listener.Addr().String(), 0600); err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var req request
		if readJSON(conn, &req) != nil {
			return
		}
		close(ready)
		io.Copy(io.Discard, conn)
	}()
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := List(ctx, root)
		result <- err
	}()
	<-ready
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled discovery: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation did not interrupt discovery")
	}
	<-done
}
