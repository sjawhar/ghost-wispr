package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/memnet"
)

// mainTestEnv is a full set of C6's bridge settings, with neutral values,
// and the test pool's: its delegated scope and its sign-in front (the
// sign-in contract, section 1).
func mainTestEnv() map[string]string {
	return map[string]string{
		"BRIDGE_PI_ADDRESS":        "100.64.0.7",
		"BRIDGE_PI_NAME":           "pi.example.com",
		"BRIDGE_PI_AUDIENCE":       "https://pi.example.com",
		"BRIDGE_ORG_DOMAINS":       "example.com, example.org",
		"BRIDGE_TESTERS":           "tester@example.com",
		"BRIDGE_CALENDAR_USER":     "bot@meet.example.com",
		"BRIDGE_ATTENDEE_URL":      "http://127.0.0.1:8000",
		"BRIDGE_ATTENDEE_API_KEY":  "api-key",
		"BRIDGE_WEBHOOK_SECRET":    "webhook-secret",
		"BRIDGE_KEY":               "bridge-key",
		"BRIDGE_TLS_CERT":          "-----BEGIN CERTIFICATE-----\nAA==\n-----END CERTIFICATE-----\n",
		"BRIDGE_TLS_KEY_FILE":      "/secrets/tls/key.pem",
		"BRIDGE_AUDIO_PORT":        "9443",
		"BRIDGE_WEBHOOK_PORT":      "9081",
		"BRIDGE_HEALTH_PORT":       "9082",
		"BRIDGE_RUN_SPEC_FILE":     "/run-spec/spec.json",
		"BRIDGE_PROBE_DNS_ADDRESS": "10.126.0.2:53",
		"BRIDGE_DELEGATION_SCOPE":  "https://www.googleapis.com/auth/meetings.space.created",
		"GHOST_WISPR_SIGNIN_FRONT": "1",
	}
}

func mainGetenv(env map[string]string) func(string) string {
	return func(k string) string { return env[k] }
}

func TestSettingsFromEnvReadsEachBridgeSetting(t *testing.T) {
	got, err := settingsFromEnv(mainGetenv(mainTestEnv()))
	if err != nil {
		t.Fatalf("settingsFromEnv: %v", err)
	}
	want := settings{
		PiAddress:       "100.64.0.7",
		PiName:          "pi.example.com",
		PiAudience:      "https://pi.example.com",
		OrgDomains:      []string{"example.com", "example.org"},
		Testers:         []string{"tester@example.com"},
		CalendarUser:    "bot@meet.example.com",
		AttendeeURL:     "http://127.0.0.1:8000",
		AttendeeAPIKey:  "api-key",
		WebhookSecret:   "webhook-secret",
		BridgeKey:       []byte("bridge-key"),
		TLSCert:         "-----BEGIN CERTIFICATE-----\nAA==\n-----END CERTIFICATE-----\n",
		TLSKeyFile:      "/secrets/tls/key.pem",
		AudioPort:       9443,
		WebhookPort:     9081,
		HealthPort:      9082,
		RunSpecFile:     "/run-spec/spec.json",
		ProbeDNSAddress: "10.126.0.2:53",
		DelegationScope: mainDelegationScope, // the callfault build's alone
		SigninFront:     true,
		SigninFrontAddr: "127.0.0.1:8443",
		MetadataURL:     "http://metadata.google.internal",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("settings:\n got %+v\nwant %+v", got, want)
	}
}

func TestSettingsFromEnvTakesAnEmptyTesterListNoRunSpecAndNoProbeDNS(t *testing.T) {
	env := mainTestEnv()
	delete(env, "BRIDGE_TESTERS")
	delete(env, "BRIDGE_RUN_SPEC_FILE")
	delete(env, "BRIDGE_PROBE_DNS_ADDRESS")
	got, err := settingsFromEnv(mainGetenv(env))
	if err != nil {
		t.Fatalf("settingsFromEnv: %v", err)
	}
	if len(got.Testers) != 0 || got.RunSpecFile != "" || got.ProbeDNSAddress != "" {
		t.Fatalf("testers %q run spec %q probe DNS %q, want none", got.Testers, got.RunSpecFile, got.ProbeDNSAddress)
	}
}

