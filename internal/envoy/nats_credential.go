package envoy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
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
	// ConnectionProof is the proof of token's key over nonce.
	ConnectionProof(token, nonce string) (string, error)
	// Drop forgets token, so the next Fresh trades for another.
	Drop(token string)
}

// placeholderJWT is the user JWT a CONNECT with a credential names: nats.go
// signs the server's nonce only for a connection that presents a user JWT or
// an nkey (connectProto), and the session signs it with its proof, so the
// CONNECT carries this placeholder; a server with no operator discards a
// CONNECT's JWT before it reads it, so the auth service is never sent it
// (legion's natscred.Session).
const placeholderJWT = "-"

// signTimeout bounds the token a CONNECT's signature waits for: nats.go signs
// inside its connect, so a broker that does not answer fails that connect,
// and nats.go dials again, rather than stalling it.
const signTimeout = 10 * time.Second

// natsCredentialRetry is how long after a CONNECT could not get a token each
// later CONNECT fails at once with that failure, without asking the
// credential again: nats.go redials every two seconds while a connection is
// down, and each would otherwise ask the broker. A test shortens it.
var natsCredentialRetry = 30 * time.Second

// natsCredential is one session connection's use of its NATSCredential: the
// CONNECT's options, the token the last CONNECT presented, the failure a
// CONNECT is refused with inside natsCredentialRetry, and the count of the
// hub's refusals of one token.
type natsCredential struct {
	source NATSCredential
	logger *slog.Logger
	now    func() time.Time
	retry  time.Duration

	mu          sync.Mutex
	presented   string
	failedUntil time.Time
	failure     error
	refused     string // the token the last refusal was of
	refusals    int    // the refusals in a row of refused
}

func newNATSCredential(source NATSCredential, logger *slog.Logger) *natsCredential {
	if logger == nil {
		logger = slog.Default()
	}
	return &natsCredential{source: source, logger: logger, now: time.Now, retry: natsCredentialRetry}
}

// options are the CONNECT's credential options: the placeholder user JWT with
// sign as its signature, token as its token, and every refusal retried, not
// given up on, so a connection whose token lapsed while the broker was down
// connects again once a live one is traded. asyncError counts the hub's
// refusals.
func (c *natsCredential) options() []nats.Option {
	return []nats.Option{
		nats.UserJWT(func() (string, error) { return placeholderJWT, nil }, c.sign),
		nats.TokenHandler(c.token),
		nats.IgnoreAuthErrorAbort(),
		nats.ErrorHandler(c.asyncError),
	}
}

// sign is the CONNECT's signature over nonce: the proof of the key for the
// token the CONNECT presents, which it takes here, once, and keeps for token
// to answer. nats.go asks for the signature before the token, so a renewal
// between the two can never send a token the proof does not name. A server
// that sent no nonce runs no auth service, and gets no token: a CONNECT with
// no credential would be admitted there while the session believed it
// presented its own.
func (c *natsCredential) sign(nonce []byte) ([]byte, error) {
	if len(nonce) == 0 {
		return nil, errors.New("envoy: the NATS server sent no nonce to sign, so it runs no auth service and takes no broker token")
	}
	c.mu.Lock()
	if c.now().Before(c.failedUntil) {
		failure := c.failure
		c.mu.Unlock()
		return nil, failure
	}
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), signTimeout)
	defer cancel()
	token, _, err := c.source.Fresh(ctx)
	if err != nil {
		failure := fmt.Errorf("envoy: no broker token for the NATS connection: %w", err)
		c.mu.Lock()
		c.failedUntil, c.failure = c.now().Add(c.retry), failure
		c.mu.Unlock()
		return nil, failure
	}
	proof, err := c.source.ConnectionProof(token, string(nonce))
	if err != nil {
		return nil, fmt.Errorf("envoy: prove the NATS connection's key: %w", err)
	}
	c.mu.Lock()
	c.presented, c.failedUntil, c.failure = token, time.Time{}, nil
	c.mu.Unlock()
	return []byte(proof), nil
}

// token is the CONNECT's token: the one sign signed for.
func (c *natsCredential) token() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.presented
}

// withheld is err, or an error of its text with each copy of the token the
// last CONNECT presented replaced by "(withheld)" where it holds one: a
// server's -ERR line reaches the session's log in the error nats.go reports,
// and no text of the session prints its token.
func (c *natsCredential) withheld(err error) error {
	if err == nil {
		return nil
	}
	token := c.token()
	if text := err.Error(); token != "" && strings.Contains(text, token) {
		return errors.New(strings.ReplaceAll(text, token, "(withheld)"))
	}
	return err
}

// asyncError reads the connection's errors for the hub's refusals of a
// CONNECT (nats.ErrAuthorization): a token refused on two connections in a
// row, as one the broker ended, is dropped, so the next CONNECT presents
// another rather than this one until it lapses. One refusal drops nothing:
// the auth service refuses a live token too while it cannot reach the broker.
func (c *natsCredential) asyncError(_ *nats.Conn, _ *nats.Subscription, err error) {
	if !errors.Is(err, nats.ErrAuthorization) {
		return
	}
	c.mu.Lock()
	token := c.presented
	if token != "" && token == c.refused {
		c.refusals++
	} else {
		c.refused, c.refusals = token, 1
	}
	drop := token != "" && c.refusals >= 2
	if drop {
		c.refused, c.refusals = "", 0
	}
	c.mu.Unlock()
	if !drop {
		c.logger.Warn("envoy: the hub refused the session's NATS connection", "error", c.withheld(err))
		return
	}
	c.logger.Warn("envoy: the hub refused the session's broker token twice; trading for another", "error", c.withheld(err))
	c.source.Drop(token)
}

// refusedAtOpen drops the token an open's CONNECT presented, which the hub
// refused: the open fails, and the voice's retries, with their own backoff,
// open again with this credential's source, so one refusal drops the token
// rather than present one the broker ended at each retry until it lapses.
func (c *natsCredential) refusedAtOpen() {
	token := c.token()
	if token == "" {
		return
	}
	c.logger.Warn("envoy: the hub refused the session's broker token at its open; trading for another")
	c.source.Drop(token)
}

// admitted starts the count of refusals over: a connection presenting the
// token was admitted.
func (c *natsCredential) admitted() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refused, c.refusals = "", 0
}

// keep moves conn to each token the credential renews, before the token conn
// presented lapses and the hub ends the user it admitted for it: it wakes at
// the credential's renewal moment, takes a fresh token, which waits for the
// renewal, and reconnects conn when that is not the token presented. A renewal
// that fails leaves conn on the token it has, and the credential's own backoff
// sets the next wake. With no token held it trades nothing: the next CONNECT
// does. The hub's ending of a user is the floor under all of it, since nats.go
// then redials with the token held. It returns when stop closes.
func (c *natsCredential) keep(life context.Context, stop <-chan struct{}, conn *nats.Conn) {
	for {
		at := c.source.RenewalAt()
		wait := c.retry
		if !at.IsZero() {
			wait = max(time.Until(at), 0)
		}
		timer := time.NewTimer(wait)
		select {
		case <-stop:
			timer.Stop()
			return
		case <-timer.C:
		}
		if at.IsZero() {
			continue
		}
		token, _, err := c.source.Fresh(life)
		if err != nil {
			if life.Err() != nil {
				return
			}
			continue
		}
		if token != c.token() {
			if err := conn.ForceReconnect(); err != nil {
				c.logger.Warn("envoy: could not move the NATS connection to the renewed broker token", "error", err)
			}
		}
	}
}
