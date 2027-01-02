package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/api/idtoken"
	"google.golang.org/api/option"

	"github.com/sjawhar/ghost-wispr/internal/config"
)

// The tests' callers, with neutral names. Serve reaches the listener from the
// loopback and names the client in X-Forwarded-For; the Pi's own processes
// reach it from the loopback with no such header.
const (
	loopbackConn  = "127.0.0.1:41000"
	tailnetAddr   = "100.101.102.103"
	tailnetV6Addr = "fd7a:115c:a1e0::1234"
	podAddr       = "10.1.2.3"
	callAddr      = "10.126.0.70"
	outsideAddr   = "192.0.2.7"

	memberLogin     = "ada@example.com"
	devAccount      = "dev-ada@example-project.iam.gserviceaccount.com"
	callAccount     = "ghost-wispr-call@example-project.iam.gserviceaccount.com"
	testPoolAccount = "ghost-wispr-call-test@example-project.iam.gserviceaccount.com"
	// unlistedAccount is in the call accounts' project, and on no row.
	unlistedAccount = "ghost-wispr-other@example-project.iam.gserviceaccount.com"
)

// testTable is the spec's first table, with neutral names: the Pi and the
// members of example.com on the API, a developer box's identity on the API,
// and the two call pools' accounts on /call, the call pool's preferred.
func testTable(enforce bool) config.Auth {
	return config.Auth{
		Enforce:       enforce,
		MemberDomains: []string{"example.com"},
		Rows: []config.AuthRow{
			{Kind: config.PrincipalPi, Routes: config.RoutesAPI},
			{Kind: config.PrincipalMember, Routes: config.RoutesAPI},
			{Kind: config.PrincipalAccount, Email: devAccount, Routes: config.RoutesAPI},
			{Kind: config.PrincipalAccount, Email: callAccount, Routes: config.RoutesCall, CallPreference: true},
			{Kind: config.PrincipalAccount, Email: testPoolAccount, Routes: config.RoutesCall},
		},
	}
}

// caller is who sends a test request, and how it reaches the listener.
type caller struct {
	remote       string   // the connection's address
	forwardedFor []string // each X-Forwarded-For header
	login        string   // Tailscale-User-Login
	token        string   // the bearer token
}

// thePi is a process on the Pi itself.
func thePi() caller { return caller{remote: loopbackConn} }

// viaServe is a client at source, through Serve.
func viaServe(source string) caller {
	return caller{remote: loopbackConn, forwardedFor: []string{source}}
}

func (c caller) withLogin(login string) caller { c.login = login; return c }

func (c caller) withToken(token string) caller { c.token = token; return c }

func (c caller) request(method, target string, body io.Reader) *http.Request {
	r := httptest.NewRequest(method, target, body)
	r.RemoteAddr = c.remote
	for _, value := range c.forwardedFor {
		r.Header.Add("X-Forwarded-For", value)
	}
	if c.login != "" {
		r.Header.Set("Tailscale-User-Login", c.login)
	}
	if c.token != "" {
		r.Header.Set("Authorization", "Bearer "+c.token)
	}
	return r
}

// lockedBuffer is a log destination the hourly count's goroutine and the
// test both use.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// messages are the messages of the JSON log lines in b.
func (b *lockedBuffer) messages(t *testing.T) []string {
	t.Helper()
	var messages []string
	for _, line := range strings.Split(strings.TrimSpace(b.String()), "\n") {
		if line == "" {
			continue
		}
		var record struct {
			Msg string `json:"msg"`
		}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("a log line is not JSON: %q", line)
		}
		messages = append(messages, record.Msg)
	}
	return messages
}

// withPrefix are the messages that start with prefix.
func withPrefix(messages []string, prefix string) []string {
	var kept []string
	for _, m := range messages {
		if strings.HasPrefix(m, prefix) {
			kept = append(kept, m)
		}
	}
	return kept
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// fromThePi is the handler h, as its builder returned it with err, serving
// each request as a process on the Pi sends it: from the loopback, with no
// X-Forwarded-For. httptest.NewRequest sends from 192.0.2.1, outside the
// tailnet, which a unit with no table refuses; the tests built on it test
// their routes, not the authorization.
func fromThePi(h http.Handler, err error) (http.Handler, error) {
	if err != nil {
		return nil, err
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(r.Context())
		r.RemoteAddr = loopbackConn
		h.ServeHTTP(w, r)
	}), nil
}

// piHandler is Handler, serving each request as the Pi's own (fromThePi).
func piHandler(staticFS fs.FS, hub *Hub, store SessionStore, controls *ControlHooks, authToken string, healthChecker HealthChecker, cfgStore ...*config.Store) (http.Handler, error) {
	return fromThePi(Handler(staticFS, hub, store, controls, authToken, healthChecker, cfgStore...))
}

// authzRig is an authorizer around a mux with three stub routes, GET /call,
// GET /api/status and /, each of which records the principal the
// authorizer gave its request.
type authzRig struct {
	keys    *keyServer
	log     *lockedBuffer
	authz   *Authorizer
	handler http.Handler
	mu      sync.Mutex
	served  []Principal
}

func newAuthzRig(t *testing.T, table config.Auth, audience string) *authzRig {
	t.Helper()
	keys := newKeyServer(t)
	return newAuthzRigWith(t, table, audience, keys, keys.validator(t))
}

// newAuthzRigWith is the rig with keys as Google's key lists, and tokens
// checked by v.
func newAuthzRigWith(t *testing.T, table config.Auth, audience string, keys *keyServer, v TokenValidator) *authzRig {
	t.Helper()
	rig := &authzRig{keys: keys, log: &lockedBuffer{}}
	rig.authz = NewAuthorizer(table, audience, v, slog.New(slog.NewJSONHandler(rig.log, nil)), time.Now)
	mux := http.NewServeMux()
	for _, pattern := range []string{"GET /call", "GET /api/status", "/"} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			p, ok := PrincipalFrom(r.Context())
			if !ok {
				p = Principal{Kind: "none on the context"}
			}
			rig.mu.Lock()
			rig.served = append(rig.served, p)
			rig.mu.Unlock()
			w.WriteHeader(http.StatusOK)
		})
	}
	rig.handler = rig.authz.Wrap(mux, mux)
	return rig
}

// send serves c's request, and returns its status and the principal its
// route saw, the zero Principal when no route ran. A panic fails the test.
func (rig *authzRig) send(t *testing.T, c caller, method, target string, body io.Reader) (int, Principal) {
	t.Helper()
	rig.mu.Lock()
	before := len(rig.served)
	rig.mu.Unlock()
	rec := httptest.NewRecorder()
	func() {
		defer func() {
			if p := recover(); p != nil {
				t.Fatalf("%s %s panicked: %v", method, target, p)
			}
		}()
		rig.handler.ServeHTTP(rec, c.request(method, target, body))
	}()
	rig.mu.Lock()
	defer rig.mu.Unlock()
	switch len(rig.served) - before {
	case 0:
		if rec.Code == http.StatusOK {
			t.Fatalf("%s %s answered 200 with no route run", method, target)
		}
		return rec.Code, Principal{}
	case 1:
		return rec.Code, rig.served[len(rig.served)-1]
	default:
		t.Fatalf("%s %s ran %d routes", method, target, len(rig.served)-before)
		return 0, Principal{}
	}
}

func (rig *authzRig) get(t *testing.T, c caller, target string) (int, Principal) {
	t.Helper()
	return rig.send(t, c, http.MethodGet, target, nil)
}

