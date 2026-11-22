//go:build linux || darwin

package liveattach

import (
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
)

func checkPrivate(path string, dir bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0077 != 0 ||
		info.Mode()&os.ModeSymlink != 0 || (dir && !info.IsDir()) || (!dir && info.Mode()&os.ModeSocket == 0) {
		return fmt.Errorf("live attachment endpoint must be private and owned by the current user: %s", path)
	}
	return nil
}

func sameUser(conn net.Conn) error {
	socket, ok := conn.(*net.UnixConn)
	if !ok {
		return errors.New("live attachment requires a Unix socket")
	}
	raw, err := socket.SyscallConn()
	if err != nil {
		return err
	}
	var authErr error
	err = raw.Control(func(fd uintptr) { authErr = checkPeer(int(fd)) })
	return errors.Join(err, authErr)
}
