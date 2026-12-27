package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// undecodableQueries are two of the shapes Go's URL decoder refuses: a
// percent escape that is no byte, and a semicolon. r.URL.Query() answers the
// pairs it could read and says nothing about the rest, so each of these takes
// a filter out of a request without refusing it.
var undecodableQueries = []string{"?x=%ZZ", "?a=1;b=2"}

// serveCounting serves r through h, and gives the answer with how many times
// pattern's route was reached by it.
func serveCounting(h http.Handler, routes *routeLog, pattern string, r *http.Request) (*httptest.ResponseRecorder, int) {
	before := routes.count(pattern)
	rec := serveRequest(h, r)
	return rec, routes.count(pattern) - before
}

// apiAndOtherRoutes splits the routes the server registered into those under
// /api/ and the rest, by the path a request for each takes.
func apiAndOtherRoutes(routes *routeLog) (api, other []string) {
	for _, pattern := range routes.patterns() {
		if _, target := patternRequest(pattern); strings.HasPrefix(target, "/api/") {
			api = append(api, pattern)
		} else {
			other = append(other, pattern)
		}
	}
	return api, other
}

// TestEveryAPIRouteRefusesAQueryItCannotDecode fails if any /api/ route is
// reached by a request whose query string the URL decoder refuses. The walk
// takes every route the server registers, so a route added later is covered
// without being named here. Control: the same route and method, with a query
// that decodes, reaches its handler, so a route the walk cannot reach fails
// the control instead of passing.
func TestEveryAPIRouteRefusesAQueryItCannotDecode(t *testing.T) {
	h, routes := everyRouteHandler(t, nil)
	api, _ := apiAndOtherRoutes(routes)
	if len(api) < 40 {
		t.Fatalf("UNKNOWN: the server registered %d /api/ routes, want every one (more than 40): %q", len(api), api)
	}
	for _, pattern := range api {
		method, target := patternRequest(pattern)
		if rec, n := serveCounting(h, routes, pattern, thePi().request(method, target+"?x=1", nil)); n != 1 {
			t.Fatalf("control: %s %s?x=1 answered %d and reached %q %d times, want once", method, target, rec.Code, pattern, n)
		}
		for _, query := range undecodableQueries {
			rec, n := serveCounting(h, routes, pattern, thePi().request(method, target+query, nil))
			if rec.Code != http.StatusBadRequest {
				t.Errorf("%s %s%s answered %d %s, want 400", method, target, query, rec.Code, rec.Body.String())
			}
			if n != 0 {
				t.Errorf("%s %s%s reached %q %d times, want never", method, target, query, pattern, n)
			}
			// A caller must be able to tell what to change in its request.
			if !strings.Contains(rec.Body.String(), "query") {
				t.Errorf("%s %s%s answered %s, want a refusal naming the query", method, target, query, rec.Body.String())
			}
		}
	}
}

