//go:build linux

package liveattach

import (
	"context"
	"errors"
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

func watchDisconnect(ctx context.Context, conn net.Conn, cancel context.CancelFunc) func() {
	raw, err := conn.(syscall.Conn).SyscallConn()
	if err != nil {
		cancel()
		return func() {}
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-stop:
				return
			default:
			}
			hungUp := false
			var pollErr error
			// Control pins the socket FD against close/reuse during Poll.
			err := raw.Control(func(fd uintptr) {
				fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLRDHUP}}
				_, pollErr = unix.Poll(fds, 25)
				hungUp = fds[0].Revents&(unix.POLLRDHUP|unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) != 0
			})
			if errors.Is(pollErr, unix.EINTR) {
				continue
			}
			if err != nil || pollErr != nil || hungUp {
				cancel()
				return
			}
		}
	}()
	return func() { close(stop); <-done }
}
