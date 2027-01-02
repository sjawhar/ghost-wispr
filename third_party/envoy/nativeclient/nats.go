package nativeclient

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/sjawhar/envoy/clock"
	"github.com/sjawhar/envoy/internal/buildversion"
	"github.com/sjawhar/envoy/internal/connend"
	"github.com/sjawhar/envoy/listenerwire/native"
	"github.com/sjawhar/envoy/natsconn"
	"github.com/sjawhar/envoy/natsdial"
)

// NATSConfig is what NATS dials the connections of a session with. Servers are the URLs of the NATS servers.
// Session is the session's id, the same as in its Config. Name is the host's name for the connections: the
// server lists each one by it, with this program's build behind it where the program names one. Resolver and
// Dialer are those of natsdial.Options, the real ones where they are nil. Drops counts what the connections
// drop, where it is not nil.
//
// NoRoles says that the host takes no roles, as one whose sign-in has no right to them. The connections then do not
// subscribe to the answers of the role service, and refuse a call to it. Such a host names no role in its Config and
// never calls Claim: each try would fail, and the session would go on trying.
type NATSConfig struct {
	Servers  []string
	Session  string
	Name     string
	Resolver natsdial.Resolver
	Dialer   natsdial.Dialer
	Drops    *NATSDrops
	NoRoles  bool
}

// NATSDrops counts the messages that the connections of a session took from NATS and dropped.
type NATSDrops struct{ answers, frames atomic.Uint64 }

// Answers is how many messages came to a reply address of the session and answered no open request.
func (d *NATSDrops) Answers() uint64 { return d.answers.Load() }

// Frames is how many live texts of session mail came for a session that takes none. They are no pushes.
func (d *NATSDrops) Frames() uint64 { return d.frames.Load() }

// NATS dials the connections of a session to NATS, under the options of each one's Rights.
//
// A dial is one try over all the servers, since a Session dials again by itself. It ends when its context
// does, which a Session gives Times.Dial.
//
// A connection never reconnects. It has ended when it breaks, and also when a holder of the nats.Conn
// forces a reconnect, since its subscriptions then missed what came meanwhile. Where that happens before
// the dial has the server's word for the subscriptions, the dial fails, and its error alone says so.
// Every later end is told by Events.Lost, also one that comes before the dial returns. No error of a
// dial or of a loss holds a part of a server's URL.
//
// A connection that goes silent is given up after a minute, well before the session stops counting as
// live. What NATS refuses on it goes to Events.Failed. Options of the Rights can change both.
//
// The two services answer below two prefixes, and nats.go's own requests know one for each connection.
// So each answer has an address of its own, and only the first message there counts. A role call names
// the address. The read service works it out from the session and the request's id, so that nobody can
// have an answer sent elsewhere, and a request to it names none.
func NATS(c NATSConfig) Dial {
	name := c.Name
	if build := buildversion.ConnectionBuild(); build != "" {
		name += " " + build
	}
	if c.Drops == nil {
		c.Drops = new(NATSDrops)
	}
	return func(ctx context.Context, rights Rights, events Events) (Connection, error) {
		live, err := native.SessionLiveSubject(c.Session, rights.Context)
		if err != nil {
			return nil, fmt.Errorf("nativeclient: %w", err)
		}
		replies, err := native.SessionReplyPrefix(c.Session, rights.Context)
		if err != nil {
			return nil, fmt.Errorf("nativeclient: %w", err)
		}
		conn, err := natsdial.Connect(ctx, c.Servers, natsdial.Options{
			Resolver: c.Resolver, Dialer: c.Dialer,
			NATS: slices.Concat(
				[]nats.Option{
					nats.PingInterval(20 * time.Second), nats.MaxPingsOutstanding(2),
					nats.ErrorHandler(func(_ *nats.Conn, _ *nats.Subscription, err error) {
						if !errors.Is(err, nats.ErrPermissionViolation) {
							err = natsconn.ConnectionError(err)
						}
						events.Failed(err)
					}),
				},
				rights.NATS,
				[]nats.Option{nats.Name(name)},
			),
		})
		if err != nil {
			return nil, err
		}
		n := &natsConnection{
			conn: conn, catchup: replies + "." + native.CatchupReplyToken + ".", push: events.Push, live: events.Live, failed: events.Failed, drops: c.Drops,
			open: map[string]chan<- natsAnswer{}, queued: make(chan struct{}, 1), over: make(chan struct{}),
		}
		if !c.NoRoles {
			n.roles = replies + "." + native.RoleReplyToken + "."
		}
		if err := n.subscribe(ctx, live); err != nil {
			conn.Close()
			return nil, fmt.Errorf("nativeclient: NATS did not take the session's subscriptions: %w", natsconn.ConnectionError(err))
		}
		go n.publish()
		connend.AtCloseOrReconnect(conn, func() {
			why := cmp.Or(conn.LastError(), nats.ErrConnectionClosed)
			if n.end() {
				events.Lost(natsconn.ConnectionError(why))
			}
		})
		return n, nil
	}
}

