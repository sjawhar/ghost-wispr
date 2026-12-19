package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

const (
	unitBrokerAudience = "test-broker-machine-audience"
	unitBrokerToken    = "unit-broker-token"
)

// unitGoogleIdentity is a service-account key file as google_credentials_file
// whose token_uri is a stand-in for Google's, which mints ID tokens for the
// audience each assertion asks for, and keeps each audience.
type unitGoogleIdentity struct {
	path, idToken string
	mu            sync.Mutex
	audiences     []string
}

func newUnitGoogleIdentity(t *testing.T) *unitGoogleIdentity {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"exp": time.Now().Add(time.Hour).Unix(), "email": "ghost-wispr@example-project.iam.gserviceaccount.com"})
	g := &unitGoogleIdentity{idToken: "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(payload) + "."}
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		var claims struct {
			TargetAudience string `json:"target_audience"`
		}
		if parts := strings.Split(r.PostForm.Get("assertion"), "."); len(parts) == 3 {
			decoded, _ := base64.RawURLEncoding.DecodeString(parts[1])
			_ = json.Unmarshal(decoded, &claims)
		}
		g.mu.Lock()
		g.audiences = append(g.audiences, claims.TargetAudience)
		g.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id_token": g.idToken})
	}))
	t.Cleanup(tokens.Close)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyFile, _ := json.Marshal(map[string]any{
		"type":         "service_account",
		"project_id":   "example-project",
		"private_key":  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
		"client_email": "ghost-wispr@example-project.iam.gserviceaccount.com",
		"token_uri":    tokens.URL,
	})
	g.path = filepath.Join(t.TempDir(), "service-account.json")
	if err := os.WriteFile(g.path, keyFile, 0o600); err != nil {
		t.Fatal(err)
	}
	return g
}

func (g *unitGoogleIdentity) asked() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.audiences...)
}

// unitBroker stands in for the secrets broker: its settings name the machine
// audience, and each trade it is sent is answered with unitBrokerToken. It
// keeps each trade's form and its DPoP proof, which names the key the token is
// bound to.
type unitBroker struct {
	*httptest.Server
	mu     sync.Mutex
	trades []url.Values
	proofs []string
}

func newUnitBroker(t *testing.T) *unitBroker {
	t.Helper()
	b := &unitBroker{}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/settings":
			_, _ = io.WriteString(w, `{"google_exchange_audience":"`+unitBrokerAudience+`"}`)
		case "/v1/oauth/token":
			_ = r.ParseForm()
			b.mu.Lock()
			b.trades = append(b.trades, r.PostForm)
			b.proofs = append(b.proofs, r.Header.Get("DPoP"))
			b.mu.Unlock()
			if r.Header.Get("DPoP") == "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":"invalid_dpop_proof"}`)
				return
			}
			_, _ = io.WriteString(w, `{"access_token":"`+unitBrokerToken+`","token_type":"DPoP","expires_in":3600}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(b.Close)
	return b
}

func (b *unitBroker) traded() []url.Values {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]url.Values(nil), b.trades...)
}

// headerHub stands in for the Envoy hub's listener on the routes the unit
// calls, and keeps each call's path with its Authorization and DPoP headers.
type headerHub struct {
	*httptest.Server
	mu    sync.Mutex
	calls []hubCall
}

type hubCall struct{ path, authorization, proof string }

func newHeaderHub(t *testing.T) *headerHub {
	t.Helper()
	h := &headerHub{}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.calls = append(h.calls, hubCall{path: r.URL.Path, authorization: r.Header.Get("Authorization"), proof: r.Header.Get("DPoP")})
		h.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/messages/publish":
			_, _ = io.WriteString(w, `{"event_id":"evt-1"}`)
		case r.URL.Path == "/v1/sessions":
			_, _ = io.WriteString(w, `[]`)
		case strings.HasPrefix(r.URL.Path, "/v1/registry/"):
			_, _ = io.WriteString(w, `{"session_id":"ses-other","state":"live"}`)
		case r.URL.Path == "/v1/interests/subscribe":
			_, _ = io.WriteString(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *headerHub) received() []hubCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]hubCall(nil), h.calls...)
}

