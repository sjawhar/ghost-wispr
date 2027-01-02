package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestTheMergeRouteOwesTheRefinementOnlyWhenTheUnitRefines fails if a merge,
// by the merge route or by the automatic merge, marks the merged session's
// refinement owed on a unit that refines no recording, or leaves it unmarked
// on one that does. The merge's write leaves that refinement pending, and the
// app claims it only after the write commits (OnSessionMerged), so a stop in
// between leaves it pending, not running and not marked, which no start runs
// and the page offers no Retry for: the write marks it in its own statement
// (storage.OwesRefinement). Only the app knows whether this unit refines a
// recording at all (ControlHooks.RefinesRecordings,
// session.Manager.RefinesRecordings): where it refines none, nothing is owed
// and the next start must leave the refinement pending, as it leaves every
// refinement of such a unit. It breaks if either route stops reading the
// hook, or the app stops setting it.
func TestTheMergeRouteOwesTheRefinementOnlyWhenTheUnitRefines(t *testing.T) {
	t.Parallel()
	started := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	ids := []string{"20261120090000", "20261120100000"}
	for _, route := range []struct {
		name  string
		merge func(t *testing.T, h http.Handler) *httptest.ResponseRecorder
	}{
		{name: "the merge route", merge: func(t *testing.T, h http.Handler) *httptest.ResponseRecorder {
			t.Helper()
			body, err := json.Marshal(map[string][]string{"session_ids": ids})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/api/sessions/merge", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			return rr
		}},
		// The two sessions are an hour apart, each a minute long: a gap of an
		// hour groups them.
		{name: "the automatic merge", merge: func(_ *testing.T, h http.Handler) *httptest.ResponseRecorder {
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/sessions/auto-merge?gap=3600&date=2026-11-20", nil))
			return rr
		}},
	} {
		for _, tc := range []struct {
			name   string
			hooks  *ControlHooks
			marked bool
		}{
			{name: "the unit refines recordings", hooks: &ControlHooks{RefinesRecordings: func() bool { return true }}, marked: true},
			{name: "no batch transcription", hooks: &ControlHooks{RefinesRecordings: func() bool { return false }}},
			{name: "the app says nothing", hooks: &ControlHooks{}},
		} {
			t.Run(route.name+", "+tc.name, func(t *testing.T) {
				store := mergeRouteStore(t, started, ids...)
				h, err := piHandler(testStaticFS(t), NewHub(), store, tc.hooks, "", nil)
				if err != nil {
					t.Fatalf("Handler failed: %v", err)
				}
				if rr := route.merge(t, h); rr.Code != http.StatusOK {
					t.Fatalf("merge = %d %s, want 200", rr.Code, rr.Body.String())
				}

				merged := mergedSessionID(t, store)
				var status, resume string
				if err := store.DB().QueryRow(`SELECT refinement_status, refinement_resume FROM sessions WHERE id = ?`, merged).Scan(&status, &resume); err != nil {
					t.Fatalf("read the merged session's refinement: %v", err)
				}
				if status != storage.RefinementPending {
					t.Fatalf("control: the merged session's refinement is %q, want pending: the merge took the sources' recordings", status)
				}
				want := ""
				if tc.marked {
					want = "seal_wait"
				}
				if resume != want {
					t.Errorf("after the merge the merged session %s has refinement_resume %q; want %q", merged, resume, want)
				}
			})
		}
	}
}

// mergedSessionID is the one session the merge made, named <time>-merged.
func mergedSessionID(t *testing.T, store *storage.SQLiteStore) string {
	t.Helper()
	var id string
	if err := store.DB().QueryRow(`SELECT id FROM sessions WHERE id LIKE '%-merged' AND status = ?`, storage.SessionEnded).Scan(&id); err != nil {
		t.Fatalf("read the merged session: %v", err)
	}
	return id
}
