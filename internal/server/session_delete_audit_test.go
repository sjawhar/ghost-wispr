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

// TestASessionDeleteNamesTheCallerWhoAsked fails if the route's line names
// anyone but the caller the authorizer resolved, for each kind it resolves.
// The table is only observed here (auth.enforce false), so a caller with no
// identity and one whose token failed a test can delete a session too.
//
// The two callers with a token send a member's login beside it, so a line
// taken from the login header would blame that member for their delete. The
// two whose name is "-" are not neighbours, so a name kept from the caller
// before shows.
func TestASessionDeleteNamesTheCallerWhoAsked(t *testing.T) {
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	keys := newKeyServer(t)
	hooks := &ControlHooks{
		Authorizer: NewAuthorizer(testTable(false), testAudience, keys.validator(t), discardLogger(), time.Now),
	}
	cfgStore, audioDir := newTestConfigStore(t), t.TempDir()
	if err := cfgStore.Update(func(cfg *config.Config) { cfg.AudioDir = audioDir }); err != nil {
		t.Fatal(err)
	}
	handler, err := Handler(testStaticFS(t), NewHub(), store, hooks, "", nil, cfgStore)
	if err != nil {
		t.Fatal(err)
	}
	_, lines := deleteJournal(t)

	at := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	member := viaServe(tailnetAddr).withLogin(memberLogin)
	for _, tc := range []struct {
		id            string
		from          caller
		by, principal string
	}{
		{"20261229180000", thePi(), "pi", "pi"},
		{"20261229180100", viaServe(tailnetAddr), "nobody", "-"},
		{"20261229180200", member, "member", memberLogin},
		{"20261229180300", member.withToken(keys.rs256(t, idClaims(devAccount).with("aud", "https://other.example.ts.net"))), "invalid", "-"},
		{"20261229180400", member.withToken(keys.rs256(t, idClaims(devAccount))), "account", devAccount},
	} {
		if err := store.CreateSession(tc.id, at); err != nil {
			t.Fatal(err)
		}
		if err := store.EndSession(tc.id, at.Add(time.Minute), "", ""); err != nil {
			t.Fatal(err)
		}
		before := len(lines(deletedByLine))
		if rec := serveRequest(handler, tc.from.request(http.MethodDelete, "/api/sessions/"+tc.id, nil)); rec.Code != http.StatusNoContent {
			t.Fatalf("the %s's DELETE /api/sessions/%s = %d; want 204: %s", tc.by, tc.id, rec.Code, rec.Body)
		}
		who := lines(deletedByLine)[before:]
		if len(who) != 1 {
			t.Fatalf("%d %s lines for the %s's delete; want 1: %v", len(who), deletedByLine, tc.by, who)
		}
		for key, want := range map[string]any{"session_id": tc.id, "by": tc.by, "principal": tc.principal} {
			if who[0][key] != want {
				t.Errorf("the %s line of the %s's delete has %s = %#v; want %#v", deletedByLine, tc.by, key, who[0][key], want)
			}
		}
	}
}