// TestABoundTheUnitCannotReadNeverWidensARead fails if a read that names a
// bound is answered from every session because the URL decoder refused part of
// its query. Each case hides the refused part from a check that looks at less
// than the whole query, or at the path as it was sent. Controls: with no
// bound the read gives all three sessions, and with a bound that decodes it
// gives none.
func TestABoundTheUnitCannotReadNeverWidensARead(t *testing.T) {
	store := rangeTestStore(t)
	for i := range 3 {
		id, at := "s"+strconv.Itoa(i), time.Date(2026, 12, 1+i, 10, 0, 0, 0, time.UTC)
		if err := store.CreateSession(id, at); err != nil {
			t.Fatal(err)
		}
		if err := store.EndSession(id, at.Add(time.Minute), id+".mp3", ""); err != nil {
			t.Fatal(err)
		}
	}
	h, err := piHandler(testStaticFS(t), NewHub(), store, &ControlHooks{}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	// read gives the answer's status and its count of sessions, -1 for none.
	read := func(t *testing.T, target string) (status, sessions int) {
		t.Helper()
		rec := serveRequest(h, httptest.NewRequest(http.MethodGet, target, nil))
		answer := struct {
			SessionCount int `json:"session_count"`
		}{SessionCount: -1}
		if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
			t.Fatalf("decode the answer %q: %v", rec.Body.String(), err)
		}
		return rec.Code, answer.SessionCount
	}
	const route, bound = "/api/sessions/aggregate", "date_from=2099-01-01T00:00:00Z"
	if status, sessions := read(t, route+"?group_by=date"); status != http.StatusOK || sessions != 3 {
		t.Fatalf("control: with no bound the read = %d with %d sessions, want 200 with 3", status, sessions)
	}
	if status, sessions := read(t, route+"?group_by=date&"+bound); status != http.StatusOK || sessions != 0 {
		t.Fatalf("control: with a bound that decodes the read = %d with %d sessions, want 200 with none", status, sessions)
	}

	for _, tc := range []struct{ name, path, query string }{
		{"a refused pair before one that decodes", route, "date_from=%ZZ&group_by=date"},
		{"a refused pair after one that decodes", route, "group_by=date&date_from=%ZZ"},
		{"a refused key", route, "%ZZ" + bound},
		{"a refused semicolon beside a pair that decodes", route, bound + ";x=1&group_by=date"},
		{"more parameters than the decoder takes", route, bound + strings.Repeat("&x=1", 10_000)},
		{"an escaped path", "/%61pi/sessions/aggregate", "date_from=%ZZ"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := url.ParseQuery(tc.query); err == nil {
				t.Fatal("UNKNOWN: this Go decodes the case's query, so the case tests nothing")
			}
			if status, sessions := read(t, tc.path+"?"+tc.query); status != http.StatusBadRequest || sessions != -1 {
				t.Errorf("the read = %d with %d sessions, want 400 with no count", status, sessions)
			}
		})
	}
}

