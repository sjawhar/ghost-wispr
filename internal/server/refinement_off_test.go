package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestAPendingRefinementReadsOffOnAUnitThatDoesNotRefine: every response
// that carries a session says what is true of its refinement, computed from
// the row and the unit's configuration on each read. On a unit that does not
// refine recordings (no batch transcription: ControlHooks.RefinesRecordings
// false or unset), a pending refinement reads "off" unless an attempt holds
// it: no new attempt runs there (RefineSession refuses), so an unmarked row,
// an owed retry (pending) and a cut-off one (exhausted) will never refine.
// An attempt's hold (seal_wait, restoring, attempted) keeps reading pending:
// an attempt that began before a reload turned refinement off still holds
// the transcriber it read, and can still refine the row. On a unit that
// refines, every pending refinement reads pending. Other statuses read as
// stored on both. No row is written: each still holds what it held.
func TestAPendingRefinementReadsOffOnAUnitThatDoesNotRefine(t *testing.T) {
	t.Parallel()
	const off = "off"
	day := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	rows := []struct {
		name string
		set  string // the row's refinement, after it ends with a recording
		off  bool   // whether it reads off on a unit that does not refine
	}{
		{"unmarked", ``, true},
		{"owed retry", `refinement_resume = 'pending'`, true},
		{"cut-off retry", `refinement_resume = 'exhausted'`, true},
		{"held: seal_wait", `refinement_resume = 'seal_wait'`, false},
		{"held: restoring", `refinement_resume = 'restoring'`, false},
		{"held: attempted", `refinement_resume = 'attempted'`, false},
		{"running", `refinement_status = 'running'`, false},
		{"completed", `refinement_status = 'completed'`, false},
		{"failed, owed retry", `refinement_status = 'failed', refinement_resume = 'pending'`, false},
		{"no_audio", `refinement_status = 'no_audio'`, false},
	}
	at := func(i int) time.Time { return day.Add(time.Duration(i) * 10 * time.Minute) }
	idOf := func(i int) string { return at(i).Format("20060102150405") }
	mergeA, mergeB, active := idOf(len(rows)), idOf(len(rows)+1), idOf(len(rows)+2)
	units := []struct {
		name    string
		refines func() bool
	}{
		{"no-hook", nil},
		{"does-not-refine", func() bool { return false }},
		{"control-refines", func() bool { return true }},
	}
	for _, unit := range units {
		t.Run(unit.name, func(t *testing.T) {
			refines := unit.refines != nil && unit.refines()
			store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "refinement-off.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			for i := range len(rows) + 2 {
				id := idOf(i)
				if err := store.CreateSession(id, at(i)); err != nil {
					t.Fatal(err)
				}
				if err := store.EndSession(id, at(i).Add(time.Minute), "/audio/"+id+".mp3", ""); err != nil {
					t.Fatal(err)
				}
				if i < len(rows) && rows[i].set != "" {
					if _, err := store.DB().Exec(`UPDATE sessions SET `+rows[i].set+` WHERE id = ?`, id); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := store.CreateSession(active, at(len(rows)+2)); err != nil {
				t.Fatal(err)
			}
			type held struct{ status, resume string }
			stored := func(id string) held {
				t.Helper()
				var h held
				if err := store.DB().QueryRow(`SELECT refinement_status, refinement_resume FROM sessions WHERE id = ?`, id).Scan(&h.status, &h.resume); err != nil {
					t.Fatalf("read %s: %v", id, err)
				}
				return h
			}
			before := map[string]held{}
			for i := range rows {
				before[idOf(i)] = stored(idOf(i))
			}
			before[active] = stored(active)

			controls := &ControlHooks{
				RefinesRecordings: unit.refines,
				ActiveSession:     func() (string, time.Time) { return active, at(len(rows) + 2) },
			}
			h, err := piHandler(testStaticFS(t), NewHub(), store, controls, "", nil)
			if err != nil {
				t.Fatalf("Handler failed: %v", err)
			}
			call := func(method, path, body string, into any) {
				t.Helper()
				req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
				if body != "" {
					req.Header.Set("Content-Type", "application/json")
				}
				rr := httptest.NewRecorder()
				h.ServeHTTP(rr, req)
				if rr.Code != http.StatusOK {
					t.Fatalf("%s %s = %d %s", method, path, rr.Code, rr.Body.String())
				}
				if err := json.Unmarshal(rr.Body.Bytes(), into); err != nil {
					t.Fatalf("%s %s: %v in %s", method, path, err, rr.Body.String())
				}
			}
			type session struct {
				ID               string `json:"id"`
				RefinementStatus string `json:"refinement_status"`
			}
			check := func(where, got, want string) {
				t.Helper()
				if got != want {
					t.Errorf("FAULT: %s reads refinement %q, want %q", where, got, want)
				}
			}
			reads := func(storedStatus string, readsOff bool) string {
				if readsOff && !refines {
					return off
				}
				return storedStatus
			}

			var list []session
			call(http.MethodGet, "/api/sessions?date=2026-11-20", "", &list)
			listed := map[string]string{}
			for _, s := range list {
				listed[s.ID] = s.RefinementStatus
			}
			for i, row := range rows {
				id := idOf(i)
				want := reads(before[id].status, row.off)
				check("GET /api/sessions: "+row.name, listed[id], want)
				var detail struct {
					Session session `json:"session"`
				}
				call(http.MethodGet, "/api/sessions/"+id, "", &detail)
				check("GET /api/sessions/{id}: "+row.name, detail.Session.RefinementStatus, want)
			}
			var current struct {
				Session session `json:"session"`
			}
			call(http.MethodGet, "/api/sessions/current/transcript", "", &current)
			check("GET /api/sessions/current/transcript: the active session", current.Session.RefinementStatus, reads(storage.RefinementPending, true))
			var patched session
			call(http.MethodPatch, "/api/sessions/"+idOf(0), `{"title":"renamed"}`, &patched)
			check("PATCH /api/sessions/{id}: unmarked", patched.RefinementStatus, reads(storage.RefinementPending, true))
			var merged session
			call(http.MethodPost, "/api/sessions/merge", `{"session_ids":["`+mergeA+`","`+mergeB+`"]}`, &merged)
			// The merge marks its row owed (seal_wait) only on a unit that
			// refines (refinementOwed): it reads pending there, off here.
			check("POST /api/sessions/merge", merged.RefinementStatus, reads(storage.RefinementPending, true))

			// The rule is a read: each row still holds what it held.
			for id, was := range before {
				if now := stored(id); now != was {
					t.Errorf("FAULT: session %s's row holds refinement %q, resume %q after the reads; it held %q, %q", id, now.status, now.resume, was.status, was.resume)
				}
			}
			wantMerged := held{storage.RefinementPending, ""}
			if refines {
				wantMerged.resume = "seal_wait"
			}
			if now := stored(merged.ID); now != wantMerged {
				t.Errorf("FAULT: the merged row holds refinement %q, resume %q; want %q, %q", now.status, now.resume, wantMerged.status, wantMerged.resume)
			}
		})
	}
}
