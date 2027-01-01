package storage

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/logging"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// The messages of the two lines a session delete leaves, as a reader of the
// unit's journal greps for them. They are written out here, not read from
// the code, so a change of either line's form fails these tests.
const (
	deleteLineMessage    = "SESSION-DELETED"
	deletedByLineMessage = "SESSION-DELETED-BY"
)

// lockedJournal is a writer the logger may use from any goroutine.
type lockedJournal struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (j *lockedJournal) Write(p []byte) (int, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.buf.Write(p)
}

func (j *lockedJournal) String() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.buf.String()
}

// journalOf captures what the unit's journal holds while the test runs: the
// app's JSON logger (logging.New) at level, as slog's default, which is
// where the store writes. text returns every line it holds, and lines the
// records whose message is the one given. A test that calls it runs alone,
// since the default logger is the process's.
func journalOf(t *testing.T, level slog.Level) (text func() string, lines func(message string) []map[string]any) {
	t.Helper()
	out := &lockedJournal{}
	previous := slog.Default()
	slog.SetDefault(logging.New(out, level))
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

// deleteLineOf fails unless the delete lines hold exactly one for session
// id, and returns it.
func deleteLineOf(t *testing.T, lines []map[string]any, id string) map[string]any {
	t.Helper()
	var found []map[string]any
	for _, line := range lines {
		if line["session_id"] == id {
			found = append(found, line)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d journal lines for the delete of session %s; want 1: %v", len(found), id, lines)
	}
	return found[0]
}

// TestEveryRemovedSessionIsNamedInACallerLine fails if a delete of several
// sessions names only one of them in the lines that say who asked. A delete
// of a merged session removes its sources too, and a reader matches these
// lines to the store's by session_id and time: a source with no line of its
// own is a meeting the journal cannot say who removed.
func TestEveryRemovedSessionIsNamedInACallerLine(t *testing.T) {
	removed := []string{"20261229160000", "20261229160100", "20261229160200"}
	text, lines := journalOf(t, slog.LevelError)

	LogSessionDeletedBy("pi", "pi", removed)

	named := map[string]int{}
	for _, record := range lines(deletedByLineMessage) {
		id, ok := record["session_id"].(string)
		if !ok {
			t.Fatalf("the %s line names no session: %v", deletedByLineMessage, record)
		}
		named[id]++
		if record["by"] != "pi" || record["principal"] != "pi" {
			t.Errorf("the %s line of %s says by=%#v principal=%#v; want pi and pi", deletedByLineMessage, id, record["by"], record["principal"])
		}
	}
	for _, id := range removed {
		if named[id] != 1 {
			t.Errorf("%d %s lines name session %s; want 1 (journal: %s)", named[id], deletedByLineMessage, id, text())
		}
	}
	if len(named) != len(removed) {
		t.Errorf("the caller lines name %d sessions; the delete removed %d (journal: %s)", len(named), len(removed), text())
	}
}

// expectDeleteLine fails for each field of want the line does not hold.
// JSON numbers come back as float64, so a count is written as one.
func expectDeleteLine(t *testing.T, line map[string]any, want map[string]any) {
	t.Helper()
	for key, value := range want {
		if line[key] != value {
			t.Errorf("the delete's journal line has %s = %#v; want %#v (line: %v)", key, line[key], value, line)
		}
	}
}

// rowsOf counts the rows of table that name session id.
func rowsOf(t *testing.T, store *SQLiteStore, table, id string) int {
	t.Helper()
	var count int
	if err := store.DB().QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE session_id = ?`, id).Scan(&count); err != nil {
		t.Fatalf("count the %s rows of %s: %v", table, id, err)
	}
	return count
}

// auditedSession makes a session with the title, speaker names, segments
// and voice-record rows a meeting leaves, ended and synced so the age delete
// may take it too, and returns the words it seeded. Each word is
// distinctive, so a journal line that leaked one is found.
func auditedSession(t *testing.T, store *SQLiteStore, id string, test bool, segments, voiceRows int) (words []string) {
	t.Helper()
	started := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	create := store.CreateSession
	if test {
		create = store.CreateTestSession
	}
	if err := create(id, started); err != nil {
		t.Fatalf("create session %s: %v", id, err)
	}
	title, speakers := "spokentitle"+id, "spokenspeakers"+id
	if err := store.UpdateTitle(id, title); err != nil {
		t.Fatalf("title session %s: %v", id, err)
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET speaker_names = ? WHERE id = ?`, speakers, id); err != nil {
		t.Fatalf("name the speakers of %s: %v", id, err)
	}
	words = append(words, title, speakers)
	for i := range segments {
		text := "spokensegment" + id + "n" + string(rune('a'+i))
		at := started.Add(time.Duration(i) * time.Second)
		if err := store.AppendSegment(id, transcribe.Segment{Text: text, Timestamp: at}); err != nil {
			t.Fatalf("append a segment to %s: %v", id, err)
		}
		words = append(words, text)
	}
	for i := range voiceRows {
		text := "spokenvoice" + id + "n" + string(rune('a'+i))
		from := started.Add(time.Duration(i) * time.Second)
		to := from.Add(time.Second)
		if _, _, err := store.AddVoiceItem(VoiceItem{
			SessionID: id,
			Exchange:  i + 1,
			At:        from,
			HeardFrom: &from,
			HeardTo:   &to,
			Kind:      "heard",
			Text:      text,
		}); err != nil {
			t.Fatalf("add a voice row to %s: %v", id, err)
		}
		words = append(words, text)
	}
	if err := store.EndSession(id, started.Add(time.Minute), "/audio/"+id+".mp3", ""); err != nil {
		t.Fatalf("end session %s: %v", id, err)
	}
	// A refinement an earlier build finished, which kept the live segments
	// (refined_revision 0): a refinement now replaces them with its own,
	// and none runs on a test session, so the row is written as that build
	// left it.
	setRowForTest(t, store, id, `refinement_status = ?`, RefinementCompleted)
	if !test {
		// A test session never leaves the unit, so it cannot be synced
		// (ErrTestSession); only the age delete needs a synced session.
		syncTo(t, store, id, SyncStateSynced, "folder", 0, "")
	}
	return words
}

// TestADeleteThroughTheStoreLeavesAJournalLine fails if DeleteSession, the
// delete DELETE /api/sessions/{id} makes, writes no line that says which
// session went, whether it was a test session, when, and how many segment
// and voice-record rows went with it. With the caller's line beside it
// (SESSION-DELETED-BY, matched by session_id and time) a later reader
// accounts for every removed meeting.
func TestADeleteThroughTheStoreLeavesAJournalLine(t *testing.T) {
	store := newTestSQLiteStore(t)
	auditedSession(t, store, "20261229100000", false, 3, 2)
	auditedSession(t, store, "20261229100100", true, 1, 0)
	_, lines := journalOf(t, slog.LevelInfo)

	if _, err := store.DeleteSession("20261229100000", t.TempDir()); err != nil {
		t.Fatalf("delete the ordinary session: %v", err)
	}
	if _, err := store.DeleteSession("20261229100100", t.TempDir()); err != nil {
		t.Fatalf("delete the test session: %v", err)
	}

	went := lines(deleteLineMessage)
	expectDeleteLine(t, deleteLineOf(t, went, "20261229100000"), map[string]any{
		"test_session":     false,
		"segments_deleted": float64(3), "voice_records_deleted": float64(2),
	})
	// The test session beside it is the control for every field that tells
	// the two apart: a line that always said false, or always gave the
	// same counts, fails one of the two.
	expectDeleteLine(t, deleteLineOf(t, went, "20261229100100"), map[string]any{
		"test_session":     true,
		"segments_deleted": float64(1), "voice_records_deleted": float64(0),
	})
	for _, line := range went {
		when, ok := line["timestamp"].(string)
		if !ok {
			t.Errorf("the delete's journal line has no timestamp: %v", line)
			continue
		}
		if _, err := time.Parse(time.RFC3339Nano, when); err != nil {
			t.Errorf("the delete's journal line has the timestamp %q, which is no time: %v", when, err)
		}
	}
}

// TestTheAgeDeleteLeavesAJournalLine fails if the other path that deletes a
// session row, the age delete GC makes (DeleteEndedSessionAndSources),
// writes no line: a meeting the unit removes on its own must be accounted
// for as one a person removed is.
func TestTheAgeDeleteLeavesAJournalLine(t *testing.T) {
	store := newTestSQLiteStore(t)
	auditedSession(t, store, "20261229110000", false, 2, 1)
	_, lines := journalOf(t, slog.LevelInfo)

	deletedIDs, deleted, err := store.DeleteEndedSessionAndSources("20261229110000", "/audio/20261229110000.mp3", "")
	if err != nil || !deleted {
		t.Fatalf("age delete = %v, %v, %v; want deleted", deletedIDs, deleted, err)
	}

	expectDeleteLine(t, deleteLineOf(t, lines(deleteLineMessage), "20261229110000"), map[string]any{
		"test_session":     false,
		"segments_deleted": float64(2), "voice_records_deleted": float64(1),
	})
}

// TestADeleteOfAMergedSessionLeavesALineForEachRow fails if a delete of a
// merged session accounts for the merged row alone, names a removed row
// twice, or gives a line the counts of another row: each source is a
// meeting that went too, and a reader must be able to say how much of
// each one went.
func TestADeleteOfAMergedSessionLeavesALineForEachRow(t *testing.T) {
	store := newTestSQLiteStore(t)
	sources := []string{"20261229120000", "20261229120100"}
	auditedSession(t, store, sources[0], false, 2, 1)
	auditedSession(t, store, sources[1], false, 3, 2)
	merged := "20261229120000-merged"
	if err := store.MergeSessions(merged, sources,
		time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC), time.Date(2026, 12, 29, 12, 5, 0, 0, time.UTC)); err != nil {
		t.Fatalf("merge the sessions: %v", err)
	}
	removed := append([]string{merged}, sources...)
	// What the delete is about to remove, row by row, read from the
	// database and not assumed from the seeding above.
	rows := map[string][2]int{}
	for _, id := range removed {
		rows[id] = [2]int{rowsOf(t, store, "segments", id), rowsOf(t, store, "voice_record", id)}
	}
	// The merge moves every segment to the merged row and leaves each
	// source its own voice rows, so the three rows hold three different
	// pairs. That asymmetry is what gives the check below its power: were
	// the counts equal, a line could hold another row's numbers and pass.
	want := map[string][2]int{merged: {5, 0}, sources[0]: {0, 1}, sources[1]: {0, 2}}
	if !maps.Equal(rows, want) {
		t.Fatalf("the merged set holds %v; this test is written for %v", rows, want)
	}
	_, lines := journalOf(t, slog.LevelInfo)

	if _, err := store.DeleteSession(merged, t.TempDir()); err != nil {
		t.Fatalf("delete the merged session: %v", err)
	}

	// deleteLineOf fails unless exactly one line names the row, so each of
	// the three is accounted for once, with its own numbers.
	went := lines(deleteLineMessage)
	for _, id := range removed {
		line := deleteLineOf(t, went, id)
		segments, segmentsOK := line["segments_deleted"].(float64)
		voice, voiceOK := line["voice_records_deleted"].(float64)
		if !segmentsOK || !voiceOK {
			t.Fatalf("the line of %s has no counts: %v", id, line)
		}
		if got := [2]int{int(segments), int(voice)}; got != rows[id] {
			t.Errorf("the line of %s says %v segment and voice-record rows went with it; that row held %v", id, got, rows[id])
		}
	}
}

