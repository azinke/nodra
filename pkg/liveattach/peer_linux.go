//go:build linux

package liveattach

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func checkPeer(fd int) error {
	peer, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return err
	}

	if peer.Uid != uint32(os.Geteuid()) {
		return errors.New("live attachment peer is not the current user")
	}
	return nil
}

func platformError() error {
	fd, err := unix.PidfdOpen(os.Getpid(), 0)
	if err != nil {
		return errors.New("live shell attachment requires Linux pidfd support (kernel 5.3+) and permission to use it")
	}
	defer unix.Close(fd)
	if err := unix.PidfdSendSignal(fd, 0, nil, 0); err != nil {
		return errors.New("live shell attachment requires permission to signal processes through pidfds")
	}
	return nil
}
