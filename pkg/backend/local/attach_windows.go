package local

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"github.com/azinke/nodra/pkg/liveattach"
	"golang.org/x/sys/windows"
)

var (
	consoleKernel              = windows.NewLazySystemDLL("kernel32.dll")
	createPseudoConsoleProc    = consoleKernel.NewProc("CreatePseudoConsole")
	updateConsoleAttributeProc = consoleKernel.NewProc("UpdateProcThreadAttribute")
)

const windowsConsoleDrainTimeout = 5 * time.Second

func runAttachedCommand(ctx context.Context, path string, _ []string, dir string, environment []string, stdin io.Reader, stdout, stderr io.Writer, _ bool) error {
	var args []string
	if strings.EqualFold(filepath.Base(path), "cmd.exe") {
		// Do not run registry AutoRun commands on startup.
		args = []string{"/D"}
	}
	return RunAttachedCommand(ctx, path, args, dir, environment, stdin, stdout, stderr)
}

// RunAttachedCommand runs a native executable with a pseudoconsole and an
// independent Job Object. The input is terminal input even when its source
// is finite; send an explicit exit command to close the shell in that case.
func RunAttachedCommand(ctx context.Context, path string, args []string, dir string, environment []string, stdin io.Reader, stdout, _ io.Writer) (resultErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := createPseudoConsoleProc.Find(); err != nil {
		return errors.New("live shell attachment requires Windows 10 version 1809 or Windows Server 2019 or later")
	}
	if stdout == nil {
		stdout = io.Discard
	}
	job, err := newWindowsJobObject()
	if err != nil {
		return fmt.Errorf("%w: %v", liveattach.ErrShellStart, err)
	}
	defer func() {
		if err := windows.CloseHandle(job); err != nil {
			resultErr = errors.Join(resultErr, liveattach.ErrShellCleanup)
		}
	}()
	size, resizes := liveattach.TerminalSize(ctx)
	console, input, output, process, pid, err := startWindowsAttachment(ctx, job, windowsConsoleSize(size), path, args, dir, environment)
	if err != nil {
		if errors.Is(err, liveattach.ErrShellCleanup) {
			return err
		}
		return fmt.Errorf("%w: %v", liveattach.ErrShellStart, err)
	}
	defer input.Close()
	defer output.Close()

	if stdin != nil {
		// Closing input cancels pending writes. The source belongs to the
		// caller, so we do not wait for a blocked Read. Live attachment closes
		// its input pipe during server-side cleanup.
		go func() { _, _ = io.Copy(input, stdin) }()
	}
	outputDone := make(chan error, 1)
	go func() {
		_, err := io.Copy(stdout, output)
		outputDone <- err
	}()
	stopResize, resizeDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(resizeDone)
		for {
			select {
			case size := <-resizes:
				_ = windows.ResizePseudoConsole(console, windowsConsoleSize(size))
			case <-stopResize:
				return
			}
		}
	}()

	run := windowsRun{job: job, process: process, pid: pid}
	ticker := time.NewTicker(10 * time.Millisecond)
	var waitErr, outputErr error
wait:
	for {
		exited, err := run.pollLeader()
		waitErr = err
		if exited || err != nil {
			break
		}
		select {
		case <-ctx.Done():
			break wait
		case outputErr = <-outputDone:
			outputDone = nil
			break wait
		case <-ticker.C:
		}
	}
	ticker.Stop()
	close(stopResize)
	_ = input.Close() // Cancels any pending write by the input copier.
	terminateErr := windows.TerminateJobObject(job, 1)
	empty, jobErr := run.waitEmpty(2 * time.Second)
	run.closeProcess()
	if terminateErr != nil || jobErr != nil || !empty || run.closeErr != nil {
		resultErr = liveattach.ErrShellCleanup
	}
	return errors.Join(resultErr, waitErr, outputErr, closeWindowsConsole(console, output, resizeDone, outputDone))
}

func windowsConsoleSize(size liveattach.Size) windows.Coord {
	return windows.Coord{X: int16(min(size.Columns, math.MaxInt16)), Y: int16(min(size.Rows, math.MaxInt16))}
}

func startWindowsAttachment(ctx context.Context, job windows.Handle, size windows.Coord, path string, args []string, dir string, environment []string) (windows.Handle, io.WriteCloser, io.ReadCloser, windows.Handle, uint32, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return 0, nil, nil, 0, 0, err
	}
	descriptor, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;" + user.User.Sid.String() + ")")
	if err != nil {
		return 0, nil, nil, 0, 0, err
	}
	attributes := &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: descriptor}
	input, guestInput, err := consolePipe(windows.PIPE_ACCESS_OUTBOUND, windows.GENERIC_READ, attributes)
	if err != nil {
		return 0, nil, nil, 0, 0, err
	}
	output, guestOutput, err := consolePipe(windows.PIPE_ACCESS_INBOUND, windows.GENERIC_WRITE, attributes)
	if err != nil {
		input.Close()
		windows.CloseHandle(guestInput)
		return 0, nil, nil, 0, 0, err
	}
	var console, process windows.Handle
	var pid uint32
	if err = windows.CreatePseudoConsole(size, guestInput, guestOutput, 0, &console); err == nil {
		if err = ctx.Err(); err == nil {
			process, pid, err = startWindowsConsoleProcess(job, console, path, args, dir, environment)
		}
	}
	// The console has its own copies after process creation. Release both
	// synchronous endpoints before closing a partially started console.
	windows.CloseHandle(guestInput)
	windows.CloseHandle(guestOutput)
	if err == nil {
		return console, input, output, process, pid, nil
	}
	input.Close()
	output.Close()
	if console != 0 {
		err = errors.Join(err, closeWindowsConsole(console, output, nil, nil))
	}
	return 0, nil, nil, 0, 0, err
}

