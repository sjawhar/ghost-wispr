package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/memnet"
)

// signinFrontSeen is one request that the fake web app behind the front got.
type signinFrontSeen struct {
	Method, Path, Query, Cookie, Host string
}

// TestTheSignInFrontForwardsOnlyBotSSO holds the sign-in page's front (spec
// v16, "The page's TLS"; the sign-in contract, section 2): over TLS with the
// bridge's localhost certificate it forwards each request whose path is under
// /bot_sso/ to Attendee's web app with its query, its cookies and the Host
// the bot's Chrome named, and gives the web app's answer back, its cookies
// too; every other path, and a /bot_sso/ path that climbs out of it, gets 404
// and reaches nothing. Its lines hold no query and no cookie. Only
// GHOST_WISPR_SIGNIN_FRONT=1 turns the front on. Control: a front that
// forwards every path fails this test, naming /admin/.
func TestTheSignInFrontForwardsOnlyBotSSO(t *testing.T) {
	const (
		samlRequest = "fVJNj9owEP0rke-quoth-4417"
		session     = "session-quoth-5521"
	)
	var (
		mu   sync.Mutex
		seen []signinFrontSeen
	)
	seenCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(seen)
	}
	logs := &botLogs{}
	// start serves the front, with the web app behind it, on the in-memory
	// network until the subtest ends. The get it gives asks the front for target
	// as the bot's Chrome does: Host localhost:8443, with the sign-in cookie.
	start := func(t *testing.T) (get func(t *testing.T, target string) (int, string, []*http.Cookie)) {
		t.Helper()
		upstream, err := url.Parse(memHTTP(t, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seen = append(seen, signinFrontSeen{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Cookie: r.Header.Get("Cookie"), Host: r.Host})
			mu.Unlock()
			http.SetCookie(w, &http.Cookie{Name: "web_app_cookie", Value: "c1", Path: "/"})
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, "attendee page "+r.URL.Path)
		}))
		if err != nil {
			t.Fatal(err)
		}
		certPEM, keyFile, pool := audiosocketCert(t)
		cert, err := loadAudioCert(certPEM, keyFile)
		if err != nil {
			t.Fatal(err)
		}
		ln := memnet.Listen()
		addr, stop := mainServeOn(t, ln, func(ctx context.Context, ln net.Listener) error {
			return serveSigninFront(ctx, ln, cert, upstream, newLogger(logs, "bridge", slog.LevelDebug))
		})
		t.Cleanup(func() { stop() })
		client := &http.Client{
			Transport: &http.Transport{
				DialContext:     ln.Dial,
				TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "localhost", MinVersion: tls.VersionTLS12},
			},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		t.Cleanup(client.CloseIdleConnections)
		return func(t *testing.T, target string) (int, string, []*http.Cookie) {
			t.Helper()
			req, err := http.NewRequest(http.MethodGet, "https://"+addr+target, http.NoBody)
			if err != nil {
				t.Fatalf("%s: %v", target, err)
			}
			req.Host = "localhost:8443"
			req.Header.Set("Cookie", "google_meet_sign_in_session_id="+session)
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("%s: %v", target, err)
			}
			defer func() { _ = resp.Body.Close() }()
			body, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, string(body), resp.Cookies()
		}
	}

	runInBubble(t, "a /bot_sso/ page reaches the web app with its query and cookies", func(t *testing.T) {
		get := start(t)
		for _, tc := range []struct{ path, query string }{
			{"/bot_sso/google_meet_sign_in", "SAMLRequest=" + samlRequest + "&RelayState=https%3A%2F%2Faccounts.google.com%2Fx"},
			{"/bot_sso/google_meet_set_cookie", "session_id=" + session},
			{"/bot_sso/google_meet_sign_out", ""},
		} {
			before := seenCount()
			target := tc.path
			if tc.query != "" {
				target += "?" + tc.query
			}
			code, body, cookies := get(t, target)
			if code != http.StatusOK || body != "attendee page "+tc.path {
				t.Fatalf("%s answered %d %q, want the web app's 200 %q", tc.path, code, body, "attendee page "+tc.path)
			}
			if len(cookies) != 1 || cookies[0].Name != "web_app_cookie" || cookies[0].Value != "c1" {
				t.Fatalf("%s gave the cookies %v, want the web app's web_app_cookie=c1", tc.path, cookies)
			}
			mu.Lock()
			got := seen[before:]
			mu.Unlock()
			want := signinFrontSeen{Method: http.MethodGet, Path: tc.path, Query: tc.query, Cookie: "google_meet_sign_in_session_id=" + session, Host: "localhost:8443"}
			if len(got) != 1 || got[0] != want {
				t.Fatalf("%s: the web app got %+v, want once %+v", tc.path, got, want)
			}
		}
	})

	runInBubble(t, "every other path answers 404 and reaches nothing", func(t *testing.T) {
		get := start(t)
		for _, path := range []string{
			"/admin/",
			"/",
			"/api/v1/bots",
			"/bot_sso",
			"/bot_sso/",
			"/bot_sso/../admin/",
			"/bot_sso/%2e%2e/admin/",
			"/bot_sso/x%2F..%2F..%2Fadmin/",
			"//bot_sso/google_meet_sign_in",
		} {
			before := seenCount()
			code, _, _ := get(t, path)
			if reached := seenCount() - before; code != http.StatusNotFound || reached != 0 {
				t.Errorf("%s answered %d and reached the web app %d times, want 404 and none", path, code, reached)
			}
		}
	})

	t.Run("its lines are marked and hold no query and no cookie", func(t *testing.T) {
		out := logs.String()
		if out == "" {
			t.Fatal("the front wrote no line: the check below would read nothing")
		}
		for line := range strings.Lines(out) {
			var m map[string]any
			if err := json.Unmarshal([]byte(line), &m); err != nil {
				t.Fatalf("a line is not JSON: %s", line)
			}
			if err := loglineMark(m, "bridge"); err != nil {
				t.Errorf("an unmarked line %s: %v", line, err)
			}
			for _, word := range []string{samlRequest, session, "accounts.google.com"} {
				if strings.Contains(line, word) {
					t.Errorf("a line holds %q: %s", word, line)
				}
			}
		}
	})

	t.Run("only GHOST_WISPR_SIGNIN_FRONT=1 turns it on", func(t *testing.T) {
		for _, tc := range []struct {
			value string
			set   bool
			on    bool
		}{
			{"1", true, true},
			{"", false, false},
			{"", true, false},
			{"0", true, false},
			{"true", true, false},
			{" 1", true, false},
			{"yes", true, false},
		} {
			env := mainTestEnv()
			delete(env, "GHOST_WISPR_SIGNIN_FRONT")
			if tc.set {
				env["GHOST_WISPR_SIGNIN_FRONT"] = tc.value
			}
			got, err := settingsFromEnv(mainGetenv(env))
			if err != nil {
				t.Fatalf("GHOST_WISPR_SIGNIN_FRONT=%q: settingsFromEnv: %v", tc.value, err)
			}
			if got.SigninFront != tc.on {
				t.Errorf("GHOST_WISPR_SIGNIN_FRONT=%q (set %v): the front is on %v, want %v", tc.value, tc.set, got.SigninFront, tc.on)
			}
		}
	})
}
