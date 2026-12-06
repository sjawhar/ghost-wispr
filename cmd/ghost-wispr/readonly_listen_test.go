package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/server"
)

// freeLoopbackAddr is a loopback address no listener holds when it returns.
func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := free.Addr().String()
	_ = free.Close()
	return addr
}

// getWithin GETs url until it answers, for 5 s at most, and returns the
// answer's status, the listener header and the body.
func getWithin(t *testing.T, url string) (int, string, string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		resp, err := http.Get(url)
		if err != nil {
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, resp.Header.Get("X-Ghost-Wispr-Listener"), string(body)
	}
	t.Fatalf("GET %s never answered", url)
	return 0, "", ""
}

// TestAReadOnlyBindFailureKeepsRecording fails if a read-only listener whose
// address another process holds stops the recorder, as the main web server's
// failure does (TestAWebServerThatCannotListenStopsTheRecorder), or leaves
// GET /api/status without one warning that names the address and the listen
// error. The main web server keeps serving, and a stop signal still stops
// the recorder with no error.
func TestAReadOnlyBindFailureKeepsRecording(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = taken.Close() })
	mainAddr := freeLoopbackAddr(t)
	mainServer := &http.Server{Addr: mainAddr, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })}
	sig := make(chan os.Signal, 1)
	t.Cleanup(func() {
		signal.Stop(sig)
		_ = mainServer.Close()
	})
	served := serveHTTP(mainServer, sig, syscall.SIGUSR2)

	warnings := newWarningsRegistry()
	serveReadOnly(newReadOnlyServer(taken.Addr().String(), http.NotFoundHandler(), discardLogger), warnings, discardLogger)
	got := warnings.List()
	if len(got) != 1 || !strings.Contains(got[0], taken.Addr().String()) || !strings.Contains(got[0], "address already in use") {
		t.Errorf("GET /api/status warns %q, want one warning that names %s and the listen error", got, taken.Addr())
	}

	stopped := make(chan error, 1)
	go func() { stopped <- awaitStop(sig, served) }()
	select {
	case err := <-stopped:
		t.Fatalf("a read-only listener that cannot listen stopped the recorder (%v); recording must go on", err)
	case <-time.After(300 * time.Millisecond):
	}
	if status, _, body := getWithin(t, "http://"+mainAddr+"/"); status != http.StatusOK || body != "ok" {
		t.Errorf("the main web server answered %d %q, want 200 ok", status, body)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGUSR2); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Errorf("a stop signal stopped the recorder with %v, want no error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("control: a stop signal did not stop the recorder")
	}
}

// TestTheStopEndsTheReadOnlyListener fails if the stop (stopServingAll, as
// main's shutdown runs it with the main web server and the read-only
// listener) leaves either taking requests, or fails over a read-only listener
// that read_only_addr did not start.
func TestTheStopEndsTheReadOnlyListener(t *testing.T) {
	mainListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mainServer := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })}
	go func() { _ = mainServer.Serve(mainListener) }()
	readOnlyAddr := freeLoopbackAddr(t)
	readOnly := newReadOnlyServer(readOnlyAddr, server.ReadOnlyHandler(nil, &server.ControlHooks{}, nil, discardLogger, nil), discardLogger)
	warnings := newWarningsRegistry()
	serveReadOnly(readOnly, warnings, discardLogger)
	if got := warnings.List(); len(got) != 0 {
		t.Fatalf("control: the read-only listener did not start: %q", got)
	}
	if status, listener, _ := getWithin(t, "http://"+readOnlyAddr+"/api/version"); status != http.StatusOK || listener != "read-only" {
		t.Fatalf("control: the read-only listener answered %d with X-Ghost-Wispr-Listener %q, want 200 read-only", status, listener)
	}
	if status, _, _ := getWithin(t, "http://"+mainListener.Addr().String()+"/"); status != http.StatusOK {
		t.Fatalf("control: the main web server answered %d, want 200", status)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stopServingAll(shutdownCtx, 200*time.Millisecond, mainServer, readOnly)
	for name, url := range map[string]string{"the read-only listener": "http://" + readOnlyAddr + "/api/version", "the main web server": "http://" + mainListener.Addr().String() + "/"} {
		if resp, err := http.Get(url); err == nil {
			_ = resp.Body.Close()
			t.Errorf("%s took a request after the stop", name)
		}
	}

	began := time.Now()
	stopServingAll(shutdownCtx, 200*time.Millisecond, nil)
	if took := time.Since(began); took > time.Second {
		t.Errorf("the stop took %v with no read-only listener", took)
	}
}

