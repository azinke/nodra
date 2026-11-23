//go:build linux || darwin

package liveattach

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func prepareEndpointDirectory(root string) error {
	if err := os.MkdirAll(root, 0700); err != nil {
		return fmt.Errorf("create attachment directory: %w", err)
	}
	return checkPrivate(root, true)
}

func listenEndpoint(root, nonce string) (net.Listener, string, error) {
	path := filepath.Join(root, nonce+".sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, "", err
	}
	if err := os.Chmod(path, 0600); err != nil {
		listener.Close()
		return nil, "", err
	}
	return listener, path, nil
}

func endpointName(name string) bool { return strings.HasSuffix(name, ".sock") }

func endpointGone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)
}

func dial(ctx context.Context, path string) (net.Conn, error) {
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	if err := sameUser(conn); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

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