// callUnitsHubRoutes makes one call of each of the unit's three clients of the
// hub, with credential: an event's publish, the voice session's listener (a
// registry read in place of the registration), and the agent functions'
// session list.
func callUnitsHubRoutes(t *testing.T, hub *headerHub, cfg *config.Config, state envoy.EnvoyState, publishing *envoyPublishing, opener envoyOpener) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	publishing.configure(ctx, cfg, discardLogger)
	if err := publishing.store.CreateSession("session-1", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := publishing.current.Load().PublishSessionStarted(ctx, "session-1"); err != nil {
		t.Fatalf("PublishSessionStarted: %v", err)
	}

	looked := make(chan error, 1)
	opener.open = func(ctx context.Context, listener *envoy.Listener, session *envoy.SessionConfig) (envoySession, error) {
		_, err := listener.Lookup(ctx, "ses-other")
		looked <- err
		return &adapterSession{id: session.SessionID}, nil
	}
	stop, err := startEnvoySession(ctx, hub.URL, state, discardLogger, opener, nil, func(envoySession) {}, func(context.Context) {})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-looked:
		if err != nil {
			t.Fatalf("the voice session's listener call: %v", err)
		}
	case <-time.After(testWait):
		t.Fatal("the voice session was never opened")
	}
	stop(context.Background())

	agents := newUnitAgents(cfg, &envoyLifetime{opener: opener}, discardLogger)
	if _, err := agents.listener.Sessions(ctx, "", ""); err != nil {
		t.Fatalf("the agent functions' session list: %v", err)
	}
}

// TestTheUnitsHubCallsPresentItsBrokerToken fails if, with
// GHOST_WISPR_ENVOY_BROKER_URL set, an event's publish, the voice session's
// listener call or the agent functions' registry read reaches the hub without
// the broker token, beside a DPoP proof; if that token was not traded for the
// unit's own Google identity, minted from its credential file for the
// broker's audience, under the unit's Envoy session id; or if the three
// clients trade more than once between them.
func TestTheUnitsHubCallsPresentItsBrokerToken(t *testing.T) {
	runParallel(t)
	google := newUnitGoogleIdentity(t)
	broker := newUnitBroker(t)
	hub := newHeaderHub(t)
	store, manager := storeSessions(t)
	cfg := &config.Config{EnvoyEnabled: true, EnvoyHubURL: hub.URL, EnvoyBrokerURL: broker.URL, GoogleCredentialsFile: google.path}
	cfg.Concierge.EnvoyURL = hub.URL

	credential := newEnvoyCredential(cfg, store, discardLogger)
	if credential == nil {
		t.Fatal("a unit with a broker URL got no broker credential")
	}
	state, err := envoy.LoadEnvoyState(store)
	if err != nil {
		t.Fatal(err)
	}
	publishing := &envoyPublishing{store: store, manager: manager, warnings: newWarningsRegistry(), hubClient: envoyPublishHTTP(credential)}
	callUnitsHubRoutes(t, hub, cfg, state, publishing, envoyOpener{hub: credential})

	calls := hub.received()
	paths := map[string]bool{}
	for _, call := range calls {
		paths[call.path] = true
		if call.authorization != "DPoP "+unitBrokerToken || call.proof == "" {
			t.Errorf("%s reached the hub with Authorization %q and DPoP %t, want the broker token beside a proof", call.path, call.authorization, call.proof != "")
		}
	}
	for _, path := range []string{"/v1/messages/publish", "/v1/registry/ses-other", "/v1/sessions"} {
		if !paths[path] {
			t.Errorf("control: the hub received no call of %s; it received %v", path, calls)
		}
	}
	trades := broker.traded()
	if len(trades) != 1 {
		t.Fatalf("the broker was sent %d trades for the unit's calls, want one token shared by its three clients", len(trades))
	}
	if trades[0].Get("session") != state.SessionID || trades[0].Get("subject_token") != google.idToken {
		t.Errorf("the trade named session %q and subject %q, want the unit's Envoy session id %q and its Google ID token",
			trades[0].Get("session"), trades[0].Get("subject_token"), state.SessionID)
	}
	if asked := google.asked(); len(asked) != 1 || asked[0] != unitBrokerAudience {
		t.Errorf("the unit's ID token was minted for %q, want once for the broker's audience %q", asked, unitBrokerAudience)
	}
}