// want fails the test unless c's GET of target is answered status.
func (rig *authzRig) want(t *testing.T, what string, c caller, target string, status int) Principal {
	t.Helper()
	got, p := rig.get(t, c, target)
	if got != status {
		t.Errorf("%s: GET %s answered %d, want %d", what, target, got, status)
	}
	return p
}

// refusedThenAdmitted holds that faulty's GET of target is refused with
// status, and that mended, the same request with its one fault mended,
// signed by the same key, is admitted: the refusal is the fault's.
func (rig *authzRig) refusedThenAdmitted(t *testing.T, faulty, mended caller, target string, status int) {
	t.Helper()
	rig.want(t, "the faulty request", faulty, target, status)
	rig.want(t, "control: the request with the fault mended", mended, target, http.StatusOK)
}

// --- c-link-auth: /call against a stub GET /call route --------------------

// The call bridge: the call pool's account, from the call pools' subnet. The
// /call tests run in observe mode, as the release ships, because /call is
// enforced from the start.

func TestCallRefusesNoToken(t *testing.T) {
	rig := newAuthzRig(t, testTable(false), testAudience)
	rig.refusedThenAdmitted(t, viaServe(callAddr), viaServe(callAddr).withToken(rig.keys.rs256(t, idClaims(callAccount))), "/call", http.StatusUnauthorized)
}

func TestCallRefusesATokenForAnotherAudience(t *testing.T) {
	rig := newAuthzRig(t, testTable(false), testAudience)
	faulty := rig.keys.rs256(t, idClaims(callAccount).with("aud", "https://other-unit.example.ts.net"))
	mended := rig.keys.rs256(t, idClaims(callAccount))
	rig.refusedThenAdmitted(t, viaServe(callAddr).withToken(faulty), viaServe(callAddr).withToken(mended), "/call", http.StatusUnauthorized)
}

// TestCallRefusesAnotherAccountsToken fails if /call takes a valid token of
// an account the table does not name for it, in the same project as the
// call pools' accounts: a match by domain would admit it.
func TestCallRefusesAnotherAccountsToken(t *testing.T) {
	rig := newAuthzRig(t, testTable(false), testAudience)
	faulty := rig.keys.rs256(t, idClaims(unlistedAccount))
	mended := rig.keys.rs256(t, idClaims(callAccount))
	rig.refusedThenAdmitted(t, viaServe(callAddr).withToken(faulty), viaServe(callAddr).withToken(mended), "/call", http.StatusUnauthorized)
}

func TestCallRefusesAnExpiredToken(t *testing.T) {
	rig := newAuthzRig(t, testTable(false), testAudience)
	now := time.Now()
	faulty := rig.keys.rs256(t, idClaims(callAccount).with("iat", now.Add(-2*time.Hour).Unix()).with("exp", now.Add(-time.Hour).Unix()))
	mended := rig.keys.rs256(t, idClaims(callAccount))
	rig.refusedThenAdmitted(t, viaServe(callAddr).withToken(faulty), viaServe(callAddr).withToken(mended), "/call", http.StatusUnauthorized)
}

// TestCallRefusesATokenOfAnotherIssuer fails if /call takes a token whose
// issuer is not Google's, which idtoken does not check, or refuses either of
// Google's two spellings of its issuer.
func TestCallRefusesATokenOfAnotherIssuer(t *testing.T) {
	rig := newAuthzRig(t, testTable(false), testAudience)
	faulty := rig.keys.rs256(t, idClaims(callAccount).with("iss", "https://issuer.example.com"))
	mended := rig.keys.rs256(t, idClaims(callAccount))
	rig.refusedThenAdmitted(t, viaServe(callAddr).withToken(faulty), viaServe(callAddr).withToken(mended), "/call", http.StatusUnauthorized)
	bare := rig.keys.rs256(t, idClaims(callAccount).with("iss", "accounts.google.com"))
	rig.want(t, "Google's issuer without its scheme", viaServe(callAddr).withToken(bare), "/call", http.StatusOK)
}

// TestCallRefusesAnES256Token fails if /call takes an ES256 token signed
// with a key of Identity-Aware Proxy's list, which the fake key server
// serves and idtoken itself accepts: the refusal must be the unit's, before
// idtoken reads a key list.
func TestCallRefusesAnES256Token(t *testing.T) {
	rig := newAuthzRig(t, testTable(false), testAudience)
	faulty := rig.keys.es256(t, idClaims(callAccount))
	mended := rig.keys.rs256(t, idClaims(callAccount))
	rig.refusedThenAdmitted(t, viaServe(callAddr).withToken(faulty), viaServe(callAddr).withToken(mended), "/call", http.StatusUnauthorized)
	if n := rig.keys.fetchCount(googleIAPKeysURL); n != 0 {
		t.Errorf("Identity-Aware Proxy's key list was fetched %d times; an ES256 token must be refused before any key is read", n)
	}
}

// TestAShortES256SignatureNeverPanics fails if an ES256 token whose
// signature is shorter than 32 bytes, which idtoken's ES256 path slices with
// no length test, panics the request instead of being refused.
func TestAShortES256SignatureNeverPanics(t *testing.T) {
	rig := newAuthzRig(t, testTable(false), testAudience)
	faulty := rig.keys.es256ShortSignature(t, idClaims(callAccount))
	mended := rig.keys.rs256(t, idClaims(callAccount))
	rig.refusedThenAdmitted(t, viaServe(callAddr).withToken(faulty), viaServe(callAddr).withToken(mended), "/call", http.StatusUnauthorized)
}

func TestCallRefusesAnUnverifiedEmail(t *testing.T) {
	rig := newAuthzRig(t, testTable(false), testAudience)
	mended := viaServe(callAddr).withToken(rig.keys.rs256(t, idClaims(callAccount)))
	for _, verified := range []any{false, "true", nil} {
		faulty := rig.keys.rs256(t, idClaims(callAccount).with("email_verified", verified))
		rig.refusedThenAdmitted(t, viaServe(callAddr).withToken(faulty), mended, "/call", http.StatusUnauthorized)
	}
}

func TestCallRefusesATokenWithNoEmail(t *testing.T) {
	rig := newAuthzRig(t, testTable(false), testAudience)
	mended := viaServe(callAddr).withToken(rig.keys.rs256(t, idClaims(callAccount)))
	for _, email := range []any{nil, ""} {
		faulty := rig.keys.rs256(t, idClaims(callAccount).with("email", email))
		rig.refusedThenAdmitted(t, viaServe(callAddr).withToken(faulty), mended, "/call", http.StatusUnauthorized)
	}
}

// TestCallRefusesAMemberAndThePiItself fails if /call takes a member or the
// Pi's own process, or refuses them with 401 as if they were nobody: each is
// a principal of the table, on the API alone.
func TestCallRefusesAMemberAndThePiItself(t *testing.T) {
	rig := newAuthzRig(t, testTable(false), testAudience)
	member := viaServe(tailnetAddr).withLogin(memberLogin)
	rig.want(t, "a member", member, "/call", http.StatusForbidden)
	rig.want(t, "the Pi", thePi(), "/call", http.StatusForbidden)
	rig.want(t, "control: a member on the API", member, "/api/status", http.StatusOK)
	rig.want(t, "control: the Pi on the API", thePi(), "/api/status", http.StatusOK)
}

// --- c-api-auth ----------------------------------------------------------

