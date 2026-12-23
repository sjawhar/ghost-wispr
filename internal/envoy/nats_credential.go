package envoy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"
)

// NATSCredential is the broker credential a session's NATS connection
// presents to a hub whose auth service admits it (legion's
// internal/cipher/natscallout): the session's broker access token in the
// CONNECT's token field and, in its signature field, a proof of the key the
// token is bound to over the nonce the server sent that one connection. The
// service admits such a connection as the session the token names, with that
// session's own grant (natsgrant.Session), where a connection presenting no
// credential becomes the hub's shared credential-free user.
// *brokertoken.Source is one: the token the session's HTTP calls present.
type NATSCredential interface {
	// Fresh is a token not yet due for renewal and its expiry, trading for
	// one where none is held.
	Fresh(ctx context.Context) (token string, expiry time.Time, err error)
	// RenewalAt is when the token held may be renewed; the zero time when
	// none is held.
	RenewalAt() time.Time
	// Held is the token held, renewed first when its renewal is due, and
	// true; with no token held it trades nothing and answers false.
	Held(ctx context.Context) (token string, held bool)
	// ConnectionProof is the proof of token's key over nonce.
	ConnectionProof(token, nonce string) (string, error)
	// Drop forgets token when it is the one held, so the next Fresh trades
	// for another, and reports whether it did.
	Drop(token string) bool
}

// placeholderJWT is the user JWT a CONNECT with a credential names: nats.go
// signs the server's nonce only for a connection that presents a user JWT or
// an nkey (connectProto), and the session signs it with its proof, so the
// CONNECT carries this placeholder; a server with no operator discards a
// CONNECT's JWT before it reads it, so the auth service is never sent it
// (legion's natscred.Session).
const placeholderJWT = "-"

// takeTimeout bounds the token a connection's dial waits for: nats.go dials
// holding its connection's lock, so a broker that does not answer fails that
// dial, and nats.go dials again, rather than stalling it.
const takeTimeout = 10 * time.Second

// defaultCredentialRetry is how long after a dial could not get a token each
// later dial fails at once with that failure, without asking the credential
// again: nats.go redials every two seconds while a connection is down, and
// each would otherwise ask the broker.
const defaultCredentialRetry = 30 * time.Second

// refusalsBeforeDrop is how many refusals of one token the hub's NATS makes
// before the session drops it and trades for another: one refusal can be the
// auth service's own outage, which a new token does not cure (legion's
// envoy-client, nats-credential.ts, REFUSALS_BEFORE_DROP).
const refusalsBeforeDrop = 2

// natsCredential is one session connection's use of its NATSCredential: the
// CONNECT's options, the token the dial of the connection being opened took
// and the one its CONNECT presented, the failure a dial is refused with inside
// retry, and the count of the hub's refusals.
type natsCredential struct {
	source NATSCredential
	logger *slog.Logger
	now    func() time.Time
	retry  time.Duration
	dialer net.Dialer

	mu          sync.Mutex
	pending     string   // the token the dial of the connection being opened took
	presented   string   // the token the last CONNECT signed for
	conn        net.Conn // the last connection dialled
	failedUntil time.Time
	failure     error
	refused     string // the token the refusals counted are of
	refusals    int    // the refusals counted of refused
	dropped     bool   // a token was dropped since a connection was last admitted
}

// newNATSCredential uses source for a session's connection; retry is the
// window after a failed token read (zero: defaultCredentialRetry).
func newNATSCredential(source NATSCredential, logger *slog.Logger, retry time.Duration) *natsCredential {
	if logger == nil {
		logger = slog.Default()
	}
	if retry <= 0 {
		retry = defaultCredentialRetry
	}
	return &natsCredential{source: source, logger: logger, now: time.Now, retry: retry, dialer: net.Dialer{Timeout: nats.DefaultTimeout}}
}

// options are the CONNECT's credential options: Dial as its dialer, the
// placeholder user JWT with sign as its signature, token as its token, and
// every refusal retried, not given up on, so a connection whose token lapsed
// while the broker was down connects again once a live one is traded.
// asyncError logs the connection's errors.
func (c *natsCredential) options() []nats.Option {
	return []nats.Option{
		nats.SetCustomDialer(c),
		nats.UserJWT(func() (string, error) { return placeholderJWT, nil }, c.sign),
		nats.TokenHandler(c.token),
		nats.IgnoreAuthErrorAbort(),
		nats.ErrorHandler(c.asyncError),
	}
}

