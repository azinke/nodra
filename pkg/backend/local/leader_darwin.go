//go:build darwin

package local

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

type darwinLeaderWatch struct {
	fd     int
	pid    int
	exited bool
}

func newDarwinLeaderWatch(pid int) (*darwinLeaderWatch, error) {
	watch := &darwinLeaderWatch{fd: -1, pid: pid}
	fd, err := unix.Kqueue()
	if err != nil {
		return watch, fmt.Errorf("create leader kqueue: %w", err)
	}
	unix.CloseOnExec(fd)
	watch.fd = fd
	var change unix.Kevent_t
	unix.SetKevent(&change, pid, unix.EVFILT_PROC, unix.EV_ADD|unix.EV_ENABLE|unix.EV_ONESHOT|unix.EV_RECEIPT)
	change.Fflags = unix.NOTE_EXIT
	var receipt [1]unix.Kevent_t
	zero := unix.Timespec{}
	for {
		n, registerErr := unix.Kevent(fd, []unix.Kevent_t{change}, receipt[:], &zero)
		if errors.Is(registerErr, unix.EINTR) {
			continue
		}
		if registerErr == nil {
			if n != 1 || receipt[0].Flags&unix.EV_ERROR == 0 {
				registerErr = errors.New("missing kqueue registration receipt")
			} else if receipt[0].Data != 0 {
				registerErr = unix.Errno(receipt[0].Data)
			}
		}
		// XNU filt_procattach only observes edges after registration and
		// proc_find excludes zombies. A retained child can therefore either
		// produce ESRCH, or exit before registration without an event.
		// NOTE_EXIT precedes SZOMB in kern_exit.c, so polling the typed
		// snapshot must continue even after registration to cover that gap.
		zombie, inspectErr := darwinLeaderZombie(pid)
		watch.exited = zombie
		if errors.Is(registerErr, unix.ESRCH) && inspectErr == nil {
			watch.close()
			registerErr = nil
		}
		if registerErr != nil || inspectErr != nil {
			watch.close()
			return watch, errors.Join(wrapDarwinWatchError(registerErr), inspectErr)
		}
		return watch, nil
	}
}

func wrapDarwinWatchError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("register leader exit event: %w", err)
}

func (watch *darwinLeaderWatch) poll() (bool, error) {
	if watch.exited {
		return true, nil
	}
	if watch.fd < 0 {
		zombie, err := darwinLeaderZombie(watch.pid)
		watch.exited = zombie
		return zombie, err
	}
	var events [1]unix.Kevent_t
	zero := unix.Timespec{}
	n, err := unix.Kevent(watch.fd, nil, events[:], &zero)
	if errors.Is(err, unix.EINTR) {
		return false, nil
	}
	if err != nil {
		watch.close()
		return false, fmt.Errorf("observe leader exit event: %w", err)
	}
	if n != 0 {
		event := events[0]
		if event.Flags&unix.EV_ERROR != 0 {
			watch.close()
			return false, fmt.Errorf("leader exit event: %w", unix.Errno(event.Data))
		}
		if int(event.Ident) != watch.pid || event.Filter != unix.EVFILT_PROC || event.Fflags&unix.NOTE_EXIT == 0 {
			watch.close()
			return false, errors.New("unexpected leader exit event")
		}
		watch.exited = true
	}
	if !watch.exited {
		// filt_procattach is edge-triggered; an exit notification delivered
		// before attachment can be missed while P_stat is not yet SZOMB.
		zombie, err := darwinLeaderZombie(watch.pid)
		if err != nil {
			watch.close()
			return false, err
		}
		watch.exited = zombie
	}
	return watch.exited, nil
}

func (watch *darwinLeaderWatch) close() {
	if watch.fd >= 0 {
		_ = unix.Close(watch.fd)
		watch.fd = -1
	}
}
