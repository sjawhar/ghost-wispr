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
	if source.Drop("tok-0") {
		t.Fatal("Drop of a token not held reported it dropped")
	}
	if token, _, _ := source.Fresh(context.Background()); token != "tok-1" || len(broker.traded()) != 1 {
		t.Fatalf("control: Fresh after dropping another token = %q after %d trades, want tok-1 from one trade", token, len(broker.traded()))
	}
	if !source.Drop("tok-1") {
		t.Fatal("Drop of the token held reported it dropped nothing")
	}
	if token, _, err := source.Fresh(context.Background()); err != nil || token != "tok-2" || len(broker.traded()) != 2 {
		t.Fatalf("Fresh after dropping tok-1 = %q, %v after %d trades; want a trade's tok-2", token, err, len(broker.traded()))
	}
}

// TestFreshKeepsTheBackoffInsideTheMargin fails if Fresh starts a trade while
// a failed renewal's backoff runs, once the token held has entered its margin
// and may not be presented: it answers the renewal's failure instead, and
// trades again once the backoff ends.
func TestFreshKeepsTheBackoffInsideTheMargin(t *testing.T) {
	broker := newStubBroker(t, "tok-1", "tok-2")
	broker.with(func(b *stubBroker) { b.expires = 100 }) // renewal at 50 s, margin from 70 s
	clk := &clock{now: time.Now()}
	source := newTestSource(t, broker.URL, clk.Now, &subjects{})
	if token, _, err := source.Fresh(context.Background()); err != nil || token != "tok-1" {
		t.Fatalf("first Fresh = %q, %v; want tok-1", token, err)
	}
	broker.with(func(b *stubBroker) {
		b.refusal, b.status = `{"error":"temporarily_unavailable"}`, http.StatusServiceUnavailable
	})
	clk.advance(50 * time.Second)
	if token, _, err := source.Fresh(context.Background()); err != nil || token != "tok-1" || len(broker.traded()) != 2 {
		t.Fatalf("Fresh due, the broker down = %q, %v after %d trades; want the live tok-1 after one more trade", token, err, len(broker.traded()))
	}
	clk.advance(21 * time.Second) // 71 s: inside the margin, inside the 30 s backoff
	if token, _, err := source.Fresh(context.Background()); err == nil || token != "" || !strings.Contains(err.Error(), "HTTP 503") || len(broker.traded()) != 2 {
		t.Fatalf("Fresh inside the margin and the backoff = %q, %v after %d trades; want the renewal's 503 and no trade", token, err, len(broker.traded()))
	}
	broker.with(func(b *stubBroker) { b.refusal = "" })
	clk.advance(10 * time.Second) // 81 s: past the backoff
	if token, _, err := source.Fresh(context.Background()); err != nil || token != "tok-2" || len(broker.traded()) != 3 {
		t.Fatalf("Fresh past the backoff = %q, %v after %d trades; want a trade's tok-2", token, err, len(broker.traded()))
	}
}

// TestHeldTradesOnlyForAHeldToken fails if Held, what a NATS keeper reads,
// trades with no token held, before the token's renewal moment, or inside a
// failed renewal's backoff; if it does not answer the token held then; or if,
// when the renewal is due, it does not wait for the renewed token and answer
// it.
func TestHeldTradesOnlyForAHeldToken(t *testing.T) {
	broker := newStubBroker(t, "tok-1", "tok-2", "tok-3")
	broker.with(func(b *stubBroker) { b.expires = 600 })
	clk := &clock{now: time.Now()}
	source := newTestSource(t, broker.URL, clk.Now, &subjects{})
	if token, held := source.Held(context.Background()); held || token != "" || len(broker.traded()) != 0 {
		t.Fatalf("Held with no token held = %q, %t after %d trades; want nothing", token, held, len(broker.traded()))
	}
	if token, _, err := source.Fresh(context.Background()); err != nil || token != "tok-1" {
		t.Fatalf("Fresh = %q, %v; want tok-1", token, err)
	}
	if token, held := source.Held(context.Background()); !held || token != "tok-1" || len(broker.traded()) != 1 {
		t.Fatalf("Held before the renewal moment = %q, %t after %d trades; want tok-1 and no trade", token, held, len(broker.traded()))
	}
	clk.advance(301 * time.Second)
	if token, held := source.Held(context.Background()); !held || token != "tok-2" || len(broker.traded()) != 2 {
		t.Fatalf("Held when due = %q, %t after %d trades; want the renewed tok-2", token, held, len(broker.traded()))
	}
	broker.with(func(b *stubBroker) {
		b.refusal, b.status = `{"error":"temporarily_unavailable"}`, http.StatusServiceUnavailable
	})
	clk.advance(301 * time.Second)
	if token, held := source.Held(context.Background()); !held || token != "tok-2" || len(broker.traded()) != 3 {
		t.Fatalf("Held due, the broker down = %q, %t after %d trades; want the live tok-2 after one more trade", token, held, len(broker.traded()))
	}
	if token, held := source.Held(context.Background()); !held || token != "tok-2" || len(broker.traded()) != 3 {
		t.Fatalf("Held inside the backoff = %q, %t after %d trades; want tok-2 and no trade", token, held, len(broker.traded()))
	}
	source.Drop("tok-2")
	clk.advance(31 * time.Second)
	if token, held := source.Held(context.Background()); held || token != "" || len(broker.traded()) != 3 {
		t.Fatalf("Held after the token was dropped = %q, %t after %d trades; want nothing", token, held, len(broker.traded()))
	}
}

// TestHeldSeesATokenAnHTTPCallRenewed fails if Held, once an HTTP call has
// renewed the token behind the call (Token) before a NATS keeper's renewal
// came due, does not answer that renewed token without a trade of its own, so
// the keeper would leave its connection on the old one.
func TestHeldSeesATokenAnHTTPCallRenewed(t *testing.T) {
	broker := newStubBroker(t, "tok-1", "tok-2")
	broker.with(func(b *stubBroker) { b.expires = 600 })
	clk := &clock{now: time.Now()}
	source := newTestSource(t, broker.URL, clk.Now, &subjects{})
	if token, held := source.Held(context.Background()); held || token != "" {
		t.Fatalf("control: Held with no token held = %q, %t; want nothing", token, held)
	}
	if token, err := source.Token(context.Background()); err != nil || token != "tok-1" {
		t.Fatalf("Token = %q, %v; want tok-1", token, err)
	}
	clk.advance(301 * time.Second)
	if token, err := source.Token(context.Background()); err != nil || token != "tok-1" {
		t.Fatalf("Token due for renewal = %q, %v; want tok-1 at once, the renewal behind it", token, err)
	}
	waitFor(t, "the HTTP call's renewal", func() bool { return len(broker.traded()) == 2 && idle(source) })
	if token, held := source.Held(context.Background()); !held || token != "tok-2" || len(broker.traded()) != 2 {
		t.Fatalf("Held after the HTTP call renewed = %q, %t after %d trades; want tok-2 and no trade", token, held, len(broker.traded()))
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
	if source.Drop("tok-1") {
		t.Error("Drop on a refusing source reported it dropped")
	}
	if token, held := source.Held(context.Background()); held || token != "" {
		t.Errorf("Held = %q, %t; want nothing", token, held)
	}
}