// TestAWellFormedQueryReachesItsRouteWhole fails if the check refuses, or
// changes, a query that decodes: spaces sent both ways, a letter outside ASCII
// sent escaped and as it is, and an escaped &, %, ; and +.
func TestAWellFormedQueryReachesItsRouteWhole(t *testing.T) {
	var searched []string
	store := &apiStoreStub{searchFunc: func(query string, _ storage.SearchOptions) ([]storage.SearchResult, error) {
		searched = append(searched, query)
		return nil, nil
	}}
	h, err := piHandler(testStaticFS(t), NewHub(), store, &ControlHooks{}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	const target, want = "/api/search?q=the+early%20caf%C3%A9+%26+100%25%3B+a%2Bb+é", "the early café & 100%; a+b é"
	rec := serveRequest(h, httptest.NewRequest(http.MethodGet, target, nil))
	if rec.Code != http.StatusOK || len(searched) != 1 || searched[0] != want {
		t.Errorf("GET %s = %d and searched for %q, want 200 and one search for %q", target, rec.Code, searched, want)
	}
}

// TestTheQueryCheckLeavesTheBodyToItsRoute fails if the check reads the body
// with the query, as r.ParseForm does for a body typed as a form: curl -d
// sends JSON with that type, and the route would find an empty body and
// answer 200 with nothing changed.
func TestTheQueryCheckLeavesTheBodyToItsRoute(t *testing.T) {
	store := &apiStoreStub{sessions: map[string]storage.Session{"s1": {ID: "s1", Title: "before"}}}
	h, err := piHandler(testStaticFS(t), NewHub(), store, &ControlHooks{}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPatch, "/api/sessions/s1?x=1", strings.NewReader(`{"title":"after"}`))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if rec := serveRequest(h, r); rec.Code != http.StatusOK || store.sessions["s1"].Title != "after" {
		t.Errorf("the PATCH = %d %s and left the title %q, want 200 and \"after\"", rec.Code, rec.Body.String(), store.sessions["s1"].Title)
	}
}

// TestARouteOutsideTheAPIAnswersAnUndecodableQueryAsBefore fails if the
// shared check reaches past the API: the web app's pages, the health checks
// and the two WebSocket routes serve a query the URL decoder refuses. None of
// them reads a filter out of its query, so a pair that drops out widens no
// read there. Control: the same request with a query that decodes, from a
// caller the route's row admits, reaches the route.
func TestARouteOutsideTheAPIAnswersAnUndecodableQueryAsBefore(t *testing.T) {
	keys := newKeyServer(t)
	h, routes := everyRouteHandler(t, NewAuthorizer(testTable(true), testAudience, keys.validator(t), discardLogger(), time.Now))
	bridge := viaServe(callAddr).withToken(keys.rs256(t, idClaims(callAccount)))
	_, outside := apiAndOtherRoutes(routes)
	if len(outside) < 5 {
		t.Fatalf("UNKNOWN: the server registered %d routes outside /api/, want the pages, the health checks and the two sockets: %q", len(outside), outside)
	}
	for _, pattern := range outside {
		method, target := patternRequest(pattern)
		admitted := thePi()
		if target == callRoute {
			admitted = bridge
		}
		decodable, n := serveCounting(h, routes, pattern, admitted.request(method, target+"?x=1", nil))
		if n != 1 {
			t.Fatalf("control: %s %s?x=1 answered %d and reached %q %d times, want once", method, target, decodable.Code, pattern, n)
		}
		for _, query := range undecodableQueries {
			rec, reached := serveCounting(h, routes, pattern, admitted.request(method, target+query, nil))
			if rec.Code != decodable.Code || reached != 1 {
				t.Errorf("%s %s%s answered %d and reached %q %d times, want %d and once", method, target, query, rec.Code, pattern, reached, decodable.Code)
			}
		}
	}
}

// TestAnUndecodableBoundDoesNotWidenALiveRead fails if a live transcript read
// whose since bound the URL decoder refuses answers the whole session: the
// bound drops out of r.URL.Query(), and the route reads on with none. The
// control is the same read with a bound that decodes, which leaves the
// earlier line out.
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
	h, err := piHandler(testStaticFS(t), NewHub(), store, &ControlHooks{
		ActiveSession: func() (string, time.Time) { return "live", base },
	}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	read := func(query string) *httptest.ResponseRecorder {
		return serveRequest(h, httptest.NewRequest(http.MethodGet, "/api/sessions/current/transcript"+query, nil))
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

// TestTheAuthorizationRefusesBeforeTheQueryCheck fails if a request the unit
// does not admit is answered 400 for its query instead of its own refusal:
// 401 for a caller the table refuses, and 403 for a POST from another site's
// page. The check sits inside both, so neither learns anything about the
// route it asked for. The control is the unit's own request, which is
// admitted and gets the 400.
func TestTheAuthorizationRefusesBeforeTheQueryCheck(t *testing.T) {
	h, routes := everyRouteHandler(t, NewAuthorizer(testTable(true), testAudience, newKeyServer(t).validator(t), discardLogger(), time.Now))
	const target = "/api/pause?x=%ZZ"
	if rec := serveRequest(h, thePi().request(http.MethodPost, target, nil)); rec.Code != http.StatusBadRequest {
		t.Fatalf("control: the unit's own POST %s answered %d, want 400", target, rec.Code)
	}
	if rec := serveRequest(h, viaServe(tailnetAddr).request(http.MethodPost, target, nil)); rec.Code != http.StatusUnauthorized {
		t.Errorf("nobody's POST %s answered %d, want 401", target, rec.Code)
	}
	crossSite := thePi().request(http.MethodPost, target, nil)
	crossSite.Header.Set("Origin", "https://pages.example.org")
	if rec := serveRequest(h, crossSite); rec.Code != http.StatusForbidden {
		t.Errorf("another site's POST %s answered %d, want 403", target, rec.Code)
	}
	if n := routes.total(); n != 0 {
		t.Errorf("the three requests reached %d routes, want none", n)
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
	if rec := serveRequest(h, httptest.NewRequest(http.MethodGet, "/api/sessions?date=2026-12-27", nil)); rec.Code != http.StatusServiceUnavailable || admitted != 1 {
		t.Fatalf("control: a query that decodes answered %d after %d admissions, want 503 after one", rec.Code, admitted)
	}
	if rec := serveRequest(h, httptest.NewRequest(http.MethodGet, "/api/sessions?date=%ZZ", nil)); rec.Code != http.StatusBadRequest || admitted != 1 {
		t.Errorf("a query the decoder refuses answered %d after %d admissions, want 400 and no further admission", rec.Code, admitted)
	}
}
