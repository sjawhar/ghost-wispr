package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/call"
	"github.com/sjawhar/ghost-wispr/internal/memnet"
)

// The servers that the package's tests put on an in-memory network (memnet),
// the clients that reach them, and the directory of files in memory.

const memDirName = "ghost-wispr-bridge-"

// memDir gives a directory of the test's own, in memory where the system has
// such a place (Linux's /dev/shm), else on the disk. A disk that others load
// can take a third of a second to open a file.
func memDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/dev/shm", memDirName)
	if err != nil {
		dir, err = os.MkdirTemp("", memDirName)
	}
	if err != nil {
		t.Fatalf("make a directory for the test's files: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// inMemDir makes a memDir the working directory until the test ends, or keeps
// the one that the test is in. A file there opened by its name alone needs no
// disk. By its full path it does: the way starts at the root directory, and the
// kernel can ask that disk for /dev again at any open. Call it outside a
// testing/synctest bubble: the change of directory opens and closes the old one,
// on the disk.
func inMemDir(t *testing.T) {
	t.Helper()
	if dir, err := os.Getwd(); err == nil && strings.HasPrefix(filepath.Base(dir), memDirName) {
		return
	}
	t.Chdir(memDir(t))
}

// memServer is httptest.NewUnstartedServer for a server on ln: an in-memory
// listener, or a socket's that the test made itself.
func memServer(ln net.Listener) func(http.Handler) *httptest.Server {
	return func(h http.Handler) *httptest.Server {
		return &httptest.Server{Listener: ln, Config: &http.Server{Handler: h}}
	}
}

// dialOnly gives the Dial of ln, a memnet listener, which serves at address
// alone: memnet's own takes every address, and would hide that the bridge dials
// another one than it was given.
func dialOnly(ln *memnet.Listener, address string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if network != "tcp" || addr != address {
			return nil, fmt.Errorf("dial %s %s: only tcp %s is served", network, addr, address)
		}
		return ln.Dial(ctx, network, addr)
	}
}

// peerDial is ln's Dial for a fake that calls a server of the bridge, as
// Attendee's bot does. Its end has a send buffer (sendBuffer). The test's end
// closes the connection, whatever still waits on it.
func peerDial(t *testing.T, ln *memnet.Listener) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := ln.Dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		c := &sendBuffer{Conn: conn, more: make(chan struct{}, 1)}
		t.Cleanup(func() {
			_ = conn.Close()
			_ = c.Close()
		})
		go c.send()
		return c, nil
	}
}

// sendBuffer is an end of an in-memory connection that takes each write at once,
// as a socket's send buffer does. Without it a fake's write lasts until the
// bridge has read it: a test that writes first and then gives the bridge a time
// to answer would not count how long the bridge took to read.
type sendBuffer struct {
	net.Conn
	more chan struct{} // holds a token when send has something to look at

	mu     sync.Mutex
	queued [][]byte
	closed bool
}

func (c *sendBuffer) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, net.ErrClosed
	}
	c.queued = append(c.queued, slices.Clone(b))
	c.wake()
	return len(b), nil
}

// A write waits for nothing, so it has no deadline.
func (c *sendBuffer) SetWriteDeadline(time.Time) error { return nil }
func (c *sendBuffer) SetDeadline(at time.Time) error   { return c.SetReadDeadline(at) }

// Close ends the connection once the bridge has read what was written before,
// as the system does for a socket. A read under way ends at once.
func (c *sendBuffer) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.wake()
	return c.SetReadDeadline(time.Unix(1, 0))
}

func (c *sendBuffer) wake() {
	select {
	case c.more <- struct{}{}:
	default:
	}
}

// send writes what is queued, until the connection ends.
func (c *sendBuffer) send() {
	defer func() { _ = c.Conn.Close() }()
	for range c.more {
		c.mu.Lock()
		queued, closed := c.queued, c.closed
		c.queued = nil
		c.mu.Unlock()
		for _, b := range queued {
			if _, err := c.Conn.Write(b); err != nil {
				return
			}
		}
		if closed {
			return
		}
	}
}

// The addresses that a client dials for the URL of a server on a memnet
// listener.
const (
	memHTTPAddr = "memnet:80"
	memTLSAddr  = "memnet:443"
)

// memNames are what every address on the in-memory network has in it: a
// server's, and an end's of a connection. A log line that must name no address
// holds neither.
func memNames() []string { return []string{"memnet", "pipe"} }

// useDefaultTransport makes rt http.DefaultTransport until the test ends. No
// test of the package runs in parallel with another.
func useDefaultTransport(t testing.TB, rt http.RoundTripper) {
	t.Helper()
	old := http.DefaultTransport
	http.DefaultTransport = rt
	t.Cleanup(func() { http.DefaultTransport = old })
}

// memHTTP serves h on an in-memory listener and gives its URL. Until the test
// ends http.DefaultTransport, by which the bridge reads its instance's id and
// account and calls the Meet API, reaches that listener and nothing else. Call
// it inside a testing/synctest bubble: there a limit of the bridge's own, as
// the 5 s of the id's read, does not count a time in which the host stops the
// process.
func memHTTP(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	ln := memnet.Listen()
	tr := &http.Transport{DialContext: dialOnly(ln, memHTTPAddr)}
	useDefaultTransport(t, tr)
	srv := memServer(ln)(h)
	srv.Start()
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		srv.Close()
	})
	return srv.URL
}

// memLink is the fake Pi and the metadata server on an in-memory network
// (memnet), the Pi behind a lagRelay.
type memLink struct {
	pi       *linkPi
	md       *linkMetadata
	relay    *lagRelay
	metadata *http.Client
}

// startMemLink starts a memLink. Call it inside a testing/synctest bubble.
// The times a test measures there are the bubble's. A wait of the bridge or
// the link on a timer, a channel or the network lasts its full length in it,
// and the time in which the host runs none of the process's goroutines does
// not count. On the wall clock it did: a loaded host that stopped the bridge,
// the relay and the Pi together for 250 ms read as the bridge's silence. The
// time a goroutine computes or is in a system call does not count either:
// bubble and longestSilence judge it apart.
func startMemLink(t *testing.T) *memLink {
	t.Helper()
	return startMemLinkAs(t, linkPiName, nil)
}

// startMemLinkAs is startMemLink with the Pi's certificate for certName, and
// auto as the hello it sends each connection (nil: the test sends it).
func startMemLinkAs(t *testing.T, certName string, auto *call.Hello) *memLink {
	t.Helper()
	piNet, mdNet := memnet.Listen(), memnet.Listen()
	transport := &http.Transport{DialContext: dialOnly(mdNet, memHTTPAddr)}
	m := &memLink{
		pi:       startLinkPiOn(t, memServer(piNet), newLinkCA(t), certName, auto),
		md:       startLinkMetadataOn(t, memServer(mdNet)),
		relay:    startLagRelay(t, piNet),
		metadata: &http.Client{Transport: transport},
	}
	t.Cleanup(transport.CloseIdleConnections)
	return m
}

// join makes l dial the Pi, through the relay, and the metadata server.
func (m *memLink) join(l *linkClient) {
	l.pi.netDial, l.pi.metadata = dialOnly(m.relay.ln, memTLSAddr), m.metadata
}

// joinDirect is join with no relay, which reads what the Pi does not.
func (m *memLink) joinDirect(l *linkClient) {
	l.pi.netDial, l.pi.metadata = dialOnly(m.relay.pi, memTLSAddr), m.metadata
}
