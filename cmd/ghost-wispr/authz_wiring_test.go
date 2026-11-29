package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/server"
)

// fromThePi is the handler h, as its builder returned it with err, serving
// each request as a process on the Pi sends it: from the loopback, with no
// X-Forwarded-For. httptest.NewRequest sends from 192.0.2.1, outside the
// tailnet, which a unit with no authorization table refuses; the tests built
// on it test their routes, not the authorization.
func fromThePi(h http.Handler, err error) (http.Handler, error) {
	if err != nil {
		return nil, err
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(r.Context())
		r.RemoteAddr = "127.0.0.1:41000"
		h.ServeHTTP(w, r)
	}), nil
}

// piHandler is server.Handler, serving each request as the Pi's own
// (fromThePi).
func piHandler(staticFS fs.FS, hub *server.Hub, store server.SessionStore, controls *server.ControlHooks, authToken string, healthChecker server.HealthChecker, cfgStore ...*config.Store) (http.Handler, error) {
	return fromThePi(server.Handler(staticFS, hub, store, controls, authToken, healthChecker, cfgStore...))
}

// authLog is the log the wired authorizer's count goroutine writes and the
// test reads.
type authLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *authLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *authLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// TestTheAuthorizerMainWiresCountsTheHandlersRequests fails if the
// authorizer main wires (wireAuthorization) is not the one the handler
// built with its hooks uses: the handler would then build its own, and the
// hourly AUTH-COUNT, which the observe report reads, would count nothing.
func TestTheAuthorizerMainWiresCountsTheHandlersRequests(t *testing.T) {
	out := &authLog{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hooks := &server.ControlHooks{}
	wireAuthorization(ctx, hooks, config.Auth{}, "", server.GoogleTokenValidator(), slog.New(slog.NewJSONHandler(out, nil)), 20*time.Millisecond)
	h, err := server.Handler(fstest.MapFS{"index.html": {Data: []byte("ok")}}, server.NewHub(), nil, hooks, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "/api/version", nil)
	r.RemoteAddr = "127.0.0.1:41000" // a process on the Pi itself
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/version from the Pi answered %d, want 200", rec.Code)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
			var record struct {
				Msg string `json:"msg"`
			}
			if json.Unmarshal([]byte(line), &record) == nil && strings.HasPrefix(record.Msg, "AUTH-COUNT served=pi:1,") {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("in 5 s, the wired authorizer's AUTH-COUNT lines never counted the Pi's request:\n%s", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestTheWiredCountsEndWithTheirLastLine fails if the channel wireAuthorization
// gives does not close once the app's context has ended and the counts' last
// AUTH-COUNT line, of the requests since the hour's line, is written: main
// waits on it before it exits, so a restart loses no count.
func TestTheWiredCountsEndWithTheirLastLine(t *testing.T) {
	out := &authLog{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hooks := &server.ControlHooks{}
	done := wireAuthorization(ctx, hooks, config.Auth{}, "", server.GoogleTokenValidator(), slog.New(slog.NewJSONHandler(out, nil)), time.Hour)
	h, err := server.Handler(fstest.MapFS{"index.html": {Data: []byte("ok")}}, server.NewHub(), nil, hooks, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "/api/version", nil)
	r.RemoteAddr = "127.0.0.1:41000"
	h.ServeHTTP(httptest.NewRecorder(), r)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the wired counts did not end within 5 s of the app's stop")
	}
	if !strings.Contains(out.String(), `"msg":"AUTH-COUNT served=pi:1,`) {
		t.Fatalf("at the app's stop the wired counts wrote no AUTH-COUNT with the Pi's request:\n%s", out.String())
	}
}
