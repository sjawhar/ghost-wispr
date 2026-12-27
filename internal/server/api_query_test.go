package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// undecodableQueries are two of the shapes Go's URL decoder refuses: a
// percent escape that is no byte, and the semicolon it dropped as a
// separator, which it now refuses anywhere in a query. It refuses more than
// 10,000 parameters as well, which no test here sends. r.URL.Query() answers
// the pairs it could read and says nothing about the rest, so each of these
// takes a filter out of a request without refusing it.
var undecodableQueries = []string{"?x=%ZZ", "?a=1;b=2"}

// TestEveryAPIRouteRefusesAQueryItCannotDecode fails if any /api/ route is
// reached by a request whose query string the URL decoder refuses. A pair
// that drops out widens the read: a bound the caller sent becomes no bound,
// and the answer covers more than the caller asked for. The walk takes every
// route the server registers, so a route added later is covered without
// being named here. Control: the same route and method, with a query that
// decodes, reaches its handler, so a route the walk cannot reach fails the
// control instead of passing.
func TestEveryAPIRouteRefusesAQueryItCannotDecode(t *testing.T) {
	h, routes := everyRouteHandler(t, nil)
	var api []string
	for _, pattern := range routes.patterns() {
		if _, target := patternRequest(pattern); strings.HasPrefix(target, "/api/") {
			api = append(api, pattern)
		}
	}
	if len(api) < 40 {
		t.Fatalf("UNKNOWN: the server registered %d /api/ routes, want every one (more than 40): %q", len(api), api)
	}
	for _, pattern := range api {
		method, target := patternRequest(pattern)
		reached := routes.count(pattern)
		if rec := serveRequest(h, thePi().request(method, target+"?x=1", nil)); routes.count(pattern) != reached+1 {
			t.Fatalf("control: %s %s?x=1 answered %d and reached %q %d times, want once", method, target, rec.Code, pattern, routes.count(pattern)-reached)
		}
		for _, query := range undecodableQueries {
			reached := routes.count(pattern)
			rec := serveRequest(h, thePi().request(method, target+query, nil))
			if rec.Code != http.StatusBadRequest {
				t.Errorf("%s %s%s answered %d %s, want 400", method, target, query, rec.Code, rec.Body.String())
			}
			if n := routes.count(pattern) - reached; n != 0 {
				t.Errorf("%s %s%s reached %q %d times, want never", method, target, query, pattern, n)
			}
			// A caller must be able to tell what to change in its request.
			if !strings.Contains(rec.Body.String(), "query") {
				t.Errorf("%s %s%s answered %s, want a refusal naming the query", method, target, query, rec.Body.String())
			}
		}
	}
}

// TestARouteOutsideTheAPIAnswersAnUndecodableQueryAsBefore fails if the
// shared check reaches past the API: the web app's pages, the health checks
// and the two WebSocket routes answer a query the URL decoder refuses
// exactly as they answer one it reads. None of them reads a filter out of
// its query, so a pair that drops out widens no read there, and a page
// refused for a stray parameter is a worse answer than the one it gave
// before this check. Each route is compared with itself, so a route the
// authorization refuses is compared with its own refusal.
func TestARouteOutsideTheAPIAnswersAnUndecodableQueryAsBefore(t *testing.T) {
	h, routes := everyRouteHandler(t, nil)
	var outside []string
	for _, pattern := range routes.patterns() {
		if _, target := patternRequest(pattern); !strings.HasPrefix(target, "/api/") {
			outside = append(outside, pattern)
		}
	}
	if len(outside) < 5 {
		t.Fatalf("UNKNOWN: the server registered %d routes outside /api/, want the pages, the health checks and the two sockets: %q", len(outside), outside)
	}
	for _, pattern := range outside {
		method, target := patternRequest(pattern)
		before := routes.count(pattern)
		decodable := serveRequest(h, thePi().request(method, target+"?x=1", nil))
		reachedDecodable := routes.count(pattern) - before
		for _, query := range undecodableQueries {
			before := routes.count(pattern)
			rec := serveRequest(h, thePi().request(method, target+query, nil))
			if reached := routes.count(pattern) - before; rec.Code != decodable.Code || reached != reachedDecodable {
				t.Errorf("%s %s%s answered %d and reached %q %d times; ?x=1 answered %d and reached it %d times",
					method, target, query, rec.Code, pattern, reached, decodable.Code, reachedDecodable)
			}
		}
	}
}

