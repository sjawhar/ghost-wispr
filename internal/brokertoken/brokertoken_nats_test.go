package brokertoken

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestAConnectionProofNamesTheConnectionAndItsNonce fails if the proof the
// unit's NATS connection presents beside its token is not one the hub's auth
// service admits (legion's ciphertoken.VerifyConnectionProof, which checks
// what cipherclient.ConnectionProof signs): a dpop+jwt ES256 JWS signed by the
// key the trade proved, naming htm CONNECT, htu nats:connect, the nonce the
// server sent that one connection, the token's hash and the time; if two
// proofs share a jti; or if it signs for no nonce, which only a hub with no
// auth service sends, or for no token.
func TestAConnectionProofNamesTheConnectionAndItsNonce(t *testing.T) {
	broker := newStubBroker(t, "tok-1")
	at := time.Now()
	source := newTestSource(t, broker.URL, func() time.Time { return at }, &subjects{})
	token, expiry, err := source.Fresh(context.Background())
	if err != nil || token != "tok-1" {
		t.Fatalf("Fresh = %q, %v; want tok-1", token, err)
	}
	if want := at.Add(3600 * time.Second); !expiry.Equal(want) {
		t.Fatalf("Fresh's expiry = %v, want the broker's 3600 s from now, %v", expiry, want)
	}
	trades := broker.traded()
	if len(trades) != 1 {
		t.Fatalf("the broker was sent %d trades, want 1", len(trades))
	}
	sum := sha256.Sum256([]byte("tok-1"))
	ath := base64.RawURLEncoding.EncodeToString(sum[:])
	jtis := map[any]bool{}
	for _, nonce := range []string{"nonce-A", "nonce-B"} {
		compact, err := source.ConnectionProof(token, nonce)
		if err != nil {
			t.Fatalf("ConnectionProof(%s): %v", nonce, err)
		}
		p := readProof(t, compact)
		if p.typ != "dpop+jwt" || p.alg != "ES256" {
			t.Errorf("%s: the proof is typ %q alg %q, want dpop+jwt ES256", nonce, p.typ, p.alg)
		}
		if fmt.Sprint(p.jwk) != fmt.Sprint(trades[0].proof.jwk) {
			t.Errorf("%s: the proof's key %v is not the key the trade proved, %v", nonce, p.jwk, trades[0].proof.jwk)
		}
		want := map[string]any{"htm": "CONNECT", "htu": "nats:connect", "nonce": nonce, "ath": ath, "iat": float64(at.Unix())}
		for claim, value := range want {
			if p.claims[claim] != value {
				t.Errorf("%s: the proof's %s = %v, want %v", nonce, claim, p.claims[claim], value)
			}
		}
		if jti, _ := p.claims["jti"].(string); jti == "" {
			t.Errorf("%s: the proof names no jti", nonce)
		}
		jtis[p.claims["jti"]] = true
	}
	if len(jtis) != 2 {
		t.Errorf("two connections' proofs share a jti: %v", jtis)
	}
	if proof, err := source.ConnectionProof(token, ""); err == nil {
		t.Errorf("ConnectionProof signed for no nonce: %q", proof)
	}
	if proof, err := source.ConnectionProof("", "nonce-A"); err == nil {
		t.Errorf("ConnectionProof signed for no token: %q", proof)
	}
}

