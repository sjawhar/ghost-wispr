//go:build !linux

package main

import (
	"errors"
	"net"
)

// peerUID reads a socket peer's user only on Linux, where the voice runs;
// elsewhere every connection is refused.
func peerUID(net.Conn) (uint32, error) {
	return 0, errors.New("the voice reads a socket peer's user only on Linux")
}

func listenPrivateSocket(string) (net.Listener, error) {
	return nil, errors.New("the voice's Unix listener requires Linux peer credentials")
}