// Dial opens the connection nats.go asks for, the first or a redial, only once
// it holds a token for that connection's CONNECT (take): with none, no socket
// opens and nats.go dials again later. Before it dials, it closes the
// connection it dialled last: nats.go dials only to replace that one, and it
// leaves the socket of a redial whose CONNECT failed open behind it
// (doReconnect), which would hold a descriptor at each refused or unsigned
// CONNECT until the garbage collector found it. The connection it returns
// reads the server's answer to its CONNECT against the token it took
// (handshakeConn).
func (c *natsCredential) Dial(network, address string) (net.Conn, error) {
	token, err := c.take()
	c.mu.Lock()
	abandoned := c.conn
	c.conn, c.pending = nil, token
	c.mu.Unlock()
	if abandoned != nil {
		_ = abandoned.Close()
	}
	if err != nil {
		return nil, err
	}
	conn, err := c.dialer.Dial(network, address)
	if err != nil {
		return nil, err
	}
	read := &handshakeConn{Conn: conn, credential: c, token: token}
	c.mu.Lock()
	c.conn = read
	c.mu.Unlock()
	return read, nil
}

// handshakeLineLimit is how much of one line a handshakeConn keeps: the lines
// it reads begin with what it looks for.
const handshakeLineLimit = 256

// handshakeConn is a connection a dial opened, which reads the server's answer
// to its CONNECT as nats.go reads it: once the connection has written its
// CONNECT, a PONG admits it (natsCredential.admitted), and an -ERR whose text
// begins "Authorization Violation", nats-server's refusal of a CONNECT's
// credential, refuses the token this connection's CONNECT presented
// (refusedAt). The refusal is so counted at the attempt that made it, against
// its own token: nats.go reports it to an error handler later, on another
// goroutine, by when a later dial may have taken another token. Bytes before
// the CONNECT, which nats.go rejects or reads as the server's INFO, any other
// -ERR, such as an admitted user's expiry, and bytes after the answer count
// for nothing.
type handshakeConn struct {
	net.Conn
	credential *natsCredential
	token      string
	connected  atomic.Bool // the CONNECT was written
	answered   atomic.Bool
	line       []byte // read between the two alone, by nats.go's one reader at a time
}

func (h *handshakeConn) Write(p []byte) (int, error) {
	n, err := h.Conn.Write(p)
	h.wrote(p[:n])
	return n, err
}

func (h *handshakeConn) Read(p []byte) (int, error) {
	n, err := h.Conn.Read(p)
	h.observe(p[:n])
	return n, err
}

// connectProto begins the first protocol line a client writes once it has
// read the server's INFO.
var connectProto = []byte("CONNECT ")

// wrote arms the reader once the connection has written its CONNECT, which
// nats.go writes first on it.
func (h *handshakeConn) wrote(data []byte) {
	if !h.connected.Load() && bytes.HasPrefix(data, connectProto) {
		h.connected.Store(true)
	}
}

// observe reads data, bytes the server sent, between the CONNECT and its
// answer.
func (h *handshakeConn) observe(data []byte) {
	if len(data) == 0 || !h.connected.Load() || h.answered.Load() {
		return
	}
	for _, b := range data {
		if b != '\n' {
			if len(h.line) < handshakeLineLimit {
				h.line = append(h.line, b)
			}
			continue
		}
		line := strings.ToLower(strings.TrimSpace(string(h.line)))
		h.line = h.line[:0]
		switch {
		case line == "pong":
			h.answered.Store(true)
			h.credential.admitted()
			return
		case strings.HasPrefix(line, "-err"):
			h.answered.Store(true)
			if text := strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "-err")), "'"); strings.HasPrefix(text, "authorization violation") {
				h.credential.refusedAt(h.token)
			}
			return
		}
	}
}

// credentialError is this package's own failure of a NATS connection's
// credential: its text is this package's and the broker client's, which
// withholds every credential, so a log prints it whole (describeNATSError).
type credentialError struct{ err error }

