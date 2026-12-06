package server

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/logging"
)

// The read-only listener (config read_only_addr) is a second listener of the
// recorder, on the loopback, that Tailscale Serve publishes at TLS port 8443
// for private pods. It serves recording reads alone: its route list is its
// only rule. It runs no origin guard, no Basic auth and no Authorizer, so
// auth.enforce, a caller's identity, a missing credential or a forged
// identity header change nothing of what it answers, and it never hands a
// request to the main listener.

// readOnlyListenerHeader names the listener on each answer of the read-only
// handler, served or refused, so a caller (the Pi's update first) can tell
// this listener from the main one at the same address.
const readOnlyListenerHeader = "X-Ghost-Wispr-Listener"

// readOnlyRefusal is the boundary's one refusal text, whatever its status:
// the update's write probe recognises the boundary by it.
const readOnlyRefusal = "the read-only endpoint serves recording reads only"

// readOnlyPatterns are the routes of registerAPIRoutes the read-only listener
// serves: version and health, recording search, session lists and details,
// transcript and segment reads, context, audio, dates and recording events.
// Semantic search is registered with no embedding client, so it answers its
// no-provider 501: it would send the caller's query to an outside model
// provider. Every other route, GET /api/batches/* (it writes completed batch
// results), /api/logs, /api/status, the settings, speech and the agents'
// routes included, is never registered.
var readOnlyPatterns = []string{
	"GET /api/version",
	"GET /healthz/live",
	"GET /healthz/ready",
	"GET /api/search",
	"GET /api/search/semantic",
	"GET /api/sessions",
	"GET /api/sessions/aggregate",
	"GET /api/sessions/current/transcript",
	"GET /api/sessions/{id}",
	"GET /api/sessions/{id}/segments",
	"GET /api/sessions/{id}/context",
	"GET /api/sessions/{id}/audio",
	"GET /api/dates",
	"GET /api/events",
}

// readOnlyRoutes registers on routes only the routes of readOnlyPatterns, and
// drops every other route registered through it.
type readOnlyRoutes struct{ routes routeMux }

func (r readOnlyRoutes) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	if slices.Contains(readOnlyPatterns, pattern) {
		r.routes.HandleFunc(pattern, handler)
	}
}

func (r readOnlyRoutes) Handle(pattern string, handler http.Handler) {
	if slices.Contains(readOnlyPatterns, pattern) {
		r.routes.Handle(pattern, handler)
	}
}

// ReadOnlyHandler is the read-only listener's handler: the recording reads of
// registerAPIRoutes, over the same store, hooks and config store as the main
// handler's, on a ServeMux of its own. Outside the mux, in this order: a
// panic recovery; the boundary (readOnlyBoundary), which refuses every
// request no served route answers; then the main handler's noStoreAPI and
// admitRequests, so the stop waits for a read as for any request. No step
// logs a request's path, query, headers or body: the journal, which every
// member who logs in to the Pi reads, gets fixed lines alone.
func ReadOnlyHandler(store SessionStore, controls *ControlHooks, healthChecker HealthChecker, logger *slog.Logger, cfgStore *config.Store) http.Handler {
	if controls == nil {
		controls = &ControlHooks{}
	}
	mux, routes, healthChecker := newHandlerRoutes(controls, healthChecker)
	registerAPIRoutes(readOnlyRoutes{routes: routes}, store, controls, healthChecker, cfgStore, nil)
	served := noStoreAPI(admitRequests(controls, mux))
	return readOnlyAnswers(logging.WithModule(logger, "server"), readOnlyBoundary(mux, served))
}

// readOnlyAnswers puts the listener's header on every answer, and recovers a
// panic of the handler under it: it answers 500 with a fixed body, or cuts
// an answer already under way, and logs one fixed line. net/http's own
// recovery would log the panic's value, which can hold what the request
// carried.
func readOnlyAnswers(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(readOnlyListenerHeader, "read-only")
		answer := &startedAnswer{ResponseWriter: w}
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			if v == http.ErrAbortHandler {
				panic(v)
			}
			logger.Error("read-only listener: a request handler panicked", "operation", "serve_read_only")
			if answer.started {
				// net/http closes the connection and logs nothing.
				panic(http.ErrAbortHandler)
			}
			writeJSONError(w, http.StatusInternalServerError, "the read-only endpoint failed to answer")
		}()
		next.ServeHTTP(answer, r)
	})
}

