//go:build linux || darwin

package local

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/azinke/nodra/pkg/liveattach"
	"golang.org/x/sys/unix"
)

// RunAttachedCommand runs an interactive command in a new controlling terminal
// and session. A cleanup error reports when the session could not be stopped.
// Environment values are passed only through exec's environment, never argv.
// Stdin is written to the terminal; its EOF is signalled with a single EOT.
func RunAttachedCommand(ctx context.Context, path string, args []string, dir string, environment []string, stdin io.Reader, stdout, stderr io.Writer) error {
	return runAttachedCommand(ctx, path, args, dir, environment, stdin, stdout, stderr, false)
}

// runAttachedCommand with pipeInput delivers finite stdin through a pipe while
// the terminal stays the controlling TTY and output. Unlike terminal input,
// a pipe preserves every byte and gives each reader a reliable EOF, including
// after an unterminated last line; programs then see a non-terminal stdin.
// A nonzero exit is returned as an *exec.ExitError unless the shell was ended
// by cancellation or cleanup.
func runAttachedCommand(ctx context.Context, path string, args []string, dir string, environment []string, stdin io.Reader, stdout, stderr io.Writer, pipeInput bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if stdout == nil {
		stdout = io.Discard
	}
	master, slave, err := openTerminal()
	if err != nil {
		return fmt.Errorf("open shell terminal: %w", err)
	}
	defer master.Close()
	defer slave.Close()
	if err := master.SetDeadline(time.Time{}); err != nil {
		return fmt.Errorf("register shell terminal for cancellable I/O: %w", err)
	}
	size, resizes := liveattach.TerminalSize(ctx)
	terminalControl(master, func(fd int) error {
		return unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Row: size.Rows, Col: size.Columns})
	})
	stopResize := make(chan struct{})
	resizeDone := make(chan struct{})
	var resizeOnce sync.Once
	stopResizing := func() { resizeOnce.Do(func() { close(stopResize); <-resizeDone }) }
	defer stopResizing()
	go func() {
		defer close(resizeDone)
		for {
			select {
			case size := <-resizes:
				terminalControl(master, func(fd int) error {
					return unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Row: size.Rows, Col: size.Columns})
				})
			case <-stopResize:
				return
			}
		}
	}()
	command := exec.Command(path, args...)
	command.Dir, command.Env = dir, environment
	command.Stdin, command.Stdout, command.Stderr = slave, slave, slave
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	var input *os.File
	if pipeInput {
		// An *os.File stdin is inherited directly, so exec starts no copier
		// that Wait would join while the caller's stream is still open.
		reader, writer, err := os.Pipe()
		if err != nil {
			return fmt.Errorf("open shell input: %w", err)
		}
		defer reader.Close()
		defer writer.Close()
		input = writer
		// Ctty is a child descriptor number; stdout (fd 1) is the terminal.
		command.Stdin, command.SysProcAttr.Ctty = reader, 1
	}
	if err := command.Start(); err != nil {
		return liveattach.ErrShellStart
	}
	slave.Close()
	if command.Stdin != slave {
		command.Stdin.(*os.File).Close()
	}
	exited, release, err := observeAttached(command)
	if err != nil {
		cleanupErr := terminateAttached(command.Process.Pid, master, false)
		command.Process.Kill()
		command.Wait()
		if cleanupErr != nil {
			return liveattach.ErrShellCleanup
		}
		return err
	}
	copyDone := make(chan error, 1)
	go func() {
		_, err := io.Copy(stdout, terminalReader{master})
		copyDone <- err
	}()
	// The input copier is never joined: the caller may close stdin only
	// after this returns. Closing input below unblocks a pending pipe write.
	go func() {
		if input != nil {
			if stdin != nil {
				io.Copy(input, stdin)
			}
			input.Close()
			return
		}
		if stdin != nil {
			io.Copy(master, stdin)
		}
		// Raw-mode terminals have no pipe EOF. An EOT lets canonical shells
		// observe a completed piped input without closing the output master.
		master.Write([]byte{4})
	}()
	var copyErr error
	var observeErr error
	leaderExited := false
	select {
	case <-ctx.Done():
	case observeErr = <-exited:
		leaderExited = observeErr == nil
	case copyErr = <-copyDone:
		// A failed client output also ends the shell.
		copyDone = nil
		if copyErr == nil && pipeInput {
			// The terminal closed: the script is exiting or redirected its
			// output. Let it finish (cancellation still bounds it) so its
			// own status, even a self-inflicted SIGKILL, is not mistaken for
			// cleanup's. Terminal sessions end with their terminal.
			select {
			case observeErr = <-exited:
				leaderExited = observeErr == nil
			case <-ctx.Done():
			}
		}
	}
	release()
	cleanupErr := terminateAttached(command.Process.Pid, master, leaderExited)
	if cleanupErr != nil {
		command.Process.Kill()
	}
	stopResizing()
	if input != nil {
		input.Close()
	}
	// Drain any remaining output before closing the master. A surviving
	// terminal reference or a stuck client writer can reach the bound.
	if copyDone != nil {
		select {
		case copyErr = <-copyDone:
		case <-time.After(outputDrainTimeout):
			copyErr = errors.New("attached terminal output did not stop")
		}
		copyDone = nil
	}
	master.Close()
	waitErr := command.Wait()
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		// A piped shell's own status is its script result. Terminal
		// sessions, cancellation, and a SIGKILL that session cleanup may
		// have sent (the leader's exit was not observed first) report none.
		status, _ := exitErr.Sys().(syscall.WaitStatus)
		cleanupKilled := !leaderExited && status.Signaled() && status.Signal() == syscall.SIGKILL
		if pipeInput && !cleanupKilled && ctx.Err() == nil {
			waitErr = fmt.Errorf("attached shell: %w", exitErr)
		} else {
			waitErr = nil
		}
	}
	if cleanupErr != nil {
		cleanupErr = liveattach.ErrShellCleanup
	}
	return errors.Join(cleanupErr, waitErr, observeErr, copyErr)
}

var outputDrainTimeout = 5 * time.Second

// terminalReader ends output at the PTY's EIO, reported once no slave
// reference remains, and at the master's close. Write errors of the output
// destination are not reads and so are preserved by io.Copy.
type terminalReader struct{ master *os.File }

func (reader terminalReader) Read(data []byte) (int, error) {
	n, err := reader.master.Read(data)
	if errors.Is(err, syscall.EIO) || errors.Is(err, os.ErrClosed) {
		err = io.EOF
	}
	return n, err
}

// terminalControl runs an ioctl without File.Fd, which would switch the master
// to blocking mode so that Close could no longer interrupt a pending read.
func terminalControl(file *os.File, control func(fd int) error) error {
	conn, err := file.SyscallConn()
	if err != nil {
		return err
	}
	var controlErr error
	if err := conn.Control(func(fd uintptr) { controlErr = control(int(fd)) }); err != nil {
		return err
	}
	return controlErr
}
