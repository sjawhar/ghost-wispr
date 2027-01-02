package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
)

// tailscaledUID is the user that tailscaled runs as (root) on the box that
// runs the voice; tailscale serve proxies to the socket from tailscaled.
const tailscaledUID uint32 = 0

// voiceSocket is the path of the Unix socket the page is served on:
// VOICE_SOCKET, else inbox-voice.sock in $XDG_RUNTIME_DIR (a systemd user
// unit's runtime directory, which only its user can enter).
func voiceSocket(logf func(string, ...any)) (string, error) {
	path := strings.TrimSpace(os.Getenv("VOICE_SOCKET"))
	if path == "" {
		dir := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR"))
		if dir == "" {
			return "", errors.New("neither VOICE_SOCKET nor XDG_RUNTIME_DIR is set: there is no path for the voice's Unix socket")
		}
		path = filepath.Join(dir, "inbox-voice.sock")
	}
	if strings.TrimSpace(os.Getenv("PORT")) != "" {
		logf("inbox-voice: PORT is no longer read: point tailscale serve at unix:%s", path)
	}
	return path, nil
}

// listenSocket listens on a Unix socket at path that admits connections
// from the user peer alone, refusing every other connection as it is
// accepted. The page trusts the login header that tailscale serve sets, so
// nothing but tailscale serve may reach it: a TCP port on 127.0.0.1 let any
// local process that knew the path token send the owner's login itself. The
// socket is mode 0600, in a directory that only root and the voice's user
// can change, as is every directory above it: anyone else could move the
// socket aside and listen at its path. An existing socket is replaced only if
// no process is listening on it.
func listenSocket(path string, peer uint32, logf func(string, ...any)) (net.Listener, error) {
	ln, err := listenPrivateSocket(path)
	if err != nil {
		return nil, fmt.Errorf("listen on voice socket %q: %w", path, err)
	}
	return &peerListener{Listener: ln, peer: peer, logf: logf}, nil
}

// peerListener accepts only connections whose peer runs as the user peer
// (SO_PEERCRED), and closes every other one at once.
type peerListener struct {
	net.Listener
	peer uint32
	logf func(string, ...any)
}

func (l *peerListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		switch uid, err := peerUID(c); {
		case err != nil:
			l.logf("inbox-voice: refused a connection whose user could not be read: %v", err)
		case uid == l.peer:
			return c, nil
		default:
			l.logf("inbox-voice: refused a connection from user %d: only tailscale serve (user %d) may connect", uid, l.peer)
		}
		_ = c.Close()
	}
}
