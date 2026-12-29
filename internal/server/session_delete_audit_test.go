package server

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/logging"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// The messages of the two lines a session delete leaves, as a reader of the
// unit's journal greps for them. They are written out here, not read from
// the code, so a change of either line's form fails this test.
const (
	deletedLine   = "SESSION-DELETED"
	deletedByLine = "SESSION-DELETED-BY"
)

// deleteJournal captures what the unit's journal holds while the test runs:
// the app's JSON logger as slog's default, which is where both lines go. A
// test that calls it runs alone, since the default logger is the process's.
func deleteJournal(t *testing.T) (text func() string, lines func(message string) []map[string]any) {
	t.Helper()
	out := &lockedBuffer{}
	previous := slog.Default()
	slog.SetDefault(logging.New(out, slog.LevelError))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return out.String, func(message string) []map[string]any {
		t.Helper()
		var found []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
			if line == "" {
				continue
			}
			record := map[string]any{}
			if err := json.Unmarshal([]byte(line), &record); err != nil {
				t.Fatalf("the journal line %q is no JSON: %v", line, err)
			}
			if record["message"] == message {
				found = append(found, record)
			}
		}
		return found
	}
}

// TestDeletingASessionFromThePiLeavesItsJournalLines fails if a delete
// through DELETE /api/sessions/{id}, made from the Pi itself, leaves no
// account of itself: the store's line of what went, with the counts, and the
// route's line of who asked. Before these lines the request was allowed and
// logged nowhere.
//
// The journal is read at log_level error, the level that drops an ordinary
// line, so a pass is the lines being unleveled.
func TestDeletingASessionFromThePiLeavesItsJournalLines(t *testing.T) {
	const id = "20261229150000"
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	audioDir := t.TempDir()
	at := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	recording := filepath.Join(audioDir, id+".mp3")
	if err := os.WriteFile(recording, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession(id, at); err != nil {
		t.Fatal(err)
	}
	// The words of the meeting: a title, two segments and a voice-record
	// row. None of them may reach the journal.
	words := []string{"spokentitle" + id}
	if err := store.UpdateTitle(id, words[0]); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		text := "spokensegment" + id + string(rune('a'+i))
		if err := store.AppendSegment(id, transcribe.Segment{Text: text, Timestamp: at.Add(time.Duration(i) * time.Second)}); err != nil {
			t.Fatal(err)
		}
		words = append(words, text)
	}
	heardFrom, heardTo := at, at.Add(time.Second)
	spoken := "spokenvoice" + id
	if _, _, err := store.AddVoiceItem(storage.VoiceItem{
		SessionID: id, Exchange: 1, At: at, HeardFrom: &heardFrom, HeardTo: &heardTo, Kind: "heard", Text: spoken,
	}); err != nil {
		t.Fatal(err)
	}
	words = append(words, spoken)
	if err := store.EndSession(id, at.Add(5*time.Minute), recording, ""); err != nil {
		t.Fatal(err)
	}

	cfgStore := newTestConfigStore(t)
	if err := cfgStore.Update(func(cfg *config.Config) { cfg.AudioDir = audioDir }); err != nil {
		t.Fatal(err)
	}
	hub := NewHub()
	hub.SetEventStore(store)
	// piHandler serves each request as the Pi's own, the principal the
	// authorizer resolves for a request on the loopback.
	handler, err := piHandler(testStaticFS(t), hub, store, &ControlHooks{}, "", nil, cfgStore)
	if err != nil {
		t.Fatal(err)
	}
	text, lines := deleteJournal(t)

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodDelete, "/api/sessions/"+id, nil))
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("DELETE /api/sessions/%s = %d; want %d: %s", id, recorder.Code, http.StatusNoContent, recorder.Body)
	}

	what := lines(deletedLine)
	if len(what) != 1 {
		t.Fatalf("%d %s lines for one delete; want 1: %s", len(what), deletedLine, text())
	}
	for key, want := range map[string]any{
		"session_id": id, "test_session": false,
		"segments_deleted": float64(2), "voice_records_deleted": float64(1),
	} {
		if what[0][key] != want {
			t.Errorf("the %s line has %s = %#v; want %#v (line: %v)", deletedLine, key, what[0][key], want, what[0])
		}
	}
	who := lines(deletedByLine)
	if len(who) != 1 {
		t.Fatalf("%d %s lines for one delete; want 1: %s", len(who), deletedByLine, text())
	}
	for key, want := range map[string]any{"session_id": id, "by": "pi", "principal": "pi"} {
		if who[0][key] != want {
			t.Errorf("the %s line has %s = %#v; want %#v (line: %v)", deletedByLine, key, who[0][key], want, who[0])
		}
	}

	journal := text()
	for _, word := range words {
		if strings.Contains(journal, word) {
			t.Errorf("the journal holds the deleted session's word %q: %s", word, journal)
		}
	}
	// The control for that search: it does find what the lines do hold, so
	// a pass is not the search reading an empty journal.
	if !strings.Contains(journal, id) {
		t.Errorf("the journal names no deleted session; the check reads nothing: %s", journal)
	}
}
