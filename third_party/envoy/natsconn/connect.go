package natsconn

import (
	"cmp"
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
)

type DialFunc func(ctx context.Context, network, address string) (net.Conn, error)

func (d DialFunc) Dial(network, address string) (net.Conn, error) {
	return d(context.Background(), network, address)
}

// Connect is nats.Connect whose connect timeout also ends a TLS handshake that a wss:// server
// never answers, at the first connect and at each reconnect: nats.go waits for that one without
// end. A wss:// server is dialled with a dialer of this package, which shares the timeout between
// the addresses of a host name, or with the caller's own, which must leave the handshake to
// nats.go and whose connections must take a second Close. Any other server is dialled as
// nats.Connect does.
//
// The client holds one connection to a wss:// server at most, and none once Connect has returned
// an error. An option may copy the Opts of another client: each client dials for itself. So
// Connect takes the dial function out of a CustomDialer that is or embeds a ClientDialer, for a
// nats:// server too.
func Connect(urls string, options ...nats.Option) (*nats.Conn, error) {
	client := &ClientDialer{}
	conn, err := nats.Connect(urls, append(slices.Clip(options), client.serve)...)
	if err != nil {
		client.CloseLast()
	}
	return conn, err
}

// ClientDialer is the dialer of one client. nats.go leaves a connection open when its TLS
// handshake, its WebSocket upgrade or, on a reconnect, its login failed, and dials the next one
// beside it. It dials only when the client has no connection in use, so each dial here first
// closes what the last one left. nats.go may have closed that connection itself, so each one that
// the dial function makes must take a second Close. Two clients that shared one ClientDialer would
// close each other's connection.
type ClientDialer struct {
	dial DialFunc
	last net.Conn
}

// NewClientDialer returns a dialer that dials with dial for one client.
func NewClientDialer(dial DialFunc) *ClientDialer { return &ClientDialer{dial: dial} }

// Dial closes the connection of the last dial, and dials.
func (d *ClientDialer) Dial(network, address string) (net.Conn, error) {
	d.CloseLast()
	conn, err := d.dial.Dial(network, address)
	if err != nil {
		return nil, err
	}
	d.last = conn
	return conn, nil
}

// CloseLast closes the connection of the last dial. It is for a client whose connect returned an
// error, which nats.go forgets with its connection open.
func (d *ClientDialer) CloseLast() {
	if d.last != nil {
		_ = d.last.Close()
		d.last = nil
	}
}

func (d *ClientDialer) forAnotherClient() nats.CustomDialer { return d.dial }

var errOwnHandshake = errors.New("natsconn: a dialer that makes the TLS handshake itself cannot reach a wss:// server, since nats.go then never reads from the connection")

func (d *ClientDialer) serve(o *nats.Options) error {
	own, ok := o.CustomDialer.(interface{ SkipTLSHandshake() bool })
	ownHandshake := ok && own.SkipTLSHandshake()
	if one, ok := o.CustomDialer.(interface{ forAnotherClient() nats.CustomDialer }); ok {
		o.CustomDialer = one.forAnotherClient()
	}
	if !overTLSWebSocket(o.Url) && !slices.ContainsFunc(o.Servers, overTLSWebSocket) {
		return nil
	}
	if ownHandshake {
		return errOwnHandshake
	}
	timeout := cmp.Or(o.Timeout, nats.DefaultTimeout)
	if custom := o.CustomDialer; custom != nil {
		d.dial = WithHandshakeDeadline(func(_ context.Context, network, address string) (net.Conn, error) {
			return custom.Dial(network, address)
		}, timeout)
	} else {
		dialer := cmp.Or(o.Dialer, &net.Dialer{Timeout: timeout})
		d.dial = WithHandshakeDeadline(dialer.DialContext, timeout)
		o.SkipHostLookup = true
	}
	o.CustomDialer = d
	return nil
}

func overTLSWebSocket(server string) bool {
	return strings.HasPrefix(strings.ToLower(server), "wss://")
}

// WithHandshakeDeadline is dial with a deadline of timeout on each connection it makes. nats.go
// sets its own once the TLS handshake of a wss:// connection has ended, and clears it once the
// client is connected.
func WithHandshakeDeadline(dial DialFunc, timeout time.Duration) DialFunc {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
			_ = conn.Close()
			return nil, err
		}
		return conn, nil
	}
}
