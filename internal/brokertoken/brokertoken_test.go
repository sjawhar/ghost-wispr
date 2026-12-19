package brokertoken

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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

func newTestSource(t *testing.T, brokerURL string, now func() time.Time, minted *subjects) *Source {
	t.Helper()
	source, err := NewSource(&Config{BrokerURL: brokerURL, Session: testSession, Subject: minted.mint, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	return source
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
// its token has more than its renewal margin left, or presents the old token
// once that margin is reached.
func TestATokenIsTradedAgainBeforeItLapses(t *testing.T) {
	broker := newStubBroker(t, "tok-1", "tok-2")
	broker.with(func(b *stubBroker) { b.expires = 600 })
	clk := &clock{now: time.Now()}
	source := newTestSource(t, broker.URL, clk.Now, &subjects{})
	if token, err := source.Token(context.Background()); err != nil || token != "tok-1" {
		t.Fatalf("first Token = %q, %v; want tok-1", token, err)
	}
	clk.advance(299 * time.Second) // 600 s tokens renew 300 s before they lapse
	if token, err := source.Token(context.Background()); err != nil || token != "tok-1" || len(broker.traded()) != 1 {
		t.Fatalf("Token with 301 s left = %q, %v after %d trades; want tok-1 from the one trade", token, err, len(broker.traded()))
	}
	clk.advance(2 * time.Second)
	if token, err := source.Token(context.Background()); err != nil || token != "tok-2" {
		t.Fatalf("Token with 299 s left = %q, %v; want the next trade's tok-2", token, err)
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
	const ended = `{"error":"the broker ended this token","code":"BROKER_TOKEN_NOT_ACTIVE"}`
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
// URL that is not http or https, or with no session name.
func TestNewSourceRefusesWhatCannotTrade(t *testing.T) {
	minted := &subjects{}
	for name, cfg := range map[string]Config{
		"a NATS URL":      {BrokerURL: "nats://broker.example.test:4222", Session: testSession, Subject: minted.mint},
		"no host":         {BrokerURL: "https://", Session: testSession, Subject: minted.mint},
		"no session name": {BrokerURL: "https://broker.example.test", Session: " ", Subject: minted.mint},
		"no subject":      {BrokerURL: "https://broker.example.test", Session: testSession},
	} {
		if _, err := NewSource(&cfg); err == nil {
			t.Errorf("%s: NewSource made a source", name)
		}
	}
	if _, err := NewSource(&Config{BrokerURL: "https://broker.example.test/", Session: testSession, Subject: minted.mint}); err != nil {
		t.Fatalf("control: NewSource refused a good config: %v", err)
	}
}
