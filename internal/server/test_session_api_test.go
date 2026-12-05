package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// testSessionStore is a real SQLite store holding an ended session for each
// of ids, in order, two minutes apart and each a minute long, so that a 300 s
// auto-merge gap groups any two neighbours: a test session (CreateTestSession)
// for each id test marks, an ordinary session for every other.
func testSessionStore(t *testing.T, ids []string, test map[string]bool) *storage.SQLiteStore {
	t.Helper()
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "test-sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	started := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	for i, id := range ids {
		at := started.Add(time.Duration(i) * 2 * time.Minute)
		create := store.CreateSession
		if test[id] {
			create = store.CreateTestSession
		}
		if err := create(id, at); err != nil {
			t.Fatal(err)
		}
		if err := store.EndSession(id, at.Add(time.Minute), "/audio/"+id+".mp3", ""); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

func serveJSON(t *testing.T, h http.Handler, method, target string, into any) {
	t.Helper()
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(method, target, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("%s %s = %d %s, want 200", method, target, rr.Code, rr.Body.String())
	}
	if err := json.Unmarshal(rr.Body.Bytes(), into); err != nil {
		t.Fatalf("%s %s: %v in %s", method, target, err, rr.Body.String())
	}
}

// TestSessionReadsSayWhichSessionsAreTestSessions fails unless GET
// /api/sessions and GET /api/sessions/{id} give every session a test_session
// boolean, true for a test session and false for the ordinary one beside it:
// an acceptance step deletes only the sessions this field marks, so a read
// that leaves it out, or says false for a test session, would make the step
// leave its own recording or, worse, take a meeting for its own. It breaks if
// storage.Session loses its test_session field or tag, or if the list's or
// the single read's query or scan stops reading the column.
func TestSessionReadsSayWhichSessionsAreTestSessions(t *testing.T) {
	const ordinary, test = "20261204090000", "20261204090200"
	store := testSessionStore(t, []string{ordinary, test}, map[string]bool{test: true})
	h, err := piHandler(testStaticFS(t), NewHub(), store, &ControlHooks{}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{ordinary: false, test: true}

	var listed []map[string]any
	serveJSON(t, h, http.MethodGet, "/api/sessions?date=2026-12-04&include_discarded=true", &listed)
	if len(listed) != len(want) {
		t.Fatalf("GET /api/sessions listed %d sessions, want %d", len(listed), len(want))
	}
	for _, sess := range listed {
		id, _ := sess["id"].(string)
		flag, ok := sess["test_session"].(bool)
		if !ok || flag != want[id] {
			t.Errorf("GET /api/sessions: session %s has test_session %v, want %t", id, sess["test_session"], want[id])
		}
	}

	for id, flag := range want {
		var detail struct {
			Session map[string]any `json:"session"`
		}
		serveJSON(t, h, http.MethodGet, "/api/sessions/"+id, &detail)
		if got, ok := detail.Session["test_session"].(bool); !ok || got != flag {
			t.Errorf("GET /api/sessions/%s: test_session %v, want %t", id, detail.Session["test_session"], flag)
		}
	}
}

// TestAutoMergeStepsAroundATestSession fails unless auto-merge treats a test
// session as the end of a group: two ordinary neighbours merge, and the test
// session beside them is left as it was, ended, unmerged and still a test
// session. The storage refuses any merge that takes a test session, so a
// group that holds one merges nothing (200, groups_found 1, no merged
// sessions). The control is the same two ordinary sessions with no test
// session after them, which merge alike. It breaks if the handler's grouping
// stops ending a group at a test session.
func TestAutoMergeStepsAroundATestSession(t *testing.T) {
	const first, second, test = "20261204090000", "20261204090200", "20261204090400"
	for _, c := range []struct {
		name string
		ids  []string
	}{
		{"control: two ordinary sessions", []string{first, second}},
		{"two ordinary sessions and a test session after them", []string{first, second, test}},
	} {
		store := testSessionStore(t, c.ids, map[string]bool{test: true})
		h, err := piHandler(testStaticFS(t), NewHub(), store, &ControlHooks{}, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		var result struct {
			MergedSessions []string `json:"merged_sessions"`
		}
		serveJSON(t, h, http.MethodPost, "/api/sessions/auto-merge?gap=300&date=2026-12-04", &result)
		if want := []string{first + "-merged"}; !slices.Equal(result.MergedSessions, want) {
			t.Errorf("%s: auto-merge merged %q, want %q", c.name, result.MergedSessions, want)
		}
		for _, id := range []string{first, second} {
			sess, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			if sess.Status != storage.SessionMerged || sess.MergedInto != first+"-merged" {
				t.Errorf("%s: ordinary session %s = status %q, merged into %q; want merged into %s", c.name, id, sess.Status, sess.MergedInto, first+"-merged")
			}
		}
		if !slices.Contains(c.ids, test) {
			continue
		}
		sess, err := store.GetSession(test)
		if err != nil {
			t.Fatal(err)
		}
		if sess.Status != storage.SessionEnded || sess.MergedInto != "" || !sess.TestSession {
			t.Errorf("%s: the test session = status %q, merged into %q, test %t; want it ended, unmerged and still a test session", c.name, sess.Status, sess.MergedInto, sess.TestSession)
		}
	}
}