// TestNoTableRefusesCallAndOutsideSources fails if a unit with no table
// serves /call, or a caller outside the tailnet other than the Pi itself, or
// stops serving the tailnet and the Pi as it does today. The handler's own
// authorizer, built from a config with no auth block, must hold it too.
func TestNoTableRefusesCallAndOutsideSources(t *testing.T) {
	rig := newAuthzRig(t, config.Auth{}, testAudience)
	call := rig.keys.rs256(t, idClaims(callAccount))
	for _, c := range []struct {
		what   string
		caller caller
		target string
	}{
		{"the Pi on /call", thePi(), "/call"},
		{"the call pool's token on /call", viaServe(callAddr).withToken(call), "/call"},
		{"the call pool's token from the tailnet on /call", viaServe(tailnetAddr).withToken(call), "/call"},
		{"an address outside the tailnet", viaServe(outsideAddr), "/api/status"},
		{"a pod", viaServe(podAddr), "/api/status"},
		{"the call pools' subnet", viaServe(callAddr), "/api/status"},
		{"a connection from outside, with no proxy", caller{remote: "192.0.2.1:1234"}, "/api/status"},
	} {
		rig.want(t, c.what, c.caller, c.target, http.StatusUnauthorized)
	}
	for _, c := range []struct {
		what   string
		caller caller
	}{
		{"control: the Pi", thePi()},
		{"control: a tailnet address", viaServe(tailnetAddr)},
		{"control: a tailnet IPv6 address", viaServe(tailnetV6Addr)},
		{"control: a member", viaServe(tailnetAddr).withLogin(memberLogin)},
	} {
		rig.want(t, c.what, c.caller, "/api/status", http.StatusOK)
	}

	h, err := Handler(testStaticFS(t), NewHub(), &apiStoreStub{}, &ControlHooks{}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		what   string
		caller caller
		target string
		want   int
	}{
		{"the handler's own authorizer: outside the tailnet", viaServe(outsideAddr), "/api/version", http.StatusUnauthorized},
		{"the handler's own authorizer: the Pi on /call", thePi(), "/call", http.StatusUnauthorized},
		{"the handler's own authorizer, control: the tailnet", viaServe(tailnetAddr), "/api/version", http.StatusOK},
		{"the handler's own authorizer, control: the Pi", thePi(), "/api/version", http.StatusOK},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, c.caller.request(http.MethodGet, c.target, nil))
		if rec.Code != c.want {
			t.Errorf("%s: GET %s answered %d, want %d", c.what, c.target, rec.Code, c.want)
		}
	}
}

// TestAnEmptyPublicURLRefusesEveryToken fails if a unit with no public_url
// takes a token: idtoken skips the audience test for an empty audience, so a
// token any Google account minted for any audience would pass.
func TestAnEmptyPublicURLRefusesEveryToken(t *testing.T) {
	rig := newAuthzRig(t, testTable(true), "")
	dev := rig.keys.rs256(t, idClaims(devAccount))
	if _, p := rig.get(t, viaServe(tailnetAddr).withToken(dev), "/api/status"); p != (Principal{}) {
		t.Errorf("with no public_url, a token of a listed account was served as %+v", p)
	}
	rig.want(t, "with no public_url, a token of a listed account", viaServe(tailnetAddr).withToken(dev), "/api/status", http.StatusUnauthorized)
	rig.want(t, "control: a member, with no public_url", viaServe(tailnetAddr).withLogin(memberLogin), "/api/status", http.StatusOK)

	mended := newAuthzRig(t, testTable(true), testAudience)
	mended.want(t, "control: the same token, with public_url its audience", viaServe(tailnetAddr).withToken(mended.keys.rs256(t, idClaims(devAccount))), "/api/status", http.StatusOK)
}

// TestLoopbackWithoutForwardedForIsThePi fails if a request on the loopback
// with no X-Forwarded-For, which only a process on the Pi sends, is not the
// Pi, or if a connection from another address is.
func TestLoopbackWithoutForwardedForIsThePi(t *testing.T) {
	rig := newAuthzRig(t, testTable(true), testAudience)
	for _, remote := range []string{loopbackConn, "[::1]:41000"} {
		if p := rig.want(t, "a loopback connection with no X-Forwarded-For", caller{remote: remote}, "/api/status", http.StatusOK); p != (Principal{Kind: "pi", Name: "pi"}) {
			t.Errorf("from %s, the principal = %+v, want the Pi", remote, p)
		}
	}
	rig.want(t, "control: a connection from another address", caller{remote: "192.0.2.1:1234"}, "/api/status", http.StatusUnauthorized)
}

// TestLoopbackWithForwardedForIsNotThePi fails if a request that Serve
// passed, which carries X-Forwarded-For, is taken as the Pi itself: every
// tailnet client would be the Pi.
func TestLoopbackWithForwardedForIsNotThePi(t *testing.T) {
	rig := newAuthzRig(t, testTable(true), testAudience)
	for _, source := range []string{"127.0.0.1", tailnetAddr, ""} {
		if _, p := rig.get(t, viaServe(source), "/api/status"); p.Kind == "pi" {
			t.Errorf("a loopback connection with X-Forwarded-For %q was the Pi", source)
		}
		rig.want(t, fmt.Sprintf("X-Forwarded-For %q", source), viaServe(source), "/api/status", http.StatusUnauthorized)
	}
}

// TestAForwardedForListIsNobody fails if a request whose X-Forwarded-For
// holds more than one address, or one that is not an address, is taken as
// anyone: Serve sets exactly one address, so such a request did not come
// from Serve as it says.
func TestAForwardedForListIsNobody(t *testing.T) {
	rig := newAuthzRig(t, testTable(true), testAudience)
	dev := rig.keys.rs256(t, idClaims(devAccount))
	for _, forwarded := range [][]string{
		{tailnetAddr + ", 100.64.0.1"},
		{tailnetAddr, "100.64.0.1"},
		{"a-host-name"},
		{tailnetAddr + ":443"},
	} {
		member := caller{remote: loopbackConn, forwardedFor: forwarded}.withLogin(memberLogin)
		rig.want(t, fmt.Sprintf("a member with X-Forwarded-For %q", forwarded), member, "/api/status", http.StatusUnauthorized)
		rig.want(t, fmt.Sprintf("a listed account's token with X-Forwarded-For %q", forwarded), member.withToken(dev), "/api/status", http.StatusUnauthorized)
	}
	if p := rig.want(t, "control: the member with one address", viaServe(tailnetAddr).withLogin(memberLogin), "/api/status", http.StatusOK); p.Kind != "member" {
		t.Errorf("control: the member with one address was %+v", p)
	}
}

func TestAServeLoginIsAMember(t *testing.T) {
	rig := newAuthzRig(t, testTable(true), testAudience)
	for _, source := range []string{tailnetAddr, tailnetV6Addr} {
		if p := rig.want(t, "a member's device", viaServe(source).withLogin(memberLogin), "/api/status", http.StatusOK); p != (Principal{Kind: "member", Name: memberLogin}) {
			t.Errorf("from %s, the principal = %+v, want the member %s", source, p, memberLogin)
		}
	}
}

func TestALoginOutsideTheMemberDomainsIsNobody(t *testing.T) {
	rig := newAuthzRig(t, testTable(true), testAudience)
	for _, login := range []string{"eve@example.org", "eve"} {
		rig.refusedThenAdmitted(t, viaServe(tailnetAddr).withLogin(login), viaServe(tailnetAddr).withLogin(memberLogin), "/api/status", http.StatusUnauthorized)
	}
}

func TestALoginWhoseDomainOnlyEndsInAMemberDomainIsNobody(t *testing.T) {
	rig := newAuthzRig(t, testTable(true), testAudience)
	for _, login := range []string{"x@evil-example.com", "x@mail.example.com", "x@example.com.evil.org"} {
		rig.refusedThenAdmitted(t, viaServe(tailnetAddr).withLogin(login), viaServe(tailnetAddr).withLogin(memberLogin), "/api/status", http.StatusUnauthorized)
	}
}

