package server

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// The sessions the joined-agents tests read: joinedPage is the session whose
// page they ask for, joinedSource is merged into it, and joinedElsewhere is
// on no page of theirs.
const (
	joinedPage      = "20261219140000"
	joinedSource    = "20261219133000"
	joinedElsewhere = "20261218090000"
)

var joinedAt = time.Date(2026, 12, 19, 14, 2, 0, 0, time.UTC)

// joinedStore is a unit holding the three sessions, with joinedSource merged
// into joinedPage.
func joinedStore() *apiStoreStub {
	return &apiStoreStub{
		sessions: map[string]storage.Session{
			joinedPage:      {ID: joinedPage, Status: storage.SessionEnded},
			joinedSource:    {ID: joinedSource, Status: storage.SessionMerged},
			joinedElsewhere: {ID: joinedElsewhere, Status: storage.SessionEnded},
		},
		sourceSessionIDs: map[string][]string{joinedPage: {joinedSource}},
	}
}

// joinedHooks lists, for each recorder session, the agents by names for it.
func joinedHooks(by map[string][]JoinedAgent) *ControlHooks {
	return &ControlHooks{JoinedAgents: func(_ context.Context, sessionID string) ([]JoinedAgent, error) { return by[sessionID], nil }}
}

// serveJoinedAgents serves GET /api/sessions/{sessionID}/joined-agents with
// the handler the unit runs.
func serveJoinedAgents(t *testing.T, store SessionStore, hooks *ControlHooks, sessionID string) *httptest.ResponseRecorder {
	t.Helper()
	h, err := piHandler(testStaticFS(t), NewHub(), store, hooks, "", nil)
	if err != nil {
		t.Fatalf("Handler failed: %v", err)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/sessions/"+sessionID+"/joined-agents", nil))
	return rr
}

// joinedRows is the answer's list of agents, and fails unless it is one.
func joinedRows(t *testing.T, rr *httptest.ResponseRecorder) []map[string]any {
	t.Helper()
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d, body %s", rr.Code, rr.Body)
	}
	var rows []map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &rows); err != nil {
		t.Fatalf("decode %s: %v", rr.Body, err)
	}
	return rows
}

// TestJoinedAgentsListAnOpenJoinAndOneThatEnded fails if a page leaves out,
// misnames or misvalues any key of an agent that listens, or of one that
// left: an open join has no leave time and no reason, and an agent that left
// carries both. Two of the three rows are one agent's, which left and joined
// again, so a page that keeps one row for each Envoy session loses a join R2
// asks for.
func TestJoinedAgentsListAnOpenJoinAndOneThatEnded(t *testing.T) {
	left, joinedBetween, joinedAgain := joinedAt.Add(3*time.Minute), joinedAt.Add(2*time.Minute), joinedAt.Add(4*time.Minute)
	hooks := joinedHooks(map[string][]JoinedAgent{joinedPage: {
		{Agent: "envoy-one", Title: "The agent that came back", JoinedAt: joinedAt, LeftAt: &left, LeaveReason: storage.LeaveMessage},
		{Agent: "envoy-two", Title: "The agent that stayed", JoinedAt: joinedBetween},
		{Agent: "envoy-one", Title: "The agent that came back", JoinedAt: joinedAgain},
	}})
	got := joinedRows(t, serveJoinedAgents(t, joinedStore(), hooks, joinedPage))
	want := []map[string]any{
		{"agent": "envoy-one", "title": "The agent that came back", "joined_at": "2026-12-19T14:02:00Z", "left_at": "2026-12-19T14:05:00Z", "leave_reason": "leave message"},
		{"agent": "envoy-two", "title": "The agent that stayed", "joined_at": "2026-12-19T14:04:00Z", "left_at": nil, "leave_reason": ""},
		{"agent": "envoy-one", "title": "The agent that came back", "joined_at": "2026-12-19T14:06:00Z", "left_at": nil, "leave_reason": ""},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the page lists %v, want %v", got, want)
	}
}

// TestJoinedAgentsListEachMergedSessionsAgents fails if a page leaves out the
// agents of a session merged into it, lists an agent of a session that is not
// on the page, or lists them in any order but the one they joined in: a
// merged source keeps its own joins, which no other page holds, and a reader
// of a merged meeting reads one meeting. Two joins of one instant come in the
// order the page's sessions give them, its own session first.
func TestJoinedAgentsListEachMergedSessionsAgents(t *testing.T) {
	joinedLater := joinedAt.Add(time.Minute)
	hooks := joinedHooks(map[string][]JoinedAgent{
		joinedPage: {{Agent: "session-of-the-page", Title: "On the page", JoinedAt: joinedLater}},
		joinedSource: {
			{Agent: "session-of-the-source", Title: "On the merged source", JoinedAt: joinedAt},
			{Agent: "session-of-the-source-again", Title: "On the merged source too", JoinedAt: joinedLater},
		},
		joinedElsewhere: {{Agent: "session-of-another", Title: "On another page", JoinedAt: joinedAt}},
	})
	var listed []string
	for _, row := range joinedRows(t, serveJoinedAgents(t, joinedStore(), hooks, joinedPage)) {
		listed = append(listed, row["agent"].(string))
	}
	want := []string{"session-of-the-source", "session-of-the-page", "session-of-the-source-again"}
	if !slices.Equal(listed, want) {
		t.Fatalf("the page lists %v, want %v: the agents of its sessions, in the order they joined", listed, want)
	}
}

