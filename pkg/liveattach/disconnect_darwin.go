//go:build darwin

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
	syscall.ForkLock.RLock()
	queue, err := unix.Kqueue()
	if err == nil {
		unix.CloseOnExec(queue)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		cancel()
		return func() {}
	}
	var watchErr error
	err = raw.Control(func(fd uintptr) {
		var change unix.Kevent_t
		zero := unix.Timespec{}
		unix.SetKevent(&change, int(fd), unix.EVFILT_READ, unix.EV_ADD|unix.EV_CLEAR)
		_, watchErr = unix.Kevent(queue, []unix.Kevent_t{change}, nil, &zero)
	})
	if err != nil || watchErr != nil {
		unix.Close(queue)
		cancel()
		return func() {}
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		defer unix.Close(queue)
		for {
			select {
			case <-ctx.Done():
				return
			case <-stop:
				return
			default:
			}
			// EOF remains observable even if unread frames fill the socket
			// buffer. The watcher does not consume those frames.
			var events [1]unix.Kevent_t
			timeout := unix.Timespec{Nsec: 25_000_000}
			n, err := unix.Kevent(queue, nil, events[:], &timeout)
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if err != nil || n > 0 && events[0].Flags&(unix.EV_EOF|unix.EV_ERROR) != 0 {
				cancel()
				return
			}
		}
	}()
	return func() { close(stop); <-done }
}
