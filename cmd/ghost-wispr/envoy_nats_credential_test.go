package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// nonceNATS is a NATS server behind an auth service as the unit's session sees
// one: each connection is sent a nonce of its own, each CONNECT's credential
// fields are kept with that nonce, and every CONNECT is admitted.
type nonceNATS struct {
	listener net.Listener
	mu       sync.Mutex
	connects []unitConnect
	n        int
}

// unitConnect is one CONNECT's credential fields and the nonce its connection
// was sent.
type unitConnect struct {
	Nonce string `json:"-"`
	Token string `json:"auth_token"`
	Sig   string `json:"sig"`
	JWT   string `json:"jwt"`
}

func newNonceNATS(t *testing.T) *nonceNATS {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &nonceNATS{listener: listener}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go server.serve(conn)
		}
	}()
	return server
}

func (s *nonceNATS) url() string { return "nats://" + s.listener.Addr().String() }

func (s *nonceNATS) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	s.mu.Lock()
	s.n++
	nonce := fmt.Sprintf("unit-nonce-%d", s.n)
	s.mu.Unlock()
	if _, err := fmt.Fprintf(conn, `INFO {"server_id":"unit-hub","version":"2.10.0","proto":1,"max_payload":1048576,"headers":true,"auth_required":true,"nonce":%q}`+"\r\n", nonce); err != nil {
		return
	}
	lines := bufio.NewScanner(conn)
	lines.Buffer(make([]byte, 64*1024), 1<<20)
	for lines.Scan() {
		line := lines.Text()
		switch {
		case strings.HasPrefix(line, "CONNECT "):
			var connect unitConnect
			_ = json.Unmarshal([]byte(strings.TrimPrefix(line, "CONNECT ")), &connect)
			connect.Nonce = nonce
			s.mu.Lock()
			s.connects = append(s.connects, connect)
			s.mu.Unlock()
		case strings.HasPrefix(line, "PING"):
			if _, err := conn.Write([]byte("PONG\r\n")); err != nil {
				return
			}
		}
	}
}

func (s *nonceNATS) seen() []unitConnect {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]unitConnect(nil), s.connects...)
}

// verifiedJWS checks compact as an ES256 JWS signed by the P-256 key its header
// embeds, and returns that key's coordinates and the claims. One that does not
// verify fails t.
func verifiedJWS(t *testing.T, compact string) (jwk map[string]string, claims map[string]any) {
	t.Helper()
	parts := strings.Split(compact, ".")
	if len(parts) != 3 {
		t.Fatalf("%q is not a compact JWS", compact)
	}
	part := func(i int) []byte {
		data, err := base64.RawURLEncoding.DecodeString(parts[i])
		if err != nil {
			t.Fatalf("JWS part %d is not base64url: %v", i, err)
		}
		return data
	}
	var header struct {
		Typ string            `json:"typ"`
		Alg string            `json:"alg"`
		JWK map[string]string `json:"jwk"`
	}
	if err := json.Unmarshal(part(0), &header); err != nil || header.Typ != "dpop+jwt" || header.Alg != "ES256" {
		t.Fatalf("JWS header typ %q alg %q (%v), want dpop+jwt ES256", header.Typ, header.Alg, err)
	}
	if err := json.Unmarshal(part(1), &claims); err != nil {
		t.Fatalf("JWS claims are not JSON: %v", err)
	}
	x, _ := base64.RawURLEncoding.DecodeString(header.JWK["x"])
	y, _ := base64.RawURLEncoding.DecodeString(header.JWK["y"])
	key, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{4}, x...), y...))
	if err != nil {
		t.Fatalf("the JWS's jwk is no P-256 point: %v", err)
	}
	sig := part(2)
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if len(sig) != 64 || !ecdsa.Verify(key, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("the JWS's signature does not verify with the key it embeds")
	}
	return header.JWK, claims
}

// openVoiceSession starts the unit's voice session as the recorder does
// (startEnvoySession), with credential as its broker token, against hub and
// the NATS server nats, and waits for it to open.
func openVoiceSession(t *testing.T, hub string, nats *nonceNATS, state envoy.EnvoyState, credential envoyOpener) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	credential.open = func(ctx context.Context, listener *envoy.Listener, cfg *envoy.SessionConfig) (envoySession, error) {
		cfg.NATSURL = nats.url()
		return envoy.OpenSession(ctx, listener, cfg)
	}
	opened := make(chan envoySession, 1)
	stop, err := startEnvoySession(ctx, hub, state, discardLogger, credential,
		func(context.Context, *envoy.Message) error { return nil }, func(s envoySession) { opened <- s }, func(context.Context) {})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopCtx, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		stop(stopCtx)
	})
	select {
	case <-opened:
	case <-time.After(testWait):
		t.Fatal("the voice session never opened")
	}
}