// TestFreshWaitsForADueRenewalAndKeepsALiveTokenWhenTheBrokerFails fails if
// Fresh, which a NATS CONNECT signs with, hands out a token due for renewal
// while the renewal can land, so the hub would admit the connection only until
// that token lapses; if a renewal the broker does not answer fails it while
// the token held is still live; if it asks again before the renewal backoff;
// or if a token the broker refuses to trade again is still handed out.
// RenewalAt, which the connection's keeper wakes at, follows each of these.
func TestFreshWaitsForADueRenewalAndKeepsALiveTokenWhenTheBrokerFails(t *testing.T) {
	broker := newStubBroker(t, "tok-1", "tok-2")
	broker.with(func(b *stubBroker) { b.expires = 600 })
	clk := &clock{now: time.Now()}
	source := newTestSource(t, broker.URL, clk.Now, &subjects{})
	if at := source.RenewalAt(); !at.IsZero() {
		t.Fatalf("RenewalAt with no token held = %v, want the zero time", at)
	}
	token, expiry, err := source.Fresh(context.Background())
	if err != nil || token != "tok-1" || !expiry.Equal(clk.Now().Add(600*time.Second)) {
		t.Fatalf("first Fresh = %q, %v, %v; want tok-1 for 600 s", token, expiry, err)
	}
	if at, want := source.RenewalAt(), expiry.Add(-300*time.Second); !at.Equal(want) {
		t.Fatalf("RenewalAt = %v, want 300 s before the expiry, %v", at, want)
	}
	clk.advance(299 * time.Second)
	if token, _, err := source.Fresh(context.Background()); err != nil || token != "tok-1" || len(broker.traded()) != 1 {
		t.Fatalf("Fresh with 301 s left = %q, %v after %d trades; want tok-1 from the one trade", token, err, len(broker.traded()))
	}
	clk.advance(2 * time.Second)
	token, expiry, err = source.Fresh(context.Background())
	if err != nil || token != "tok-2" || !expiry.Equal(clk.Now().Add(600*time.Second)) {
		t.Fatalf("Fresh with 299 s left = %q, %v, %v; want the renewal's tok-2 for 600 s, waited for", token, expiry, err)
	}

	broker.with(func(b *stubBroker) {
		b.refusal, b.status = `{"error":"temporarily_unavailable"}`, http.StatusServiceUnavailable
	})
	clk.advance(301 * time.Second)
	if token, _, err := source.Fresh(context.Background()); err != nil || token != "tok-2" || len(broker.traded()) != 3 {
		t.Fatalf("Fresh due, the broker down = %q, %v after %d trades; want the live tok-2 after one more trade", token, err, len(broker.traded()))
	}
	if at, want := source.RenewalAt(), clk.Now().Add(30*time.Second); !at.Equal(want) {
		t.Fatalf("RenewalAt after a renewal failed = %v, want its backoff, %v", at, want)
	}
	if token, _, err := source.Fresh(context.Background()); err != nil || token != "tok-2" || len(broker.traded()) != 3 {
		t.Fatalf("Fresh inside the backoff = %q, %v after %d trades; want tok-2 and no trade", token, err, len(broker.traded()))
	}

	broker.with(func(b *stubBroker) { b.refusal, b.status = `{"error":"invalid_grant"}`, http.StatusBadRequest })
	clk.advance(31 * time.Second)
	if token, _, err := source.Fresh(context.Background()); err == nil || token != "" || !strings.Contains(err.Error(), "invalid_grant") {
		t.Fatalf("Fresh after the broker refused the identity = %q, %v; want the refusal", token, err)
	}
	if at := source.RenewalAt(); !at.IsZero() {
		t.Fatalf("RenewalAt after the token was dropped = %v, want the zero time", at)
	}
}

// TestDropForgetsOnlyTheTokenNamed fails if Drop, which the NATS connection
// calls for a token the hub refused twice, leaves that token held, or forgets
// a newer one the source traded since.
func TestDropForgetsOnlyTheTokenNamed(t *testing.T) {
	broker := newStubBroker(t, "tok-1", "tok-2")
	source := newTestSource(t, broker.URL, nil, &subjects{})
	if token, _, err := source.Fresh(context.Background()); err != nil || token != "tok-1" {
		t.Fatalf("Fresh = %q, %v; want tok-1", token, err)
	}
	source.Drop("tok-0")
	if token, _, _ := source.Fresh(context.Background()); token != "tok-1" || len(broker.traded()) != 1 {
		t.Fatalf("control: Fresh after dropping another token = %q after %d trades, want tok-1 from one trade", token, len(broker.traded()))
	}
	source.Drop("tok-1")
	if token, _, err := source.Fresh(context.Background()); err != nil || token != "tok-2" || len(broker.traded()) != 2 {
		t.Fatalf("Fresh after dropping tok-1 = %q, %v after %d trades; want a trade's tok-2", token, err, len(broker.traded()))
	}
}

// TestARefusingSourceGivesTheNATSConnectionNothing fails if a source for a
// broker the unit cannot use hands a NATS connection a token or a proof, so the
// connection would go out on the hub's credential-free user.
func TestARefusingSourceGivesTheNATSConnectionNothing(t *testing.T) {
	refused := errors.New("the broker URL is refused")
	source := Refusing(refused)
	if token, _, err := source.Fresh(context.Background()); !errors.Is(err, refused) || token != "" {
		t.Errorf("Fresh = %q, %v; want the refusal", token, err)
	}
	if proof, err := source.ConnectionProof("tok-1", "nonce-A"); err == nil || proof != "" {
		t.Errorf("ConnectionProof = %q, %v; want an error", proof, err)
	}
	if at := source.RenewalAt(); !at.IsZero() {
		t.Errorf("RenewalAt = %v, want the zero time", at)
	}
	source.Drop("tok-1") // no panic on a source with no state
}
