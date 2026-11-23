//go:build windows

package local

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"time"
	"unsafe"

	"github.com/azinke/nodra/pkg/engine"
	"github.com/azinke/nodra/pkg/liveattach"
	"golang.org/x/sys/windows"
)

// PROC_THREAD_ATTRIBUTE_JOB_LIST is not yet exported by x/sys/windows.
// The SDK encodes ProcThreadAttributeJobList (13) with the input flag.
const procThreadAttributeJobList = 0x0002000d

// jobAccounting matches JOBOBJECT_BASIC_ACCOUNTING_INFORMATION.
type jobAccounting struct {
	totalUser, totalKernel, periodUser, periodKernel int64
	pageFaults, total, active, terminated            uint32
}

// Infrastructure errors must not be mistaken for a clean caller
// cancellation, even when a caller-supplied writer returns a context error.
type windowsInfrastructureError struct{ cause error }

func (e windowsInfrastructureError) Error() string { return e.cause.Error() }

func (e windowsInfrastructureError) Is(target error) bool {
	if target == context.Canceled || target == context.DeadlineExceeded {
		return false
	}
	return errors.Is(e.cause, target)
}

func runProcess(ctx context.Context, path string, args []string, dir string, environment []string, output engine.JobOutput, grace time.Duration) (int, bool, error) {
	exitCode, interrupted, _, err := runProcessAttached(ctx, path, args, dir, environment, output, grace, nil, false, 0)
	return exitCode, interrupted, err
}

func runProcessAttached(ctx context.Context, path string, args []string, dir string, environment []string, output engine.JobOutput, grace time.Duration,
	onStart func() *liveattach.Registration, keepAttachedShell bool, failureShellWait time.Duration) (exitCode int, interrupted, retainedShell bool, runErr error) {
	defer func() {
		if errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) {
			runErr = windowsInfrastructureError{cause: runErr}
		}
	}()
	if ctx.Err() != nil {
		return 0, true, false, nil
	}
	pipes, err := newOutputPipes(output)
	if err != nil {
		return 0, false, false, fmt.Errorf("create output pipes: %w", err)
	}
	for _, file := range append(append([]*os.File{}, pipes.readers...), pipes.stdoutWriter, pipes.stderrWriter) {
		if err := windows.SetHandleInformation(windows.Handle(file.Fd()), windows.HANDLE_FLAG_INHERIT, 0); err != nil {
			pipes.closeWriters()
			pipes.closeReaders()
			return 0, false, false, fmt.Errorf("protect pipe handle: %w", err)
		}
	}
	job, err := newWindowsJobObject()
	if err != nil {
		pipes.closeWriters()
		pipes.closeReaders()
		return 0, false, false, err
	}
	defer func() {
		if err := windows.CloseHandle(job); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("close job object: %w", err))
		}
	}()
	if ctx.Err() != nil {
		pipes.closeWriters()
		pipes.closeReaders()
		return 0, true, false, nil
	}
	process, pid, err := startWindowsProcess(job, path, args, dir, environment, pipes)
	pipes.closeWriters()
	if err != nil {
		pipes.closeReaders()
		return 0, ctx.Err() != nil, false, fmt.Errorf("start %q: %w", path, err)
	}
	pipes.startCopying(cleanupBound(grace))

	run := windowsRun{job: job, process: process, pid: pid}
	defer func() {
		run.closeProcess()
		runErr = errors.Join(runErr, run.closeErr)
	}()
	var attachment *liveattach.Registration
	if onStart != nil {
		attachment = onStart()
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	var waitErr error
	finished := false
wait:
	for {
		done, err := run.pollLeader()
		if err != nil {
			waitErr = err
			break
		}
		if done {
			finished = true
			break
		}
		select {
		case <-ctx.Done():
			interrupted = true
			break wait
		case <-pipes.failed:
			break wait
		case <-ticker.C:
		}
	}

	ticker.Stop()
	shells := beginProcessAttachmentCleanup(attachment, keepAttachedShell && finished)
	bound := cleanupBound(grace)
	cleanupErr := run.cleanup(grace, bound)
	drainErr := pipes.drain(bound)
	infraErr := errors.Join(waitErr, cleanupErr, drainErr)
	shellInterrupted, infraErr := shells.finish(ctx, int(run.exitCode), failureShellWait, output.Stderr, infraErr)
	if interrupted || shellInterrupted {
		return 0, true, shells.retained, infraErr
	}
	return int(run.exitCode), false, shells.retained, infraErr
}

