package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/brokertoken"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/dispatch"
)

// newDispatchClient is the unit's Dispatch client. It names the program and
// its commit, by which Dispatch's request log tells who still calls an
// address that ends.
func newDispatchClient(cfg *config.Config, logger *slog.Logger) (*dispatch.Client, error) {
	client, err := dispatch.NewClient(cfg.Voice.DispatchURL, cfg.DispatchToken, newDispatchHTTP(logger))
	if err != nil {
		return nil, err
	}
	client.UserAgent = "ghost-wispr/" + Commit
	return client, nil
}

// newDispatchHTTP is the voice's HTTP client for Dispatch: the dispatch
// package's 15 s bound, with each call timed (timedCalls).
func newDispatchHTTP(logger *slog.Logger) *http.Client {
	return &http.Client{Timeout: 15 * time.Second, Transport: timedCalls{msg: "dispatch call", route: dispatchRoute, next: http.DefaultTransport, logger: logger}}
}

// newEnvoyHTTP is the Envoy listener's HTTP client: the envoy package's 10 s
// bound and its hub transport, presenting credential's broker token when
// there is one (envoyHubTransport) and then following no redirect, with the
// voice's registry reads and sends timed (timedCalls).
func newEnvoyHTTP(logger *slog.Logger, credential *brokertoken.Source) *http.Client {
	client := &http.Client{Timeout: 10 * time.Second, Transport: timedCalls{msg: "envoy call", route: envoyRoute, next: envoyHubTransport(credential), logger: logger}}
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
	route  func(*http.Request) string
	next   http.RoundTripper
	logger *slog.Logger
}

func (t timedCalls) RoundTrip(request *http.Request) (*http.Response, error) {
	start := time.Now()
	response, err := t.next.RoundTrip(request)
	route := t.route(request)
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
// the context reports its deadline; else "error" (Dispatch or Envoy refused
// the connection, or it broke). A cancel the context already holds wins over
// a deadline that passed after it. It never holds the error's text, which
// names the URL, and so a search's words.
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
func envoyRoute(request *http.Request) string {
	switch path := request.URL.Path; {
	case strings.HasPrefix(path, "/v1/registry/"):
		return "registry"
	case path == "/v1/messages/send":
		return "send"
	}
	return ""
}

// dispatchRoute names a read of Dispatch by its route, as dispatch.APIError
// does: projects, search, search_keywords, issue, events, role_holders,
// document, else other, as each write is.
func dispatchRoute(request *http.Request) string {
	parts := strings.Split(strings.Trim(request.URL.Path, "/"), "/")
	if request.Method != http.MethodGet || len(parts) < 3 || parts[0] != "api" || parts[1] != "v2" {
		return "other"
	}
	switch {
	case len(parts) == 3 && parts[2] == "projects":
		return "projects"
	case len(parts) == 3 && parts[2] == "search-results":
		if request.URL.Query().Get("keywords_only") == "true" {
			return "search_keywords"
		}
		return "search"
	case parts[2] == "artifacts", len(parts) == 5 && parts[4] == "artifacts":
		return "document"
	case parts[2] != "issues":
		return "other"
	case len(parts) == 4:
		return "issue"
	case len(parts) == 5 && parts[4] == "events":
		return "events"
	case len(parts) == 5 && parts[4] == "runs":
		return "role_holders"
	}
	return "other"
}
