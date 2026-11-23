//go:build darwin

package local

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func openTerminal() (*os.File, *os.File, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, err
	}
	var name [128]byte // TIOCPTYGNAME writes a fixed-size device name.
	err = terminalControl(master, func(fd int) error {
		if err := unix.IoctlSetInt(fd, unix.TIOCPTYGRANT, 0); err != nil {
			return err
		}
		if err := unix.IoctlSetInt(fd, unix.TIOCPTYUNLK, 0); err != nil {
			return err
		}
		_, _, errno := syscall.Syscall(unix.SYS_IOCTL, uintptr(fd), unix.TIOCPTYGNAME, uintptr(unsafe.Pointer(&name[0])))
		if errno != 0 {
			return errno
		}
		return nil
	})
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	slave, err := os.OpenFile(unix.ByteSliceToString(name[:]), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		master.Close()
	}
	return master, slave, err
}

func observeAttached(command *exec.Cmd) (<-chan error, func(), error) {
	watch, err := newDarwinLeaderWatch(command.Process.Pid)
	if err != nil {
		return nil, nil, err
	}
	exited := make(chan error, 1)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		defer watch.close()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			finished, err := watch.poll()
			if finished || err != nil {
				exited <- err
				return
			}
			select {
			case <-stop:
				return
			case <-ticker.C:
			}
		}
	}()
	return exited, func() { close(stop); <-done }, nil
}

func terminateAttached(sid int, master *os.File, leaderExited bool) error {
	if !leaderExited {
		// The kernel resolves the foreground group under the PTY lock. Looking
		// up its PGID in userspace and then signaling it could hit a recycled ID.
		_ = terminalControl(master, func(fd int) error {
			return unix.IoctlSetInt(fd, unix.TIOCSIG, int(unix.SIGKILL))
		})
	}
	// The unreaped shell pins its own process group. Other groups in this
	// session cannot safely be signaled by a PID read from a process snapshot.
	killErr := signalProcessGroup(sid, syscall.SIGKILL)
	killErr = confirmDarwinSignalError(sid, killErr, darwinLeaderZombie, inspectProcessGroup)
	if killErr != nil {
		return killErr
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		active, err := attachedSessionActive(sid)
		if err != nil || !active {
			return err
		}
		if !time.Now().Before(deadline) {
			return errors.New("attached shell session cleanup timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func attachedSessionActive(sid int) (bool, error) {
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return false, err
	}
	for _, process := range processes {
		if process.Proc.P_pid <= 0 || process.Proc.P_stat == darwinZombie {
			continue
		}
		session, err := unix.Getsid(int(process.Proc.P_pid))
		if errors.Is(err, unix.ESRCH) {
			continue
		}
		if err != nil {
			return false, err
		}
		if session == sid {
			return true, nil
		}
	}
	return false, nil
}