// TestJoinedAgentsListNobodyAsAnEmptyList fails if a session nobody joined
// answers anything but an empty list: the page and the Pi step both read the
// answer as a list.
func TestJoinedAgentsListNobodyAsAnEmptyList(t *testing.T) {
	hooks := joinedHooks(map[string][]JoinedAgent{
		joinedElsewhere: {{Agent: "session-of-another", Title: "On another page", JoinedAt: joinedAt}},
	})
	rr := serveJoinedAgents(t, joinedStore(), hooks, joinedPage)
	if rr.Code != http.StatusOK || strings.TrimSpace(rr.Body.String()) != "[]" {
		t.Fatalf("the page answered %d %s, want 200 []", rr.Code, rr.Body)
	}
}

// TestJoinedAgentsRefuseAnIdThatNamesNoSession fails if an id that is not a
// session's form is served, or if a session the unit does not have answers
// anything but 404 naming the session read: the Pi step reads that 404 as
// this unit having no such recorder session.
func TestJoinedAgentsRefuseAnIdThatNamesNoSession(t *testing.T) {
	if rr := serveJoinedAgents(t, joinedStore(), &ControlHooks{}, "not.a.session.id"); rr.Code != http.StatusForbidden {
		t.Errorf("an id that is not a session's answered %d, want 403", rr.Code)
	}
	rr := serveJoinedAgents(t, joinedStore(), &ControlHooks{}, "20261225120000")
	if rr.Code != http.StatusNotFound {
		t.Fatalf("a session the unit does not have answered %d %s, want 404", rr.Code, rr.Body)
	}
	var answer map[string]string
	if err := json.Unmarshal(rr.Body.Bytes(), &answer); err != nil || !strings.HasPrefix(answer["error"], "get session: ") {
		t.Errorf("the 404 says %s, want an error that names the session read", rr.Body)
	}
}

// TestJoinedAgentsGiveADiscardedSessionNoPage fails if a discarded recorder
// session's agents are served, or if its read asks the roster at all: a
// discarded session has no page (R2), so the leave of its agents shows only
// in their last pointer, and a read of the roster would ask Envoy about its
// agents for a page nobody can open. The control is an ended session of the
// same store, whose agents are served.
func TestJoinedAgentsGiveADiscardedSessionNoPage(t *testing.T) {
	const discarded = "20261219150000"
	store := joinedStore()
	store.sessions[discarded] = storage.Session{ID: discarded, Status: storage.SessionDiscarded}
	var read []string
	hooks := &ControlHooks{JoinedAgents: func(_ context.Context, sessionID string) ([]JoinedAgent, error) {
		read = append(read, sessionID)
		return []JoinedAgent{{Agent: "envoy-one", Title: "The agent that listened", JoinedAt: joinedAt}}, nil
	}}
	if rows := joinedRows(t, serveJoinedAgents(t, store, hooks, joinedElsewhere)); len(rows) != 1 {
		t.Fatalf("control: the ended session lists %v, want the hook's one agent", rows)
	}
	read = nil
	rr := serveJoinedAgents(t, store, hooks, discarded)
	if rr.Code != http.StatusNotFound || !strings.Contains(rr.Body.String(), "discarded") {
		t.Errorf("the discarded session answered %d %s, want 404 saying it was discarded", rr.Code, rr.Body)
	}
	if len(read) != 0 {
		t.Errorf("the read of the discarded session asked the roster for %v, want nothing", read)
	}
}

// TestJoinedAgentsSayAReadTheUnitCouldNotMake fails if a list the unit could
// not read is served as a page with no agent: a reader would then take a
// meeting whose agents the unit cannot read for one nobody listened to. A
// unit with no roster hook is such a read: the unit always sets the hook. A
// server built with no hooks at all (HandlerWithLogger takes nil) answers the
// same, and does not panic.
func TestJoinedAgentsSayAReadTheUnitCouldNotMake(t *testing.T) {
	for name, pair := range map[string]struct {
		hooks *ControlHooks
		says  string
	}{
		"a store the unit could not read": {&ControlHooks{JoinedAgents: func(context.Context, string) ([]JoinedAgent, error) {
			return nil, errors.New("the joined agents of a meeting: database is locked")
		}}, "database is locked"},
		"a unit with no roster hook": {&ControlHooks{}, "keeps no roster"},
		"a server with no hooks":     {nil, "keeps no roster"},
	} {
		t.Run(name, func(t *testing.T) {
			rr := serveJoinedAgents(t, joinedStore(), pair.hooks, joinedPage)
			if rr.Code != http.StatusInternalServerError || !strings.Contains(rr.Body.String(), pair.says) {
				t.Fatalf("the page answered %d %s, want 500 saying %q", rr.Code, rr.Body, pair.says)
			}
		})
	}
}

