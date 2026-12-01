package main

import (
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// mainFreeAddr gives an address of 127.0.0.1 that nothing listens on now.
func mainFreeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// mainFreePort gives a port of 127.0.0.1 that nothing listens on now.
func mainFreePort(t *testing.T) int {
	t.Helper()
	_, port, err := net.SplitHostPort(mainFreeAddr(t))
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestServeBridgeServesTheSignInFrontOnlyWithItsSetting holds serveBridge's
// wiring, main's path after the settings, with a fake metadata server and a
// fake Attendee web app: with GHOST_WISPR_SIGNIN_FRONT on, the sign-in page's
// front listens on SigninFrontAddr, over TLS with the bridge's certificate,
// and forwards /bot_sso/ to Attendee's web app; with it off, nothing listens
// there. The audio socket's server mounts the call's socket and, in the
// callfault build alone, measure_bot's socket: each is mounted for GET, so a
// POST at a mounted socket's path answers 405, and one at a path with no
// socket 404 (the controls: the call's socket, and a path of none).
// Controls: a bridge that listens on the front with the setting off, or
// mounts no measuring socket, fails this test.
func TestServeBridgeServesTheSignInFrontOnlyWithItsSetting(t *testing.T) {
	md := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/computeMetadata/v1/instance/service-accounts/default/email":
			_, _ = io.WriteString(w, dwdAccount)
		case "/computeMetadata/v1/instance/id":
			_, _ = io.WriteString(w, "serve-test-instance")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(md.Close)
	// Every Google sign-in of the bridge reads this fake alone: its own
	// account, and Application Default Credentials, which find no file.
	t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(md.URL, "http://"))
	home := t.TempDir()
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	t.Setenv("HOME", home)
	t.Setenv("CLOUDSDK_CONFIG", home)

	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/bot_sso/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, "attendee page "+r.URL.Path)
	}))
	t.Cleanup(web.Close)
	certPEM, keyFile, pool := audiosocketCert(t)
	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "localhost", MinVersion: tls.VersionTLS12}},
	}
	t.Cleanup(client.CloseIdleConnections)

	for _, on := range []bool{true, false} {
		t.Run("GHOST_WISPR_SIGNIN_FRONT on "+strconv.FormatBool(on), func(t *testing.T) {
			s := settings{
				PiAddress: mainFreeAddr(t), PiName: "pi.example.com", PiAudience: "https://pi.example.com",
				OrgDomains: []string{"example.com"}, CalendarUser: dwdBotUser,
				AttendeeURL: web.URL, AttendeeAPIKey: "api-key", WebhookSecret: webhookTestSecret, BridgeKey: []byte("bridge-key"),
				TLSCert: certPEM, TLSKeyFile: keyFile,
				AudioPort: mainFreePort(t), WebhookPort: mainFreePort(t), HealthPort: mainFreePort(t),
				DelegationScope: "https://www.googleapis.com/auth/meetings.space.created",
				SigninFront:     on, SigninFrontAddr: mainFreeAddr(t),
				MetadataURL: md.URL,
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- serveBridge(ctx, &s, newLogger(io.Discard, "bridge", slog.LevelDebug)) }()
			defer func() {
				cancel()
				select {
				case err := <-done:
					if err != nil {
						t.Errorf("serveBridge: %v", err)
					}
				case <-time.After(30 * time.Second):
					t.Error("serveBridge did not return after its context ended")
				}
			}()
			health := "http://127.0.0.1:" + strconv.Itoa(s.HealthPort) + "/healthz"
			clockWaitFor(t, func() bool {
				select {
				case err := <-done:
					t.Fatalf("serveBridge returned %v before its servers were up", err)
				default:
				}
				resp, err := http.Get(health)
				if err != nil {
					return false
				}
				_ = resp.Body.Close()
				return resp.StatusCode == http.StatusOK
			}, "the bridge's health server")

			get := func(target string) (int, string, error) {
				resp, err := client.Get(target)
				if err != nil {
					return 0, "", err
				}
				defer func() { _ = resp.Body.Close() }()
				body, _ := io.ReadAll(resp.Body)
				return resp.StatusCode, string(body), nil
			}
			code, body, err := get("https://" + s.SigninFrontAddr + "/bot_sso/google_meet_sign_in?SAMLRequest=x")
			switch {
			case on && (err != nil || code != http.StatusOK || body != "attendee page /bot_sso/google_meet_sign_in"):
				t.Fatalf("the front answered %d %q (%v), want the web app's sign-in page", code, body, err)
			case !on && err == nil:
				t.Fatalf("the front answered %d with GHOST_WISPR_SIGNIN_FRONT off: nothing may listen on %s", code, s.SigninFrontAddr)
			}
			if on {
				if code, _, err := get("https://" + s.SigninFrontAddr + "/admin/"); err != nil || code != http.StatusNotFound {
					t.Fatalf("the front answered /admin/ with %d (%v), want 404", code, err)
				}
			}

			audio := "https://127.0.0.1:" + strconv.Itoa(s.AudioPort)
			for _, tc := range []struct {
				path string
				want int
			}{
				{audioSocketPath + "x", http.StatusMethodNotAllowed}, // control: the call's socket, mounted in each build
				{"/attendee/measure/x", mainMeasureSocketAnswer},
				{"/attendee/none/x", http.StatusNotFound}, // control: a path of no socket
			} {
				resp, err := client.Post(audio+tc.path, "text/plain", strings.NewReader("x"))
				if err != nil {
					t.Fatalf("POST %s: %v", tc.path, err)
				}
				_ = resp.Body.Close()
				if resp.StatusCode != tc.want {
					t.Errorf("POST %s answered %d, want %d", tc.path, resp.StatusCode, tc.want)
				}
			}
		})
	}
}