func TestSettingsFromEnvRefusesAMissingOrBadSetting(t *testing.T) {
	for _, tc := range []struct{ key, value string }{
		{"BRIDGE_PI_ADDRESS", ""},
		{"BRIDGE_PI_NAME", ""},
		{"BRIDGE_PI_AUDIENCE", ""},
		{"BRIDGE_ORG_DOMAINS", " , "},
		{"BRIDGE_CALENDAR_USER", ""},
		{"BRIDGE_ATTENDEE_URL", ""},
		{"BRIDGE_ATTENDEE_API_KEY", ""},
		{"BRIDGE_WEBHOOK_SECRET", ""},
		{"BRIDGE_KEY", ""},
		{"BRIDGE_TLS_CERT", ""},
		{"BRIDGE_TLS_KEY_FILE", ""},
		{"BRIDGE_AUDIO_PORT", ""},
		{"BRIDGE_WEBHOOK_PORT", "http"},
		{"BRIDGE_HEALTH_PORT", "70000"},
	} {
		env := mainTestEnv()
		env[tc.key] = tc.value
		_, err := settingsFromEnv(mainGetenv(env))
		if err == nil {
			t.Errorf("%s=%q: settingsFromEnv took it", tc.key, tc.value)
			continue
		}
		if !strings.Contains(err.Error(), tc.key) {
			t.Errorf("%s=%q: error %q does not name the setting", tc.key, tc.value, err)
		}
	}
}

func TestAMissingOrUnknownModePrintsUsageAndExits2(t *testing.T) {
	for _, args := range [][]string{nil, {"call"}, {"bridge", "extra"}} {
		var stderr bytes.Buffer
		code := run(t.Context(), args, mainGetenv(nil), io.Discard, &stderr)
		if code != 2 {
			t.Errorf("args %q: exit %d, want 2", args, code)
		}
		if !strings.Contains(stderr.String(), "usage: ghost-wispr-bridge") {
			t.Errorf("args %q: stderr %q has no usage", args, stderr.String())
		}
	}
}

// C9: in bridge mode a settings error is one marked JSON line on stdout,
// which names each refused setting and why, never its value; stderr is
// empty, and the exit code is still 2.
func TestBridgeModeWithABadSettingExits2(t *testing.T) {
	const sentinel = "zebra-sentinel-5521"
	env := mainTestEnv()
	delete(env, "BRIDGE_ATTENDEE_API_KEY")
	env["BRIDGE_WEBHOOK_PORT"] = sentinel
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"bridge"}, mainGetenv(env), &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit %d, want 2", code)
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr %q, want nothing: the settings error is a marked line on stdout", stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("stdout = %q, want one line", stdout.String())
	}
	var line map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &line); err != nil {
		t.Fatalf("the line is not JSON: %s", lines[0])
	}
	want := "SETTINGS-REFUSED BRIDGE_ATTENDEE_API_KEY=unset BRIDGE_WEBHOOK_PORT=malformed"
	if line["severity"] != "ERROR" || line["message"] != want || loglineMark(line, "bridge") != nil {
		t.Fatalf("the line = %s, want a marked ERROR line of the bridge %q (%v)", lines[0], want, loglineMark(line, "bridge"))
	}
	if strings.Contains(stdout.String(), sentinel) {
		t.Fatalf("the line holds the refused value: %s", lines[0])
	}
}

// mainAheadConn is a client's connection that takes each write of the server
// whole. The in-memory network buffers nothing: a client that ends a handshake
// with a part of the server's message unread gets no alert through to it.
type mainAheadConn struct {
	net.Conn
	r *bufio.Reader
}

