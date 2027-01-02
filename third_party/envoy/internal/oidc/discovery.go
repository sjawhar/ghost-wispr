package oidc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/sjawhar/envoy/clock"
	"github.com/sjawhar/envoy/internal/redact"
)

var ErrIssuerUnavailable = errors.New("oidc: the issuer cannot be reached")

var ErrGrantRefused = errors.New("oidc: the issuer refused the refresh token")

const (
	discoveryAttemptTimeout = 10 * time.Second
	discoveryRetrySpacing   = 5 * time.Second
	discoveryRetryFirst     = time.Second
	discoveryRetryMax       = 30 * time.Second
	discoveryLogInterval    = time.Minute
)

type discovery[T any] struct {
	issuer string
	read   func(ctx context.Context) (T, error)
	lazyOptions
	now    func() time.Time
	after  func(time.Duration) <-chan time.Time
	flight singleflight.Group

	mu         sync.Mutex
	value      T
	discovered bool
	failedAt   time.Time
	failure    error
	loggedAt   time.Time
}

type lazyOptions struct {
	spacing    time.Duration
	retryFirst time.Duration
	arm        WaitArm
}

func lazyOptionsOf(options []LazyOption) lazyOptions {
	settings := lazyOptions{spacing: discoveryRetrySpacing, retryFirst: discoveryRetryFirst}
	for _, option := range options {
		option(&settings)
	}
	return settings
}

func newDiscovery[T any](issuer string, read func(ctx context.Context) (T, error), settings lazyOptions) *discovery[T] {
	return &discovery[T]{issuer: issuer, read: read, lazyOptions: settings, now: time.Now, after: time.After}
}

func (d *discovery[T]) attemptContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return d.arm.or(context.WithTimeout)(ctx, discoveryAttemptTimeout)
}

func (d *discovery[T]) done() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.discovered
}

func (d *discovery[T]) discover(ctx context.Context) (T, error) { return d.join(ctx, false) }

var errLoopEnded = errors.New("oidc: the background discovery loop ended")

func (d *discovery[T]) join(ctx context.Context, bound bool) (T, error) {
	var zero T
	deadline := keysDeadline(ctx)
	for {
		if value, err, settled := d.settled(); settled {
			return value, err
		}
		if bound && ctx.Err() != nil {
			return zero, d.ended(ctx, nil)
		}
		attempt := d.flight.DoChan("discover", func() (any, error) {
			if value, err, settled := d.settled(); settled {
				return value, err
			}
			base := context.WithoutCancel(ctx)
			if bound {
				if ctx.Err() != nil {
					return zero, fmt.Errorf("%w: %w", errLoopEnded, d.ended(ctx, nil))
				}
				base = ctx
			}
			attemptCtx, cancel := d.attemptContext(base)
			defer cancel()
			value, err := d.read(attemptCtx)
			d.mu.Lock()
			defer d.mu.Unlock()
			if err != nil {
				if bound && ctx.Err() != nil {
					return zero, fmt.Errorf("%w: %w: %w", ErrIssuerUnavailable, errLoopEnded, err)
				}
				d.failedAt = d.now()
				d.failure = fmt.Errorf("%w: %w", ErrIssuerUnavailable, err)
				return zero, d.failure
			}
			d.value, d.discovered = value, true
			return value, nil
		})
		if waitEnded(ctx, deadline) != nil {
			break
		}
		var expired <-chan struct{}
		if deadline != nil {
			expired = deadline.Done()
		}
		select {
		case result := <-attempt:
			if result.Err == nil {
				return result.Val.(T), nil
			}
			if !bound && errors.Is(result.Err, errLoopEnded) {
				continue
			}
			return zero, result.Err
		case <-ctx.Done():
		case <-expired:
		}
		break
	}
	return zero, d.ended(ctx, deadline)
}

func (d *discovery[T]) ended(ctx, deadline context.Context) error {
	return fmt.Errorf("%w: waiting for issuer %s's discovery: %w", ErrIssuerUnavailable, redact.URL(d.issuer), waitEnded(ctx, deadline))
}

func (d *discovery[T]) settled() (value T, err error, settled bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.discovered {
		return d.value, nil, true
	}
	if d.failure != nil && d.now().Sub(d.failedAt) < d.spacing {
		return value, d.failure, true
	}
	return value, nil, false
}

