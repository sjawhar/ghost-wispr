package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/brokertoken"
)

// newDispatchHTTP is the voice's HTTP client for Dispatch: the dispatch
// package's 15 s bound, with each call timed (timedCalls).
func newDispatchHTTP(logger *slog.Logger) *http.Client {
	return &http.Client{Timeout: 15 * time.Second, Transport: timedCalls{msg: "dispatch call", route: dispatchRoute, next: http.DefaultTransport, logger: logger}}
}

// envoyCallBound is the Envoy HTTP client's own bound on one call. It is a
// backstop for a caller that gives its call no deadline, and never the bound
// that decides for a caller that gives one: it is longer than the longest
// deadline any caller of this client sets, which is the 30 s one agent's
// whole pointer round has (internal/voice, agentRoundWait).
//
// It was 10 s, shorter than that round, and so decided every call in the
// round's place: a registry read of 1 s and a store of 14 s, 15 s of the
// round's 30 s, was cut at 10 s and Envoy stored the pointer nowhere
// (joined_client_bound_test.go). It stays a bound, and does not become no
// bound at all, because the callers below set none of their own.
//
// These callers set a deadline, which is shorter than this bound and decides
// for them: the roster's registry read (registryReadWait, 15 s) and its
// sends (what the agent's round has left of its 30 s), the session's first
// registration (envoy.openTimeout, 15 s), each registration the heartbeat
// and a NATS reconnect make (15 s), and the deregistration behind a close
// that passed its own deadline (5 s).
//
// For these this bound is the only one: the voice's ask_agent and tell_agent
// and the notice that answers a message no meeting heard, whose calls carry
// a cancel and no deadline (internal/voice, supervisor.go startCallLocked),
// and the agents function's session list and role lookup.
const envoyCallBound = 35 * time.Second

// newEnvoyHTTP is the Envoy listener's HTTP client: envoyCallBound and the
// envoy package's hub transport, presenting credential's broker token when
// there is one (envoyHubTransport) and then following no redirect, with the
// voice's registry reads and sends timed (timedCalls).
func newEnvoyHTTP(logger *slog.Logger, credential *brokertoken.Source) *http.Client {
	client := &http.Client{Timeout: envoyCallBound, Transport: timedCalls{msg: "envoy call", route: envoyRoute, next: envoyHubTransport(credential), logger: logger}}
	if credential != nil {
		client.CheckRedirect = noRedirect
	}
	return client
}

// timedCalls logs each call's route, status and time to the answer's
// headers, for the fast answer's 8 s bound (R6), and, for a call that got no
// answer, why it ended (callEnd). It names the route only: a path holds an
// issue key heard in the room or a session id, and a search's query holds the
// room's words. A route named "" is not logged.
type timedCalls struct {
	msg    string
	route  func(path string) string
	next   http.RoundTripper
	logger *slog.Logger
}

func (t timedCalls) RoundTrip(request *http.Request) (*http.Response, error) {
	start := time.Now()
	response, err := t.next.RoundTrip(request)
	route := t.route(request.URL.Path)
	if route == "" {
		return response, err
	}
	status := 0
	if response != nil {
		status = response.StatusCode
	}
	attrs := []any{"route", route, "status", status, "ms", time.Since(start).Milliseconds(), "failed", err != nil}
	if err != nil {
		attrs = append(attrs, "why", callEnd(request.Context(), time.Now()))
	}
	t.logger.Info(t.msg, attrs...)
	return response, err
}

// callEnd names why a call whose request context is ctx got no answer at
// now: "cancelled" when its caller cancelled it (the voice's call was
// withdrawn, or its exchange ended); "bound" when its deadline passed, its
// caller's or the client's timeout, whose own cancel can end the call before
// the context reports its deadline (Sol's review of #216); else "error"
// (Dispatch or Envoy refused the connection, or it broke). A cancel the
// context already holds wins over a deadline that passed after it (Sol's
// third review). It never holds the error's text, which names the URL, and
// so a search's words.
func callEnd(ctx context.Context, now time.Time) string {
	switch err := ctx.Err(); {
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "bound"
	}
	if deadline, ok := ctx.Deadline(); ok && !now.Before(deadline) {
		return "bound"
	}
	return "error"
}

// envoyRoute names the listener's routes the voice waits on: a session's
// liveness (registry) and a message (send). The unit's own registration and
// close are not logged.
func envoyRoute(path string) string {
	switch {
	case strings.HasPrefix(path, "/v1/registry/"):
		return "registry"
	case path == "/v1/messages/send":
		return "send"
	}
	return ""
}

// dispatchRoute names a Dispatch API path by its route, as dispatch.APIError
// does: projects, search, search_keywords, issue, events, role_holders,
// document, else other.
func dispatchRoute(path string) string {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) < 3 || parts[0] != "api" || parts[1] != "v1" {
		return "other"
	}
	switch {
	case len(parts) == 3 && parts[2] == "projects":
		return "projects"
	case len(parts) == 3 && parts[2] == "search":
		return "search"
	case len(parts) == 4 && parts[2] == "search" && parts[3] == "results":
		return "search_keywords" // the keyword search (keywords_only)
	case parts[2] != "issues":
		return "other"
	case len(parts) == 4:
		return "issue"
	case len(parts) == 5 && parts[4] == "events":
		return "events"
	case len(parts) == 5 && parts[4] == "role-holders":
		return "role_holders"
	case len(parts) == 7 && parts[4] == "artifacts" && parts[6] == "text":
		return "document"
	}
	return "other"
}