// TestATaggedPeerWithNoTokenIsNobody fails if a tagged device, to which
// Serve adds no login, is served with no token once the table is enforced,
// or is not logged as nobody while it is observed.
func TestATaggedPeerWithNoTokenIsNobody(t *testing.T) {
	enforced := newAuthzRig(t, testTable(true), testAudience)
	enforced.want(t, "a tagged peer, enforced", viaServe(tailnetAddr), "/api/status", http.StatusUnauthorized)

	observed := newAuthzRig(t, testTable(false), testAudience)
	if p := observed.want(t, "a tagged peer, observed", viaServe(tailnetAddr), "/api/status", http.StatusOK); p != (Principal{Kind: "nobody", Name: "-"}) {
		t.Errorf("a tagged peer's principal = %+v, want nobody", p)
	}
	want := `AUTH-WOULD-REFUSE kind=nobody principal=- route="GET /api/status" source=` + tailnetAddr
	if got := withPrefix(observed.log.messages(t), "AUTH-"); !slices.Equal(got, []string{want}) {
		t.Errorf("auth log = %q, want %q", got, want)
	}
}

// TestTheCallSubnetIsRefusedFromTheStart fails if a request from the call
// pools' subnet is served outside the table while the table is only
// observed: the cloud call instance must reach /call alone, from the first
// day. A login header from that subnet, which Serve never sets for a routed
// address, makes no member.
func TestTheCallSubnetIsRefusedFromTheStart(t *testing.T) {
	rig := newAuthzRig(t, testTable(false), testAudience)
	call := rig.keys.rs256(t, idClaims(callAccount))
	rig.want(t, "nobody from the call pools' subnet", viaServe(callAddr), "/api/status", http.StatusUnauthorized)
	rig.want(t, "a forged login from the call pools' subnet", viaServe(callAddr).withLogin(memberLogin), "/api/status", http.StatusUnauthorized)
	rig.want(t, "the call pool's token on the API", viaServe(callAddr).withToken(call), "/api/status", http.StatusForbidden)
	rig.want(t, "control: the call pool's token on /call", viaServe(callAddr).withToken(call), "/call", http.StatusOK)
	got := withPrefix(rig.log.messages(t), "AUTH-")
	want := []string{
		`AUTH-REFUSED kind=nobody principal=- route="GET /api/status" source=10.126.0.70 status=401`,
		`AUTH-REFUSED kind=nobody principal=- route="GET /api/status" source=10.126.0.70 status=401`,
		`AUTH-REFUSED kind=account principal=` + callAccount + ` route="GET /api/status" source=10.126.0.70 status=403`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("auth log =\n%q\nwant\n%q", got, want)
	}
}

func TestAValidTokenOfAListedAccountIsItsPrincipal(t *testing.T) {
	rig := newAuthzRig(t, testTable(true), testAudience)
	dev := rig.keys.rs256(t, idClaims(devAccount))
	for _, source := range []string{tailnetAddr, podAddr} {
		if p := rig.want(t, "a listed account's token", viaServe(source).withToken(dev), "/api/status", http.StatusOK); p != (Principal{Kind: "account", Name: devAccount}) {
			t.Errorf("from %s, the principal = %+v, want the account %s", source, p, devAccount)
		}
	}
}

func TestAValidTokenOfAnUnlistedAccountIsRefused(t *testing.T) {
	rig := newAuthzRig(t, testTable(true), testAudience)
	faulty := rig.keys.rs256(t, idClaims(unlistedAccount))
	mended := rig.keys.rs256(t, idClaims(devAccount))
	rig.refusedThenAdmitted(t, viaServe(tailnetAddr).withToken(faulty), viaServe(tailnetAddr).withToken(mended), "/api/status", http.StatusUnauthorized)
}

// TestABoxIdentityOfAnotherProjectIsRefused fails if a developer box's
// identity is matched by its name alone: the same name in another project is
// another account, which anyone with that project can make.
func TestABoxIdentityOfAnotherProjectIsRefused(t *testing.T) {
	rig := newAuthzRig(t, testTable(true), testAudience)
	faulty := rig.keys.rs256(t, idClaims("dev-ada@other-project.iam.gserviceaccount.com"))
	mended := rig.keys.rs256(t, idClaims(devAccount))
	rig.refusedThenAdmitted(t, viaServe(tailnetAddr).withToken(faulty), viaServe(tailnetAddr).withToken(mended), "/api/status", http.StatusUnauthorized)
}

func TestATokenForAnotherAudienceThanPublicURLIsRefused(t *testing.T) {
	rig := newAuthzRig(t, testTable(true), testAudience)
	faulty := rig.keys.rs256(t, idClaims(devAccount).with("aud", "https://other-unit.example.ts.net"))
	mended := rig.keys.rs256(t, idClaims(devAccount))
	rig.refusedThenAdmitted(t, viaServe(tailnetAddr).withToken(faulty), viaServe(tailnetAddr).withToken(mended), "/api/status", http.StatusUnauthorized)
}

// TestABadTokenNeverFallsBackToTheLogin fails if a member's request with a
// token that fails a test is taken as the member: the request named an
// identity, and it did not hold.
func TestABadTokenNeverFallsBackToTheLogin(t *testing.T) {
	enforced := newAuthzRig(t, testTable(true), testAudience)
	bad := enforced.keys.rs256(t, idClaims(devAccount).with("aud", "https://other-unit.example.ts.net"))
	good := enforced.keys.rs256(t, idClaims(devAccount))
	member := viaServe(tailnetAddr).withLogin(memberLogin)
	enforced.refusedThenAdmitted(t, member.withToken(bad), member.withToken(good), "/api/status", http.StatusUnauthorized)

	observed := newAuthzRig(t, testTable(false), testAudience)
	bad = observed.keys.rs256(t, idClaims(devAccount).with("aud", "https://other-unit.example.ts.net"))
	if p := observed.want(t, "a member with a bad token, observed", member.withToken(bad), "/api/status", http.StatusOK); p != (Principal{Kind: "invalid", Name: "-"}) {
		t.Errorf("a member with a bad token was %+v, want invalid", p)
	}
	want := `AUTH-WOULD-REFUSE kind=invalid principal=- route="GET /api/status" source=` + tailnetAddr
	if got := withPrefix(observed.log.messages(t), "AUTH-"); !slices.Equal(got, []string{want}) {
		t.Errorf("auth log = %q, want %q", got, want)
	}
}

// TestTheAuthorizationHeaderNamesOneBearerToken fails if a request with a
// second Authorization header beside a bearer one, in either order, is taken
// as the token's account, which a proxy that adds its own header would give;
// if the scheme's case decides whether a token counts (RFC 9110 makes it
// case-insensitive); or if a bare Bearer with no token is taken as no
// token at all, which would let the request fall back to the member's
// login. Each such request names a token the authorizer cannot read, and is
// invalid. The control, the same token alone, is its account.
func TestTheAuthorizationHeaderNamesOneBearerToken(t *testing.T) {
	rig := newAuthzRig(t, testTable(false), testAudience)
	dev := rig.keys.rs256(t, idClaims(devAccount))
	member := viaServe(tailnetAddr).withLogin(memberLogin)
	invalid := Principal{Kind: principalInvalid, Name: "-"}
	account := Principal{Kind: config.PrincipalAccount, Name: devAccount}
	for _, tc := range []struct {
		name   string
		values []string
		want   Principal
	}{
		{"control: the token alone", []string{"Bearer " + dev}, account},
		{"Basic, then Bearer", []string{"Basic eDp5", "Bearer " + dev}, invalid},
		{"Bearer, then Basic", []string{"Bearer " + dev, "Basic eDp5"}, invalid},
		{"a lowercase bearer", []string{"bearer " + dev}, account},
		{"a bare Bearer", []string{"Bearer"}, invalid},
		{"Bearer and a space", []string{"Bearer "}, invalid},
	} {
		r := member.request(http.MethodGet, "/api/status", nil)
		for _, value := range tc.values {
			r.Header.Add("Authorization", value)
		}
		rig.handler.ServeHTTP(httptest.NewRecorder(), r) // observed: every request is served
		rig.mu.Lock()
		p := rig.served[len(rig.served)-1]
		rig.mu.Unlock()
		if p != tc.want {
			t.Errorf("%s: a member's request with those Authorization headers is %+v, want %+v", tc.name, p, tc.want)
		}
	}
}