func (c mainAheadConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// mainClientAddr is the client's address on the connections that a
// mainAddrListener gives: the in-memory network's own is a word, and what must
// not reach a log line is an address and a port.
const mainClientAddr = "192.0.2.7:4431"

type mainAddrListener struct{ net.Listener }

func (l mainAddrListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	return mainAddrConn{conn}, err
}

type mainAddrConn struct{ net.Conn }

func (mainAddrConn) RemoteAddr() net.Addr {
	return net.TCPAddrFromAddrPort(netip.MustParseAddrPort(mainClientAddr))
}

// C9: net/http's own report of a failed TLS handshake, as Attendee's socket
// client makes when it does not trust the certificate, is one marked line
// that names the server and the failure's kind; nothing goes to the standard
// logger, the process's stderr, and the line holds no client address or
// error text.
func TestAServerFailureIsOneMarkedLine(t *testing.T) {
	bubble(t, func(t *testing.T) {
		stderr := botLifeStderr(t)
		logs := &botLogs{}
		cert, _ := audiosocketCert(t)
		ln := memnet.Listen()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		sock := newAudioSocket([]byte(audiosocketKey), make(chan audioIn), time.Now)
		go func() {
			done <- serveAudioSocket(ctx, mainAddrListener{ln}, cert, sock, newLogger(logs, "bridge", slog.LevelDebug))
		}()
		defer func() {
			cancel()
			if err := <-done; err != nil {
				t.Errorf("serveAudioSocket: %v", err)
			}
		}()

		conn, err := peerDial(t, ln)(t.Context(), "", "")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		client := tls.Client(mainAheadConn{conn, bufio.NewReaderSize(conn, 1<<16)}, &tls.Config{ServerName: "localhost", RootCAs: x509.NewCertPool(), MinVersion: tls.VersionTLS12})
		began := time.Now()
		if err := client.HandshakeContext(t.Context()); err == nil {
			t.Fatal("the handshake passed with a client that trusts no certificate")
		}
		if d := time.Since(began); d != 0 {
			t.Fatalf("the handshake ended after %v, want at once: the server did not read the client's refusal", d)
		}
		clockWaitFor(t, func() bool { return logs.String() != "" || stderr.String() != "" }, "the server's report of the failed handshake")
		time.Sleep(100 * time.Millisecond) // a second report would come by now
		if s := stderr.String(); s != "" {
			t.Fatalf("net/http wrote an unmarked line to stderr: %q", s)
		}
		lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
		var line map[string]any
		if len(lines) != 1 || json.Unmarshal([]byte(lines[0]), &line) != nil {
			t.Fatalf("log = %q, want one JSON line", logs.String())
		}
		if line["message"] != "SERVER-ERROR server=audio_socket kind=tls_handshake" || loglineMark(line, "bridge") != nil {
			t.Fatalf("the line = %s, want the bridge's marked SERVER-ERROR of the audio socket's TLS handshake (%v)", lines[0], loglineMark(line, "bridge"))
		}
		for _, word := range append(memNames(), "192.0.2.7", "4431", "tls:", "handshake error") {
			if strings.Contains(lines[0], word) {
				t.Fatalf("the line holds %q: %s", word, lines[0])
			}
		}
	})
}

// mainServeOn runs serve on ln and gives its address and a stop that ends
// serve's context and waits for its return.
func mainServeOn(t *testing.T, ln net.Listener, serve func(ctx context.Context, ln net.Listener) error) (string, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- serve(ctx, ln) }()
	return ln.Addr().String(), func() {
		t.Helper()
		cancel()
		if err := clockRecv(t, done, clockWaitLimit, "the server to return after its context ended"); err != nil {
			t.Errorf("serve: %v", err)
		}
	}
}

// CR17: the webhook server stops with the service. A webhook whose delivery
// waits on the bridge's loop gets 503 when the service's context ends, so
// Attendee tries it again, and the server's stop does not wait on it. The 2
// s tells that stop from a Shutdown that waits out its own 5 s, so the test
// runs in a testing/synctest bubble, on the in-memory network of
// internal/memnet with a client of its own: the stop's time is the bubble's
// clock, which no stop of the host moves.
func TestTheWebhookServerStopsWithTheService(t *testing.T) {
	f := webhookReadFixture(t, "state_change_ended.json")
	bubble(t, func(t *testing.T) {
		logs := &botLogs{}
		log := newLogger(logs, "bridge", slog.LevelDebug)
		r, err := newWebhookReceiver(webhookTestSecret, make(chan webhookEvent), log) // nobody takes a webhook
		if err != nil {
			t.Fatal(err)
		}
		ln := memnet.Listen()
		addr, stop := mainServeOn(t, ln, func(ctx context.Context, ln net.Listener) error { return serveWebhooks(ctx, ln, r, log) })
		client := &http.Client{Transport: &http.Transport{DialContext: peerDial(t, ln)}}
		t.Cleanup(client.CloseIdleConnections)
		answered := make(chan int, 1)
		go func() {
			req, err := http.NewRequest(http.MethodPost, "http://"+addr+webhookPath, strings.NewReader(f.Body))
			if err != nil {
				answered <- -1
				return
			}
			req.Header.Set("X-Webhook-Signature", f.Signature)
			resp, err := client.Do(req)
			if err != nil {
				answered <- 0
				return
			}
			_ = resp.Body.Close()
			answered <- resp.StatusCode
		}()
		clockWaitFor(t, func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return len(r.pending) == 1
		}, "the webhook waiting on its delivery")
		began := momentNow()
		stop()
		if d := momentNow().after(t, began, 2*time.Second); d > 2*time.Second {
			t.Fatalf("the webhook server took %v to stop with a webhook waiting", d)
		}
		if code := clockRecv(t, answered, 5*time.Second, "the waiting webhook's answer after the service stopped"); code != http.StatusServiceUnavailable {
			t.Fatalf("the waiting webhook got %d, want 503", code)
		}
		if strings.Contains(logs.String(), "SERVER-SHUTDOWN-FAILED") {
			t.Fatalf("the stop failed: %s", logs.String())
		}
	})
}