func (d *discovery[T]) run(ctx context.Context) {
	wait := d.retryFirst
	for {
		if _, err := d.join(ctx, true); err == nil {
			slog.Info("oidc: discovered the issuer", "issuer", redact.URL(d.issuer))
			return
		} else if ctx.Err() == nil {
			d.logFailure(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-d.after(wait):
		}
		wait = min(2*wait, discoveryRetryMax)
	}
}

func (d *discovery[T]) logFailure(err error) {
	d.mu.Lock()
	now := d.now()
	due := d.loggedAt.IsZero() || now.Sub(d.loggedAt) >= discoveryLogInterval
	if due {
		d.loggedAt = now
	}
	d.mu.Unlock()
	if due {
		slog.Error("oidc: discover the issuer; retrying in the background, and what needs it answers 503 meanwhile", "issuer", redact.URL(d.issuer), "error", err)
	}
}

type LazyVerifier struct {
	discovery *discovery[*Verifier]
}

func NewLazyVerifier(issuer, audience string, options ...LazyOption) *LazyVerifier {
	settings := lazyOptionsOf(options)
	return &LazyVerifier{discovery: newDiscovery(issuer, func(ctx context.Context) (*Verifier, error) {
		keys, err := newKeys(ctx, issuer, settings.arm)
		if err != nil {
			return nil, err
		}
		return NewWithKeys(issuer, audience, keys), nil
	}, settings)}
}

type LazyOption func(*lazyOptions)

func WithDiscoveryRetrySpacing(spacing time.Duration) LazyOption {
	return func(d *lazyOptions) {
		if spacing > 0 {
			d.spacing = spacing
		}
	}
}

func WithDiscoveryRetryFirst(first time.Duration) LazyOption {
	return func(d *lazyOptions) {
		if first > 0 {
			d.retryFirst = first
		}
	}
}

type WaitArm func(ctx context.Context, bound time.Duration) (context.Context, context.CancelFunc)

func (arm WaitArm) or(fallback WaitArm) WaitArm {
	if arm == nil {
		return fallback
	}
	return arm
}

func WithWaitArm(arm WaitArm) LazyOption {
	return func(d *lazyOptions) {
		d.arm = arm
	}
}

func (v *LazyVerifier) Verify(ctx context.Context, raw string) (Claims, error) {
	verifier, err := v.discovery.discover(ctx)
	if err != nil {
		return Claims{}, err
	}
	return verifier.Verify(ctx, raw)
}

// VerifyClaims is Verifier.VerifyClaims once the issuer is discovered, discovering it first as
// Verify does; before that every error matches ErrIssuerUnavailable.
func (v *LazyVerifier) VerifyClaims(ctx context.Context, raw string, into ...any) (Claims, error) {
	verifier, err := v.discovery.discover(ctx)
	if err != nil {
		return Claims{}, err
	}
	return verifier.VerifyClaims(ctx, raw, into...)
}

func (v *LazyVerifier) VerifyGoogleIdentity(ctx context.Context, raw string) (Claims, error) {
	verifier, err := v.discovery.discover(ctx)
	if err != nil {
		return Claims{}, err
	}
	return verifier.VerifyGoogleIdentity(ctx, raw)
}

func (v *LazyVerifier) WaitWithin(ctx context.Context, c clock.Clock, bound time.Duration) (context.Context, context.CancelFunc) {
	return v.discovery.arm.or(c.WithTimeout)(ctx, bound)
}

func (v *LazyVerifier) Issues(raw string) bool {
	iss, err := UnverifiedIssuer(raw)
	return err == nil && issuerNamed(v.discovery.issuer, iss)
}

func DiscoveredVerifier(v *Verifier, options ...LazyOption) *LazyVerifier {
	if v == nil {
		return nil
	}
	discovered := newDiscovery(v.issuer, func(context.Context) (*Verifier, error) { return v, nil }, lazyOptionsOf(options))
	discovered.value, discovered.discovered = v, true
	return &LazyVerifier{discovery: discovered}
}

func (v *LazyVerifier) Discover(ctx context.Context) error {
	_, err := v.discovery.discover(ctx)
	return err
}

func (v *LazyVerifier) Discovered() bool { return v.discovery.done() }

func (v *LazyVerifier) Run(ctx context.Context) { v.discovery.run(ctx) }