// TestEveryPrincipalIsRefusedOutsideItsRow walks each row of the table: its
// principal is admitted on its routes and refused, with 403, on the others;
// and for each account row, a token for another audience, an expired token
// and a token of another account are each refused with 401.
func TestEveryPrincipalIsRefusedOutsideItsRow(t *testing.T) {
	rig := newAuthzRig(t, testTable(true), testAudience)
	token := func(email string) string { return rig.keys.rs256(t, idClaims(email)) }
	for _, row := range []struct {
		name            string
		caller          caller
		inside, outside []string
	}{
		{"the Pi", thePi(), []string{"/api/status", "/"}, []string{"/call"}},
		{"a member", viaServe(tailnetAddr).withLogin(memberLogin), []string{"/api/status", "/"}, []string{"/call"}},
		{devAccount, viaServe(tailnetAddr).withToken(token(devAccount)), []string{"/api/status", "/"}, []string{"/call"}},
		{callAccount, viaServe(callAddr).withToken(token(callAccount)), []string{"/call"}, []string{"/api/status", "/"}},
		{testPoolAccount, viaServe(callAddr).withToken(token(testPoolAccount)), []string{"/call"}, []string{"/api/status", "/"}},
	} {
		for _, route := range row.inside {
			rig.want(t, "control: "+row.name+" on its own route", row.caller, route, http.StatusOK)
		}
		for _, route := range row.outside {
			if got, _ := rig.get(t, row.caller, route); got != http.StatusForbidden {
				t.Errorf("%s on %s, outside its row: answered %d, want 403", row.name, route, got)
			}
		}
	}
	now := time.Now()
	for _, account := range []struct{ email, source, route string }{
		{devAccount, tailnetAddr, "/api/status"},
		{callAccount, callAddr, "/call"},
		{testPoolAccount, callAddr, "/call"},
	} {
		mended := viaServe(account.source).withToken(token(account.email))
		for _, fault := range []struct {
			name   string
			claims claims
		}{
			{"a token for another audience", idClaims(account.email).with("aud", "https://other-unit.example.ts.net")},
			{"an expired token", idClaims(account.email).with("iat", now.Add(-2*time.Hour).Unix()).with("exp", now.Add(-time.Hour).Unix())},
			{"another account's token", idClaims(unlistedAccount)},
		} {
			faulty := viaServe(account.source).withToken(rig.keys.rs256(t, fault.claims))
			if got, _ := rig.get(t, faulty, account.route); got != http.StatusUnauthorized {
				t.Errorf("%s in place of %s on %s: answered %d, want 401", fault.name, account.email, account.route, got)
			}
			rig.want(t, "control: "+account.email+"'s own token", mended, account.route, http.StatusOK)
		}
	}
}