// TestAServerWhoseRequestNeverEndsIsGivenUpAfter5s holds that a request that
// goes on after the service's context ended holds up the server's stop for 5 s,
// no more and no less, and that a marked line names the server that was given
// up.
func TestAServerWhoseRequestNeverEndsIsGivenUpAfter5s(t *testing.T) {
	bubble(t, func(t *testing.T) {
		logs := &botLogs{}
		log := newLogger(logs, "bridge", slog.LevelDebug)
		began, over := make(chan struct{}), make(chan struct{})
		endless := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			close(began)
			<-over
		})
		ln := memnet.Listen()
		_, stop := mainServeOn(t, ln, func(ctx context.Context, ln net.Listener) error { return serveWebhooks(ctx, ln, endless, log) })
		conn, err := peerDial(t, ln)(t.Context(), "", "")
		if err != nil {
			t.Fatal(err)
		}
		end := sync.OnceFunc(func() {
			_ = conn.Close()
			close(over)
		})
		defer end()
		if _, err := io.WriteString(conn, "POST "+webhookPath+" HTTP/1.1\r\nHost: bridge\r\nContent-Length: 0\r\n\r\n"); err != nil {
			t.Fatalf("send the request that never ends: %v", err)
		}
		clockRecv(t, began, clockWaitLimit, "the request that never ends")
		defer time.AfterFunc(clockWaitLimit-time.Second, end).Stop() // the end of a stop with no limit, before mainServeOn's
		stopped := time.Now()
		stop()
		if took := time.Since(stopped); took != 5*time.Second {
			t.Fatalf("the server with a request that never ends took %v to stop, want 5s", took)
		}
		if got := logs.String(); !strings.Contains(got, `"message":"SERVER-SHUTDOWN-FAILED"`) || !strings.Contains(got, `"server":"webhook"`) {
			t.Fatalf("log = %q, want the webhook server's SERVER-SHUTDOWN-FAILED line", got)
		}
	})
}

// C9: each of the bridge's HTTP servers is made by newServer, so net/http's
// own reports are marked lines that name the server and the report's kind
// alone. A handler's panic on the webhook server is one such line and
// nothing on stderr; the health server's report of a handshake holds no
// client address.
func TestEachServerWritesOnlyMarkedLines(t *testing.T) {
	bubble(t, func(t *testing.T) {
		const sentinel = "zebra-sentinel-3301"
		stderr := botLifeStderr(t)
		logs := &botLogs{}
		log := newLogger(logs, "bridge", slog.LevelDebug)
		panics := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(sentinel) })
		ln := memnet.Listen()
		addr, stop := mainServeOn(t, ln, func(ctx context.Context, ln net.Listener) error { return serveWebhooks(ctx, ln, panics, log) })
		client := &http.Client{Transport: &http.Transport{DialContext: peerDial(t, ln)}}
		t.Cleanup(client.CloseIdleConnections)
		if resp, err := client.Post("http://"+addr+webhookPath, "application/json", strings.NewReader("{}")); err == nil {
			_ = resp.Body.Close()
		}
		clockWaitFor(t, func() bool { return logs.String() != "" || stderr.String() != "" }, "the webhook server's report of the panic")
		stop()
		if s := stderr.String(); s != "" {
			t.Fatalf("net/http wrote an unmarked line to stderr: %q", s)
		}
		want := `"message":"SERVER-ERROR server=webhook kind=panic"`
		if got := logs.String(); !strings.Contains(got, want) || strings.Contains(got, sentinel) || strings.Count(got, "\n") != 1 {
			t.Fatalf("log = %s, want one line %s without the panic's text", got, want)
		}

		health := newServer(t.Context(), "health", healthHandler(), log)
		health.ErrorLog.Printf("http: TLS handshake error from 192.0.2.7:4431: EOF")
		lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
		if last := lines[len(lines)-1]; !strings.Contains(last, `"message":"SERVER-ERROR server=health kind=tls_handshake"`) || strings.Contains(last, "192.0.2.7") {
			t.Fatalf("the health server's line = %s, want its marked TLS handshake line with no address", last)
		}
		for _, raw := range lines {
			var line map[string]any
			if err := json.Unmarshal([]byte(raw), &line); err != nil || loglineMark(line, "bridge") != nil {
				t.Fatalf("a server's line is not the bridge's marked line: %s (%v)", raw, loglineMark(line, "bridge"))
			}
		}
	})
}

