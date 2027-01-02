// Package natsdial opens the NATS connection of Envoy's native session library. Connect is one dial
// over every server that the caller names and every address that each host resolves to, and it ends
// with the caller's context. Whether and when to dial again is the caller's choice.
//
// # One bound
//
// nats.go bounds no dial as a whole: it looks a host up without a deadline, divides a timeout over the
// host's addresses, and gives each server's handshake a deadline of its own, all on the wall clock. So
// this package looks the hosts up and dials their addresses itself, and sets nats.go's timeout to the
// longest there is. The context alone bounds the dial, on whatever clock it was made. Its end closes
// the socket of a handshake and fails the dial at once. A context that never ends sets no bound.
//
// A lookup or an address's dial that ignores its context can outlive Connect. A connection that it
// still brings is closed.
//
// A server that closes early fails at once, and the dial goes on with the next server, not with the
// next address of the same host. Once a server connects, its socket alone is open.
//
// # The error
//
// A dial that connects no server fails with "could not connect to NATS at the server: <class>", or "at
// the N servers" for a list of N. The class is natsconn.ConnectionClass's of the failure, which is the
// context's error once that has ended. No part of a URL prints, since a URL can carry a credential and
// its host can be a piece of one. The failure stays beneath the words for errors.Is and errors.As.
// Where the last server refused the TCP connection, nats.go says nats.ErrNoServers alone, so the
// refusal is joined to it.
//
// # The connection
//
// The end of the context does not touch a connection that Connect has returned. The connection does not
// reconnect by itself, whatever the caller's options say: it closes once it is lost, and also when a
// reconnect is forced on it.
package natsdial

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net"
	"slices"
	"sync"

	"github.com/nats-io/nats.go"

	"github.com/sjawhar/envoy/natsconn"
	"github.com/sjawhar/envoy/natsurl"
)

// Resolver looks a server's host up, as *net.Resolver does. It must end its lookup once ctx ends.
type Resolver interface {
	LookupHost(ctx context.Context, host string) (addrs []string, err error)
}

// Dialer dials one address, as *net.Dialer does. It must end its dial once ctx ends.
type Dialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
}

// Options are what Connect dials with. Each zero value is the real one: net.DefaultResolver and a zero
// net.Dialer.
//
// NATS are the caller's options for the connection. Connect replaces what they set of the servers, the dialer
// (nats.SetCustomDialer; a caller's own dialer goes in Dialer), nats.SkipHostLookup, nats.Timeout,
// nats.RetryOnFailedConnect and the reconnects.
type Options struct {
	Resolver Resolver
	Dialer   Dialer
	NATS     []nats.Option
}

// Connect dials servers, NATS server URLs, once and returns the first connection that connects, with
// opts.NATS applied to it. The dial, with every lookup, every address and every server's handshake, ends
// when ctx ends. Connect refuses a list with no server in it, and a URL nats.go would read other than as
// written (natsurl.CheckEntries), by its position, before it dials.
func Connect(ctx context.Context, servers []string, opts Options) (*nats.Conn, error) {
	dialled, position, why := natsurl.CheckEntries(servers)
	if why != "" {
		return nil, fmt.Errorf("natsdial: NATS server URL %d of %d cannot be read: %s", position, len(servers), why)
	}
	if len(dialled) == 0 {
		return nil, errors.New("natsdial: no NATS server URL to dial")
	}
	options := nats.GetDefaultOptions()
	for _, option := range opts.NATS {
		if option == nil {
			continue
		}
		if err := option(&options); err != nil {
			return nil, fmt.Errorf("natsdial: a NATS option failed: %w", natsconn.ConnectionError(err))
		}
	}
	d := &dial{
		ctx: ctx, randomize: !options.NoRandomize,
		resolver: cmp.Or[Resolver](opts.Resolver, net.DefaultResolver), dialer: cmp.Or[Dialer](opts.Dialer, &net.Dialer{}),
	}
	options.Url = ""
	options.Servers = dialled
	options.CustomDialer = d
	options.SkipHostLookup = true
	options.Timeout = math.MaxInt64
	options.RetryOnFailedConnect = false
	options.AllowReconnect = false
	options.MaxReconnect = 0
	conn, err := d.connect(options)
	if err != nil {
		at := "the server"
		if n := len(dialled); n > 1 {
			at = fmt.Sprintf("the %d servers", n)
		}
		return nil, fmt.Errorf("could not connect to NATS at %s: %w", at, natsconn.ConnectionError(err))
	}
	return conn, nil
}

var errOver = errors.New("natsdial: the dial is over")

type dial struct {
	ctx       context.Context
	resolver  Resolver
	dialer    Dialer
	randomize bool

	mu     sync.Mutex
	over   bool
	open   net.Conn
	failed error
}

func (d *dial) connect(options nats.Options) (*nats.Conn, error) {
	type connected struct {
		conn *nats.Conn
		err  error
	}
	done := make(chan connected, 1)
	go func() {
		conn, err := options.Connect()
		done <- connected{conn: conn, err: err}
	}()
	select {
	case got := <-done:
		open := d.end()
		if got.err == nil {
			return got.conn, nil
		}
		closeSocket(open)
		return nil, cmp.Or(d.ctx.Err(), d.explained(got.err))
	case <-d.ctx.Done():
		closeSocket(d.end())
		go func() {
			if late := <-done; late.conn != nil {
				late.conn.Close()
			}
		}()
		return nil, d.ctx.Err()
	}
}

func (d *dial) end() (open net.Conn) {
	d.mu.Lock()
	defer d.mu.Unlock()
	open, d.open, d.over = d.open, nil, true
	return open
}

func closeSocket(conn net.Conn) {
	if conn != nil {
		_ = conn.Close()
	}
}

func (d *dial) explained(err error) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if errors.Is(err, nats.ErrNoServers) && d.failed != nil {
		return errors.Join(d.failed, err)
	}
	return err
}

func (d *dial) Dial(network, address string) (net.Conn, error) {
	d.mu.Lock()
	previous, over := d.open, d.over
	d.open = nil
	d.mu.Unlock()
	if over {
		return nil, errOver
	}
	closeSocket(previous)
	conn, err := d.reach(network, address)
	d.mu.Lock()
	defer d.mu.Unlock()
	if err != nil {
		d.failed = err
		return nil, err
	}
	if d.over {
		_ = conn.Close()
		return nil, errOver
	}
	d.open = conn
	return conn, nil
}

func (d *dial) reach(network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	addrs := []string{host}
	if net.ParseIP(host) == nil {
		resolved, err := d.resolver.LookupHost(d.ctx, host)
		if err != nil {
			return nil, err
		}
		if len(resolved) == 0 {
			return nil, &net.DNSError{Err: "no address for the host", Name: host, IsNotFound: true}
		}
		addrs = resolved
		if d.randomize {
			addrs = slices.Clone(resolved)
			rand.Shuffle(len(addrs), func(i, j int) { addrs[i], addrs[j] = addrs[j], addrs[i] })
		}
	}
	var last error
	for _, addr := range addrs {
		conn, err := d.dialer.DialContext(d.ctx, network, net.JoinHostPort(addr, port))
		if err == nil {
			return conn, nil
		}
		last = err
		if d.ctx.Err() != nil {
			break
		}
	}
	return nil, last
}
