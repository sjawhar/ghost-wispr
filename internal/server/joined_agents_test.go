package server

import (
	"encoding/json"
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
	return &ControlHooks{JoinedAgents: func(sessionID string) []JoinedAgent { return by[sessionID] }}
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
// carries both.
func TestJoinedAgentsListAnOpenJoinAndOneThatEnded(t *testing.T) {
	joinedLater, left := joinedAt.Add(time.Minute), joinedAt.Add(9*time.Minute)
	hooks := joinedHooks(map[string][]JoinedAgent{joinedPage: {
		{Agent: "session-listening", Title: "The agent that stayed", JoinedAt: joinedAt},
		{Agent: "session-gone", Title: "The agent that left", JoinedAt: joinedLater, LeftAt: &left, LeaveReason: storage.LeaveMessage},
	}})
	got := joinedRows(t, serveJoinedAgents(t, joinedStore(), hooks, joinedPage))
	want := []map[string]any{
		{"agent": "session-listening", "title": "The agent that stayed", "joined_at": "2026-12-19T14:02:00Z", "left_at": nil, "leave_reason": ""},
		{"agent": "session-gone", "title": "The agent that left", "joined_at": "2026-12-19T14:03:00Z", "left_at": "2026-12-19T14:11:00Z", "leave_reason": "leave message"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the page lists %v, want %v", got, want)
	}
}

// TestJoinedAgentsListEachMergedSessionsAgents fails if a page leaves out the
// agents of a session merged into it, lists an agent of a session that is not
// on the page, or lists them in any order but the one they joined in: a
// merged source keeps its own joins, which no other page holds, and a reader
// of a merged meeting reads one meeting.
func TestJoinedAgentsListEachMergedSessionsAgents(t *testing.T) {
	hooks := joinedHooks(map[string][]JoinedAgent{
		joinedPage:      {{Agent: "session-of-the-page", Title: "On the page", JoinedAt: joinedAt.Add(time.Minute)}},
		joinedSource:    {{Agent: "session-of-the-source", Title: "On the merged source", JoinedAt: joinedAt}},
		joinedElsewhere: {{Agent: "session-of-another", Title: "On another page", JoinedAt: joinedAt}},
	})
	var listed []string
	for _, row := range joinedRows(t, serveJoinedAgents(t, joinedStore(), hooks, joinedPage)) {
		listed = append(listed, row["agent"].(string))
	}
	if want := []string{"session-of-the-source", "session-of-the-page"}; !slices.Equal(listed, want) {
		t.Fatalf("the page lists %v, want %v: the agents of its sessions, in the order they joined", listed, want)
	}
}

// TestJoinedAgentsListNobodyAsAnEmptyList fails if a session nobody joined,
// or a unit whose hook is unset, answers anything but an empty list: the page
// and the Pi step both read the answer as a list.
func TestJoinedAgentsListNobodyAsAnEmptyList(t *testing.T) {
	for name, hooks := range map[string]*ControlHooks{
		"no joined-agents hook": {},
		"a session nobody joined": joinedHooks(map[string][]JoinedAgent{
			joinedElsewhere: {{Agent: "session-of-another", Title: "On another page", JoinedAt: joinedAt}},
		}),
	} {
		t.Run(name, func(t *testing.T) {
			rr := serveJoinedAgents(t, joinedStore(), hooks, joinedPage)
			if rr.Code != http.StatusOK || strings.TrimSpace(rr.Body.String()) != "[]" {
				t.Fatalf("the page answered %d %s, want 200 []", rr.Code, rr.Body)
			}
		})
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