// TestTheVoiceSessionsNATSConnectionPresentsTheUnitsBrokerToken fails if the
// recorder's voice session, with GHOST_WISPR_ENVOY_BROKER_URL set, connects to
// the hub's NATS without the broker token its listener calls present, which
// leaves it the hub's shared credential-free user: its CONNECT must carry the
// token the broker traded, and a proof the hub's auth service admits (an ES256
// dpop+jwt signed by the key the trade proved, naming htm CONNECT, htu
// nats:connect, that connection's nonce and the token's hash), and its
// registration on the listener must present the same token.
func TestTheVoiceSessionsNATSConnectionPresentsTheUnitsBrokerToken(t *testing.T) {
	runParallel(t)
	google := newUnitGoogleIdentity(t)
	broker := newUnitBroker(t)
	hub := newHeaderHub(t)
	nats := newNonceNATS(t)
	store, _ := storeSessions(t)
	cfg := &config.Config{EnvoyBrokerURL: broker.URL, GoogleCredentialsFile: google.path}
	cfg.Concierge.EnvoyURL = hub.URL
	credential := newEnvoyCredential(cfg, store, discardLogger)
	if credential == nil {
		t.Fatal("a unit with a broker URL got no broker credential")
	}
	state, err := envoy.LoadEnvoyState(store)
	if err != nil {
		t.Fatal(err)
	}
	openVoiceSession(t, hub.URL, nats, state, envoyOpener{hub: credential})

	connects := nats.seen()
	if len(connects) != 1 {
		t.Fatalf("the hub's NATS got %d CONNECTs, want 1", len(connects))
	}
	connect := connects[0]
	if connect.Token != unitBrokerToken || connect.JWT != "-" {
		t.Fatalf("CONNECT token %q jwt %q, want the broker's token and the placeholder user JWT", connect.Token, connect.JWT)
	}
	sig, err := base64.RawURLEncoding.DecodeString(connect.Sig)
	if err != nil {
		t.Fatalf("CONNECT sig is not base64url: %v", err)
	}
	jwk, claims := verifiedJWS(t, string(sig))
	broker.mu.Lock()
	tradeProofs := append([]string(nil), broker.proofs...)
	broker.mu.Unlock()
	if len(tradeProofs) != 1 {
		t.Fatalf("the broker was sent %d trades, want one token for the listener and NATS alike", len(tradeProofs))
	}
	tradeKey, _ := verifiedJWS(t, tradeProofs[0])
	if fmt.Sprint(jwk) != fmt.Sprint(tradeKey) {
		t.Fatalf("the CONNECT's proof is signed by %v, not the key the trade proved, %v", jwk, tradeKey)
	}
	sum := sha256.Sum256([]byte(unitBrokerToken))
	want := map[string]any{"htm": "CONNECT", "htu": "nats:connect", "nonce": connect.Nonce, "ath": base64.RawURLEncoding.EncodeToString(sum[:])}
	for claim, value := range want {
		if claims[claim] != value {
			t.Errorf("the CONNECT's proof %s = %v, want %v", claim, claims[claim], value)
		}
	}
	if trades := broker.traded(); trades[0].Get("session") != state.SessionID {
		t.Errorf("the token was traded under session %q, want the voice session's own, %q", trades[0].Get("session"), state.SessionID)
	}
	registered := false
	for _, call := range hub.received() {
		if call.path == "/v1/interests/subscribe" {
			registered = true
			if call.authorization != "DPoP "+unitBrokerToken {
				t.Errorf("the registration presented %q, want the token the CONNECT presented", call.authorization)
			}
		}
	}
	if !registered {
		t.Error("control: the session never registered on the listener")
	}
}

// TestWithNoBrokerTheVoiceSessionsNATSConnectionPresentsNone is the control of
// the test above: a unit that names no broker connects as before, with no
// token, signature or user JWT, and its session still opens.
func TestWithNoBrokerTheVoiceSessionsNATSConnectionPresentsNone(t *testing.T) {
	runParallel(t)
	hub := newHeaderHub(t)
	nats := newNonceNATS(t)
	store, _ := storeSessions(t)
	cfg := &config.Config{}
	cfg.Concierge.EnvoyURL = hub.URL
	state, err := envoy.LoadEnvoyState(store)
	if err != nil {
		t.Fatal(err)
	}
	openVoiceSession(t, hub.URL, nats, state, envoyOpener{hub: newEnvoyCredential(cfg, store, discardLogger)})
	if connects := nats.seen(); len(connects) != 1 || connects[0].Token != "" || connects[0].Sig != "" || connects[0].JWT != "" {
		t.Fatalf("CONNECTs %+v, want one with no credential", connects)
	}
}