// TestDeletingAMergedSessionFromThePiNamesEveryRemovedRow fails if a delete
// of a merged session through DELETE /api/sessions/{id} accounts for some
// of the rows it removed and not others. A merged session's delete takes
// its sources with it, and the route names who asked from a list it reads
// before the delete, while the store writes what went from the list it
// reads inside the transaction. The test holds the two lists together, and
// fails if the route names only the session the request asked for.
//
// Each of the three rows must end with different counts, or the assertion
// could pass on lines that all carry the same numbers. MergeSessions moves
// the sources' segments onto the merged row and leaves their voice-record
// rows where they are, so seeding a different number of voice rows per
// source gives the merged row every segment and no voice row, and each
// source no segment and its own count. The counts come from the database
// after the merge and before the delete, not from literals, because that
// distribution is the merge's to decide.
func TestDeletingAMergedSessionFromThePiNamesEveryRemovedRow(t *testing.T) {
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	audioDir := t.TempDir()
	at := time.Date(2026, 12, 29, 17, 0, 0, 0, time.UTC)

	sources := []string{"20261229170000", "20261229170100"}
	for i, id := range sources {
		if err := store.CreateSession(id, at.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if err := store.UpdateTitle(id, "spokentitle"+id); err != nil {
			t.Fatal(err)
		}
		for n := range i + 2 {
			if err := store.AppendSegment(id, transcribe.Segment{Text: "spokensegment" + id, Timestamp: at.Add(time.Duration(n) * time.Second)}); err != nil {
				t.Fatal(err)
			}
		}
		for n := range i + 1 {
			from, to := at.Add(time.Duration(n)*time.Second), at.Add(time.Duration(n)*time.Second+time.Second)
			if _, _, err := store.AddVoiceItem(storage.VoiceItem{SessionID: id, Exchange: n + 1, At: from, HeardFrom: &from, HeardTo: &to, Kind: "heard", Text: "spokenvoice" + id}); err != nil {
				t.Fatal(err)
			}
		}
		recording := filepath.Join(audioDir, id+".mp3")
		if err := os.WriteFile(recording, []byte("audio"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := store.EndSession(id, at.Add(5*time.Minute), recording, ""); err != nil {
			t.Fatal(err)
		}
	}
	merged := "20261229170000-merged"
	if err := store.MergeSessions(merged, sources, at, at.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	removed := append([]string{merged}, sources...)

	type rowCounts struct{ segments, voice float64 }
	want := map[string]rowCounts{}
	for _, id := range removed {
		var counts rowCounts
		if err := store.DB().QueryRow(`SELECT (SELECT count(*) FROM segments WHERE session_id = ?), (SELECT count(*) FROM voice_record WHERE session_id = ?)`,
			id, id).Scan(&counts.segments, &counts.voice); err != nil {
			t.Fatal(err)
		}
		want[id] = counts
	}

	cfgStore := newTestConfigStore(t)
	if err := cfgStore.Update(func(cfg *config.Config) { cfg.AudioDir = audioDir }); err != nil {
		t.Fatal(err)
	}
	hub := NewHub()
	hub.SetEventStore(store)
	handler, err := piHandler(testStaticFS(t), hub, store, &ControlHooks{}, "", nil, cfgStore)
	if err != nil {
		t.Fatal(err)
	}
	text, lines := deleteJournal(t)

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodDelete, "/api/sessions/"+merged, nil))
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("DELETE /api/sessions/%s = %d; want 204: %s", merged, recorder.Code, recorder.Body)
	}
	var left int
	if err := store.DB().QueryRow(`SELECT count(*) FROM sessions`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("the delete left %d of 3 rows, so the merged set was not removed and this check reads nothing", left)
	}

	what, who := map[string]int{}, map[string]int{}
	for _, record := range lines(deletedLine) {
		id, _ := record["session_id"].(string)
		what[id]++
		if record["segments_deleted"] != want[id].segments || record["voice_records_deleted"] != want[id].voice {
			t.Errorf("the %s line of %s says %v segment and %v voice-record rows; the database held %+v",
				deletedLine, id, record["segments_deleted"], record["voice_records_deleted"], want[id])
		}
	}
	for _, record := range lines(deletedByLine) {
		id, _ := record["session_id"].(string)
		who[id]++
		if record["by"] != "pi" || record["principal"] != "pi" {
			t.Errorf("the %s line of %s says by=%v principal=%v; want pi and pi", deletedByLine, id, record["by"], record["principal"])
		}
	}
	for _, id := range removed {
		if what[id] != 1 || who[id] != 1 {
			t.Errorf("session %s has %d %s and %d %s lines; want 1 and 1 (journal: %s)",
				id, what[id], deletedLine, who[id], deletedByLine, text())
		}
	}
	for _, word := range []string{"spokentitle", "spokensegment", "spokenvoice"} {
		if strings.Contains(text(), word) {
			t.Errorf("the journal holds %q, a word of the deleted meeting: %s", word, text())
		}
	}
}

// TestARefusedDeleteLeavesNoJournalLine fails if a delete the route refused
// leaves either line: the journal would then say a meeting went that is
// still there. A merged session's source is refused (409) while the session
// it merged into exists, and an id no session has is not found (404).
//
// The delete of the merged session at the end is the control: the same
// handler and journal do show both lines once a delete is not refused.
func TestARefusedDeleteLeavesNoJournalLine(t *testing.T) {
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	at := time.Date(2026, 12, 29, 19, 0, 0, 0, time.UTC)
	sources := []string{"20261229190000", "20261229190100"}
	for _, id := range sources {
		if err := store.CreateSession(id, at); err != nil {
			t.Fatal(err)
		}
		if err := store.EndSession(id, at.Add(time.Minute), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	const merged = "20261229190000-merged"
	if err := store.MergeSessions(merged, sources, at, at.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}

	cfgStore, audioDir := newTestConfigStore(t), t.TempDir()
	if err := cfgStore.Update(func(cfg *config.Config) { cfg.AudioDir = audioDir }); err != nil {
		t.Fatal(err)
	}
	handler, err := piHandler(testStaticFS(t), NewHub(), store, &ControlHooks{}, "", nil, cfgStore)
	if err != nil {
		t.Fatal(err)
	}
	text, lines := deleteJournal(t)
	deleteSession := func(id string, want int) {
		t.Helper()
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodDelete, "/api/sessions/"+id, nil))
		if recorder.Code != want {
			t.Fatalf("DELETE /api/sessions/%s = %d; want %d: %s", id, recorder.Code, want, recorder.Body)
		}
	}

	for _, refused := range []struct {
		id     string
		status int
	}{
		{sources[0], http.StatusConflict},
		{"20261229199999", http.StatusNotFound},
	} {
		deleteSession(refused.id, refused.status)
		if what, who := lines(deletedLine), lines(deletedByLine); len(what) != 0 || len(who) != 0 {
			t.Errorf("the delete of %s was refused with %d and left %d %s and %d %s lines; want none (journal: %s)",
				refused.id, refused.status, len(what), deletedLine, len(who), deletedByLine, text())
		}
		for _, id := range append([]string{merged}, sources...) {
			if _, err := store.GetSession(id); err != nil {
				t.Errorf("session %s after the refused delete of %s: %v; want it still there", id, refused.id, err)
			}
		}
	}

	before, beforeBy := len(lines(deletedLine)), len(lines(deletedByLine))
	deleteSession(merged, http.StatusNoContent)
	if what, who := len(lines(deletedLine))-before, len(lines(deletedByLine))-beforeBy; what != 3 || who != 3 {
		t.Errorf("the delete of the merged session left %d %s and %d %s lines; want 3 and 3, or the check above reads nothing (journal: %s)",
			what, deletedLine, who, deletedByLine, text())
	}
}