func (e *credentialError) Error() string { return e.err.Error() }
func (e *credentialError) Unwrap() error { return e.err }

// take is the token for one connection's CONNECT. After a read that failed,
// each take inside the retry window fails at once with that failure.
func (c *natsCredential) take() (string, error) {
	c.mu.Lock()
	if c.now().Before(c.failedUntil) {
		failure := c.failure
		c.mu.Unlock()
		return "", failure
	}
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), takeTimeout)
	defer cancel()
	token, _, err := c.source.Fresh(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		c.failedUntil = c.now().Add(c.retry)
		c.failure = &credentialError{fmt.Errorf("envoy: no broker token for the NATS connection: %w", err)}
		return "", c.failure
	}
	c.failedUntil, c.failure = time.Time{}, nil
	return token, nil
}

// sign is the CONNECT's signature over nonce: the proof of the key for the
// token the connection's dial took, which it keeps for token to answer.
// nats.go asks for the signature before the token, so the token sent is
// always the one the proof names. A server that sent no nonce runs no auth
// service, and gets no token: a CONNECT with no credential would be admitted
// there while the session believed it presented its own.
func (c *natsCredential) sign(nonce []byte) ([]byte, error) {
	if len(nonce) == 0 {
		return nil, &credentialError{errors.New("envoy: the NATS server sent no nonce to sign, so it runs no auth service and takes no broker token")}
	}
	c.mu.Lock()
	token := c.pending
	c.mu.Unlock()
	if token == "" {
		return nil, &credentialError{errors.New("envoy: the NATS connection's dial took no broker token")}
	}
	proof, err := c.source.ConnectionProof(token, string(nonce))
	if err != nil {
		return nil, &credentialError{fmt.Errorf("envoy: prove the NATS connection's key: %w", err)}
	}
	c.mu.Lock()
	c.presented = token
	c.mu.Unlock()
	return []byte(proof), nil
}

// token is the CONNECT's token: the one sign signed for.
func (c *natsCredential) token() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.presented
}

// natsErrorClasses are the NATS errors a credentialed connection reports by
// name: nats.go's own words for each, which no server text joins.
var natsErrorClasses = []error{
	nats.ErrAuthorization, nats.ErrAuthExpired, nats.ErrAuthRevoked, nats.ErrAccountAuthExpired,
	nats.ErrPermissionViolation, nats.ErrStaleConnection, nats.ErrMaxConnectionsExceeded,
	nats.ErrMaxAccountConnectionsExceeded, nats.ErrMaxSubscriptionsExceeded, nats.ErrSlowConsumer,
	nats.ErrConnectionClosed, nats.ErrNoServers, nats.ErrTimeout,
}

// errNATSServerText stands for an error of a credentialed connection whose
// text can be a server's.
var errNATSServerText = errors.New("nats: the hub answered an error; its text is withheld, since a server can repeat a connection's credential in it")

// describeNATSError is err as a credentialed connection's log or error may
// print it: nats.go puts a server's words into its errors (an -ERR line, the
// bytes its parser could not read), and a server can repeat the CONNECT's
// token or proof there, so no such text is printed. An error of a class
// natsErrorClasses names, by nats.go's sentinel or by the server's line it
// begins with, is that class's own words; this package's credential failures,
// the network's, the end of a stream and a context's are printed whole; any
// other is errNATSServerText, naming its Go type.
func describeNATSError(err error) error {
	if err == nil {
		return nil
	}
	text := strings.ToLower(err.Error())
	for _, class := range natsErrorClasses {
		if errors.Is(err, class) || strings.HasPrefix(text, class.Error()) {
			return class
		}
	}
	var credential *credentialError
	var network net.Error
	switch {
	case errors.As(err, &credential), errors.As(err, &network), errors.Is(err, io.EOF),
		errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	}
	return fmt.Errorf("%w (%T)", errNATSServerText, err)
}

// asyncError logs the connection's errors, described. The hub's refusals of
// the token are counted where they are read, at the attempt that made each
// (handshakeConn), not here: nats.go reports one here later, by when another
// dial may have taken another token.
func (c *natsCredential) asyncError(_ *nats.Conn, _ *nats.Subscription, err error) {
	c.logger.Warn("envoy: the session's NATS connection reported an error", "error", describeNATSError(err))
}

