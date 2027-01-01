package phone

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

const (
	testToken = "0123456789abcdef0123"
	testLogin = "person@example.com"
)

func testServer(t *testing.T) *Server {
	t.Helper()
	s, err := NewServer(ServerConfig{PathToken: testToken, Logins: []string{testLogin}, Engine: "test",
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
		{"control: the login in another case", "/" + testToken + "/app.js", "PERSON@example.com", http.StatusOK},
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

// TestNewServerRefusesAWeakGate fails if a server starts with a short path
// token or with no allowed login.
func TestNewServerRefusesAWeakGate(t *testing.T) {
	newCall := func(context.Context, func(bool, []byte) error, voice.Seed) (*Call, error) { return nil, nil }
	if _, err := NewServer(ServerConfig{PathToken: "short", Logins: []string{testLogin}, NewCall: newCall}); err == nil {
		t.Error("a short path token was taken")
	}
	if _, err := NewServer(ServerConfig{PathToken: testToken, Logins: []string{" "}, NewCall: newCall}); err == nil {
		t.Error("a server with no login was made")
	}
	if _, err := NewServer(ServerConfig{PathToken: testToken, Logins: []string{testLogin}, NewCall: newCall}); err != nil {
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
