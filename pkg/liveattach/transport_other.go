//go:build !linux && !darwin && !windows

package liveattach

import (
	"context"
	"net"
)

func prepareEndpointDirectory(string) error { return platformError() }
func listenEndpoint(string, string) (net.Listener, string, error) {
	return nil, "", platformError()
}
func endpointName(string) bool                       { return false }
func endpointGone(error) bool                        { return false }
func checkPrivate(string, bool) error                { return platformError() }
func sameUser(net.Conn) error                        { return platformError() }
func dial(context.Context, string) (net.Conn, error) { return nil, platformError() }
