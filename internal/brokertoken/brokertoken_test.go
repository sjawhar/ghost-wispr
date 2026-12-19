package brokertoken

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

const (
	testAudience = "broker-machine-audience"
	testSubject  = "unit-google-id-token"
	testSession  = "ses-unit-1"
)

// stubBroker stands in for the secrets broker: GET /v1/settings names the
// machine audience, and POST /v1/oauth/token answers each trade with the next
// of its tokens, or with refusal while one is set.
type stubBroker struct {
	*httptest.Server
	t *testing.T

	mu       sync.Mutex
	audience string
	tokens   []string
	expires  int64
	refusal  string
	status   int
	trades   []trade
	settings int
	// gate, when set, holds each trade's answer until it is closed; the trade
	// is recorded before it waits.
	gate chan struct{}
}

// trade is one trade the broker was sent: its form and its DPoP proof.
type trade struct {
	form  url.Values
	proof proof
}

func newStubBroker(t *testing.T, tokens ...string) *stubBroker {
	t.Helper()
	b := &stubBroker{t: t, audience: testAudience, tokens: tokens, expires: 3600}
	b.Server = httptest.NewServer(http.HandlerFunc(b.serve))
	t.Cleanup(b.Close)
	return b
}

func (b *stubBroker) serve(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/settings":
		b.settings++
		if b.audience == "" {
			_, _ = io.WriteString(w, `{"store":"memory"}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"store": "memory", "google_exchange_audience": b.audience})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/oauth/token":
		if err := r.ParseForm(); err != nil {
			b.t.Errorf("the trade's form does not parse: %v", err)
		}
		b.trades = append(b.trades, trade{form: r.PostForm, proof: readProof(b.t, r.Header.Get("DPoP"))})
		if gate := b.gate; gate != nil {
			b.mu.Unlock()
			<-gate
			b.mu.Lock()
		}
		if b.refusal != "" {
			w.WriteHeader(b.status)
			_, _ = io.WriteString(w, b.refusal)
			return
		}
		next := len(b.trades) - 1
		if next >= len(b.tokens) {
			next = len(b.tokens) - 1
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": b.tokens[next], "token_type": "DPoP", "expires_in": b.expires,
			"issued_token_type": "urn:ietf:params:oauth:token-type:access_token",
		})
	default:
		http.NotFound(w, r)
	}
}

func (b *stubBroker) traded() []trade {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]trade(nil), b.trades...)
}

// with changes the broker under its lock, which each answer reads under.
func (b *stubBroker) with(change func(b *stubBroker)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	change(b)
}

// settingsReads is the number of settings reads the broker answered.
func (b *stubBroker) settingsReads() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.settings
}

// stubHub stands in for the Envoy hub's listener: it keeps each request's
// method, URL, headers and body, and answers each with answer, or 200 {}.
type stubHub struct {
	*httptest.Server
	mu       sync.Mutex
	requests []hubRequest
	answer   func(r *http.Request) (int, string)
}

type hubRequest struct {
	method, path, query, body string
	header                    http.Header
}

func newStubHub(t *testing.T) *stubHub {
	t.Helper()
	h := &stubHub{}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.requests = append(h.requests, hubRequest{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, body: string(body), header: r.Header.Clone()})
		answer := h.answer
		h.mu.Unlock()
		status, text := http.StatusOK, `{}`
		if answer != nil {
			status, text = answer(r)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, text)
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *stubHub) received() []hubRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]hubRequest(nil), h.requests...)
}

// answerWith has the hub answer each later request with answer.
func (h *stubHub) answerWith(answer func(r *http.Request) (int, string)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.answer = answer
}

// proof is a DPoP proof as the test read and verified it.
type proof struct {
	typ, alg string
	jwk      map[string]string
	claims   map[string]any
}

// readProof verifies compact as an ES256 JWS signed by the key its header
// embeds, and returns what it says. A proof that does not verify fails t.
func readProof(t *testing.T, compact string) proof {
	t.Helper()
	parts := strings.Split(compact, ".")
	if len(parts) != 3 {
		t.Errorf("DPoP header %q is not a compact JWS", compact)
		return proof{}
	}
	var header struct {
		Typ string            `json:"typ"`
		Alg string            `json:"alg"`
		JWK map[string]string `json:"jwk"`
	}
	var claims map[string]any
	if err := json.Unmarshal(decodePart(t, parts[0]), &header); err != nil {
		t.Errorf("the proof's header is not JSON: %v", err)
	}
	if err := json.Unmarshal(decodePart(t, parts[1]), &claims); err != nil {
		t.Errorf("the proof's claims are not JSON: %v", err)
	}
	if header.JWK["kty"] != "EC" || header.JWK["crv"] != "P-256" || len(header.JWK) != 4 {
		t.Errorf("the proof's jwk = %v, want a P-256 public key alone", header.JWK)
	}
	point := append([]byte{4}, append(decodePart(t, header.JWK["x"]), decodePart(t, header.JWK["y"])...)...)
	key, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), point)
	if err != nil {
		t.Errorf("the proof's jwk is no P-256 point: %v", err)
		return proof{}
	}
	sig := decodePart(t, parts[2])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if len(sig) != 64 || !ecdsa.Verify(key, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Errorf("the proof's signature does not verify with the key it embeds")
	}
	return proof{typ: header.Typ, alg: header.Alg, jwk: header.JWK, claims: claims}
}

func decodePart(t *testing.T, part string) []byte {
	t.Helper()
	data, err := base64.RawURLEncoding.DecodeString(part)
	if err != nil {
		t.Errorf("%q is not base64url: %v", part, err)
	}
	return data
}

// clock is a settable test clock.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// subjects mints the unit's Google ID token for any audience, and keeps each
// audience asked for.
type subjects struct {
	mu        sync.Mutex
	audiences []string
}

func (s *subjects) mint(_ context.Context, audience string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.audiences = append(s.audiences, audience)
	return testSubject, nil
}

// asked is each audience an ID token was minted for.
func (s *subjects) asked() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.audiences...)
}

// testSessionName is the session name every test source trades under.
func testSessionName() (string, error) { return testSession, nil }

func newTestSource(t *testing.T, brokerURL string, now func() time.Time, minted *subjects) *Source {
	t.Helper()
	source, err := NewSource(&Config{BrokerURL: brokerURL, Session: testSessionName, Subject: minted.mint, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	return source
}

// idle reports whether source has no trade in flight.
func idle(source *Source) bool {
	source.mu.Lock()
	defer source.mu.Unlock()
	return source.flight == nil
}

// waitFor waits up to 10 s for done, which the code under test makes true
// on another goroutine.
func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestATradeShowsTheUnitsGoogleIdentityUnderItsSession fails if the trade does
// not mint the unit's Google ID token for the audience the broker's settings
// name, or does not post it to the broker's token endpoint as legion's
// machine client does: an RFC 8693 exchange of a google-identity subject,
// under the source's session, declining the launcher credential, with a DPoP
// proof of the source's key that names the endpoint and no access token.
func TestATradeShowsTheUnitsGoogleIdentityUnderItsSession(t *testing.T) {
	broker := newStubBroker(t, "tok-1")
	minted := &subjects{}
	at := time.Now()
	source := newTestSource(t, broker.URL, func() time.Time { return at }, minted)
	token, err := source.Token(context.Background())
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	if token != "tok-1" {
		t.Fatalf("Token = %q, want the broker's tok-1", token)
	}
	if len(minted.audiences) != 1 || minted.audiences[0] != testAudience {
		t.Fatalf("the ID token was minted for %q, want once for the broker's google_exchange_audience %q", minted.audiences, testAudience)
	}
	trades := broker.traded()
	if len(trades) != 1 {
		t.Fatalf("the broker was sent %d trades, want 1", len(trades))
	}
	want := url.Values{
		"grant_type":          {"urn:ietf:params:oauth:grant-type:token-exchange"},
		"client_id":           {"dispatch-token-exchange"},
		"subject_token":       {testSubject},
		"subject_token_type":  {"urn:envoy:params:oauth:token-type:google-identity"},
		"session":             {testSession},
		"launcher_credential": {"false"},
	}
	if got := trades[0].form; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("the trade's form = %v, want %v", got, want)
	}
	p := trades[0].proof
	if p.typ != "dpop+jwt" || p.alg != "ES256" {
		t.Errorf("the trade's proof is typ %q alg %q, want dpop+jwt ES256", p.typ, p.alg)
	}
	if p.claims["htm"] != http.MethodPost || p.claims["htu"] != broker.URL+"/v1/oauth/token" {
		t.Errorf("the trade's proof names %v %v, want POST %s/v1/oauth/token", p.claims["htm"], p.claims["htu"], broker.URL)
	}
	if _, named := p.claims["ath"]; named {
		t.Error("the trade's proof names an access token; a token endpoint request presents none")
	}
	if iat, _ := p.claims["iat"].(float64); int64(iat) != at.Unix() {
		t.Errorf("the trade's proof iat = %v, want the clock's %d", p.claims["iat"], at.Unix())
	}
	if jti, _ := p.claims["jti"].(string); jti == "" {
		t.Error("the trade's proof names no jti")
	}
}

// TestEachHubCallPresentsTheTokenBesideAProofOfItsKey fails if a call through
// the transport does not carry `Authorization: DPoP <token>` and a proof that
// the key the trade proved signed, naming the call's method, its URL without
// the query, and the token's hash; if two calls share a jti; if the body does
// not arrive whole; or if a second call trades again while the token is good.
func TestEachHubCallPresentsTheTokenBesideAProofOfItsKey(t *testing.T) {
	broker := newStubBroker(t, "tok-1")
	hub := newStubHub(t)
	source := newTestSource(t, broker.URL, nil, &subjects{})
	client := &http.Client{Transport: source.Transport(nil)}

	publish, err := http.NewRequestWithContext(t.Context(), http.MethodPost, hub.URL+"/v1/messages/publish", strings.NewReader(`{"topic":"notifications.ghostwispr.s.session.started"}`))
	if err != nil {
		t.Fatal(err)
	}
	publish.Header.Set("Content-Type", "application/json")
	lookup, err := http.NewRequestWithContext(t.Context(), http.MethodGet, hub.URL+"/v1/registry/ses-other?include=unresponsive", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range []*http.Request{publish, lookup} {
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", req.Method, req.URL.Path, err)
		}
		_ = resp.Body.Close()
	}

	trades := broker.traded()
	if len(trades) != 1 {
		t.Fatalf("the broker was sent %d trades for two calls, want 1", len(trades))
	}
	received := hub.received()
	if len(received) != 2 {
		t.Fatalf("the hub received %d calls, want 2", len(received))
	}
	sum := sha256.Sum256([]byte("tok-1"))
	ath := base64.RawURLEncoding.EncodeToString(sum[:])
	jtis := map[any]bool{}
	for i, want := range []struct{ method, path string }{{http.MethodPost, "/v1/messages/publish"}, {http.MethodGet, "/v1/registry/ses-other"}} {
		got := received[i]
		if auth := got.header.Get("Authorization"); auth != "DPoP tok-1" {
			t.Errorf("%s: Authorization = %q, want DPoP tok-1", want.path, auth)
		}
		p := readProof(t, got.header.Get("DPoP"))
		if fmt.Sprint(p.jwk) != fmt.Sprint(trades[0].proof.jwk) {
			t.Errorf("%s: the proof's key %v is not the key the trade proved, %v", want.path, p.jwk, trades[0].proof.jwk)
		}
		if p.claims["htm"] != want.method || p.claims["htu"] != hub.URL+want.path || p.claims["ath"] != ath {
			t.Errorf("%s: the proof names %v %v ath %v, want %s %s%s ath %s", want.path, p.claims["htm"], p.claims["htu"], p.claims["ath"], want.method, hub.URL, want.path, ath)
		}
		jtis[p.claims["jti"]] = true
	}
	if len(jtis) != 2 {
		t.Errorf("the two calls' proofs share a jti: %v", jtis)
	}
	if received[0].body != `{"topic":"notifications.ghostwispr.s.session.started"}` || received[0].header.Get("Content-Type") != "application/json" {
		t.Errorf("the publish arrived as %q (%q), want its body and type whole", received[0].body, received[0].header.Get("Content-Type"))
	}
	if received[1].query != "include=unresponsive" {
		t.Errorf("the lookup's query arrived as %q, want include=unresponsive", received[1].query)
	}
}

// TestATokenIsTradedAgainBeforeItLapses fails if the source trades again while
// its token has more than its renewal margin left, or does not trade again,
// behind the calls, once that margin is reached, and then present the new
// token.
func TestATokenIsTradedAgainBeforeItLapses(t *testing.T) {
	broker := newStubBroker(t, "tok-1", "tok-2")
	broker.with(func(b *stubBroker) { b.expires = 600 })
	clk := &clock{now: time.Now()}
	source := newTestSource(t, broker.URL, clk.Now, &subjects{})
	if token, err := source.Token(context.Background()); err != nil || token != "tok-1" {
		t.Fatalf("first Token = %q, %v; want tok-1", token, err)
	}
	clk.advance(299 * time.Second) // 600 s tokens renew 300 s before they lapse
	if token, err := source.Token(context.Background()); err != nil || token != "tok-1" || !idle(source) || len(broker.traded()) != 1 {
		t.Fatalf("Token with 301 s left = %q, %v after %d trades; want tok-1 from the one trade", token, err, len(broker.traded()))
	}
	clk.advance(2 * time.Second)
	waitFor(t, "the renewed token", func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		token, err := source.Token(ctx)
		return err == nil && token == "tok-2"
	})
	if n := len(broker.traded()); n != 2 {
		t.Errorf("the renewal made %d trades in all, want 2", n)
	}
	if reads := broker.settingsReads(); reads != 1 {
		t.Errorf("the broker's settings were read %d times, want once", reads)
	}
}

// TestARefusedTradeSendsNothingAndSaysWhy fails if a call goes to the hub when
// the broker refused the trade, if the error does not name the broker's OAuth
// error and its description, or if it ever holds the subject token.
func TestARefusedTradeSendsNothingAndSaysWhy(t *testing.T) {
	for name, tc := range map[string]struct {
		description string
		want        string
	}{
		"its description":                         {"the account ghost-wispr@example.test is not one BROKER_VM_SERVICES lists", "invalid_grant: the account ghost-wispr@example.test is not one BROKER_VM_SERVICES lists"},
		"a description holding the subject token": {"cannot read " + testSubject, "invalid_grant"},
	} {
		t.Run(name, func(t *testing.T) {
			broker := newStubBroker(t, "tok-1")
			body, _ := json.Marshal(map[string]string{"error": "invalid_grant", "error_description": tc.description})
			broker.with(func(b *stubBroker) { b.refusal, b.status = string(body), http.StatusBadRequest })
			hub := newStubHub(t)
			source := newTestSource(t, broker.URL, nil, &subjects{})
			client := &http.Client{Transport: source.Transport(nil)}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, hub.URL+"/v1/messages/publish", strings.NewReader(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Do(req)
			if err == nil {
				_ = resp.Body.Close()
				t.Fatal("the call succeeded with the trade refused")
			}
			if n := len(hub.received()); n != 0 {
				t.Fatalf("the hub received %d calls with the trade refused, want none", n)
			}
			if len(broker.traded()) != 1 {
				t.Fatalf("control: the broker was sent %d trades, want 1", len(broker.traded()))
			}
			text := err.Error()
			if !strings.HasSuffix(text, "HTTP 400: "+tc.want) || !strings.Contains(text, "under session "+testSession) {
				t.Errorf("error = %q, want the session and HTTP 400: %s", text, tc.want)
			}
			if strings.Contains(text, testSubject) {
				t.Errorf("error = %q holds the subject token", text)
			}
		})
	}
}

// TestATokenTheHubSaysIsNotActiveIsTradedAgain fails if the source presents a
// token again after the hub answered 401 BROKER_TOKEN_NOT_ACTIVE for it, or if
// that answer does not reach the caller whole.
func TestATokenTheHubSaysIsNotActiveIsTradedAgain(t *testing.T) {
	broker := newStubBroker(t, "tok-1", "tok-2")
	hub := newStubHub(t)
	// A refusal is handed on as its JSON written again (scrubbed), keys in order.
	const ended = `{"code":"BROKER_TOKEN_NOT_ACTIVE","error":"the broker ended this token"}`
	hub.answerWith(func(r *http.Request) (int, string) {
		if r.Header.Get("Authorization") == "DPoP tok-1" {
			return http.StatusUnauthorized, ended
		}
		return http.StatusOK, `{}`
	})
	source := newTestSource(t, broker.URL, nil, &subjects{})
	client := &http.Client{Transport: source.Transport(nil)}
	statuses := []int{}
	for range 2 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, hub.URL+"/v1/registry/ses-x", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized && string(body) != ended {
			t.Errorf("the 401 reached the caller as %q, want it whole", body)
		}
		statuses = append(statuses, resp.StatusCode)
	}
	if fmt.Sprint(statuses) != "[401 200]" || len(broker.traded()) != 2 {
		t.Fatalf("statuses %v after %d trades, want [401 200] after 2: the ended token is traded again", statuses, len(broker.traded()))
	}
}

// TestABrokerThatTradesNoMachineIdentityIsNotAsked fails if the source mints
// an ID token or posts a trade when the broker's settings name no
// google_exchange_audience.
func TestABrokerThatTradesNoMachineIdentityIsNotAsked(t *testing.T) {
	broker := newStubBroker(t, "tok-1")
	broker.with(func(b *stubBroker) { b.audience = "" })
	minted := &subjects{}
	source := newTestSource(t, broker.URL, nil, minted)
	_, err := source.Token(context.Background())
	if err == nil || !strings.Contains(err.Error(), "google_exchange_audience") {
		t.Fatalf("Token = %v, want an error naming google_exchange_audience", err)
	}
	if len(minted.audiences) != 0 || len(broker.traded()) != 0 {
		t.Fatalf("minted %d ID tokens and posted %d trades, want none", len(minted.audiences), len(broker.traded()))
	}
}

// TestATradeFollowsNoRedirect fails if a broker's redirect moves the trade,
// and so the unit's Google ID token, to another server.
func TestATradeFollowsNoRedirect(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	t.Cleanup(other.Close)
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/settings" {
			_, _ = io.WriteString(w, `{"google_exchange_audience":"`+testAudience+`"}`)
			return
		}
		http.Redirect(w, r, other.URL+"/v1/oauth/token", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(broker.Close)
	source := newTestSource(t, broker.URL, nil, &subjects{})
	if _, err := source.Token(context.Background()); err == nil || !strings.Contains(err.Error(), "HTTP 307") {
		t.Fatalf("Token = %v, want the 307 as a refusal", err)
	}
	if n := elsewhere.Load(); n != 0 {
		t.Fatalf("the redirect's target was sent %d requests, want none", n)
	}
}

// TestNewSourceRefusesWhatCannotTrade fails if a source is made with a broker
// URL that is not https or http to a loopback host, or that carries user
// info, a query or a fragment, or with no session name or subject source. A
// broker on plain http that anyone on the path could answer would choose the
// audience of the unit's Google ID token.
func TestNewSourceRefusesWhatCannotTrade(t *testing.T) {
	minted := &subjects{}
	for name, cfg := range map[string]Config{
		"a NATS URL":           {BrokerURL: "nats://broker.example.test:4222", Session: testSessionName, Subject: minted.mint},
		"no host":              {BrokerURL: "https://", Session: testSessionName, Subject: minted.mint},
		"plain http":           {BrokerURL: "http://broker.example.test", Session: testSessionName, Subject: minted.mint},
		"user info":            {BrokerURL: "https://user:pass@broker.example.test", Session: testSessionName, Subject: minted.mint},
		"a query":              {BrokerURL: "https://broker.example.test/?a=b", Session: testSessionName, Subject: minted.mint},
		"a fragment":           {BrokerURL: "https://broker.example.test/#f", Session: testSessionName, Subject: minted.mint},
		"no session source":    {BrokerURL: "https://broker.example.test", Subject: minted.mint},
		"no subject":           {BrokerURL: "https://broker.example.test", Session: testSessionName},
		"http to another host": {BrokerURL: "http://10.0.0.1:8080", Session: testSessionName, Subject: minted.mint},
	} {
		if _, err := NewSource(&cfg); err == nil {
			t.Errorf("%s: NewSource made a source", name)
		}
	}
	for _, good := range []string{"https://broker.example.test/", "http://127.0.0.1:8080", "http://localhost:8080", "http://[::1]:8080"} {
		if _, err := NewSource(&Config{BrokerURL: good, Session: testSessionName, Subject: minted.mint}); err != nil {
			t.Errorf("control: NewSource refused %s: %v", good, err)
		}
	}
}

// TestARenewalRunsBehindTheCallsWhileTheTokenIsLive fails if a call waits for
// a renewal while the token held has more than its margin left, if a renewal
// the broker cannot answer drops that token or is tried again before its
// backoff, or if the token is still presented inside its margin.
func TestARenewalRunsBehindTheCallsWhileTheTokenIsLive(t *testing.T) {
	broker := newStubBroker(t, "tok-1", "tok-2")
	broker.with(func(b *stubBroker) { b.expires = 600 })
	clk := &clock{now: time.Now()}
	source := newTestSource(t, broker.URL, clk.Now, &subjects{})
	if token, err := source.Token(context.Background()); err != nil || token != "tok-1" {
		t.Fatalf("first Token = %q, %v; want tok-1", token, err)
	}
	broker.with(func(b *stubBroker) {
		b.refusal, b.status = `{"error":"temporarily_unavailable"}`, http.StatusServiceUnavailable
	})
	clk.advance(301 * time.Second) // due for renewal: 299 s left
	if token, err := source.Token(context.Background()); err != nil || token != "tok-1" {
		t.Fatalf("Token due for renewal = %q, %v; want tok-1 at once, the renewal behind it", token, err)
	}
	waitFor(t, "the renewal to end", func() bool { return len(broker.traded()) == 2 && idle(source) })
	if token, err := source.Token(context.Background()); err != nil || token != "tok-1" {
		t.Fatalf("Token after a renewal the broker could not answer = %q, %v; want tok-1 kept", token, err)
	}
	if !idle(source) || len(broker.traded()) != 2 {
		t.Fatalf("a renewal started again before its backoff: %d trades", len(broker.traded()))
	}
	clk.advance(31 * time.Second) // past the backoff
	if token, err := source.Token(context.Background()); err != nil || token != "tok-1" {
		t.Fatalf("Token after the backoff = %q, %v; want tok-1, a renewal behind it", token, err)
	}
	waitFor(t, "the second renewal to end", func() bool { return len(broker.traded()) == 3 && idle(source) })
	clk.advance(240 * time.Second) // 28 s left: inside the margin
	if token, err := source.Token(context.Background()); err == nil || token != "" || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("Token inside the margin = %q, %v; want the trade's 503, not the old token", token, err)
	}
}

// TestABrokerRefusalOfARenewalDropsTheToken fails if the token held is still
// presented after the broker refused to trade the identity again: the broker
// no longer trades it, as legion's client reads such a refusal.
func TestABrokerRefusalOfARenewalDropsTheToken(t *testing.T) {
	broker := newStubBroker(t, "tok-1")
	broker.with(func(b *stubBroker) { b.expires = 600 })
	clk := &clock{now: time.Now()}
	source := newTestSource(t, broker.URL, clk.Now, &subjects{})
	if token, err := source.Token(context.Background()); err != nil || token != "tok-1" {
		t.Fatalf("first Token = %q, %v; want tok-1", token, err)
	}
	broker.with(func(b *stubBroker) { b.refusal, b.status = `{"error":"invalid_grant"}`, http.StatusBadRequest })
	clk.advance(301 * time.Second)
	if token, _ := source.Token(context.Background()); token != "tok-1" {
		t.Fatalf("control: Token due for renewal = %q, want tok-1", token)
	}
	waitFor(t, "the renewal to end", func() bool { return len(broker.traded()) == 2 && idle(source) })
	if token, err := source.Token(context.Background()); err == nil || token != "" || !strings.Contains(err.Error(), "invalid_grant") {
		t.Fatalf("Token after the broker refused the identity = %q, %v; want a trade refused invalid_grant", token, err)
	}
}

// TestConcurrentCallsShareOneTrade fails if calls made at once with no token
// make more than one trade between them, or if any goes out without it.
func TestConcurrentCallsShareOneTrade(t *testing.T) {
	broker := newStubBroker(t, "tok-1", "tok-2")
	hub := newStubHub(t)
	source := newTestSource(t, broker.URL, nil, &subjects{})
	client := &http.Client{Transport: source.Transport(nil)}
	const calls = 8
	var group sync.WaitGroup
	failed := make(chan error, calls)
	for range calls {
		group.Go(func() {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, hub.URL+"/v1/sessions", http.NoBody)
			if err == nil {
				var resp *http.Response
				if resp, err = client.Do(req); err == nil {
					_ = resp.Body.Close()
				}
			}
			if err != nil {
				failed <- err
			}
		})
	}
	group.Wait()
	close(failed)
	for err := range failed {
		t.Errorf("a call failed: %v", err)
	}
	if n := len(broker.traded()); n != 1 {
		t.Fatalf("%d calls at once made %d trades, want 1", calls, n)
	}
	for _, got := range hub.received() {
		if got.header.Get("Authorization") != "DPoP tok-1" {
			t.Errorf("a call presented %q, want DPoP tok-1", got.header.Get("Authorization"))
		}
	}
	if n := len(hub.received()); n != calls {
		t.Fatalf("the hub received %d calls, want %d", n, calls)
	}
}

// TestASessionNameThatCannotBeReadTradesNothing fails if a trade goes on, or
// the unit's ID token is minted, when the session name cannot be read: the
// call it serves is not sent, and the next call tries again.
func TestASessionNameThatCannotBeReadTradesNothing(t *testing.T) {
	broker := newStubBroker(t, "tok-1")
	minted := &subjects{}
	var unreadable atomic.Bool
	unreadable.Store(true)
	source, err := NewSource(&Config{BrokerURL: broker.URL, Subject: minted.mint, Session: func() (string, error) {
		if unreadable.Load() {
			return "", errors.New("app_state is locked")
		}
		return testSession, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.Token(context.Background()); err == nil || !strings.Contains(err.Error(), "read the session name") {
		t.Fatalf("Token = %v, want the session name's read refused", err)
	}
	if len(minted.asked()) != 0 || len(broker.traded()) != 0 {
		t.Fatalf("minted %d ID tokens and posted %d trades with no session name, want none", len(minted.asked()), len(broker.traded()))
	}
	unreadable.Store(false)
	if token, err := source.Token(context.Background()); err != nil || token != "tok-1" {
		t.Fatalf("control: Token once the name reads = %q, %v; want tok-1", token, err)
	}
}

// lockedBuffer is a log destination the test reads while a trade writes it.
type lockedBuffer struct {
	mu   sync.Mutex
	text strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.String()
}

// TestEachTradeIsLoggedWithoutItsTokens fails if a trade that lands writes no
// line naming its session and expiry, which the runbook's check reads, or if
// a line holds the access token or the ID token.
func TestEachTradeIsLoggedWithoutItsTokens(t *testing.T) {
	broker := newStubBroker(t, "tok-1")
	var logs lockedBuffer
	source, err := NewSource(&Config{BrokerURL: broker.URL, Session: testSessionName, Subject: (&subjects{}).mint,
		Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.Token(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the trade's log line", func() bool {
		return strings.Contains(logs.String(), "traded the unit's Google identity for a broker token")
	})
	text := logs.String()
	if !strings.Contains(text, "session="+testSession) || !strings.Contains(text, "expires=") {
		t.Errorf("the trade's line %q names no session or expiry", text)
	}
	if strings.Contains(text, "tok-1") || strings.Contains(text, testSubject) {
		t.Errorf("the log %q holds a token", text)
	}
}

// TestARenewalTheBrokerHoldsDoesNotHoldTheCalls fails if a call that finds a
// live token due for renewal waits for that renewal: it returns before the
// broker answers, and the new token is presented once it has.
func TestARenewalTheBrokerHoldsDoesNotHoldTheCalls(t *testing.T) {
	broker := newStubBroker(t, "tok-1", "tok-2")
	broker.with(func(b *stubBroker) { b.expires = 600 })
	clk := &clock{now: time.Now()}
	source := newTestSource(t, broker.URL, clk.Now, &subjects{})
	if token, err := source.Token(context.Background()); err != nil || token != "tok-1" {
		t.Fatalf("first Token = %q, %v; want tok-1", token, err)
	}
	gate := make(chan struct{})
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(gate) }) })
	broker.with(func(b *stubBroker) { b.gate = gate })
	clk.advance(301 * time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if token, err := source.Token(ctx); err != nil || token != "tok-1" {
		t.Fatalf("Token with the renewal held = %q, %v; want tok-1 before the broker answers", token, err)
	}
	waitFor(t, "the held renewal to reach the broker", func() bool { return len(broker.traded()) == 2 })
	if idle(source) {
		t.Fatal("control: the renewal ended while the broker held it")
	}
	release.Do(func() { close(gate) })
	waitFor(t, "the renewed token", func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		token, err := source.Token(ctx)
		return err == nil && token == "tok-2"
	})
}

// TestCallersWithNoTokenShareOneTradeAndOneMayLeave fails if callers that
// find no token while a trade is in flight start trades of their own, if one
// that stops waiting cancels the trade for the others, or if it does not
// return when its own context ends.
func TestCallersWithNoTokenShareOneTradeAndOneMayLeave(t *testing.T) {
	broker := newStubBroker(t, "tok-1", "tok-2")
	gate := make(chan struct{})
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(gate) }) })
	broker.with(func(b *stubBroker) { b.gate = gate })
	source := newTestSource(t, broker.URL, nil, &subjects{})

	leaving, leave := context.WithCancel(context.Background())
	left := make(chan error, 1)
	go func() {
		_, err := source.Token(leaving)
		left <- err
	}()
	waitFor(t, "the first trade to reach the broker", func() bool { return len(broker.traded()) == 1 })
	type answer struct {
		token string
		err   error
	}
	stayed := make(chan answer, 2)
	for range 2 {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), testWaitFor)
			defer cancel()
			token, err := source.Token(ctx)
			stayed <- answer{token, err}
		}()
	}
	waitFor(t, "all three callers to wait for the one trade", func() bool { return waiters(source) == 3 })
	leave()
	select {
	case err := <-left:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the caller that left got %v, want its own cancel", err)
		}
	case <-time.After(testWaitFor):
		t.Fatal("the caller that left was not answered when its context ended")
	}
	release.Do(func() { close(gate) })
	for range 2 {
		select {
		case got := <-stayed:
			if got.err != nil || got.token != "tok-1" {
				t.Errorf("a caller that stayed got %q, %v; want the shared trade's tok-1", got.token, got.err)
			}
		case <-time.After(testWaitFor):
			t.Fatal("a caller that stayed was never answered")
		}
	}
	if n := len(broker.traded()); n != 1 {
		t.Fatalf("three callers with no token made %d trades, want 1", n)
	}
}

// testWaitFor bounds each wait of a test on the code under test.
const testWaitFor = 10 * time.Second

// TestARateLimitedRenewalKeepsTheToken fails if the broker's 429, an OAuth
// error on an outage status, drops the live token as a final refusal would.
func TestARateLimitedRenewalKeepsTheToken(t *testing.T) {
	broker := newStubBroker(t, "tok-1")
	broker.with(func(b *stubBroker) { b.expires = 600 })
	clk := &clock{now: time.Now()}
	source := newTestSource(t, broker.URL, clk.Now, &subjects{})
	if token, err := source.Token(context.Background()); err != nil || token != "tok-1" {
		t.Fatalf("first Token = %q, %v; want tok-1", token, err)
	}
	broker.with(func(b *stubBroker) {
		b.refusal, b.status = `{"error":"temporarily_unavailable"}`, http.StatusTooManyRequests
	})
	clk.advance(301 * time.Second)
	if token, _ := source.Token(context.Background()); token != "tok-1" {
		t.Fatalf("control: Token due for renewal = %q, want tok-1", token)
	}
	waitFor(t, "the renewal to end", func() bool { return len(broker.traded()) == 2 && idle(source) })
	if token, err := source.Token(context.Background()); err != nil || token != "tok-1" || len(broker.traded()) != 2 {
		t.Fatalf("Token after a 429 = %q, %v after %d trades; want tok-1 kept and no trade before the backoff", token, err, len(broker.traded()))
	}
}

// TestARefusingSourceSendsNothing fails if a Source for a broker the unit
// cannot use lets a call through its Transport.
func TestARefusingSourceSendsNothing(t *testing.T) {
	hub := newStubHub(t)
	source := Refusing(errors.New("the broker URL is refused"))
	client := &http.Client{Transport: source.Transport(nil)}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, hub.URL+"/v1/messages/publish", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if resp, err := client.Do(req); err == nil {
		_ = resp.Body.Close()
		t.Fatal("the call succeeded through a refusing source")
	}
	if n := len(hub.received()); n != 0 {
		t.Fatalf("the hub received %d calls, want none", n)
	}
}

// TestARefusalPrintsNoTokenAndNoUnknownCode fails if a refusal's error
// carries a JSON Web Token the broker repeated in its description, or a code
// the OAuth specifications do not define, which is the broker's own text.
func TestARefusalPrintsNoTokenAndNoUnknownCode(t *testing.T) {
	const planted = "eyJhbGciOiJFUzI1NiJ9.eyJzdWIiOiJwbGFudGVkIn0.c2ln"
	for name, tc := range map[string]struct{ body, want, absent string }{
		"a token in the description": {`{"error":"invalid_grant","error_description":"bad token ` + planted + `"}`, "HTTP 400: invalid_grant", planted},
		"an unknown code":            {`{"error":"` + planted + `"}`, "HTTP 400: other_error", planted},
	} {
		t.Run(name, func(t *testing.T) {
			broker := newStubBroker(t, "tok-1")
			broker.with(func(b *stubBroker) { b.refusal, b.status = tc.body, http.StatusBadRequest })
			source := newTestSource(t, broker.URL, nil, &subjects{})
			_, err := source.Token(context.Background())
			if err == nil || !strings.HasSuffix(err.Error(), tc.want) || strings.Contains(err.Error(), tc.absent) {
				t.Fatalf("Token = %v, want an error ending %q with no planted token", err, tc.want)
			}
		})
	}
}

// waiters is the number of callers that waited for source's trade in flight,
// or 0 when none is.
func waiters(source *Source) int {
	source.mu.Lock()
	defer source.mu.Unlock()
	if source.flight == nil {
		return 0
	}
	return source.flight.waiters
}

// TestNoIssuedTokenReachesAnAnswerAnErrorOrALog fails if the token the source
// presents reaches the caller in the body of a hub's refusal that repeats it,
// or reaches an error or a log line from a broker's refusal that repeats it,
// also after the refusal dropped it. The hub's answer stays whole otherwise.
func TestNoIssuedTokenReachesAnAnswerAnErrorOrALog(t *testing.T) {
	broker := newStubBroker(t, "tok-opaque-1")
	broker.with(func(b *stubBroker) { b.expires = 600 })
	hub := newStubHub(t)
	hub.answerWith(func(r *http.Request) (int, string) {
		return http.StatusForbidden, `{"error":"token tok-opaque-1 may not","reason":"tok-opaque-1"}`
	})
	var logs lockedBuffer
	clk := &clock{now: time.Now()}
	source, err := NewSource(&Config{BrokerURL: broker.URL, Session: testSessionName, Subject: (&subjects{}).mint, Now: clk.Now,
		Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: source.Transport(nil)}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, hub.URL+"/v1/sessions", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if want := `{"error":"token (withheld) may not","reason":"(withheld)"}`; string(body) != want {
		t.Fatalf("the hub's refusal reached the caller as %q, want %q", body, want)
	}
	if got := len(hub.received()); got != 1 || hub.received()[0].header.Get("Authorization") != "DPoP tok-opaque-1" {
		t.Fatal("control: the call did not present tok-opaque-1")
	}

	broker.with(func(b *stubBroker) {
		b.refusal, b.status = `{"error":"invalid_grant","error_description":"tok-opaque-1 has ended"}`, http.StatusBadRequest
	})
	clk.advance(301 * time.Second)
	_, _ = source.Token(context.Background()) // the held token, and its renewal behind
	waitFor(t, "the refused renewal", func() bool { return len(broker.traded()) == 2 && idle(source) })
	_, err = source.Token(context.Background()) // the token is dropped: this trade is refused too
	if err == nil || !strings.HasSuffix(err.Error(), "HTTP 400: invalid_grant") {
		t.Fatalf("Token after the refusal = %v, want invalid_grant with its description withheld", err)
	}
	waitFor(t, "both refusals' log lines", func() bool { return strings.Count(logs.String(), "the broker token trade failed") == 2 })
	if text := logs.String(); strings.Contains(text, "tok-opaque-1") {
		t.Errorf("the log %q holds the token", text)
	}
}

// TestAHubThatRepeatsTheTokenReachesNoListenerError fails if the presented
// token reaches an envoy.Listener's error, its fields or its body from a hub
// refusal that repeats it with JSON escapes, or under a key it repeats with a
// null, which a typed decode would read another way than a generic one; from a
// redirect whose Location Go cannot parse, which Go's client quotes in its
// error before it asks the caller's redirect policy; or from a response line
// Go cannot parse, which its transport quotes in its error.
func TestAHubThatRepeatsTheTokenReachesNoListenerError(t *testing.T) {
	const token = "tok-opaque-1"
	broker := newStubBroker(t, token)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "DPoP "+token {
			t.Errorf("control: %s presented %q, want the token", r.URL.Path, r.Header.Get("Authorization"))
		}
		switch r.URL.Path {
		case "/v1/sessions":
			w.Header().Set("Location", "http://%zz/"+token)
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		case "/v1/registry/ses-repeated":
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":"`+token+` is refused","error":null}`)
			return
		case "/v1/registry/ses-huge":
			// A number past float64's range, which a generic decode into float64 refuses.
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"n":1e999,"error":"tok\u002dopaque\u002d1 is refused"}`)
			return
		case "/v1/registry/ses-text":
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `refused: "tok\u002dopaque\u002d1"`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":"tok\u002dopaque\u002d1 is refused","reason":"`+token+`"}`)
	}))
	t.Cleanup(hub.Close)
	garbled, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = garbled.Close() })
	go func() {
		for {
			conn, err := garbled.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				req, err := http.ReadRequest(bufio.NewReader(conn))
				if err != nil {
					return
				}
				if strings.HasSuffix(req.URL.Path, "/ses-trailer") {
					// A 200 whose chunked body ends in a trailer line Go cannot
					// parse, which its body read quotes.
					_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n"+
						"2\r\n{}\r\n0\r\n"+token+" is no trailer\r\n\r\n")
					return
				}
				// Go reads the status code first, then quotes a version it cannot parse.
				_, _ = io.WriteString(conn, token+" 200 OK\r\n\r\n")
			}()
		}
	}()
	source := newTestSource(t, broker.URL, nil, &subjects{})
	client := &http.Client{Transport: source.Transport(nil), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	listener, err := envoy.NewListener(hub.URL, client)
	if err != nil {
		t.Fatal(err)
	}
	garbledListener, err := envoy.NewListener("http://"+garbled.Addr().String(), client)
	if err != nil {
		t.Fatal(err)
	}
	_, lookupErr := listener.Lookup(t.Context(), "ses-other")
	_, repeatedErr := listener.Lookup(t.Context(), "ses-repeated")
	_, hugeErr := listener.Lookup(t.Context(), "ses-huge")
	_, textErr := listener.Lookup(t.Context(), "ses-text")
	_, listErr := listener.Sessions(t.Context(), "", "")
	_, garbledErr := garbledListener.Lookup(t.Context(), "ses-other")
	_, trailerErr := garbledListener.Lookup(t.Context(), "ses-trailer")
	for name, err := range map[string]error{"the refusal": lookupErr, "the repeated key": repeatedErr, "the huge number": hugeErr, "the text": textErr, "the redirect": listErr} {
		var refused *envoy.ListenerError
		if !errors.As(err, &refused) {
			t.Errorf("%s: %v, want the listener's answer", name, err)
			continue
		}
		for _, text := range []string{err.Error(), refused.Message, refused.Reason, string(refused.Body)} {
			if strings.Contains(text, token) {
				t.Errorf("%s: %q holds the token", name, text)
			}
		}
	}
	if garbledErr == nil || strings.Contains(garbledErr.Error(), token) || !strings.Contains(garbledErr.Error(), `malformed HTTP version "(withheld)"`) {
		t.Errorf("the garbled response's error = %v, want the transport's words with the token withheld", garbledErr)
	}
	if trailerErr == nil || strings.Contains(trailerErr.Error(), token) || !strings.Contains(trailerErr.Error(), "(withheld) is no trailer") {
		t.Errorf("the malformed trailer's error = %v, want the body read's words with the token withheld", trailerErr)
	}
	var refused *envoy.ListenerError
	if errors.As(lookupErr, &refused) && refused.Message != "(withheld) is refused" {
		t.Errorf("control: the refusal's error = %q, want the rest of the hub's words", refused.Message)
	}
	if !errors.As(textErr, &refused) || refused.Message != "(the hub's answer is withheld: it is not JSON)" {
		t.Errorf("the plain-text refusal reached the listener as %v, want the fixed withheld answer", textErr)
	}
}