// TestTheSocketRoutesShareOneList fails if one of the three places that
// treat the WebSocket routes apart from the rest leaves /ws or /call out: the
// origin check (a page on another site must not open either socket), the
// stop's wait (a socket lasts as long as its client, which the stop must not
// wait for) and the web app (neither path is a page of the app).
func TestTheSocketRoutesShareOneList(t *testing.T) {
	for _, path := range []string{"/ws", "/call"} {
		if !checksOrigin(httptest.NewRequest(http.MethodGet, path, nil)) {
			t.Errorf("GET %s: the origin is not checked", path)
		}
		admitted := false
		hooks := &ControlHooks{AdmitRequest: func(ctx context.Context, serve func(context.Context)) error {
			admitted = true
			serve(ctx)
			return nil
		}}
		admitRequests(hooks, http.NotFoundHandler()).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
		if admitted {
			t.Errorf("GET %s runs as work the stop waits for", path)
		}
		rec := httptest.NewRecorder()
		serveSPA(testStaticFS(t), http.NotFoundHandler(), discardLogger())(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s from the web app's route answered %d, want 404", path, rec.Code)
		}
	}
	// The controls: an API read is none of the three.
	if checksOrigin(httptest.NewRequest(http.MethodGet, "/api/status", nil)) {
		t.Error("control: GET /api/status checks its origin")
	}
	admitted := false
	hooks := &ControlHooks{AdmitRequest: func(ctx context.Context, serve func(context.Context)) error {
		admitted = true
		serve(ctx)
		return nil
	}}
	admitRequests(hooks, http.NotFoundHandler()).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if !admitted {
		t.Error("control: GET /api/status does not run as work the stop waits for")
	}
	rec := httptest.NewRecorder()
	serveSPA(testStaticFS(t), http.NotFoundHandler(), discardLogger())(rec, httptest.NewRequest(http.MethodGet, "/sessions", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ok") {
		t.Errorf("control: GET /sessions from the web app's route answered %d %q, want its page", rec.Code, rec.Body.String())
	}
}

// TestTheKeysAreKeptForTheirMaxAge fails if the unit fetches Google's keys
// for each token, or keeps them past the max-age of their answer.
func TestTheKeysAreKeptForTheirMaxAge(t *testing.T) {
	rig := newAuthzRig(t, testTable(true), testAudience)
	rig.keys.maxAge.Store(2)
	dev := viaServe(tailnetAddr).withToken(rig.keys.rs256(t, idClaims(devAccount)))
	rig.want(t, "the first token", dev, "/api/status", http.StatusOK)
	rig.want(t, "a second token within the max-age", dev, "/api/status", http.StatusOK)
	if n := rig.keys.fetchCount(googleRSAKeysURL); n != 1 {
		t.Fatalf("within the max-age, Google's keys were fetched %d times, want once", n)
	}
	time.Sleep(2100 * time.Millisecond)
	rig.want(t, "a token after the max-age", dev, "/api/status", http.StatusOK)
	if n := rig.keys.fetchCount(googleRSAKeysURL); n != 2 {
		t.Fatalf("after the max-age, Google's keys were fetched %d times in all, want twice", n)
	}
	if n := rig.keys.fetchCount(googleIAPKeysURL); n != 0 {
		t.Errorf("Identity-Aware Proxy's keys were fetched %d times, want never", n)
	}
}

// TestAKeyFetchFailureRefusesTokensAndKeepsMembersAndThePi fails if a token
// is admitted while Google's keys cannot be fetched, or if members and the
// Pi lose the API with them.
func TestAKeyFetchFailureRefusesTokensAndKeepsMembersAndThePi(t *testing.T) {
	rig := newAuthzRig(t, testTable(true), testAudience)
	dev := viaServe(tailnetAddr).withToken(rig.keys.rs256(t, idClaims(devAccount)))
	rig.keys.failing.Store(true)
	rig.want(t, "a token while the keys cannot be fetched", dev, "/api/status", http.StatusUnauthorized)
	rig.want(t, "a member while the keys cannot be fetched", viaServe(tailnetAddr).withLogin(memberLogin), "/api/status", http.StatusOK)
	rig.want(t, "the Pi while the keys cannot be fetched", thePi(), "/api/status", http.StatusOK)
	rig.keys.failing.Store(false)
	rig.want(t, "control: the token once the keys answer", dev, "/api/status", http.StatusOK)
}

// TestAValidatorThatFailsToStartIsLoggedOnceAndTriedAgain fails if, when
// Google's token validator cannot be made (idtoken.NewValidator fails), the
// unit says nothing, says it at each token, names a token in what it says,
// or never makes the validator again: every token, the call bridge's too,
// would be refused until a restart nobody would know to make. Its control:
// once the validator can be made, the next token is admitted, and the
// validator made then is kept.
func TestAValidatorThatFailsToStartIsLoggedOnceAndTriedAgain(t *testing.T) {
	keys := newKeyServer(t)
	var failing atomic.Bool
	failing.Store(true)
	var starts atomic.Int32
	v := &googleKeys{
		opts: []idtoken.ClientOption{option.WithHTTPClient(&http.Client{Transport: keys})},
		start: func(ctx context.Context, opts ...idtoken.ClientOption) (*idtoken.Validator, error) {
			starts.Add(1)
			if failing.Load() {
				return nil, errors.New("the client certificate source cannot be read")
			}
			return idtoken.NewValidator(ctx, opts...)
		},
	}
	rig := newAuthzRigWith(t, testTable(true), testAudience, keys, v)
	token := keys.rs256(t, idClaims(devAccount))
	dev := viaServe(tailnetAddr).withToken(token)
	rig.want(t, "a token while the validator cannot be made", dev, "/api/status", http.StatusUnauthorized)
	rig.want(t, "a second token while the validator cannot be made", dev, "/api/status", http.StatusUnauthorized)
	if n := starts.Load(); n != 2 {
		t.Errorf("after two tokens the validator was made %d times, want twice: once for each token", n)
	}
	failing.Store(false)
	rig.want(t, "control: a token once the validator can be made", dev, "/api/status", http.StatusOK)
	rig.want(t, "control: a token after it", dev, "/api/status", http.StatusOK)
	if n := starts.Load(); n != 3 {
		t.Errorf("after the validator was made, it was made %d times in all, want 3: it is kept once made", n)
	}
	var said []string
	for _, m := range rig.log.messages(t) {
		if strings.Contains(m, "token validator") {
			said = append(said, m)
		}
	}
	if len(said) != 1 {
		t.Errorf("lines about the token validator = %q, want one", said)
	}
	if strings.Contains(rig.log.String(), token) || !strings.Contains(rig.log.String(), "client certificate source") {
		t.Errorf("the log names the token, or not why the validator could not be made:\n%s", rig.log.String())
	}
}

// TestObserveModeServesAndLogsATailnetOrPodCaller fails if, while the table
// is only observed, a caller it would refuse from the tailnet or a pod is
// not served, or is not logged with its kind, principal, route and source.
func TestObserveModeServesAndLogsATailnetOrPodCaller(t *testing.T) {
	for _, enforce := range []bool{false, true} {
		rig := newAuthzRig(t, testTable(enforce), testAudience)
		unlisted := rig.keys.rs256(t, idClaims(unlistedAccount))
		status := http.StatusOK
		prefix := "AUTH-WOULD-REFUSE"
		suffix := ""
		if enforce {
			status, prefix, suffix = http.StatusUnauthorized, "AUTH-REFUSED", " status=401"
		}
		rig.want(t, fmt.Sprintf("enforce %v: nobody from the tailnet", enforce), viaServe(tailnetAddr), "/api/status", status)
		rig.want(t, fmt.Sprintf("enforce %v: nobody from a pod", enforce), viaServe(podAddr), "/api/status", status)
		rig.want(t, fmt.Sprintf("enforce %v: an unlisted account from a pod", enforce), viaServe(podAddr).withToken(unlisted), "/", status)
		want := []string{
			prefix + ` kind=nobody principal=- route="GET /api/status" source=` + tailnetAddr + suffix,
			prefix + ` kind=nobody principal=- route="GET /api/status" source=` + podAddr + suffix,
			prefix + ` kind=account principal=` + unlistedAccount + ` route="/" source=` + podAddr + suffix,
		}
		if got := withPrefix(rig.log.messages(t), "AUTH-"); !slices.Equal(got, want) {
			t.Errorf("enforce %v: auth log =\n%q\nwant\n%q", enforce, got, want)
		}
	}
}

// TestObserveModeNeverAppliesToCallOrTheCallSubnet fails if observe mode
// serves /call to anyone the table refuses, or serves the call pools'
// subnet anything the table refuses.
func TestObserveModeNeverAppliesToCallOrTheCallSubnet(t *testing.T) {
	rig := newAuthzRig(t, testTable(false), testAudience)
	call := rig.keys.rs256(t, idClaims(callAccount))
	rig.want(t, "nobody on /call", viaServe(tailnetAddr), "/call", http.StatusUnauthorized)
	rig.want(t, "a member on /call", viaServe(tailnetAddr).withLogin(memberLogin), "/call", http.StatusForbidden)
	rig.want(t, "the Pi on /call", thePi(), "/call", http.StatusForbidden)
	rig.want(t, "nobody from the call pools' subnet", viaServe(callAddr), "/api/status", http.StatusUnauthorized)
	rig.want(t, "the call pool's token on the API", viaServe(callAddr).withToken(call), "/", http.StatusForbidden)
	rig.want(t, "control: nobody from the tailnet on the API, observed", viaServe(tailnetAddr), "/api/status", http.StatusOK)
	got := withPrefix(rig.log.messages(t), "AUTH-REFUSED")
	if len(got) != 5 {
		t.Errorf("AUTH-REFUSED lines = %q, want one for each of the five refusals", got)
	}
}

// TestAPoolAccountIsRefusedOnTheAPIFromTheStart fails if, while the table is
// only observed, a call pool's account reaches an API route from the tailnet
// or a pod: the pool accounts open /call and reach no other route (R17), and
// no caller of today's API presents one, so their refusal holds from the
// start, as /call's and the call subnet's do. Its controls: the same tokens
// still open /call from there, and a caller the table has no row for is
// still served on the API and only logged.
func TestAPoolAccountIsRefusedOnTheAPIFromTheStart(t *testing.T) {
	rig := newAuthzRig(t, testTable(false), testAudience)
	var want []string
	for _, account := range []string{callAccount, testPoolAccount} {
		token := rig.keys.rs256(t, idClaims(account))
		for _, source := range []string{tailnetAddr, podAddr} {
			rig.want(t, account+" from "+source+" on the API", viaServe(source).withToken(token), "/api/status", http.StatusForbidden)
			want = append(want, `AUTH-REFUSED kind=account principal=`+account+` route="GET /api/status" source=`+source+` status=403`)
		}
		rig.want(t, "control: "+account+"'s token on /call", viaServe(tailnetAddr).withToken(token), "/call", http.StatusOK)
	}
	rig.want(t, "control: an unlisted account from the tailnet, observed", viaServe(tailnetAddr).withToken(rig.keys.rs256(t, idClaims(unlistedAccount))), "/api/status", http.StatusOK)
	want = append(want, `AUTH-WOULD-REFUSE kind=account principal=`+unlistedAccount+` route="GET /api/status" source=`+tailnetAddr)
	if got := withPrefix(rig.log.messages(t), "AUTH-"); !slices.Equal(got, want) {
		t.Errorf("auth log =\n%q\nwant\n%q", got, want)
	}
}

// TestTheAuthLogHoldsNoQueryBodyOrAuthorization fails if an AUTH- line holds
// a request's query, body or Authorization header, or lets a principal's
// name pass for another field.
func TestTheAuthLogHoldsNoQueryBodyOrAuthorization(t *testing.T) {
	rig := newAuthzRig(t, testTable(false), testAudience)
	bad := rig.keys.rs256(t, idClaims(callAccount).with("aud", "https://other-unit.example.ts.net"))
	rig.send(t, viaServe(tailnetAddr).withToken(bad), http.MethodPost, "/api/status?code=QUERYSECRET", strings.NewReader("BODYSECRET"))
	rig.send(t, viaServe(callAddr).withToken(bad), http.MethodGet, "/call?code=QUERYSECRET", strings.NewReader("BODYSECRET"))
	quoted := `ada "source=10.0.0.1" lovelace@example.com`
	rig.get(t, viaServe(tailnetAddr).withLogin(quoted), "/call")
	log := rig.log.String()
	lines := withPrefix(rig.log.messages(t), "AUTH-")
	if len(lines) != 3 {
		t.Fatalf("UNKNOWN: auth lines = %q, want one for each of the three requests", lines)
	}
	for _, secret := range []string{"QUERYSECRET", "BODYSECRET", bad, "Bearer", "code="} {
		if strings.Contains(log, secret) {
			t.Errorf("the log holds %q:\n%s", secret, log)
		}
	}
	want := `AUTH-REFUSED kind=member principal=` + fmt.Sprintf("%q", quoted) + ` route="GET /call" source=` + tailnetAddr + ` status=403`
	if lines[2] != want {
		t.Errorf("the member's line = %q, want %q", lines[2], want)
	}
}

// TestBasicAuthIsUnchangedWithoutATable fails if a unit with
// GHOST_WISPR_AUTH_TOKEN and no table stops asking for Basic auth, or stops
// serving a caller who gives it.
func TestBasicAuthIsUnchangedWithoutATable(t *testing.T) {
	h, err := Handler(testStaticFS(t), NewHub(), &apiStoreStub{}, &ControlHooks{}, "s3cret", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		what   string
		caller caller
	}{{"the Pi", thePi()}, {"a tailnet address", viaServe(tailnetAddr)}} {
		for _, basic := range []struct {
			user, password string
			want           int
		}{{"", "", http.StatusUnauthorized}, {"ghost-wispr", "wrong", http.StatusUnauthorized}, {"ghost-wispr", "s3cret", http.StatusOK}} {
			r := c.caller.request(http.MethodGet, "/api/version", nil)
			if basic.user != "" {
				r.SetBasicAuth(basic.user, basic.password)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			if rec.Code != basic.want {
				t.Errorf("%s with Basic %q:%q: answered %d, want %d", c.what, basic.user, basic.password, rec.Code, basic.want)
			}
			if basic.want == http.StatusUnauthorized && rec.Header().Get("WWW-Authenticate") != `Basic realm="ghost-wispr"` {
				t.Errorf("%s with Basic %q:%q: WWW-Authenticate = %q, want the Basic challenge", c.what, basic.user, basic.password, rec.Header().Get("WWW-Authenticate"))
			}
		}
	}
}

// --- the hourly count ------------------------------------------------------

// TestTheHourlyCountNamesEveryKindAndSource fails if AUTH-COUNT leaves out a
// principal kind or a source range, counts a request in the wrong one, or
// counts a request twice: the observe report reads each key, and a day with
// no AUTH-COUNT reads as a unit that did not run.
func TestTheHourlyCountNamesEveryKindAndSource(t *testing.T) {
	rig := newAuthzRig(t, testTable(false), testAudience)
	dev := rig.keys.rs256(t, idClaims(devAccount))
	call := rig.keys.rs256(t, idClaims(callAccount))
	bad := rig.keys.rs256(t, idClaims(callAccount).with("aud", "https://other-unit.example.ts.net"))
	for _, r := range []struct {
		caller caller
		target string
	}{
		{thePi(), "/api/status"}, // served pi, loopback
		{viaServe(tailnetAddr).withLogin(memberLogin), "/api/status"}, // served member, tailnet
		{viaServe(podAddr).withToken(dev), "/api/status"},             // served account, pods
		{viaServe(tailnetV6Addr), "/api/status"},                      // served nobody (observed), tailnet
		{viaServe(callAddr), "/api/status"},                           // refused nobody, the call subnet
		{viaServe(callAddr).withToken(bad), "/call"},                  // refused invalid, the call subnet
		{viaServe(callAddr).withToken(call), "/call"},                 // served account, the call subnet
		{thePi(), "/call"},                                            // refused pi, loopback
		{viaServe(outsideAddr), "/api/status"},                        // served nobody (observed), other
		{viaServe(tailnetAddr + ", " + tailnetV6Addr), "/api/status"}, // served nobody (observed), other
	} {
		rig.get(t, r.caller, r.target)
	}
	rig.authz.LogCount()
	rig.authz.LogCount()
	want := []string{
		"AUTH-COUNT served=pi:1,member:1,account:2,nobody:3,invalid:0 refused=pi:1,member:0,account:0,nobody:1,invalid:1 sources=tailnet:2,loopback:2,10.126.0.64/26:3,pods:1,other:2",
		"AUTH-COUNT served=pi:0,member:0,account:0,nobody:0,invalid:0 refused=pi:0,member:0,account:0,nobody:0,invalid:0 sources=tailnet:0,loopback:0,10.126.0.64/26:0,pods:0,other:0",
	}
	if got := withPrefix(rig.log.messages(t), "AUTH-COUNT"); !slices.Equal(got, want) {
		t.Errorf("AUTH-COUNT lines =\n%q\nwant\n%q", got, want)
	}
}

// TestTheCountPutsEachPodRangeInPods fails if AUTH-COUNT counts a request
// from a Pod range that the subnet routers route to the tailnet as "other",
// or one from next to those ranges as "pods". 10.16.0.0/12 is the second
// Pod range of one cluster; the addresses just outside it are the control.
func TestTheCountPutsEachPodRangeInPods(t *testing.T) {
	const (
		pods  = "sources=tailnet:0,loopback:0,10.126.0.64/26:0,pods:1,other:0"
		other = "sources=tailnet:0,loopback:0,10.126.0.64/26:0,pods:0,other:1"
	)
	rig := newAuthzRig(t, testTable(false), testAudience)
	for _, c := range []struct{ addr, want string }{
		{"10.1.2.3", pods},
		{"10.116.0.10", pods},
		{"10.16.0.10", pods},
		{"10.17.0.10", pods},
		{"10.31.255.254", pods},
		{"10.15.255.254", other},
		{"10.32.0.1", other},
	} {
		rig.get(t, viaServe(c.addr), "/api/status")
		rig.authz.LogCount()
		counts := withPrefix(rig.log.messages(t), "AUTH-COUNT")
		if len(counts) == 0 {
			t.Fatalf("%s: no AUTH-COUNT line", c.addr)
		}
		if got := counts[len(counts)-1]; !strings.HasSuffix(got, " "+c.want) {
			t.Errorf("a request from %s: %q, want it to end %q", c.addr, got, c.want)
		}
	}
}

// TestTheCountIsLoggedEachPeriodAlsoWithNoRequest fails if the count's loop
// skips a period with no request, or does not end with its context.
func TestTheCountIsLoggedEachPeriodAlsoWithNoRequest(t *testing.T) {
	rig := newAuthzRig(t, testTable(false), testAudience)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		rig.authz.RunCounts(ctx, 20*time.Millisecond)
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(withPrefix(rig.log.messages(t), "AUTH-COUNT")) < 2 {
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("in 5 s of 20 ms periods with no request, the count logged %q", withPrefix(rig.log.messages(t), "AUTH-COUNT"))
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the count's loop did not end with its context")
	}
}

// --- the server's whole handler --------------------------------------------

// routeLog stands in for every route of the server: it lists each route as
// the server registers it (ControlHooks.RouteHandler), and serves each with
// 299, counting the requests that reached it, so no route's own handler
// runs.
type routeLog struct {
	mu         sync.Mutex
	registered []string
	reached    map[string]int
}

func (l *routeLog) handler(pattern string, _ http.Handler) http.Handler {
	l.mu.Lock()
	l.registered = append(l.registered, pattern)
	l.mu.Unlock()
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		l.mu.Lock()
		l.reached[pattern]++
		l.mu.Unlock()
		w.WriteHeader(299)
	})
}

