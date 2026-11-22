//go:build linux

package local

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

func openTerminal() (*os.File, *os.File, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, err
	}
	if err = terminalControl(master, func(fd int) error { return unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0) }); err != nil {
		master.Close()
		return nil, nil, err
	}
	var number int
	err = terminalControl(master, func(fd int) (err error) {
		number, err = unix.IoctlGetInt(fd, unix.TIOCGPTN)
		return err
	})
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		master.Close()
	}
	return master, slave, err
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

func observeAttached(command *exec.Cmd) (<-chan struct{}, func(), error) {
	done := make(chan struct{})
	go func() {
		waitLeaderExit(command)
		close(done)
	}()
	return done, func() {}, nil
}

func sessionMembers(sid int) ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			continue
		}
		if err != nil {
			return nil, err
		}
		end := bytes.LastIndexByte(data, ')')
		if end < 0 {
			return nil, errors.New("invalid process session metadata")
		}
		fields := bytes.Fields(data[end+1:])
		if len(fields) < 4 {
			return nil, errors.New("invalid process session metadata")
		}
		session, err := strconv.Atoi(string(fields[3]))
		if err != nil {
			return nil, err
		}
		if session == sid && fields[0][0] != 'Z' && fields[0][0] != 'X' {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

func killSessionMember(pid, sid int) error {
	// Pin the specific process before rechecking session membership. A PID
	// reaped/reused between the /proc scan and signaling cannot reach an
	// unrelated process through this pidfd.
	fd, err := unix.PidfdOpen(pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	fields := bytes.Fields(data[bytes.LastIndexByte(data, ')')+1:])
	if len(fields) < 4 {
		return errors.New("invalid process session metadata")
	}
	session, err := strconv.Atoi(string(fields[3]))
	if err != nil {
		return err
	}
	if session != sid {
		return nil
	}
	return unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0)
}
