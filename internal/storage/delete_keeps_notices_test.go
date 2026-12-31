package storage

import (
	"errors"
	"log/slog"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestADeleteKeepsTheNoticesItsMeetingOwesAndWritesItsJournalLine fails if a
// session delete, by a person (DeleteSession) or by age
// (DeleteEndedSessionAndSources), changes the unheard-notice queue, leaves a
// voice-record row of the deleted meeting, or writes no SESSION-DELETED line
// with the counts of the rows it removed.
//
// The rules it checks:
//   - a delete refuses an active meeting, so a meeting that still holds a
//     held reply cannot be deleted; the refusal changes nothing and writes no
//     line;
//   - a notice outlives its meeting (unheard_notices has no session and no
//     foreign key): the delete and the next start keep every notice as it
//     was, and queue none;
//   - a notice holds no word of the meeting, so the delete leaves none behind
//     in it, and the journal line holds none either;
//   - the deleted meeting's replies go with it (ON DELETE CASCADE), and the
//     other meeting's stay.
func TestADeleteKeepsTheNoticesItsMeetingOwesAndWritesItsJournalLine(t *testing.T) {
	const doomed, kept = "20261231090000", "20261231110000"
	words := []string{"spokenreplyalpha", "spokenreplybravo", "spokenreplylate", "spokenreplykept"}
	for _, path := range []string{"person", "age"} {
		t.Run(path, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "test.db")
			store, err := openSQLiteStore(dbPath, true)
			if err != nil {
				t.Fatalf("open the store: %v", err)
			}
			closed := false
			t.Cleanup(func() {
				if !closed {
					_ = store.Close()
				}
			})
			text, lines := journalOf(t, slog.LevelInfo)
			deleteDoomed := func() error {
				if path == "person" {
					_, err := store.DeleteSession(doomed, t.TempDir())
					return err
				}
				_, deleted, err := store.DeleteEndedSessionAndSources(doomed, "/audio/"+doomed+".mp3", "")
				if err == nil && !deleted {
					return errors.New("the age delete deleted nothing")
				}
				return err
			}

			if err := store.CreateSession(doomed, recordStarted); err != nil {
				t.Fatal(err)
			}
			addVoiceItem(t, store, VoiceItem{SessionID: doomed, Kind: "reply", At: recordStarted, Text: words[0],
				EventID: "evt-a", Target: "agent-a", Held: true})
			addVoiceItem(t, store, VoiceItem{SessionID: doomed, Kind: "reply", At: recordStarted.Add(time.Second), Text: words[1],
				EventID: "evt-b", Target: "agent-b", Held: true})

			// While the meeting records, it holds two held replies and owes
			// no notice yet. The delete must refuse it and change nothing.
			err = deleteDoomed()
			var block *GCSessionBlockError
			switch {
			case path == "person" && !errors.Is(err, ErrDeleteMergeActive):
				t.Fatalf("the delete of the recording meeting returned %v; want %v", err, ErrDeleteMergeActive)
			case path == "age" && (!errors.As(err, &block) || block.Reason != "active"):
				t.Fatalf("the age delete of the recording meeting returned %v; want a block for an active session", err)
			}
			if held := heldKinds(t, store, doomed); !slices.Equal(held, []string{"reply", "reply"}) {
				t.Fatalf("after the refused delete the meeting holds %v; want its two held replies", held)
			}
			if owed := owedNotices(t, store); len(owed) != 0 {
				t.Fatalf("the refused delete queued notices %+v; want none", owed)
			}
			if went := lines(deleteLineMessage); len(went) != 0 {
				t.Fatalf("the refused delete wrote %v; want no %s line", went, deleteLineMessage)
			}

			// The meeting ends: its two held replies are cleared and each
			// owes its agent a notice. A reply that arrives after the end
			// is stored unheld with its notice. Another meeting owes one
			// too, and is not deleted.
			if err := store.EndSession(doomed, recordStarted.Add(time.Minute), "/audio/"+doomed+".mp3", ""); err != nil {
				t.Fatal(err)
			}
			if err := store.UpdateRefinementAtGeneration(doomed, "", RefinementCompleted, "", 0); err != nil {
				t.Fatal(err)
			}
			syncTo(t, store, doomed, SyncStateSynced, "folder", 0, "")
			addVoiceItem(t, store, VoiceItem{SessionID: doomed, Kind: "reply", At: recordStarted.Add(2 * time.Minute), Text: words[2],
				EventID: "evt-late", Target: "agent-a", Held: true})
			if err := store.CreateSession(kept, recordStarted.Add(2*time.Hour)); err != nil {
				t.Fatal(err)
			}
			addVoiceItem(t, store, VoiceItem{SessionID: kept, Kind: "reply", At: recordStarted.Add(2 * time.Hour), Text: words[3],
				EventID: "evt-kept", Target: "agent-a", Held: true})
			if err := store.EndSession(kept, recordStarted.Add(2*time.Hour+time.Minute), "", ""); err != nil {
				t.Fatal(err)
			}

			before := owedNotices(t, store)
			var events []string
			for _, notice := range before {
				events = append(events, notice.EventID)
			}
			slices.Sort(events)
			if want := []string{"evt-a", "evt-b", "evt-kept", "evt-late"}; !slices.Equal(events, want) {
				t.Fatalf("before the delete the store owes notices for %v; this test is written for %v", events, want)
			}
			if held := heldKinds(t, store, doomed); len(held) != 0 {
				t.Fatalf("the ended meeting still holds %v; this test is written for none", held)
			}
			if rows := rowsOf(t, store, "voice_record", doomed); rows != 3 {
				t.Fatalf("the meeting holds %d voice-record rows; this test is written for 3", rows)
			}

			if err := deleteDoomed(); err != nil {
				t.Fatalf("delete the ended meeting: %v", err)
			}

			if after := owedNotices(t, store); !reflect.DeepEqual(after, before) {
				t.Errorf("the delete changed the notices owed:\n before %+v\n after  %+v", before, after)
			}
			if rows := rowsOf(t, store, "voice_record", doomed); rows != 0 {
				t.Errorf("the deleted meeting still has %d voice-record rows; want 0", rows)
			}
			if rows := rowsOf(t, store, "voice_record", kept); rows != 1 {
				t.Errorf("the other meeting has %d voice-record rows after the delete; want 1", rows)
			}
			went := lines(deleteLineMessage)
			expectDeleteLine(t, deleteLineOf(t, went, doomed), map[string]any{
				"test_session":     false,
				"segments_deleted": float64(0), "voice_records_deleted": float64(3),
			})
			if len(went) != 1 {
				t.Errorf("the delete wrote %d %s lines; want 1 (journal: %s)", len(went), deleteLineMessage, text())
			}
			journal := text()
			// Each notice is one of the two fixed texts: a reply that came
			// after its meeting ended is told no meeting was recording
			// (queueNoMeetingNotice), the others that nobody asked for it.
			// Neither holds a word of the meeting.
			for _, notice := range before {
				want := unheardNoticeText
				if notice.EventID == "evt-late" {
					want = NoMeetingNotice
				}
				if notice.Text != want {
					t.Errorf("the notice for %s says %q; want %q", notice.EventID, notice.Text, want)
				}
				for _, word := range words {
					if strings.Contains(notice.Text, word) {
						t.Errorf("the notice for %s holds the meeting's word %q", notice.EventID, word)
					}
				}
			}
			for _, word := range words {
				if strings.Contains(journal, word) {
					t.Errorf("the journal holds the meeting's word %q", word)
				}
			}

			// A delete the app makes sweeps in its own write, so the next
			// start has nothing to sweep. A delete made outside the app
			// (the sqlite3 shell, whose foreign keys are off) leaves the
			// meeting's voice-record rows, and the next start sweeps them
			// (dropWhatDeletedSessionsLeft). The notices must stay through
			// that sweep too, the other meeting's included.
			if _, err := store.DB().Exec(`PRAGMA foreign_keys = OFF`); err != nil {
				t.Fatal(err)
			}
			if _, err := store.DB().Exec(`DELETE FROM sessions WHERE id = ?`, kept); err != nil {
				t.Fatalf("delete the other meeting outside the app: %v", err)
			}
			if rows := rowsOf(t, store, "voice_record", kept); rows != 1 {
				t.Fatalf("the delete outside the app left %d voice-record rows of the other meeting; this test is written for 1", rows)
			}
			if err := store.Close(); err != nil {
				t.Fatalf("close the store: %v", err)
			}
			closed = true
			restarted := newStoreSkipping(t, dbPath, true)
			if !strings.Contains(text(), "deleted what deleted sessions left") {
				t.Fatalf("the start did not sweep what the deleted sessions left; this test is written for a start that does (journal: %s)", text())
			}
			if after := owedNotices(t, restarted); !reflect.DeepEqual(after, before) {
				t.Errorf("the start's sweep changed the notices owed:\n before %+v\n after  %+v", before, after)
			}
			for _, id := range []string{doomed, kept} {
				if rows := rowsOf(t, restarted, "voice_record", id); rows != 0 {
					t.Errorf("after the start the deleted meeting %s has %d voice-record rows; want 0", id, rows)
				}
			}
		})
	}
}
