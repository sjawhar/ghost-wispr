// Package memnet is an in-memory network for tests: a listener whose
// connections are net.Pipe pairs. A goroutine blocked on one is durably
// blocked inside a testing/synctest bubble, as one blocked on a socket is not,
// so a bubble's fake clock can move while a client and a server wait on each
// other. A bubble that uses a listener must make it inside the bubble.
package memnet

import (
	"context"
	"net"
	"sync"
)

// Listener hands each Dial's server end to Accept.
type Listener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

// Listen makes a listener.
func Listen() *Listener {
	return &Listener{conns: make(chan net.Conn), closed: make(chan struct{})}
}

// Accept returns the server end of the next Dial, or net.ErrClosed once the
// listener is closed.
func (l *Listener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

// Close stops Accept and Dial.
func (l *Listener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

// Addr is the listener's address: every Dial reaches it, whatever address it
// is given.
func (l *Listener) Addr() net.Addr { return addr{} }

// Dial connects to the listener, as a net.Dialer's DialContext does; network
// and address are not read.
func (l *Listener) Dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.closed:
		_, _ = client.Close(), server.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_, _ = client.Close(), server.Close()
		return nil, ctx.Err()
	}
}

type addr struct{}

func (addr) Network() string { return "memnet" }
func (addr) String() string  { return "memnet" }