// TestTheReadOnlyServerLogsNoRequestText fails if text a caller sent the
// read-only listener reaches the app log, which /api/logs serves, or stdout,
// which the journal keeps: a route's panic with the caller's text (the
// handler's recovery), a panic net/http recovers itself (the server's
// ErrorLog), and request lines net/http refuses. Its control: the fixed line
// of each panic is logged, so both logs were written.
func TestTheReadOnlyServerLogsNoRequestText(t *testing.T) {
	keepDefaultLogger(t)
	stdout := &authLog{}
	appLogger, sink := startAppLogger(appLogConfigStore(t), stdout)
	marker := "caller-text-" + rand.Text()
	warnings := newWarningsRegistry()

	hooks := &server.ControlHooks{ActiveSession: func() (string, time.Time) { panic("the read of " + marker) }}
	routed := newReadOnlyServer(freeLoopbackAddr(t), server.ReadOnlyHandler(nil, hooks, nil, appLogger, nil), appLogger)
	bare := newReadOnlyServer(freeLoopbackAddr(t), http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("the read of " + marker) }), appLogger)
	for _, srv := range []*http.Server{routed, bare} {
		if srv.ReadHeaderTimeout != 10*time.Second {
			t.Errorf("the read-only server waits %v for a request's header, want 10s", srv.ReadHeaderTimeout)
		}
		serveReadOnly(srv, warnings, appLogger)
		t.Cleanup(func() { _ = srv.Close() })
	}
	if got := warnings.List(); len(got) != 0 {
		t.Fatalf("control: a read-only listener did not start: %q", got)
	}

	status, listener, body := getWithin(t, "http://"+routed.Addr+"/api/sessions/current/transcript?q="+marker)
	if status != http.StatusInternalServerError || listener != "read-only" || strings.Contains(body, marker) {
		t.Errorf("a route's panic answered %d, X-Ghost-Wispr-Listener %q, %q; want 500 with the fixed body", status, listener, body)
	}
	req, err := http.NewRequest(http.MethodGet, "http://"+bare.Addr+"/"+marker, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", marker)
	if resp, err := http.DefaultClient.Do(req); err == nil {
		_ = resp.Body.Close()
		t.Errorf("control: the bare handler's panic answered %d, want the connection closed", resp.StatusCode)
	}
	for _, raw := range []string{
		"GET /" + marker + " HTTP/" + marker + "\r\nHost: x\r\n\r\n",
		"GET /api/version HTTP/1.1\r\nHost: x\r\n" + marker + " header: x\r\n\r\n",
	} {
		conn, err := net.Dial("tcp", routed.Addr)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.WriteString(conn, raw); err != nil {
			t.Fatal(err)
		}
		answer, _ := io.ReadAll(conn)
		_ = conn.Close()
		if !strings.HasPrefix(string(answer), "HTTP/1.1 400 ") {
			t.Errorf("control: net/http answered %q, want 400", answer)
		}
	}

	want := []string{"read-only listener: a request handler panicked", "read-only listener: net/http reported an error"}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		logged := stdout.String()
		if strings.Contains(logged, want[0]) && strings.Contains(logged, want[1]) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("control: stdout does not hold both fixed lines %q:\n%s", want, logged)
		}
	}
	if strings.Contains(stdout.String(), marker) {
		t.Errorf("stdout holds the caller's text:\n%s", stdout.String())
	}
	entries, err := json.Marshal(sink.GetLogs("ALL", 0, time.Time{}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(entries), marker) {
		t.Errorf("/api/logs holds the caller's text: %s", entries)
	}
}