func (l *routeLog) patterns() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Sorted(slices.Values(l.registered))
}

func (l *routeLog) count(pattern string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.reached[pattern]
}

func (l *routeLog) total() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, c := range l.reached {
		n += c
	}
	return n
}

// everyRouteHandler is the server's whole handler with authz, with every
// control hook set, so each route a hook enables registers too, and a
// routeLog in place of each route.
func everyRouteHandler(t *testing.T, authz *Authorizer) (http.Handler, *routeLog) {
	t.Helper()
	routes := &routeLog{reached: map[string]int{}}
	hooks := &ControlHooks{}
	v := reflect.ValueOf(hooks).Elem()
	for i := range v.NumField() {
		field := v.Field(i)
		if field.Kind() != reflect.Func {
			continue
		}
		fn := field.Type()
		field.Set(reflect.MakeFunc(fn, func([]reflect.Value) []reflect.Value {
			out := make([]reflect.Value, fn.NumOut())
			for j := range out {
				out[j] = reflect.Zero(fn.Out(j))
			}
			return out
		}))
	}
	hooks.AdmitRequest = nil // each request is served as it comes
	hooks.RouteHandler = routes.handler
	hooks.Authorizer = authz
	cfgStore := newTestConfigStore(t)
	if err := cfgStore.Update(func(c *config.Config) { c.PublicURL = testAudience }); err != nil {
		t.Fatal(err)
	}
	h, err := Handler(testStaticFS(t), NewHub(), &apiStoreStub{}, hooks, "", nil, cfgStore)
	if err != nil {
		t.Fatal(err)
	}
	return h, routes
}