// ConPTY requires synchronous handles. Use a private pipe pair so the host
// end can still be overlapped and interrupted when closing the attachment.
func consolePipe(direction, access uint32, attributes *windows.SecurityAttributes) (io.ReadWriteCloser, windows.Handle, error) {
	id, err := windows.GenerateGUID()
	if err != nil {
		return nil, 0, err
	}
	name := windows.StringToUTF16Ptr(`\\.\pipe\nodra-conpty-` + id.String())
	host, err := windows.CreateNamedPipe(name, direction|windows.FILE_FLAG_OVERLAPPED|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 65536, 65536, 0, attributes)
	if err != nil {
		return nil, 0, err
	}
	guest, err := windows.CreateFile(name, access, 0, nil, windows.OPEN_EXISTING,
		windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
	if err != nil {
		windows.CloseHandle(host)
		return nil, 0, err
	}
	// CreateFile has already connected this private pair. Check the peer
	// before forwarding output. A subsequent ConnectNamedPipe would report
	// ERROR_PIPE_CONNECTED, since the client handle stays live here.
	var peer uint32
	if err := windows.GetNamedPipeClientProcessId(host, &peer); err != nil || peer != uint32(os.Getpid()) {
		windows.CloseHandle(guest)
		windows.CloseHandle(host)
		return nil, 0, errors.New("ConPTY pipe did not connect to this process")
	}
	// Register our private overlapped handle directly. os.NewFile may leave
	// a named pipe unassociated when it cannot query its completion modes.
	file, err := winio.NewOpenFile(host)
	if err != nil {
		windows.CloseHandle(guest)
		windows.CloseHandle(host)
		return nil, 0, fmt.Errorf("register ConPTY pipe for cancellable I/O: %w", err)
	}
	return file, guest, nil
}

func startWindowsConsoleProcess(job, console windows.Handle, path string, args []string, dir string, environment []string) (windows.Handle, uint32, error) {
	attrs, err := windows.NewProcThreadAttributeList(2)
	if err != nil {
		return 0, 0, err
	}
	defer attrs.Delete()
	if err := addWindowsJobAttribute(attrs, job); err != nil {
		return 0, 0, err
	}
	// Unlike the job list, this attribute takes the HPCON value directly.
	result, _, callErr := updateConsoleAttributeProc.Call(uintptr(unsafe.Pointer(attrs.List())), 0,
		windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE, uintptr(console), unsafe.Sizeof(console), 0, 0)
	if result == 0 {
		return 0, 0, callErr
	}
	startup := windows.StartupInfoEx{}
	// Null standard handles prevent the child from inheriting the caller's
	// redirected streams; Windows replaces them with pseudoconsole handles.
	startup.Flags = windows.STARTF_USESTDHANDLES
	return createWindowsProcess(path, args, dir, environment, attrs, startup, false, 0)
}

// Older ConPTY versions can block in ClosePseudoConsole until the output
// pipe is drained or closed. Keep draining in parallel and close the pipe
// after the drain bound even if stdout or a resize request stalls.
func closeWindowsConsole(console windows.Handle, output io.Closer, resizeDone <-chan struct{}, outputDone <-chan error) error {
	if outputDone == nil {
		// The copier already stopped or never started. No one else can
		// drain this pipe while the console closes.
		_ = output.Close()
	}
	closed := make(chan struct{})
	go func() {
		if resizeDone != nil {
			<-resizeDone
		}
		windows.ClosePseudoConsole(console)
		close(closed)
	}()
	deadline := time.NewTimer(windowsConsoleDrainTimeout)
	defer deadline.Stop()
	var outputErr error
	for closed != nil || outputDone != nil {
		select {
		case <-closed:
			closed = nil
		case outputErr = <-outputDone:
			outputDone = nil
			// A failed destination cannot drain the pipe any further. Give
			// older ConPTY hosts EOF immediately instead of waiting on the
			// shutdown deadline to break a blocked final write.
			_ = output.Close()
		case <-deadline.C:
			_ = output.Close()
			if closed != nil {
				select {
				case <-closed:
				case <-time.After(2 * time.Second):
					return liveattach.ErrShellCleanup
				}
			}
			return errors.New("attached terminal output did not stop")
		}
	}
	return outputErr
}