// TestADeletesJournalLineHoldsNoneOfTheSessionsWords fails if a delete's
// line holds any word of the meeting it removed: its title, a segment's
// text, its speaker names or a voice-record row's words. The journal says
// what was deleted, not what was said.
func TestADeletesJournalLineHoldsNoneOfTheSessionsWords(t *testing.T) {
	store := newTestSQLiteStore(t)
	words := auditedSession(t, store, "20261229130000", false, 3, 2)
	words = append(words, auditedSession(t, store, "20261229130100", false, 1, 1)...)
	text, lines := journalOf(t, slog.LevelInfo)

	if _, err := store.DeleteSession("20261229130000", t.TempDir()); err != nil {
		t.Fatalf("delete the session: %v", err)
	}
	if _, _, err := store.DeleteEndedSessionAndSources("20261229130100", "/audio/20261229130100.mp3", ""); err != nil {
		t.Fatalf("age delete the session: %v", err)
	}

	// The lines must be there, or the check reads nothing.
	if went := lines(deleteLineMessage); len(went) != 2 {
		t.Fatalf("%d delete lines for two deletes; want 2: %v", len(went), went)
	}
	journal := text()
	for _, word := range words {
		if strings.Contains(journal, word) {
			t.Errorf("the journal holds the deleted session's word %q: %s", word, journal)
		}
	}
	// The control: the same search finds a word the line does hold, so a
	// pass is not the search failing to read the journal.
	if !strings.Contains(journal, "20261229130000") {
		t.Errorf("the journal names no deleted session; the check reads nothing: %s", journal)
	}
}

