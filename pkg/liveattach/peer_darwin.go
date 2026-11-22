//go:build darwin

package liveattach

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func platformError() error {
	return errors.New("live shell attachment is unsupported on macOS: safe process identity pinning requires Linux pidfds")
}

func checkPeer(fd int) error {
	peer, err := unix.GetsockoptXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	if err != nil {
		return err
	}
	if peer.Uid != uint32(os.Geteuid()) {
		return errors.New("live attachment peer is not the current user")
	}
	return nil
}