// TestWithNoBrokerTheUnitsHubCallsCarryNoCredential is the control of the
// test above: with no GHOST_WISPR_ENVOY_BROKER_URL the unit gets no broker
// credential, and the same three calls reach the hub with no Authorization or
// DPoP header, as before a broker was named.
func TestWithNoBrokerTheUnitsHubCallsCarryNoCredential(t *testing.T) {
	runParallel(t)
	hub := newHeaderHub(t)
	store, manager := storeSessions(t)
	cfg := &config.Config{EnvoyEnabled: true, EnvoyHubURL: hub.URL}
	cfg.Concierge.EnvoyURL = hub.URL
	credential := newEnvoyCredential(cfg, store, discardLogger)
	if credential != nil {
		t.Fatal("a unit with no broker URL got a broker credential")
	}
	state, err := envoy.LoadEnvoyState(store)
	if err != nil {
		t.Fatal(err)
	}
	publishing := &envoyPublishing{store: store, manager: manager, warnings: newWarningsRegistry(), hubClient: envoyPublishHTTP(credential)}
	callUnitsHubRoutes(t, hub, cfg, state, publishing, envoyOpener{hub: credential})
	calls := hub.received()
	paths := map[string]bool{}
	for _, call := range calls {
		paths[call.path] = true
		if call.authorization != "" || call.proof != "" {
			t.Errorf("%s carried Authorization %q and DPoP %q with no broker named, want neither", call.path, call.authorization, call.proof)
		}
	}
	if len(paths) != 3 {
		t.Fatalf("the hub received %v, want each of the three calls", calls)
	}
}

// hubGet is one GET of path at base through client, its answer's status, or
// the error.
func hubGet(t *testing.T, client *http.Client, base, path string) (int, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// TestAnUnusableBrokerSendsNoHubCall fails if a unit whose
// GHOST_WISPR_ENVOY_BROKER_URL is set but cannot be used, here plain http to
// a host that is not loopback, sends any call to the hub: it would go with no
// credential. TestWithNoBrokerTheUnitsHubCallsCarryNoCredential is its
// control, with the variable unset.
func TestAnUnusableBrokerSendsNoHubCall(t *testing.T) {
	runParallel(t)
	hub := newHeaderHub(t)
	store, _ := storeSessions(t)
	cfg := &config.Config{EnvoyEnabled: true, EnvoyHubURL: hub.URL, EnvoyBrokerURL: "http://broker.example.test"}
	cfg.Concierge.EnvoyURL = hub.URL
	credential := newEnvoyCredential(cfg, store, discardLogger)
	if credential == nil {
		t.Fatal("a unit with an unusable broker URL got no credential, so its calls would carry none")
	}
	for name, client := range map[string]*http.Client{"publisher": envoyPublishHTTP(credential), "listener": newEnvoyHTTP(discardLogger, credential)} {
		if status, err := hubGet(t, client, hub.URL, "/v1/sessions"); err == nil {
			t.Errorf("the %s's call was answered %d, want it refused before it was sent", name, status)
		}
	}
	if calls := hub.received(); len(calls) != 0 {
		t.Fatalf("the hub received %v from a unit whose broker cannot be used, want nothing", calls)
	}
}

// TestTheCredentialedHubClientsFollowNoRedirect fails if the publisher's or
// the listener's client, presenting the broker token, follows a hub's
// redirect to another origin. The control is Go's default policy over the hub
// transport with no credential, which does follow the same redirect.
func TestTheCredentialedHubClientsFollowNoRedirect(t *testing.T) {
	runParallel(t)
	google := newUnitGoogleIdentity(t)
	broker := newUnitBroker(t)
	elsewhere := newHeaderHub(t)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(hub.Close)
	store, _ := storeSessions(t)
	cfg := &config.Config{EnvoyEnabled: true, EnvoyHubURL: hub.URL, EnvoyBrokerURL: broker.URL, GoogleCredentialsFile: google.path}
	credential := newEnvoyCredential(cfg, store, discardLogger)
	if credential == nil {
		t.Fatal("a unit with a broker URL got no broker credential")
	}
	for name, client := range map[string]*http.Client{"publisher": envoyPublishHTTP(credential), "listener": newEnvoyHTTP(discardLogger, credential)} {
		if status, err := hubGet(t, client, hub.URL, "/v1/sessions"); err != nil || status != http.StatusTemporaryRedirect {
			t.Errorf("the %s's call = %d, %v; want the 307 handed back", name, status, err)
		}
	}
	if calls := elsewhere.received(); len(calls) != 0 {
		t.Fatalf("the redirect's target received %v, want nothing", calls)
	}
	if _, err := hubGet(t, &http.Client{Transport: envoyHubTransport(nil)}, hub.URL, "/v1/sessions"); err != nil || len(elsewhere.received()) != 1 {
		t.Fatalf("control: Go's default policy with no credential reached the target %d times (%v), want once", len(elsewhere.received()), err)
	}
}