// startedAnswer records whether an answer has started, so a panic after it
// cuts the answer rather than writing a second one into it.
type startedAnswer struct {
	http.ResponseWriter
	started bool
}

func (a *startedAnswer) WriteHeader(status int) {
	a.started = true
	a.ResponseWriter.WriteHeader(status)
}

func (a *startedAnswer) Write(p []byte) (int, error) {
	a.started = true
	return a.ResponseWriter.Write(p)
}

// ReadFrom keeps net/http's own copy of a file (an audio read's
// http.ServeContent), which sends it with no copy through this process.
func (a *startedAnswer) ReadFrom(src io.Reader) (int64, error) {
	a.started = true
	if from, ok := a.ResponseWriter.(io.ReaderFrom); ok {
		return from.ReadFrom(src)
	}
	return io.Copy(a.ResponseWriter, src)
}

// Unwrap gives http.ResponseController the connection's writer.
func (a *startedAnswer) Unwrap() http.ResponseWriter { return a.ResponseWriter }

// readOnlyBoundary refuses, with readOnlyRefusal and in this order: a request
// from the call pools' subnet (403), which reaches /call alone on the main
// listener; any method but GET and HEAD (405, Allow: GET, HEAD); a protocol
// upgrade (400); and a path no route of mux serves (404). mux decides the
// last, so no ServeMux text (its 404, 405 or redirect) reaches a caller, and
// a path not in its clean form is refused rather than redirected. Every other
// request goes to next.
func readOnlyBoundary(mux *http.ServeMux, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case fromCallPools(r):
			writeJSONError(w, http.StatusForbidden, readOnlyRefusal)
		case r.Method != http.MethodGet && r.Method != http.MethodHead:
			w.Header().Set("Allow", "GET, HEAD")
			writeJSONError(w, http.StatusMethodNotAllowed, readOnlyRefusal)
		case asksUpgrade(r):
			writeJSONError(w, http.StatusBadRequest, readOnlyRefusal)
		case !servesPath(mux, r):
			writeJSONError(w, http.StatusNotFound, readOnlyRefusal)
		default:
			next.ServeHTTP(w, r)
		}
	})
}

// fromCallPools reports whether r comes from the call pools' subnet: its
// source (sourceOf), or any address of its X-Forwarded-For. With no
// Authorizer on this listener, the boundary keeps that subnet's one fence:
// it reaches /call alone.
func fromCallPools(r *http.Request) bool {
	if callSubnet.Contains(sourceOf(r).addr) {
		return true
	}
	for _, value := range r.Header.Values("X-Forwarded-For") {
		for _, part := range strings.Split(value, ",") {
			if addr, err := netip.ParseAddr(strings.TrimSpace(part)); err == nil && callSubnet.Contains(addr.Unmap()) {
				return true
			}
		}
	}
	return false
}