// TestADeletesJournalLineIsWrittenAtEveryLogLevel fails if a log_level drops
// the line: a unit set to warn or error would then delete meetings and
// account for none of them, as the authorization's AUTH- lines would lose
// their record (NewAuthorizer).
func TestADeletesJournalLineIsWrittenAtEveryLogLevel(t *testing.T) {
	for _, level := range []slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelWarn, slog.LevelError} {
		t.Run(level.String(), func(t *testing.T) {
			store := newTestSQLiteStore(t)
			auditedSession(t, store, "20261229140000", false, 1, 1)
			text, lines := journalOf(t, level)

			if _, err := store.DeleteSession("20261229140000", t.TempDir()); err != nil {
				t.Fatalf("delete the session: %v", err)
			}
			slog.Info("an ordinary line of this level's run")

			if went := lines(deleteLineMessage); len(went) != 1 {
				t.Fatalf("%d delete lines at log_level %s; want 1: %v", len(went), level, text())
			}
			// The control: an ordinary info line is dropped above info, so
			// the level really is set, and the delete's line passing above
			// info is the line being unleveled, not the level being unset.
			ordinary := strings.Contains(text(), "an ordinary line of this level's run")
			if want := level <= slog.LevelInfo; ordinary != want {
				t.Errorf("an ordinary info line written = %v at log_level %s; want %v: the level is not set", ordinary, level, want)
			}
		})
	}
}