func newWindowsJobObject() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("create job object: %w", err)
	}
	limit := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limit.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limit)), uint32(unsafe.Sizeof(limit))); err != nil {
		return 0, errors.Join(fmt.Errorf("configure job object: %w", err), windows.CloseHandle(job))
	}
	return job, nil
}

func addWindowsJobAttribute(attrs *windows.ProcThreadAttributeListContainer, job windows.Handle) error {
	if err := attrs.Update(procThreadAttributeJobList, unsafe.Pointer(&job), unsafe.Sizeof(job)); err != nil {
		return fmt.Errorf("set job list (Windows 10 or later required): %w", err)
	}
	return nil
}

func startWindowsProcess(job windows.Handle, path string, args []string, dir string, environment []string, pipes *outputPipes) (windows.Handle, uint32, error) {
	attrs, err := windows.NewProcThreadAttributeList(2)
	if err != nil {
		return 0, 0, err
	}
	defer attrs.Delete()
	if err := addWindowsJobAttribute(attrs, job); err != nil {
		return 0, 0, err
	}

	nulName, _ := windows.UTF16PtrFromString("NUL")
	sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), InheritHandle: 1}
	nul, err := windows.CreateFile(nulName, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, &sa, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return 0, 0, fmt.Errorf("open null stdin: %w", err)
	}
	defer windows.CloseHandle(nul)
	stdout, err := inheritableHandle(pipes.stdoutWriter)
	if err != nil {
		return 0, 0, err
	}
	defer windows.CloseHandle(stdout)
	stderr := stdout
	if pipes.stderrWriter != pipes.stdoutWriter {
		stderr, err = inheritableHandle(pipes.stderrWriter)
		if err != nil {
			return 0, 0, err
		}
		defer windows.CloseHandle(stderr)
	}
	handles := []windows.Handle{nul, stdout}
	if stderr != stdout {
		handles = append(handles, stderr)
	}
	if err := attrs.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&handles[0]), uintptr(len(handles))*unsafe.Sizeof(handles[0])); err != nil {
		return 0, 0, fmt.Errorf("set inherited handles: %w", err)
	}

	startup := windows.StartupInfoEx{}
	startup.Flags = windows.STARTF_USESTDHANDLES
	startup.StdInput, startup.StdOutput, startup.StdErr = nul, stdout, stderr
	return createWindowsProcess(path, args, dir, environment, attrs, startup, true, windows.CREATE_NEW_PROCESS_GROUP)
}

func createWindowsProcess(path string, args []string, dir string, environment []string, attrs *windows.ProcThreadAttributeListContainer,
	startup windows.StartupInfoEx, inherit bool, flags uint32) (windows.Handle, uint32, error) {
	app, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, err
	}
	line, err := windows.UTF16FromString(windows.ComposeCommandLine(append([]string{path}, args...)))
	if err != nil {
		return 0, 0, err
	}
	var cwd *uint16
	if dir != "" {
		cwd, err = windows.UTF16PtrFromString(dir)
		if err != nil {
			return 0, 0, err
		}
	}
	// A non-nil, double-NUL block is essential: nil inherits the caller's environment.
	var block []uint16
	for _, entry := range environment {
		part, err := windows.UTF16FromString(entry)
		if err != nil {
			return 0, 0, err
		}
		block = append(block, part...)
	}
	block = append(block, 0)
	if len(block) == 1 {
		block = append(block, 0)
	}
	startup.Cb = uint32(unsafe.Sizeof(startup))
	startup.ProcThreadAttributeList = attrs.List()
	var info windows.ProcessInformation
	flags |= windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT
	err = windows.CreateProcess(app, &line[0], nil, nil, inherit, flags, &block[0], cwd, &startup.StartupInfo, &info)
	// Attributes may point to Go memory; keep their owning container live
	// until CreateProcess has consumed the startup information.
	runtime.KeepAlive(attrs)
	if err != nil {
		return 0, 0, err
	}
	windows.CloseHandle(info.Thread)
	return info.Process, info.ProcessId, nil
}

