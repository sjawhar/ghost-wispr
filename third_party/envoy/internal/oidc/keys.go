package oidc

import (
	"context"
	"crypto"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	jose "github.com/go-jose/go-jose/v4"

	"github.com/sjawhar/envoy/internal/redact"
)

var (
	ErrNoKey        = errors.New("oidc: issuer publishes no such signing key")
	ErrAmbiguousKey = errors.New("oidc: issuer publishes several keys and the token names none")
	ErrKeySet       = errors.New("oidc: key set could not be read")
)

const (
	DefaultKeysLifetime       = 15 * time.Minute
	DefaultKeysMinRefresh     = time.Minute
	DefaultKeysFetchTimeout   = 10 * time.Second
	DefaultKeysFailureSpacing = discoveryRetrySpacing
)

const maxKeySetBytes = 1 << 20

type Keys struct {
	Lifetime       time.Duration
	MinRefresh     time.Duration
	FetchTimeout   time.Duration
	FailureSpacing time.Duration
	HTTPClient     *http.Client
	Now            func() time.Time

	jwksURI string
	arm     WaitArm

	mu       sync.Mutex
	keys     []jose.JSONWebKey
	fetched  time.Time
	missed   time.Time
	inflight *keysFetch
	failedAt time.Time
	failure  error
}

type keysFetch struct {
	done chan struct{}
	keys []jose.JSONWebKey
	err  error
}

func NewKeys(ctx context.Context, issuer string, options ...LazyOption) (*Keys, error) {
	return newKeys(ctx, issuer, lazyOptionsOf(options).arm)
}

func newKeys(ctx context.Context, issuer string, arm WaitArm) (*Keys, error) {
	provider, err := gooidc.NewProvider(ctx, issuer)
	if err != nil {
		return nil, fmt.Errorf("oidc: discovering issuer %s: %w", redact.URL(issuer), issuerError(issuer, err))
	}
	var discovery struct {
		JWKSURI string `json:"jwks_uri"`
	}
	if err := provider.Claims(&discovery); err != nil {
		return nil, fmt.Errorf("oidc: reading issuer %s discovery document: %w", redact.URL(issuer), issuerError(issuer, err))
	}
	return keysAt(issuer, discovery.JWKSURI, arm)
}

func keysAt(issuer, jwksURI string, arm WaitArm) (*Keys, error) {
	if jwksURI == "" {
		return nil, fmt.Errorf("oidc: issuer %s names no jwks_uri in its discovery document", redact.URL(issuer))
	}
	keys := NewKeysAt(jwksURI)
	keys.arm = arm
	return keys, nil
}

func issuerError(issuer string, err error) error {
	if redact.Clean(issuer) {
		return err
	}
	return redact.Class(err)
}

func NewKeysAt(jwksURI string, options ...LazyOption) *Keys {
	return &Keys{
		Lifetime:       DefaultKeysLifetime,
		MinRefresh:     DefaultKeysMinRefresh,
		FetchTimeout:   DefaultKeysFetchTimeout,
		FailureSpacing: DefaultKeysFailureSpacing,
		HTTPClient:     &http.Client{},
		jwksURI:        jwksURI,
		arm:            lazyOptionsOf(options).arm,
	}
}

func (k *Keys) Key(ctx context.Context, kid, alg string) (crypto.PublicKey, error) {
	key, err := k.key(ctx, kid, alg)
	if errors.Is(err, ErrKeySet) {
		return nil, &keySetFailure{err: err, wait: k.FailureSpacing}
	}
	return key, err
}

type keySetFailure struct {
	err  error
	wait time.Duration
}

func (f *keySetFailure) Error() string { return f.err.Error() }

func (f *keySetFailure) Unwrap() error { return f.err }

func RetryAfter(err error) (time.Duration, bool) {
	var failure *keySetFailure
	if !errors.As(err, &failure) {
		return 0, false
	}
	return failure.wait, true
}

