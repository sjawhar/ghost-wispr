package cipherclient

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"time"

	"github.com/sjawhar/envoy/cipheraddr"
	"github.com/sjawhar/envoy/internal/ctxlock"
	"github.com/sjawhar/envoy/internal/redact"
)

const SignInsDir = "signins"

const SignInDirVar = "AGENT_SECRETS_SIGNIN_DIR"

func SignIns(getenv func(string) string) SignInStore {
	if dir := getenv(SignInDirVar); dir != "" {
		return SignInStore{Dir: dir}
	}
	state := getenv("XDG_STATE_HOME")
	if state == "" {
		state = filepath.Join(getenv("HOME"), ".local", "state")
	}
	return SignInStore{Dir: filepath.Join(state, "agent-secrets", SignInsDir)}
}

type Authority struct {
	Key          *ecdsa.PrivateKey
	CredentialID string
	Operator     string
}

type SignInAuthority struct {
	Store     SignInStore
	Person    string
	Machine   Source
	Flow      *DeviceFlow
	BrokerURL cipheraddr.Address
	HTTP      *http.Client
	Log       *slog.Logger
	now       func() time.Time

	mu             ctxlock.Mutex
	held           *Client
	heldFor        string
	heldCredential string
	refused        map[string]bool
}

func (a *SignInAuthority) Current(ctx context.Context) (*Authority, error) {
	if a.Machine == nil || a.Flow == nil {
		return nil, errors.New("brokerclient: a sign-in's authority needs this machine's own identity and the sign-in client that renews the person's")
	}
	record, err := a.Store.Choose(a.Person)
	switch {
	case errors.Is(err, ErrNoSignIn):
		return nil, nil
	case err != nil:
		return nil, err
	}

	if err := a.mu.LockContext(ctx); err != nil {
		return nil, fmt.Errorf("%s: %w", SignInWaitEnded(record.Person, err), err)
	}
	defer a.mu.Unlock()
	name := record.Person + "\x00" + record.Thumbprint
	if a.refused[name] {
		return nil, nil
	}
	if a.held == nil || a.heldFor != name {
		key, err := record.Key()
		if err != nil {
			return nil, err
		}
		client, err := New(Config{
			BrokerURL: a.BrokerURL,
			Key:       key,
			Subject:   &PersonIdentity{Flow: a.Flow, RefreshToken: record.RefreshToken, Person: record.Person},
			Actor:     a.Machine,
			Session:   SessionFor(record),
			HTTP:      a.HTTP,
			Log:       a.Log,
			Now:       a.now,
		})
		if err != nil {
			return nil, err
		}
		a.held, a.heldFor, a.heldCredential = client, name, ""
	}
	token, err := a.held.Token(ctx)
	if IsFinalRefusal(err) {
		code := "invalid_grant"
		var refusal *RefusedError
		if errors.As(err, &refusal) {
			code = a.BrokerURL.Words(redact.Code(refusal.saidCode()))
		}
		a.markRefused(name, record.Person, code)
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("trade %s's sign-in on this machine: %w", record.Person, err)
	}
	if token.CredentialID == "" {
		return nil, fmt.Errorf("the broker took %s's sign-in but named no launcher credential, so no session can enrol under it", record.Person)
	}
	a.heldCredential = token.CredentialID
	return &Authority{Key: a.held.Key(), CredentialID: token.CredentialID, Operator: record.Person}, nil
}

func (a *SignInAuthority) SignedIn() (person, thumbprint string, err error) {
	record, err := a.Store.Choose(a.Person)
	switch {
	case errors.Is(err, ErrNoSignIn):
		return "", "", nil
	case err != nil:
		return "", "", err
	}
	return record.Person, record.Thumbprint, nil
}

func SignInWaitEnded(person string, err error) string {
	wait := "wait for "
	if errors.Is(err, context.DeadlineExceeded) {
		wait = "timed out waiting for "
	}
	return wait + person + "'s sign-in on this machine, which another call holds while it trades"
}

func SessionFor(record SignInRecord) string {
	name := "signin-" + record.Person
	if thumbprint := record.Thumbprint; thumbprint != "" {
		name += "-" + thumbprint[:min(12, len(thumbprint))]
	}
	return name
}

func (a *SignInAuthority) Refused(ctx context.Context, credentialID string) error {
	if err := a.mu.LockContext(ctx); err != nil {
		return err
	}
	defer a.mu.Unlock()
	if credentialID != "" && credentialID == a.heldCredential {
		a.held, a.heldFor, a.heldCredential = nil, "", ""
	}
	return nil
}

func (a *SignInAuthority) markRefused(name, person, code string) {
	if a.refused == nil {
		a.refused = map[string]bool{}
	}
	a.refused[name] = true
	a.held, a.heldFor, a.heldCredential = nil, "", ""
	if a.Log != nil {
		a.Log.Warn("this machine's sign-in was refused; sessions enrol under this machine's own authority",
			"person", person, "code", code)
	}
}
