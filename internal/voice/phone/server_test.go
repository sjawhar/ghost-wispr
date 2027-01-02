package phone

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

const (
	testToken = "0123456789abcdef0123"
	testLogin = "person@example.com"
)

func testServer(t *testing.T) *Server {
	t.Helper()
	s, err := NewServer(ServerConfig{PathToken: testToken, Login: testLogin, Engine: "test",
		NewCall: func(context.Context, func(bool, []byte) error, voice.Seed) (*Call, error) {
			return nil, errors.New("no voice in this test")
		}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestTheServerServesOnlyTheTokenPathToAnAllowedLogin fails if a request
// without the exact path token or an allowed login gets anything but a bare
// 404, or if the page lacks its security headers. The control is the right
// path and login, which must get the page.
func TestTheServerServesOnlyTheTokenPathToAnAllowedLogin(t *testing.T) {
	s := testServer(t)
	for _, tc := range []struct {
		name, path, login string
		want              int
	}{
		{"control: the token path and an allowed login", "/" + testToken + "/", testLogin, http.StatusOK},
		{"control: the allowed login on a page file", "/" + testToken + "/app.js", testLogin, http.StatusOK},
		{"the login in another case", "/" + testToken + "/", "PERSON@example.com", http.StatusNotFound},
		{"the login with surrounding space", "/" + testToken + "/", " " + testLogin + " ", http.StatusNotFound},
		{"no token", "/", testLogin, http.StatusNotFound},
		{"part of the token", "/" + testToken[:16] + "/", testLogin, http.StatusNotFound},
		{"the token without its slash", "/" + testToken, testLogin, http.StatusNotFound},
		{"another login", "/" + testToken + "/", "other@example.com", http.StatusNotFound},
		{"no login", "/" + testToken + "/", "", http.StatusNotFound},
		{"an unknown file", "/" + testToken + "/secret", testLogin, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, tc.path, nil)
			if tc.login != "" {
				r.Header.Set(LoginHeader, tc.login)
			}
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("status %d, want %d", w.Code, tc.want)
			}
			if tc.want != http.StatusOK {
				if w.Header().Get("Content-Security-Policy") != "" {
					t.Error("a refused request got the page's headers: the refusal says the server is there")
				}
				return
			}
			for header, want := range map[string]string{"Referrer-Policy": "no-referrer", "Cache-Control": "no-store"} {
				if got := w.Header().Get(header); got != want {
					t.Errorf("%s = %q, want %q", header, got, want)
				}
			}
			if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") {
				t.Errorf("Content-Security-Policy = %q, want default-src 'self'", csp)
			}
		})
	}
}

// TestTheServerComparesTheLoginExactly fails if a login that differs from
// the allowed one in any byte gets in: another case, or a character that
// Unicode case mapping turns into an ASCII letter (the Kelvin sign into "k",
// "İ" into "i"). The control is the allowed login itself, which gets in.
func TestTheServerComparesTheLoginExactly(t *testing.T) {
	s, err := NewServer(ServerConfig{PathToken: testToken, Login: "kim@example.com", Engine: "test",
		NewCall: func(context.Context, func(bool, []byte) error, voice.Seed) (*Call, error) { return nil, nil }})
	if err != nil {
		t.Fatal(err)
	}
	for login, want := range map[string]int{
		"kim@example.com":       http.StatusOK,
		"KIM@EXAMPLE.COM":       http.StatusNotFound,
		"Kim@example.com":       http.StatusNotFound,
		"\u212Aim@example.com":  http.StatusNotFound,
		"k\u0130m@example.com":  http.StatusNotFound,
		"kim@example.com" + " ": http.StatusNotFound,
	} {
		r := httptest.NewRequest(http.MethodGet, "/"+testToken+"/", nil)
		r.Header.Set(LoginHeader, login)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("login %q: status %d, want %d", login, w.Code, want)
		}
	}
}

// TestTheSocketRefusesAnotherOrigin fails if a page from another origin can
// open the call's socket. The control is the server's own origin, whose
// socket opens and is told the voice did not start.
func TestTheSocketRefusesAnotherOrigin(t *testing.T) {
	srv := httptest.NewServer(testServer(t))
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/" + testToken + "/ws"
	dial := func(origin string) (*websocket.Conn, *http.Response, error) {
		h := http.Header{}
		h.Set(LoginHeader, testLogin)
		if origin != "" {
			h.Set("Origin", origin)
		}
		return websocket.DefaultDialer.Dial(url, h)
	}
	for _, origin := range []string{"https://evil.example", ""} {
		conn, resp, err := dial(origin)
		if err == nil {
			_ = conn.Close()
			t.Fatalf("the socket opened for origin %q", origin)
		}
		if resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("origin %q: %v, want 403", origin, err)
		}
	}
	conn, _, err := dial(srv.URL)
	if err != nil {
		t.Fatalf("control: the server's own origin could not open the socket: %v", err)
	}
	defer func() { _ = conn.Close() }()
	_, data, err := conn.ReadMessage()
	if err != nil || !strings.Contains(string(data), `"type":"error"`) {
		t.Fatalf("control: the socket said %q, %v; want the voice's start error", data, err)
	}
}