// TestAnUndecodableBoundDoesNotWidenALiveRead fails if a live transcript read
// whose since bound the URL decoder refuses answers the whole session, as it
// did before the shared check: the bound dropped out of r.URL.Query() and the
// route read on with none. The control is the same read with a bound that
// decodes, which leaves the earlier line out.
func TestAnUndecodableBoundDoesNotWidenALiveRead(t *testing.T) {
	store := rangeTestStore(t)
	base := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
	if err := store.CreateSession("live", base); err != nil {
		t.Fatal(err)
	}
	for _, seg := range []transcribe.Segment{
		{Speaker: 0, Text: "the early words", StartTime: 0, EndTime: 1, Timestamp: base},
		{Speaker: 0, Text: "the later words", StartTime: 60, EndTime: 61, Timestamp: base.Add(time.Minute)},
	} {
		if err := store.AppendSegment("live", seg); err != nil {
			t.Fatal(err)
		}
	}
	handler, err := piHandler(testStaticFS(t), NewHub(), store, &ControlHooks{
		ActiveSession: func() (string, time.Time) { return "live", base },
	}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	read := func(query string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/sessions/current/transcript"+query, nil))
		return rec
	}

	since := strconv.FormatInt(base.Add(30*time.Second).UnixMilli(), 10)
	rec := read("?since=" + since)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "the early words") || !strings.Contains(rec.Body.String(), "the later words") {
		t.Fatalf("control: ?since=%s = %d %s, want the later line alone", since, rec.Code, rec.Body.String())
	}

	rec = read("?since=%ZZ")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("?since=%%ZZ = %d, want 400", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "the early words") {
		t.Errorf("?since=%%ZZ answered the words the bound leaves out: %s", rec.Body.String())
	}
}

// TestTheAuthorizationRefusesBeforeTheQueryCheck fails if a caller the table
// refuses is answered 400 for its query instead of 401: the check sits inside
// the authorization, so a caller it does not admit learns nothing about the
// route it asked for. The control is the unit itself, which the table admits
// and which gets the 400.
func TestTheAuthorizationRefusesBeforeTheQueryCheck(t *testing.T) {
	h, _ := everyRouteHandler(t, NewAuthorizer(testTable(true), testAudience, newKeyServer(t).validator(t), discardLogger(), time.Now))
	const target = "/api/sessions?date=%ZZ"
	if rec := serveRequest(h, thePi().request(http.MethodGet, target, nil)); rec.Code != http.StatusBadRequest {
		t.Fatalf("control: the unit's own GET %s answered %d, want 400", target, rec.Code)
	}
	if rec := serveRequest(h, viaServe(tailnetAddr).request(http.MethodGet, target, nil)); rec.Code != http.StatusUnauthorized {
		t.Errorf("nobody's GET %s answered %d, want 401", target, rec.Code)
	}
}

// TestARefusedQueryIsNoWorkTheStopWaitsFor fails if a query the check refuses
// is served through ControlHooks.AdmitRequest, the gate the app's stop waits
// on. A refusal is no work, and a unit that is stopping must still answer the
// caller the 400 that says what to fix, not the 503 that says to come back.
// The control is the same route with a query that decodes, which does reach
// the gate and is refused 503.
func TestARefusedQueryIsNoWorkTheStopWaitsFor(t *testing.T) {
	admitted := 0
	hooks := &ControlHooks{AdmitRequest: func(context.Context, func(context.Context)) error {
		admitted++
		return errors.New("the app is stopping")
	}}
	h, err := piHandler(testStaticFS(t), NewHub(), &apiStoreStub{}, hooks, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	serve := func(target string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		return rec
	}
	if rec := serve("/api/sessions?date=2026-12-27"); rec.Code != http.StatusServiceUnavailable || admitted != 1 {
		t.Fatalf("control: a query that decodes answered %d after %d admissions, want 503 after one", rec.Code, admitted)
	}
	if rec := serve("/api/sessions?date=%ZZ"); rec.Code != http.StatusBadRequest || admitted != 1 {
		t.Errorf("a query the decoder refuses answered %d after %d admissions, want 400 and no further admission", rec.Code, admitted)
	}
}
