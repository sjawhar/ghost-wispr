package main

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// TestTheEnvoyClientUsesTheHubTransport fails if the Concierge's Envoy client,
// whose session registers every 60 s, keeps a pooled connection past the
// hub's idle limit, as Go's default transport does (dispatch://INFRA-6965).
func TestTheEnvoyClientUsesTheHubTransport(t *testing.T) {
	calls, ok := newEnvoyHTTP(slog.Default()).Transport.(timedCalls)
	if !ok {
		t.Fatal("the Envoy client's calls are not timed")
	}
	if tr, ok := calls.next.(*http.Transport); !ok || tr.IdleConnTimeout != envoy.HubIdleConnTimeout {
		t.Fatalf("the Envoy client's transport is %T, want envoy.NewHubTransport's", calls.next)
	}
}

// TestDispatchCallsAreTimedByRouteOnly fails if a Dispatch call of the
// Concierge's client is not logged with its route and time, or the log holds
// the issue key or the search's words, which are the room's. It also fails
// if a call's User-Agent is not ghost-wispr/<commit>, by which Dispatch's
// request log tells the unit's calls apart.
func TestDispatchCallsAreTimedByRouteOnly(t *testing.T) {
	var mu sync.Mutex
	var agents []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		agents = append(agents, r.UserAgent())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/search"):
			_, _ = w.Write([]byte(`{"results":[]}`))
		default:
			_, _ = w.Write([]byte(`{"issue":{"key":"ABC-12","title":"t","status":"in_progress"}}`))
		}
	}))
	t.Cleanup(server.Close)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	client, err := dispatch.NewClient(server.URL, strings.Repeat("k", 8), dispatchUserAgent(), newDispatchHTTP(logger))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Search(context.Background(), "purple elephant budget", 5); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Issue(context.Background(), "ABC-12"); err != nil {
		t.Fatal(err)
	}
	got := logs.String()
	for _, want := range []string{`msg="dispatch call" route=search status=200`, `msg="dispatch call" route=issue status=200`} {
		if !strings.Contains(got, want) {
			t.Errorf("the log lacks %q:\n%s", want, got)
		}
	}
	for _, room := range []string{"purple", "elephant", "ABC-12", "abc-12"} {
		if strings.Contains(got, room) {
			t.Errorf("the log holds %q, the room's words:\n%s", room, got)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(agents) != 2 {
		t.Errorf("control: %d calls reached the fake Dispatch, want 2", len(agents))
	}
	want := "ghost-wispr/" + Commit
	for _, agent := range agents {
		if agent != want {
			t.Errorf("a Dispatch call's User-Agent = %q, want %q", agent, want)
		}
	}
}

// TestACallWithNoAnswerSaysWhyItEnded fails if a Dispatch call that returned
// no answer is logged without why it ended: the Concierge cancelled it (it took
// the keyword result, or its exchange ended), its own bound passed (the
// search's 5 s), or the call itself failed. On 2026-11-30 every full search
// the office Pi made was logged "status=0 failed=true", which read as Dispatch
// out of reach, though the Concierge had cancelled or bounded each one while
// Dispatch's full search took 12 to 15 s that day (dispatch://INFRA-6601,
// dispatch://INFRA-6916).
func TestACallWithNoAnswerSaysWhyItEnded(t *testing.T) {
	release := make(chan struct{})
	held := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(held.Close)
	t.Cleanup(func() { close(release) })
	// Port 1 refuses: a closed test server's port can go to the next test
	// server this process opens, which then answers.
	const closedURL = "http://127.0.0.1:1"

	for _, tc := range []struct {
		name, url, want string
		call            func() (context.Context, context.CancelFunc)
	}{
		{"the caller cancelled it", held.URL, "why=cancelled", func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(100*time.Millisecond, cancel)
			return ctx, cancel
		}},
		{"the caller's bound passed", held.URL, "why=bound", func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 100*time.Millisecond)
		}},
		// Cancelled before its deadline, and called after it passed: the
		// cancel is why (Sol's third review of #216).
		{"the caller cancelled it before its bound", held.URL, "why=cancelled", func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			cancel()
			time.Sleep(45 * time.Millisecond)
			return ctx, cancel
		}},
		{"control: Dispatch could not be reached", closedURL, "why=error", func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 5*time.Second)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			client, err := dispatch.NewClient(tc.url, strings.Repeat("k", 8), dispatchUserAgent(), newDispatchHTTP(slog.New(slog.NewTextHandler(&logs, nil))))
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := tc.call()
			defer cancel()
			if _, err := client.Search(ctx, "purple elephant budget", 5); err == nil {
				t.Fatal("control: the search answered")
			}
			got := logs.String()
			if !strings.Contains(got, `msg="dispatch call" route=search status=0`) || !strings.Contains(got, "failed=true "+tc.want) {
				t.Errorf("the log lacks failed=true %s:\n%s", tc.want, got)
			}
			if strings.Contains(got, "purple") {
				t.Errorf("the log holds the room's words:\n%s", got)
			}
		})
	}
	var logs bytes.Buffer
	client, err := dispatch.NewClient(closedURL, strings.Repeat("k", 8), dispatchUserAgent(), newDispatchHTTP(slog.New(slog.NewTextHandler(&logs, nil))))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = client.Issue(context.Background(), "ABC-12")
	if strings.Contains(logs.String(), "ABC-12") {
		t.Errorf("the log of a failed call holds the issue key, the room's words:\n%s", logs.String())
	}
}

