package natscred

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/sjawhar/envoy/internal/cipherclient"
)

type Keeper interface {
	Keep(ctx context.Context, nc *nats.Conn)
	// Failed takes the error of a connection that was never made, which nats.go gives to the caller of
	// Connect alone.
	Failed(err error)
}

func untilClosed(ctx context.Context, nc *nats.Conn) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	closed := nc.StatusChanged(nats.CLOSED)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		select {
		case <-closed:
			cancel()
		case <-ctx.Done():
		}
	}()
	if nc.IsClosed() {
		cancel()
	}
	return ctx, func() {
		cancel()
		<-watched
		nc.RemoveStatusListener(closed)
	}
}

const placeholderJWT = "-"

const signTimeout = 10 * time.Second

// Session is the credential of client's session: each login presents the client's token with a proof
// of its key, and the Keeper reconnects the connection with each renewed token but one that names
// the problem cipherclient.PathTryAgain or PathAnotherList, which the hub refuses now. When the server
// refuses a token for the second time, the client drops it and trades for another, once until the
// server admits the session, and it is told of each admission (cipherclient.Client.Admitted).
//
// The option learns of both from ConnectedCB, ReconnectedCB and ReconnectErrCB, and calls the handler
// that each holds already, so a host sets its own handlers of these three before it applies the
// option. nats.go tells a refused first connection to the caller of Connect alone, unless it retries
// that connection (RetryOnFailedConnect), so a caller that connects again gives the error to the
// Keeper's Failed first. For a list of servers it tells the last one's error alone, so such a caller
// connects to one server at a time. A connection that ends without the server's refusal counts as none.
func Session(client *cipherclient.Client) (nats.Option, Keeper) {
	credential := &sessionCredential{
		key:      client.Key(),
		current:  client.Token,
		run:      client.Run,
		renewal:  client.RenewalAt,
		now:      client.Now,
		drop:     client.Drop,
		admitted: client.Admitted,
	}
	return credential.option(), credential
}

const refusalsBeforeDrop = 2

type sessionCredential struct {
	key      *ecdsa.PrivateKey
	current  func(context.Context) (*cipherclient.Token, error)
	run      func(context.Context, func(context.Context, *cipherclient.Token) error) error
	renewal  func(*cipherclient.Token) time.Time
	now      func() time.Time
	drop     func(*cipherclient.Token)
	admitted func()

	mu        sync.Mutex
	presented *cipherclient.Token
	refusals  sessionRefusals
}

type sessionRefusals struct {
	token     string
	count     int
	dropped   bool
	askFailed error
	askAgain  time.Time
}

func (c *sessionCredential) option() nats.Option {
	return allOf(
		nats.UserJWT(func() (string, error) { return placeholderJWT, nil }, c.sign),
		nats.TokenHandler(c.token),
		nats.IgnoreAuthErrorAbort(),
		c.follow,
	)
}

func (c *sessionCredential) follow(o *nats.Options) error {
	connected, reconnected, failed := o.ConnectedCB, o.ReconnectedCB, o.ReconnectErrCB
	o.ConnectedCB = func(nc *nats.Conn) {
		c.admit()
		if connected != nil {
			connected(nc)
		}
	}
	o.ReconnectedCB = func(nc *nats.Conn) {
		c.admit()
		if reconnected != nil {
			reconnected(nc)
		}
	}
	o.ReconnectErrCB = func(nc *nats.Conn, err error) {
		c.Failed(err)
		if failed != nil {
			failed(nc, err)
		}
	}
	return nil
}

func (c *sessionCredential) admit() {
	c.mu.Lock()
	c.refusals = sessionRefusals{}
	c.mu.Unlock()
	c.admitted()
}

func (c *sessionCredential) Failed(err error) {
	c.mu.Lock()
	refused := c.presented
	drop := errors.Is(err, nats.ErrAuthorization) && refused != nil && c.refusals.drops(refused)
	c.mu.Unlock()
	if drop {
		c.drop(refused)
	}
}

func (r *sessionRefusals) drops(refused *cipherclient.Token) bool {
	if refused.PathProblem == cipherclient.PathTryAgain {
		return false
	}
	if refused.AccessToken != r.token {
		r.token, r.count = refused.AccessToken, 0
	}
	r.count++
	if r.count < refusalsBeforeDrop || r.dropped {
		return false
	}
	r.dropped = true
	return true
}

func (c *sessionCredential) ask() (*cipherclient.Token, error) {
	c.mu.Lock()
	failed, again := c.refusals.askFailed, c.refusals.askAgain
	c.mu.Unlock()
	if failed != nil && c.now().Before(again) {
		return nil, failed
	}
	ctx, cancel := context.WithTimeout(context.Background(), signTimeout)
	defer cancel()
	token, err := c.current(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refusals.askFailed = nil
	if c.refusals.dropped {
		c.refusals.askFailed, c.refusals.askAgain = err, c.now().Add(cipherclient.PathAskEvery)
	}
	return token, err
}

func (c *sessionCredential) sign(nonce []byte) ([]byte, error) {
	token, err := c.ask()
	if err != nil {
		return nil, fmt.Errorf("natscred: no broker access token for this session: %w", err)
	}
	proof, err := cipherclient.ConnectionProofAt(c.key, token.AccessToken, string(nonce), c.now())
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.presented = token
	c.mu.Unlock()
	return []byte(proof), nil
}

func (c *sessionCredential) token() string {
	token, _ := c.presentedToken()
	return token
}

func (c *sessionCredential) presentedToken() (string, time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.presented == nil {
		return "", time.Time{}
	}
	return c.presented.AccessToken, c.presented.Expiry
}

func (c *sessionCredential) Keep(ctx context.Context, nc *nats.Conn) {
	ctx, stop := untilClosed(ctx, nc)
	defer stop()
	_ = c.run(ctx, c.onToken(nc))
}

type reconnector interface {
	ForceReconnect() error
}

func (c *sessionCredential) onToken(conn reconnector) func(context.Context, *cipherclient.Token) error {
	first := true
	return func(_ context.Context, token *cipherclient.Token) error {
		if token.PathProblem == cipherclient.PathTryAgain || token.PathProblem == cipherclient.PathAnotherList {
			return nil
		}
		presented, expiry := c.presentedToken()
		outlives := first && expiry.After(c.renewal(token))
		first = false
		if outlives || token.AccessToken == presented {
			return nil
		}
		if err := conn.ForceReconnect(); err != nil {
			return fmt.Errorf("natscred: reconnect with the renewed token: %w", err)
		}
		return nil
	}
}

func allOf(options ...nats.Option) nats.Option {
	return func(o *nats.Options) error {
		for _, option := range options {
			if err := option(o); err != nil {
				return err
			}
		}
		return nil
	}
}