// refusedAt counts the hub's refusal of a CONNECT that presented token, as
// legion's envoy-client counts (brokerTokenRefusals): refusals are counted per
// token, and a token's second drops it, so a revoked token is not presented
// again until it lapses; and one token is dropped until a connection is
// admitted again, since an auth service that is away refuses every token, and
// costs one trade for the outage, never one every second refusal.
func (c *natsCredential) refusedAt(token string) {
	c.mu.Lock()
	if token != c.refused {
		c.refused, c.refusals = token, 0
	}
	c.refusals++
	drop := token != "" && c.refusals == refusalsBeforeDrop && !c.dropped
	droppedBefore := c.dropped
	c.mu.Unlock()
	if drop && c.source.Drop(token) {
		c.mu.Lock()
		c.dropped = true
		c.mu.Unlock()
		c.logger.Warn("envoy: the hub refused the session's broker token on NATS twice; trading for another")
		return
	}
	c.logger.Warn("envoy: the hub refused the session's broker token on NATS: its auth service is away, or the token was revoked; the connection keeps redialling",
		"dropped_before", droppedBefore)
}

// refusedCredential reports whether described, a described NATS error, is the
// hub's refusal of the credential a CONNECT presented.
func refusedCredential(described error) bool {
	return errors.Is(described, nats.ErrAuthorization)
}

// refusedAtOpen drops the token an open's CONNECT presented, which the hub
// refused: the open fails, and the voice's retries, with their own backoff,
// open again with this credential's source, so one refusal drops the token
// rather than present one the broker ended at each retry until it lapses.
func (c *natsCredential) refusedAtOpen() {
	if token := c.token(); token != "" && c.source.Drop(token) {
		c.logger.Warn("envoy: the hub refused the session's broker token at its open; trading for another")
	}
}

// admitted starts the count of refusals over, and allows a drop again: a
// connection presenting the token was admitted.
func (c *natsCredential) admitted() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refused, c.refusals, c.dropped = "", 0, false
}

// keptConn is the connection a keeper holds to the token held: *nats.Conn.
type keptConn interface {
	IsConnected() bool
	ForceReconnect() error
}

// keep holds conn to the token the credential holds, so the hub need not end
// the user it admitted for a token the session has moved off: it wakes at the
// credential's renewal moment, and at least every retry window, reads the
// token held (Held, which renews it first when due and trades nothing with no
// token held), and reconnects conn when conn is connected and that is a token
// conn has not presented, whether this renewal landed it or the session's
// HTTP calls did. A conn that is not connected is left to its redial, whose
// dial takes the token held (take): a reconnect forced there would end the
// connection that redial is opening, as soon as the hub admits it. So conn's
// state is read before the token it presented: nats.go holds conn through a
// redial's dial and CONNECT, so a conn that reads connected has signed for
// the token it presented. A renewal that fails leaves conn on the token it
// has, and the credential's backoff sets the next renewal. This is best
// effort: a broker that cannot renew leaves conn on its token until the hub
// ends the user it admitted for it, at the token's expiry or ten minutes
// after it admitted it, and nats.go then redials with the token held, or none
// and no CONNECT. It returns when stop closes or life ends.
func (c *natsCredential) keep(life context.Context, stop <-chan struct{}, conn keptConn) {
	for {
		wait := c.retry
		if at := c.source.RenewalAt(); !at.IsZero() {
			wait = min(max(time.Until(at), 0), c.retry)
		}
		timer := time.NewTimer(wait)
		select {
		case <-stop:
			timer.Stop()
			return
		case <-timer.C:
		}
		token, held := c.source.Held(life)
		if life.Err() != nil {
			return
		}
		if !held || token == "" || !conn.IsConnected() || token == c.token() {
			continue
		}
		select {
		case <-stop:
			return
		default:
		}
		if err := conn.ForceReconnect(); err != nil {
			c.logger.Warn("envoy: could not move the NATS connection to the broker token held", "error", describeNATSError(err))
		}
	}
}