// TestAClientTimeoutIsLoggedAsItsBound fails if a call that the Dispatch
// client's own Timeout ends is logged as anything but why=bound: Go's client
// also ends such a call through Request.Cancel, which can return before the
// request's context reports its deadline. Sol's review of #216 saw 17 of 400
// such calls logged why=error. It makes 300 calls with a 4 ms Timeout.
func TestAClientTimeoutIsLoggedAsItsBound(t *testing.T) {
	held := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(held.Close)
	var logs bytes.Buffer
	httpClient := newDispatchHTTP(slog.New(slog.NewTextHandler(&logs, nil)))
	httpClient.Timeout = 4 * time.Millisecond
	client, err := dispatch.NewClient(held.URL, strings.Repeat("k", 8), dispatchUserAgent(), httpClient)
	if err != nil {
		t.Fatal(err)
	}
	for range 300 {
		if _, err := client.Search(context.Background(), "purple elephant budget", 5); err == nil {
			t.Fatal("control: the search answered")
		}
	}
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	bound := 0
	for _, line := range lines {
		if strings.Contains(line, "failed=true why=bound") {
			bound++
		}
	}
	if bound == 0 || bound != len(lines) {
		t.Fatalf("%d of %d calls the client's Timeout ended logged why=bound:\n%s", bound, len(lines), strings.Join(lines[:min(len(lines), 5)], "\n"))
	}
}

// TestDispatchRoutes fails if a path is named by anything but its route.
func TestDispatchRoutes(t *testing.T) {
	for path, want := range map[string]string{
		"/api/v1/projects":                       "projects",
		"/api/v1/search":                         "search",
		"/api/v1/search/results":                 "search_keywords",
		"/api/v1/issues/ABC-12":                  "issue",
		"/api/v1/issues/ABC-12/events":           "events",
		"/api/v1/issues/ABC-12/role-holders":     "role_holders",
		"/api/v1/issues/ABC-12/artifacts/s/text": "document",
		"/api/v1/issues/ABC-12/claims":           "other",
		"/health":                                "other",
	} {
		if got := dispatchRoute(path); got != want {
			t.Errorf("dispatchRoute(%q) = %q, want %q", path, got, want)
		}
	}
}

// TestEnvoyRoutes fails if an Envoy call the Concierge waits on is not named,
// or the unit's own registration is logged every 90 s.
func TestEnvoyRoutes(t *testing.T) {
	for path, want := range map[string]string{
		"/v1/registry/agent-7":    "registry",
		"/v1/messages/send":       "send",
		"/v1/interests/subscribe": "",
		"/v1/sessions/unit-1":     "",
	} {
		if got := envoyRoute(path); got != want {
			t.Errorf("envoyRoute(%q) = %q, want %q", path, got, want)
		}
	}
}