// asksUpgrade reports whether r asks for a protocol upgrade: an Upgrade
// header, or a Connection header with the upgrade token.
func asksUpgrade(r *http.Request) bool {
	if len(r.Header.Values("Upgrade")) > 0 {
		return true
	}
	for _, value := range r.Header.Values("Connection") {
		for _, token := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

// servesPath reports whether a route of mux serves r's path as it is: one
// that ServeMux would first clean, and answer with a redirect, is not served.
func servesPath(mux *http.ServeMux, r *http.Request) bool {
	escaped := r.URL.EscapedPath()
	if path.Clean(escaped) != escaped {
		return false
	}
	_, pattern := mux.Handler(r)
	return pattern != ""
}

// readOnlyEndpointFile is the nightly update's record of its last read of
// the read-only endpoint through Serve (deploy/pi/update.sh), which it writes
// in the deploy directory, beside the config file.
const readOnlyEndpointFile = "read-only-endpoint.json"

// readOnlyEndpointLimit bounds the record's read: it is a few hundred bytes.
const readOnlyEndpointLimit = 64 << 10

// readOnlyEndpointStates describe the last endpoint check: passed (live),
// an unrelated 8443 handler (occupied), unreadable Serve, ownership record or device identity
// (serve-unreadable), a rejected backend with no owned mapping left
// (backend-down), or failed publication, TLS verification, cleanup or record replacement (failed).
// Cleanup failure is never live. The updater reports whether removal was
// confirmed and preserves unrelated handlers. Only a healthy backend within
// provision.sh's live window permits a skip with no TLS read (provisioning).
var readOnlyEndpointStates = []string{"live", "occupied", "serve-unreadable", "backend-down", "failed", "provisioning"}

// readOnlyEndpointUnreadable is the state GET /api/status serves, alone, for
// a record that cannot be read or is not of the record's shape. It is none
// of readOnlyEndpointStates: the update never writes it.
const readOnlyEndpointUnreadable = "unreadable"

// commitPattern is a full git commit, as update.sh records the release and
// /api/version gives it.
var commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// readOnlyEndpointRecord is the record as GET /api/status serves it: its
// known keys alone, so a key the file holds beside them is never served.
type readOnlyEndpointRecord struct {
	Endpoint        *string `json:"endpoint"`
	Release         string  `json:"release"`
	Commit          *string `json:"commit"`
	CheckedAt       string  `json:"checked_at"`
	State           string  `json:"state"`
	SessionsCounted *int64  `json:"sessions_counted"`
	WriteRefused    *bool   `json:"write_refused"`
}

// readOnlyEndpointStatus is GET /api/status's read_only_endpoint: the record
// in the directory of the config file the store loaded, read at each request,
// and false when there is no record, or no config file. A record that cannot
// be read, or is not of the record's shape, is {"state": "unreadable"}
// (readOnlyEndpointUnreadable).
func readOnlyEndpointStatus(cfgStore *config.Store) (any, bool) {
	if cfgStore == nil || cfgStore.Path() == "" {
		return nil, false
	}
	data, err := readBounded(filepath.Join(filepath.Dir(cfgStore.Path()), readOnlyEndpointFile), readOnlyEndpointLimit)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false
	}
	if err == nil {
		if record, ok := parseReadOnlyEndpointRecord(data); ok {
			return record, true
		}
	}
	return map[string]string{"state": readOnlyEndpointUnreadable}, true
}

// readBounded reads the file at name, and fails for one longer than limit.
func readBounded(name string, limit int64) ([]byte, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("the file is longer than its limit")
	}
	return data, nil
}

// parseReadOnlyEndpointRecord reads data as the record: a JSON object that
// holds each known key, by its exact name, with a value of its type. endpoint
// is an https address or null, release a commit, commit a commit or null,
// checked_at an RFC 3339 time, state one of readOnlyEndpointStates,
// sessions_counted a count or null, and write_refused a boolean or null.
func parseReadOnlyEndpointRecord(data []byte) (readOnlyEndpointRecord, bool) {
	var record readOnlyEndpointRecord
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return record, false
	}
	for key, into := range map[string]any{
		"endpoint":         &record.Endpoint,
		"release":          &record.Release,
		"commit":           &record.Commit,
		"checked_at":       &record.CheckedAt,
		"state":            &record.State,
		"sessions_counted": &record.SessionsCounted,
		"write_refused":    &record.WriteRefused,
	} {
		raw, ok := fields[key]
		if !ok || json.Unmarshal(raw, into) != nil {
			return record, false
		}
	}
	if record.Endpoint != nil {
		endpoint, err := url.Parse(*record.Endpoint)
		if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" {
			return record, false
		}
	}
	if _, err := time.Parse(time.RFC3339, record.CheckedAt); err != nil {
		return record, false
	}
	ok := commitPattern.MatchString(record.Release) &&
		(record.Commit == nil || commitPattern.MatchString(*record.Commit)) &&
		slices.Contains(readOnlyEndpointStates, record.State) &&
		(record.SessionsCounted == nil || *record.SessionsCounted >= 0)
	return record, ok
}