// Each of the bridge's servers gives a client 10 s for a request's header, and
// one over TLS 10 s for the handshake before it, no more and no less. The rest
// of a request has no limit: a server waits for a body that comes a minute
// after its header.
func TestEachServerGivesAClient10sForAHeader(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	sock := newAudioSocket([]byte(audiosocketKey), nil, time.Now)
	upstream := &url.URL{Scheme: "http", Host: "attendee.invalid"}
	for _, tc := range []struct {
		name  string
		tls   bool
		serve func(ctx context.Context, ln net.Listener, cert *tls.Certificate) error
	}{
		{"health", false, func(ctx context.Context, ln net.Listener, _ *tls.Certificate) error {
			return serveHealth(ctx, ln, log)
		}},
		{"webhook", false, func(ctx context.Context, ln net.Listener, _ *tls.Certificate) error {
			return serveWebhooks(ctx, ln, http.NotFoundHandler(), log)
		}},
		{"audio socket", true, func(ctx context.Context, ln net.Listener, cert *tls.Certificate) error {
			return serveAudioSocket(ctx, ln, cert, sock, log)
		}},
		{"sign-in front", true, func(ctx context.Context, ln net.Listener, cert *tls.Certificate) error {
			return serveSigninFront(ctx, ln, cert, upstream, log)
		}},
	} {
		for _, step := range []string{"handshake", "header", "body"} {
			if step == "handshake" && !tc.tls {
				continue
			}
			runInBubble(t, tc.name+", no end of the "+step, func(t *testing.T) {
				cert, pool := audiosocketCert(t)
				ln := memnet.Listen()
				_, stop := mainServeOn(t, ln, func(ctx context.Context, ln net.Listener) error { return tc.serve(ctx, ln, cert) })
				defer stop()
				conn, err := peerDial(t, ln)(t.Context(), "", "")
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = conn.Close() }()
				client := conn
				if step != "handshake" && tc.tls {
					client = tls.Client(conn, &tls.Config{RootCAs: pool, ServerName: "localhost", MinVersion: tls.VersionTLS12})
				}
				if step == "body" {
					if _, err := io.WriteString(client, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 1\r\n\r\n"); err != nil {
						t.Fatalf("send a header: %v", err)
					}
					began := time.Now()
					time.AfterFunc(time.Minute, func() { _, _ = io.WriteString(client, "x") })
					resp, err := http.ReadResponse(bufio.NewReader(client), nil)
					if err != nil {
						t.Fatalf("the server ended a request %v after its header, with its body to come: %v", time.Since(began), err)
					}
					_ = resp.Body.Close()
					if took := time.Since(began); took != time.Minute {
						t.Fatalf("the server answered %v after a request's header; want it to wait for the body, which came after 1m0s", took)
					}
					return
				}
				if step == "header" {
					if _, err := io.WriteString(client, "GET / HTTP/1.1\r\n"); err != nil {
						t.Fatalf("send the first line of a header: %v", err)
					}
				}
				clockLimit(t, 10*time.Second, func(ctx context.Context) error {
					defer context.AfterFunc(ctx, func() { _ = conn.Close() })() // the end of a server with no limit
					_, err := client.Read(make([]byte, 1))
					return err
				})
			})
		}
	}
}

func TestHealthzAnswers200(t *testing.T) {
	bubble(t, func(t *testing.T) {
		server := memHTTP(t, healthHandler().ServeHTTP)
		resp, err := http.Get(server + "/healthz")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("/healthz: %d", resp.StatusCode)
		}
		resp, err = http.Get(server + "/other")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("/other: %d, want 404", resp.StatusCode)
		}
	})
}

func TestServeBridgeRefusesABadAudioCertificate(t *testing.T) {
	s, err := settingsFromEnv(mainGetenv(mainTestEnv()))
	if err != nil {
		t.Fatal(err)
	}
	s.TLSKeyFile = t.TempDir() + "/missing.pem"
	err = serveBridge(t.Context(), &s, newLogger(io.Discard, "bridge", slog.LevelDebug))
	if err == nil || !strings.Contains(err.Error(), "audio socket certificate") {
		t.Fatalf("serveBridge with a bad certificate = %v, want an error naming the audio socket certificate", err)
	}
}