func TestTheUnixProxyPreservesThePublicOrigin(t *testing.T) {
	const publicHost = "voice.example:8443"
	s := testServer(t)
	proxyRequest := func(r *http.Request) {
		// Tailscale Serve's Unix proxy sends the public host and scheme in
		// these headers, and uses localhost as the upstream HTTP Host.
		r.Host = "localhost"
		r.Header.Set("X-Forwarded-Host", publicHost)
		r.Header.Set("X-Forwarded-Proto", "https")
		r.Header.Set(LoginHeader, testLogin)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyRequest(r)
		s.ServeHTTP(w, r)
	}))
	defer srv.Close()

	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/" + testToken + "/ws"
	for _, tc := range []struct {
		origin string
		want   int
	}{
		{"https://" + publicHost, http.StatusSwitchingProtocols},
		{"http://" + publicHost, http.StatusForbidden},
		{"https://localhost", http.StatusForbidden},
		{"https://other.example:8443", http.StatusForbidden},
	} {
		t.Run(tc.origin, func(t *testing.T) {
			conn, resp, err := websocket.DefaultDialer.Dial(url, http.Header{"Origin": {tc.origin}})
			if conn != nil {
				_ = conn.Close()
			}
			if resp == nil || resp.StatusCode != tc.want {
				t.Fatalf("WebSocket handshake: %v, %v; want status %d", resp, err, tc.want)
			}
			_ = resp.Body.Close()
		})
	}
	req := httptest.NewRequest(http.MethodGet, "/"+testToken+"/", nil)
	proxyRequest(req)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "wss://"+publicHost+" ") {
		t.Errorf("the page does not allow a WebSocket at its public address: %s", csp)
	}
}

func TestTheWebSocketRequiresTheOwnerLoginBeforeStartingACall(t *testing.T) {
	var starts atomic.Int32
	s, err := NewServer(ServerConfig{PathToken: testToken, Login: testLogin,
		NewCall: func(context.Context, func(bool, []byte) error, voice.Seed) (*Call, error) {
			starts.Add(1)
			return nil, errors.New("no voice in this test")
		}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/" + testToken + "/ws"
	for _, login := range []string{"", "other@example.com"} {
		t.Run(login, func(t *testing.T) {
			h := http.Header{"Origin": {srv.URL}}
			if login != "" {
				h.Set(LoginHeader, login)
			}
			conn, resp, err := websocket.DefaultDialer.Dial(url, h)
			if conn != nil {
				_ = conn.Close()
			}
			if resp != nil {
				defer func() { _ = resp.Body.Close() }()
			}
			if resp == nil || resp.StatusCode != http.StatusNotFound {
				t.Fatalf("WebSocket handshake for %q: %v, %v; want 404", login, resp, err)
			}
			if got := starts.Load(); got != 0 {
				t.Errorf("started %d calls with a refused login", got)
			}
		})
	}
}

func TestStoppingTheHTTPServerCancelsAnOpeningCall(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opening, finished, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer close(release)
	s, err := NewServer(ServerConfig{PathToken: testToken, Login: testLogin,
		NewCall: func(ctx context.Context, _ func(bool, []byte) error, _ voice.Seed) (*Call, error) {
			close(opening)
			defer close(finished)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
				return nil, errors.New("test released a call after detecting stuck shutdown")
			}
		}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(s)
	srv.Config.BaseContext = func(net.Listener) context.Context { return ctx }
	srv.Start()
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/" + testToken + "/ws"
	conn, _, err := websocket.DefaultDialer.Dial(url, http.Header{"Origin": {srv.URL}, LoginHeader: {testLogin}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	select {
	case <-opening:
	case <-time.After(time.Second):
		t.Fatal("the call did not start")
	}
	cancel()
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("stopping the HTTP server did not cancel the opening WebSocket call")
	}
}

// TestNewServerRefusesAWeakGate fails if a server starts with a short path
// token, with no allowed login, or with a login that has surrounding space
// (no header tailscale serve sends could equal it).
func TestNewServerRefusesAWeakGate(t *testing.T) {
	newCall := func(context.Context, func(bool, []byte) error, voice.Seed) (*Call, error) { return nil, nil }
	if _, err := NewServer(ServerConfig{PathToken: "short", Login: testLogin, NewCall: newCall}); err == nil {
		t.Error("a short path token was taken")
	}
	for _, login := range []string{"", " ", " " + testLogin} {
		if _, err := NewServer(ServerConfig{PathToken: testToken, Login: login, NewCall: newCall}); err == nil {
			t.Errorf("a server with the login %q was made", login)
		}
	}
	if _, err := NewServer(ServerConfig{PathToken: testToken, Login: testLogin, NewCall: newCall}); err != nil {
		t.Errorf("control: a sound gate was refused: %v", err)
	}
}

// TestTheOriginMustBeTheSocketsOwnOverHTTPS fails if a page on the socket's
// host name but served over plain HTTP may open the socket, from anywhere
// but this machine (the finding on 61d2dcd: http and https were both
// taken). The controls: the HTTPS page on the same host, and plain HTTP on
// 127.0.0.1, where the tests and the runbook's checks run.
func TestTheOriginMustBeTheSocketsOwnOverHTTPS(t *testing.T) {
	for _, tc := range []struct {
		host, origin string
		want         bool
	}{
		{"voice.example:8443", "https://voice.example:8443", true},
		{"voice.example:8443", "http://voice.example:8443", false},
		{"voice.example:8443", "https://voice.example", false},
		{"voice.example:8443", "https://other.example:8443", false},
		{"127.0.0.1:18603", "http://127.0.0.1:18603", true},
		{"localhost:18603", "http://localhost:18603", true},
		{"voice.example:8443", "", false},
	} {
		r := httptest.NewRequest(http.MethodGet, "/x/ws", nil)
		r.Host = tc.host
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		if got := sameOrigin(r); got != tc.want {
			t.Errorf("sameOrigin(host %s, origin %q) = %t, want %t", tc.host, tc.origin, got, tc.want)
		}
	}
}
