package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestARefinementReadsOffWithNoControlHooks: a server built with no control
// hooks (a nil *ControlHooks, as the server's other reads of the hooks
// allow) reads a refinement as a unit with no RefinesRecordings hook does. A
// pending refinement that no attempt holds reads off, in the list and in the
// session's own response, and the read does not fail.
func TestARefinementReadsOffWithNoControlHooks(t *testing.T) {
	t.Parallel()
	day := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	id := day.Format("20060102150405")
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "refinement-off.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.CreateSession(id, day); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession(id, day.Add(time.Minute), "/audio/"+id+".mp3", ""); err != nil {
		t.Fatal(err)
	}
	h, err := piHandler(testStaticFS(t), NewHub(), store, nil, "", nil)
	if err != nil {
		t.Fatalf("Handler failed: %v", err)
	}
	get := func(path string, into any) {
		t.Helper()
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, rr.Code, rr.Body.String())
		}
		if err := json.Unmarshal(rr.Body.Bytes(), into); err != nil {
			t.Fatalf("GET %s: %v in %s", path, err, rr.Body.String())
		}
	}
	var list []struct {
		ID               string `json:"id"`
		RefinementStatus string `json:"refinement_status"`
	}
	get("/api/sessions?date=2026-11-20", &list)
	if len(list) != 1 || list[0].ID != id || list[0].RefinementStatus != "off" {
		t.Errorf("GET /api/sessions = %+v; want session %s reading refinement off", list, id)
	}
	var detail struct {
		Session struct {
			RefinementStatus string `json:"refinement_status"`
		} `json:"session"`
	}
	get("/api/sessions/"+id, &detail)
	if detail.Session.RefinementStatus != "off" {
		t.Errorf("GET /api/sessions/{id} reads refinement %q; want off", detail.Session.RefinementStatus)
	}
}