func RetryAfterOrDefault(err error) time.Duration {
	if wait, ok := RetryAfter(err); ok {
		return wait
	}
	return DefaultKeysFailureSpacing
}

func (k *Keys) key(ctx context.Context, kid, alg string) (crypto.PublicKey, error) {
	set, fetched := k.state()
	age := k.now().Sub(fetched)
	stale := !fetched.IsZero() && age >= k.Lifetime
	if stale && age < k.Lifetime+k.MinRefresh {
		if key, err := selectKey(set, kid, alg); err == nil {
			k.refreshInBackground(ctx)
			return key, nil
		}
	}
	var fetchErr error
	read := false
	if fetched.IsZero() || stale {
		read = true
		fresh, err := k.fetch(ctx)
		switch {
		case err == nil:
			set = fresh
		case fetched.IsZero() || ctx.Err() != nil:
			return nil, err
		default:
			fetchErr = err
		}
	}
	key, err := selectKey(set, kid, alg)
	if err == nil {
		return key, nil
	}
	if read || !errors.Is(err, ErrNoKey) || !k.openMissWindow() {
		if fetchErr != nil {
			return nil, fetchErr
		}
		if !read && errors.Is(err, ErrNoKey) {
			return k.settleMiss(ctx, kid, alg)
		}
		return nil, err
	}
	fresh, err := k.fetch(ctx)
	if err != nil {
		return nil, err
	}
	return selectKey(fresh, kid, alg)
}

func (k *Keys) state() ([]jose.JSONWebKey, time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.keys, k.fetched
}

func (k *Keys) openMissWindow() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := k.now()
	unsettled := k.failure != nil && now.Sub(k.failedAt) >= k.FailureSpacing
	if !k.missed.IsZero() && now.Sub(k.missed) < k.MinRefresh && !unsettled {
		return false
	}
	k.missed = now
	return true
}

func (k *Keys) settleMiss(ctx context.Context, kid, alg string) (crypto.PublicKey, error) {
	k.mu.Lock()
	inflight, current := k.inflight, k.keys
	failedRecently := k.failure != nil && k.now().Sub(k.failedAt) < k.MinRefresh
	failure := k.failure
	k.mu.Unlock()
	switch {
	case inflight != nil:
		set, err := k.wait(ctx, inflight)
		if err != nil {
			return nil, err
		}
		return selectKey(set, kid, alg)
	case failedRecently:
		return nil, fmt.Errorf("%w: key id %s is not in the cached set, and the last read of %s failed: %w", ErrKeySet, keyIDName(kid), k.jwksURI, failure)
	}
	return selectKey(current, kid, alg)
}

func (k *Keys) fetch(ctx context.Context) ([]jose.JSONWebKey, error) {
	k.mu.Lock()
	inflight := k.inflight
	if inflight == nil {
		if k.spacedLocked() {
			failure := k.failure
			k.mu.Unlock()
			return nil, failure
		}
		inflight = k.startReadLocked(ctx)
		k.mu.Unlock()
	} else {
		k.mu.Unlock()
	}
	return k.wait(ctx, inflight)
}

func (k *Keys) spacedLocked() bool {
	return k.failure != nil && k.now().Sub(k.failedAt) < k.FailureSpacing
}

func (k *Keys) startReadLocked(ctx context.Context) *keysFetch {
	k.inflight = &keysFetch{done: make(chan struct{})}
	go k.complete(context.WithoutCancel(ctx), k.inflight)
	return k.inflight
}

func (k *Keys) refreshInBackground(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	k.mu.Lock()
	if k.inflight != nil || k.now().Sub(k.fetched) < k.Lifetime || k.spacedLocked() {
		k.mu.Unlock()
		return
	}
	k.startReadLocked(ctx)
	k.mu.Unlock()
}