var errNATSOver = errors.New("nativeclient: the connection has ended")

type natsConnection struct {
	conn           *nats.Conn
	roles, catchup string
	push           func([]byte)
	live           func(nats.Header, []byte)
	failed         func(error)
	drops          *NATSDrops
	queued         chan struct{}
	over           chan struct{}

	mu    sync.Mutex
	open  map[string]chan<- natsAnswer
	queue []*natsRequest
}

type natsAnswer struct {
	body []byte
	err  error
}

func (n *natsConnection) subscribe(ctx context.Context, live string) error {
	if _, err := n.conn.Subscribe(live, n.pushed); err != nil {
		return err
	}
	for _, replies := range []string{n.roles, n.catchup} {
		if replies == "" {
			continue
		}
		if _, err := n.conn.Subscribe(replies+"*", n.answered); err != nil {
			return err
		}
	}
	shown, release := clock.WithShownDeadline(ctx)
	defer release()
	if err := n.conn.FlushWithContext(shown); err != nil {
		return cmp.Or(n.conn.LastError(), err)
	}
	if err := n.conn.LastError(); errors.Is(err, nats.ErrPermissionViolation) || errors.Is(err, nats.ErrMaxSubscriptionsExceeded) {
		return err
	}
	return nil
}

func (n *natsConnection) pushed(m *nats.Msg) {
	if n.ended() {
		return
	}
	switch _, stored := m.Header[native.HeaderNatsStream]; {
	case !stored:
		n.push(m.Data)
	case n.live != nil:
		n.live(m.Header, m.Data)
	default:
		n.drops.frames.Add(1)
	}
}

func (n *natsConnection) answered(m *nats.Msg) {
	answer := natsAnswer{body: m.Data}
	if len(m.Data) == 0 && m.Header.Get("Status") == "503" {
		answer.err = ErrNoAnswer
	}
	if !n.settle(m.Subject, answer) {
		n.drops.answers.Add(1)
	}
}

func (n *natsConnection) settle(address string, answer natsAnswer) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	request, open := n.open[address]
	if open {
		delete(n.open, address)
		request <- answer
	}
	return open
}

func (n *natsConnection) Send(subject string, header nats.Header, body []byte, id string) (Pending, error) {
	m := &nats.Msg{Subject: subject, Header: header, Data: body}
	var address string
	switch {
	case strings.HasPrefix(subject, native.RoleServicePrefix) && n.roles == "":
		return nil, fmt.Errorf("nativeclient: %q is a subject of the role service, and this host takes no roles (NATSConfig.NoRoles)", subject)
	case strings.HasPrefix(subject, native.RoleServicePrefix):
		address = n.roles + id
		m.Reply = address
	case strings.HasPrefix(subject, native.CatchupPrefix):
		address = n.catchup + id
	default:
		return nil, fmt.Errorf("nativeclient: %q is a subject of neither the role service nor the read service", subject)
	}
	answer := make(chan natsAnswer, 1)
	r := &natsRequest{n: n, m: m, address: address, answer: answer}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.ended() {
		return nil, errNATSOver
	}
	n.open[address] = answer
	n.queue = append(n.queue, r)
	select {
	case n.queued <- struct{}{}:
	default:
	}
	return r, nil
}

func (n *natsConnection) publish() {
	for {
		select {
		case <-n.queued:
		case <-n.over:
			return
		}
		n.mu.Lock()
		batch := n.queue
		n.queue = nil
		n.mu.Unlock()
		for _, r := range batch {
			if err := n.conn.PublishMsg(r.m); err != nil {
				err = fmt.Errorf("nativeclient: the request cannot be sent: %w", err)
				if n.settle(r.address, natsAnswer{err: err}) {
					n.failed(err)
				}
			}
		}
	}
}

func (n *natsConnection) ended() bool {
	select {
	case <-n.over:
		return true
	default:
		return false
	}
}

func (n *natsConnection) end() (first bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.ended() {
		return false
	}
	close(n.over)
	clear(n.open)
	n.queue = nil
	go n.conn.Close()
	return true
}

// Close returns at once. nats.go's own Close, which waits for a write that is stuck, for a minute at
// most, goes on behind it.
func (n *natsConnection) Close() { n.end() }

type natsRequest struct {
	n       *natsConnection
	m       *nats.Msg
	address string
	answer  <-chan natsAnswer
}

func (r *natsRequest) Answer(ctx context.Context) ([]byte, error) {
	var ended error
	select {
	case answer := <-r.answer:
		return answer.body, answer.err
	case <-ctx.Done():
		ended = ErrNoAnswer
	case <-r.n.over:
		ended = errNATSOver
	}
	r.n.mu.Lock()
	delete(r.n.open, r.address)
	r.n.mu.Unlock()
	select {
	case answer := <-r.answer:
		return answer.body, answer.err
	default:
		return nil, ended
	}
}
