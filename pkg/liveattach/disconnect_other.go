//go:build !linux

package liveattach

import (
	"context"
	"net"
)

func watchDisconnect(context.Context, net.Conn, context.CancelFunc) func() {
	return func() {}
}