func (k *Keys) wait(ctx context.Context, inflight *keysFetch) ([]jose.JSONWebKey, error) {
	deadline := keysDeadline(ctx)
	if waitEnded(ctx, deadline) == nil {
		var expired <-chan struct{}
		if deadline != nil {
			expired = deadline.Done()
		}
		select {
		case <-inflight.done:
			return inflight.keys, inflight.err
		case <-ctx.Done():
		case <-expired:
		}
	}
	return nil, fmt.Errorf("%w: waiting on %s: %w", ErrKeySet, k.jwksURI, waitEnded(ctx, deadline))
}

func waitEnded(ctx, deadline context.Context) error {
	if err := ctx.Err(); err != nil || deadline == nil {
		return err
	}
	return deadline.Err()
}

func (k *Keys) complete(ctx context.Context, inflight *keysFetch) {
	inflight.keys, inflight.err = k.read(ctx)
	k.mu.Lock()
	k.inflight = nil
	if inflight.err == nil {
		k.keys, k.fetched = inflight.keys, k.now()
		k.failedAt, k.failure = time.Time{}, nil
	} else {
		k.failedAt, k.failure = k.now(), inflight.err
	}
	k.mu.Unlock()
	close(inflight.done)
}

type keysDeadlineKey struct{}

func WithKeysDeadline(ctx, deadline context.Context) context.Context {
	return context.WithValue(ctx, keysDeadlineKey{}, deadline)
}

func keysDeadline(ctx context.Context) context.Context {
	deadline, _ := ctx.Value(keysDeadlineKey{}).(context.Context)
	return deadline
}

func (k *Keys) now() time.Time {
	if k.Now == nil {
		return time.Now()
	}
	return k.Now()
}

func (k *Keys) fetchContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return k.arm.or(context.WithTimeout)(ctx, k.FetchTimeout)
}

func (k *Keys) read(ctx context.Context) ([]jose.JSONWebKey, error) {
	ctx, cancel := k.fetchContext(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.jwksURI, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: requesting %s: %w", ErrKeySet, k.jwksURI, err)
	}
	resp, err := k.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: reading %s: %w", ErrKeySet, k.jwksURI, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: %s answered %s", ErrKeySet, k.jwksURI, resp.Status)
	}
	var set jose.JSONWebKeySet
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxKeySetBytes)).Decode(&set); err != nil {
		return nil, fmt.Errorf("%w: parsing %s: %w", ErrKeySet, k.jwksURI, err)
	}
	return set.Keys, nil
}

func selectKey(set []jose.JSONWebKey, kid, alg string) (crypto.PublicKey, error) {
	var match jose.JSONWebKey
	usable := 0
	for _, key := range set {
		if key.Use != "" && key.Use != "sig" {
			continue
		}
		if alg != "" && key.Algorithm != "" && key.Algorithm != alg {
			continue
		}
		if kid != "" && key.KeyID != kid {
			continue
		}
		if usable == 0 {
			match = key
		}
		usable++
	}
	switch {
	case usable == 1:
		return match.Key, nil
	case usable == 0 && kid == "":
		return nil, fmt.Errorf("%w: the token names no key id and the issuer publishes none for %s", ErrNoKey, algorithmName(alg))
	case usable == 0:
		return nil, fmt.Errorf("%w: key id %s for %s", ErrNoKey, keyIDName(kid), algorithmName(alg))
	case kid == "":
		return nil, fmt.Errorf("%w: the token names no key id and the issuer publishes %d for %s", ErrAmbiguousKey, usable, algorithmName(alg))
	default:
		return nil, fmt.Errorf("%w: the issuer publishes %d keys under key id %s", ErrAmbiguousKey, usable, keyIDName(kid))
	}
}

func algorithmName(alg string) string {
	if alg == "" {
		return "any algorithm"
	}
	return alg
}

const maxKeyIDInError = 64

func keyIDName(kid string) string {
	if len(kid) > maxKeyIDInError {
		return fmt.Sprintf("%q (%d bytes, shortened)", kid[:maxKeyIDInError], len(kid))
	}
	return fmt.Sprintf("%q", kid)
}