func inheritableHandle(file *os.File) (windows.Handle, error) {
	current, err := windows.GetCurrentProcess()
	if err != nil {
		return 0, err
	}
	var result windows.Handle
	err = windows.DuplicateHandle(current, windows.Handle(file.Fd()), current, &result, 0, true, windows.DUPLICATE_SAME_ACCESS)
	if err != nil {
		return 0, fmt.Errorf("duplicate output handle: %w", err)
	}
	return result, nil
}

type windowsRun struct {
	job, process windows.Handle
	pid          uint32
	exited       bool
	exitCode     uint32
	closeErr     error
}

func (run *windowsRun) pollLeader() (bool, error) {
	if run.exited {
		return true, nil
	}
	status, err := windows.WaitForSingleObject(run.process, 0)
	if err != nil {
		return false, fmt.Errorf("wait for process: %w", err)
	}
	if status == uint32(windows.WAIT_TIMEOUT) {
		return false, nil
	}
	if status != windows.WAIT_OBJECT_0 {
		return false, fmt.Errorf("unexpected process wait status %d", status)
	}
	if err := windows.GetExitCodeProcess(run.process, &run.exitCode); err != nil {
		return false, fmt.Errorf("read process exit code: %w", err)
	}
	run.exited = true
	return true, nil
}

func (run *windowsRun) closeProcess() {
	if run.process != 0 {
		if err := windows.CloseHandle(run.process); err != nil {
			run.closeErr = errors.Join(run.closeErr, fmt.Errorf("close process handle: %w", err))
		}
		run.process = 0
	}
}

func (run *windowsRun) active() (uint32, error) {
	var info jobAccounting
	err := windows.QueryInformationJobObject(run.job, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil)
	if err != nil {
		return 0, fmt.Errorf("query job processes: %w", err)
	}
	return info.active, nil
}

func (run *windowsRun) waitEmpty(duration time.Duration) (bool, error) {
	deadline := time.Now().Add(duration)
	for {
		if !run.exited {
			if _, err := run.pollLeader(); err != nil {
				return false, err
			}
		}
		if run.exited {
			run.closeProcess()
		}
		active, err := run.active()
		if err != nil {
			return false, err
		}
		if active == 0 && run.exited {
			return true, nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false, nil
		}
		time.Sleep(min(10*time.Millisecond, remaining))
	}
}

func (run *windowsRun) cleanup(grace, bound time.Duration) error {
	// The leader handle pins the process-group ID during this targeted signal.
	// Detached/no-console and GUI processes cannot receive CTRL_BREAK; they
	// still get the grace interval before the job is forcibly terminated.
	if run.process != 0 {
		_ = windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, run.pid)
	}
	empty, queryErr := run.waitEmpty(grace)
	if empty {
		return nil
	}
	killErr := windows.TerminateJobObject(run.job, 1)
	if killErr != nil {
		killErr = fmt.Errorf("terminate job object: %w", killErr)
	}
	empty, afterErr := run.waitEmpty(bound)
	if !empty {
		afterErr = errors.Join(afterErr, fmt.Errorf("job did not terminate within %s", bound))
	}
	return errors.Join(queryErr, killErr, afterErr)
}