// joinedRequestKey marks the context of the one request
// TestJoinedAgentsReadUnderTheRequestsContext sends.
type joinedRequestKey struct{}

// TestJoinedAgentsReadUnderTheRequestsContext fails if the route reads a
// page's agents under any context but the request's own (r.Context()): the
// read asks Envoy about each agent still listening, for up to 15 s, and a
// reader who closed the page must not keep those reads running. Each session
// of a merged page is read under it.
func TestJoinedAgentsReadUnderTheRequestsContext(t *testing.T) {
	var read []string
	hooks := &ControlHooks{JoinedAgents: func(ctx context.Context, sessionID string) ([]JoinedAgent, error) {
		if ctx.Value(joinedRequestKey{}) != "this request" {
			return nil, errors.New("read under a context that is not the request's")
		}
		read = append(read, sessionID)
		return nil, nil
	}}
	h, err := piHandler(testStaticFS(t), NewHub(), joinedStore(), hooks, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/sessions/"+joinedPage+"/joined-agents", nil)
	req = req.WithContext(context.WithValue(req.Context(), joinedRequestKey{}, "this request"))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("the page answered %d %s, want 200", rr.Code, rr.Body)
	}
	if want := []string{joinedPage, joinedSource}; !slices.Equal(read, want) {
		t.Fatalf("the route read %v under the request's context, want %v", read, want)
	}
}

// TestJoinedAgentsNeedTheAuthToken fails if a page's agents are served
// without the unit's auth token, or are not served with it.
func TestJoinedAgentsNeedTheAuthToken(t *testing.T) {
	hooks := joinedHooks(map[string][]JoinedAgent{joinedPage: {
		{Agent: "session-listening", Title: "The agent that stayed", JoinedAt: joinedAt},
	}})
	h, err := piHandler(testStaticFS(t), NewHub(), joinedStore(), hooks, "secret123", nil)
	if err != nil {
		t.Fatal(err)
	}
	get := func(password string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/sessions/"+joinedPage+"/joined-agents", nil)
		if password != "" {
			req.SetBasicAuth("ghost-wispr", password)
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}
	for _, password := range []string{"", "wrong"} {
		if rr := get(password); rr.Code != http.StatusUnauthorized || strings.Contains(rr.Body.String(), "The agent that stayed") {
			t.Fatalf("password %q: status %d body %s, want 401 and no agent", password, rr.Code, rr.Body)
		}
	}
	if rr := get("secret123"); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "The agent that stayed") {
		t.Fatalf("with the token: status %d body %s, want 200 and the agent", rr.Code, rr.Body)
	}
}

// TestOpenAPISpecAndTheServedJoinedAgentAgree fails if the spec's agent and
// the served one hold different keys: either side gaining or losing one
// leaves the page's readers a description that does not match the answer.
func TestOpenAPISpecAndTheServedJoinedAgentAgree(t *testing.T) {
	left := joinedAt.Add(time.Minute)
	hooks := joinedHooks(map[string][]JoinedAgent{joinedPage: {
		{Agent: "session-gone", Title: "The agent that left", JoinedAt: joinedAt, LeftAt: &left, LeaveReason: storage.LeaveMeetingEnded},
	}})
	rows := joinedRows(t, serveJoinedAgents(t, joinedStore(), hooks, joinedPage))
	if len(rows) != 1 {
		t.Fatalf("the page lists %d agents, want one to compare with the spec", len(rows))
	}
	served := slices.Sorted(maps.Keys(rows[0]))

	raw, err := OpenAPISpecJSON()
	if err != nil {
		t.Fatal(err)
	}
	var spec map[string]any
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	agent := dig(t, spec, "paths", "/api/sessions/{id}/joined-agents", "get",
		"responses", "200", "content", "application/json", "schema", "items")
	var required []string
	for _, name := range dig(t, agent, "required").([]any) {
		required = append(required, name.(string))
	}
	slices.Sort(required)
	if !slices.Equal(required, served) {
		t.Errorf("the spec requires %v, and the served agent holds %v", required, served)
	}
	described := slices.Sorted(maps.Keys(dig(t, agent, "properties").(map[string]any)))
	if !slices.Equal(described, served) {
		t.Errorf("the spec describes %v, and the served agent holds %v", described, served)
	}
}
