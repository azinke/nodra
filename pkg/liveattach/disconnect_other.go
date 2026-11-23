//go:build !linux && !darwin && !windows

package liveattach

import (
	"context"
	"net"
)

func watchDisconnect(context.Context, net.Conn, context.CancelFunc) func() {
	return func() {}
}