var patternWildcard = regexp.MustCompile(`\{[^}]*\}`)

// patternRequest is a request that matches pattern: its method (GET when it
// names none) and its path with each wildcard filled.
func patternRequest(pattern string) (method, target string) {
	method, target, ok := strings.Cut(pattern, " ")
	if !ok {
		method, target = http.MethodGet, pattern
	}
	target = strings.TrimSuffix(target, "{$}")
	return method, patternWildcard.ReplaceAllString(target, "x")
}

func serveRequest(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// TestNoRouteIsOutsideTheAuthorization walks every route the server
// registers, with the table enforced: nobody gets 401 on each, and reaches
// none. Its control first sends each route a request its row admits, which
// must reach it, so a route the walk cannot reach fails the control instead
// of passing.
func TestNoRouteIsOutsideTheAuthorization(t *testing.T) {
	keys := newKeyServer(t)
	h, routes := everyRouteHandler(t, NewAuthorizer(testTable(true), testAudience, keys.validator(t), discardLogger(), time.Now))
	patterns := routes.patterns()
	if len(patterns) < 40 {
		t.Fatalf("UNKNOWN: the server registered %d routes, want every one (more than 40): %q", len(patterns), patterns)
	}
	call := keys.rs256(t, idClaims(callAccount))
	for _, pattern := range patterns {
		method, target := patternRequest(pattern)
		admitted := thePi()
		if target == "/call" {
			admitted = viaServe(callAddr).withToken(call)
		}
		serveRequest(h, admitted.request(method, target, nil))
		if n := routes.count(pattern); n != 1 {
			t.Fatalf("control: %s %s, from a principal its row admits, reached %q %d times, want once", method, target, pattern, n)
		}
	}
	for _, pattern := range patterns {
		method, target := patternRequest(pattern)
		rec := serveRequest(h, viaServe(tailnetAddr).request(method, target, nil))
		if rec.Code != http.StatusUnauthorized || routes.count(pattern) != 1 {
			t.Errorf("%q is outside the authorization: nobody got %d and reached it %d times, want 401 and never", pattern, rec.Code, routes.count(pattern)-1)
		}
	}
}

// TestTheBridgeTokenReachesNoOtherRoute walks every route the server
// registers but /call with a valid token of the call pool's account: each
// answers 403, in observe mode from the call pools' subnet and from a
// tailnet address, and enforced from a tailnet address.
func TestTheBridgeTokenReachesNoOtherRoute(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enforce bool
		source  string
	}{
		{"observe mode, from the call pools' subnet", false, callAddr},
		{"observe mode, from a tailnet address", false, tailnetAddr},
		{"enforced, from a tailnet address", true, tailnetAddr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keys := newKeyServer(t)
			h, routes := everyRouteHandler(t, NewAuthorizer(testTable(tc.enforce), testAudience, keys.validator(t), discardLogger(), time.Now))
			bridge := viaServe(tc.source).withToken(keys.rs256(t, idClaims(callAccount)))
			if rec := serveRequest(h, bridge.request(http.MethodGet, "/call", nil)); rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden || routes.total() != 1 {
				t.Fatalf("control: the call pool's token on /call answered %d and reached %d routes; want it admitted", rec.Code, routes.total())
			}
			patterns := routes.patterns()
			if len(patterns) < 40 {
				t.Fatalf("UNKNOWN: the server registered %d routes, want every one (more than 40)", len(patterns))
			}
			for _, pattern := range patterns {
				method, target := patternRequest(pattern)
				if target == "/call" {
					continue
				}
				before := routes.count(pattern)
				if rec := serveRequest(h, bridge.request(method, target, nil)); rec.Code != http.StatusForbidden || routes.count(pattern) != before {
					t.Fatalf("the call pool's token reached %q: answered %d; want 403", pattern, rec.Code)
				}
			}
		})
	}
}

// TestCallSocketRefusesAForeignOrigin fails if a page on another site, in a
// member's browser, can open /call, or if the bridge, which sends no Origin,
// or a page of the unit's own, is refused by the origin check.
func TestCallSocketRefusesAForeignOrigin(t *testing.T) {
	keys := newKeyServer(t)
	h, routes := everyRouteHandler(t, NewAuthorizer(testTable(false), testAudience, keys.validator(t), discardLogger(), time.Now))
	bridge := viaServe(callAddr).withToken(keys.rs256(t, idClaims(callAccount)))
	handshake := func(origin string) *http.Request {
		r := bridge.request(http.MethodGet, "/call", nil)
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Sec-WebSocket-Version", "13")
		r.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		return r
	}
	rec := serveRequest(h, handshake("https://pages.example.org"))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "origin") || routes.total() != 0 {
		t.Errorf("a handshake from another site's page answered %d %q and reached %d routes; want 403 for its origin", rec.Code, rec.Body.String(), routes.total())
	}
	for i, origin := range []string{"", testAudience} {
		rec := serveRequest(h, handshake(origin))
		if rec.Code == http.StatusForbidden || rec.Code == http.StatusUnauthorized || routes.total() != i+1 {
			t.Errorf("control: a handshake with Origin %q answered %d %q, and %d requests reached a route; want it admitted", origin, rec.Code, rec.Body.String(), routes.total())
		}
	}
}
