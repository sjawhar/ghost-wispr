package storage

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// recordStarted is when the voice record tests' sessions start.
var recordStarted = time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)

// spokenItem is a heard or said row of session sessionID whose words were
// heard from from to to.
func spokenItem(sessionID, kind, text string, from, to time.Time) VoiceItem {
	return VoiceItem{SessionID: sessionID, Exchange: 1, At: to, HeardFrom: &from, HeardTo: &to, Kind: kind, Text: text}
}

// addVoiceItem stores item and returns its id; it fails unless the row went in.
//
//nolint:gocritic // hugeParam: as AddVoiceItem, the helper takes the item by value
func addVoiceItem(t *testing.T, store *SQLiteStore, item VoiceItem) int64 {
	t.Helper()
	id, inserted, err := store.AddVoiceItem(item)
	if err != nil || !inserted {
		t.Fatalf("add the %s row %q: id %d, inserted %v, %v", item.Kind, item.Text, id, inserted, err)
	}
	return id
}

// voiceRecordRows lists every row the record holds, oldest first, as
// "<session> <kind> <text>", read with SQL rather than VoiceItems.
func voiceRecordRows(t *testing.T, store *SQLiteStore) []string {
	t.Helper()
	rows, err := store.DB().Query(`SELECT session_id, kind, COALESCE(text, '') FROM voice_record ORDER BY id`)
	if err != nil {
		t.Fatalf("read the voice record: %v", err)
	}
	defer func() { _ = rows.Close() }()
	found := []string{}
	for rows.Next() {
		var session, kind, text string
		if err := rows.Scan(&session, &kind, &text); err != nil {
			t.Fatal(err)
		}
		found = append(found, session+" "+kind+" "+text)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return found
}

// hearWords stores a heard row of session sessionID whose text, "heard " +
// words, the room said from from to to.
func hearWords(t *testing.T, store *SQLiteStore, sessionID, words string, from, to time.Time) {
	t.Helper()
	addVoiceItem(t, store, spokenItem(sessionID, "heard", "heard "+words, from, to))
}

// voiceRecordHeard lists the text of every heard row the record holds, of
// every session, in the order its words were heard.
func voiceRecordHeard(t *testing.T, store *SQLiteStore) []string {
	t.Helper()
	rows, err := store.DB().Query(`SELECT COALESCE(text, '') FROM voice_record WHERE kind = 'heard' ORDER BY heard_from, id`)
	if err != nil {
		t.Fatalf("read the heard rows: %v", err)
	}
	defer func() { _ = rows.Close() }()
	heard := []string{}
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			t.Fatal(err)
		}
		heard = append(heard, text)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return heard
}

// segmentTestSessionWith is segmentTestSession, with during run while the
// session records, before it ends.
func segmentTestSessionWith(t *testing.T, store *SQLiteStore, id string, during func(started time.Time)) {
	t.Helper()
	started := time.Date(2026, 11, 11, 10, 0, 0, 0, time.UTC)
	if err := store.CreateSession(id, started); err != nil {
		t.Fatalf("create session: %v", err)
	}
	for i, text := range []string{"before bridge", "deleted segment words", "after bridge"} {
		segment := transcribeSegment(text, i, started)
		segment.Speaker = i % 2
		if err := store.AppendSegment(id, segment); err != nil {
			t.Fatalf("append segment: %v", err)
		}
	}
	during(started)
	if err := store.EndSession(id, started.Add(6*time.Second), "recording.mp3", ""); err != nil {
		t.Fatalf("end session: %v", err)
	}
}

// segmentID is the id of the segment of session sessionID whose text holds
// words.
func segmentID(t *testing.T, store *SQLiteStore, sessionID, words string) int64 {
	t.Helper()
	segments, err := store.GetSegments(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range segments {
		if strings.Contains(segments[i].Text, words) {
			return segments[i].ID
		}
	}
	t.Fatalf("session %s has no segment that holds %q", sessionID, words)
	return 0
}

// recordSessions creates the ended sessions ids, each starting at
// recordStarted.
func recordSessions(t *testing.T, store *SQLiteStore, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if err := store.CreateSession(id, recordStarted); err != nil {
			t.Fatal(err)
		}
	}
}

// TestTheVoiceRecordKeepsEachKindOfRow fails if a row of any kind does not
// read back as it was stored (its absent span, its held mark and the message
// a reply answers included), if another session's rows are listed, or if the
// record takes a row of an unknown kind, a heard or said row with no heard
// span, which no segment deletion could find, or a row of a session the
// database does not hold.
func TestTheVoiceRecordKeepsEachKindOfRow(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	recordSessions(t, store, "s1", "s2")
	from, to := recordStarted.Add(2*time.Second), recordStarted.Add(4*time.Second)
	second := func(s int) time.Time { return recordStarted.Add(time.Duration(s) * time.Second) }

	want := []VoiceItem{
		{SessionID: "s1", Exchange: 1, At: to, HeardFrom: &from, HeardTo: &to, Kind: "heard", Text: "Wispr, what is happening with INFRA-1027?"},
		{SessionID: "s1", Exchange: 1, At: second(5), HeardFrom: &from, HeardTo: &to, Kind: "call", Name: "dispatch_read", Status: "ok"},
		{SessionID: "s1", Exchange: 1, At: second(7), HeardFrom: &from, HeardTo: &to, Kind: "said", Text: "INFRA-1027 is in review.", Held: true},
		{SessionID: "s1", Exchange: 2, At: second(30), Kind: "write", Name: "file_issue", Act: "a1", Status: "done", Target: "INFRA", Link: "dispatch://INFRA-9", Text: "File the release notes"},
		{SessionID: "s1", Exchange: 2, At: second(31), Kind: "message", Name: "ask_agent", Act: "a2", Status: "sent", Target: "session:agent-7", EventID: "evt-1", Text: "Ben asks: is the release out?"},
	}
	for i := range want {
		want[i].ID = addVoiceItem(t, store, want[i])
	}
	message := want[4].ID
	reply := VoiceItem{SessionID: "s1", Exchange: 3, At: second(90), Kind: "reply", EventID: "evt-2", ReplyTo: &message, Text: "It went out at noon.", Held: true}
	reply.ID = addVoiceItem(t, store, reply)
	want = append(want, reply)

	got, err := store.VoiceItems("s1")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("VoiceItems(s1) =\n%+v\nwant\n%+v", got, want)
	}
	if other, err := store.VoiceItems("s2"); err != nil || len(other) != 0 {
		t.Errorf("VoiceItems(s2) = %+v (%v), want none", other, err)
	}

	for name, refused := range map[string]VoiceItem{
		"an unknown kind":          {SessionID: "s1", Exchange: 1, At: to, Kind: "shrugged", Text: "refused words"},
		"a heard row with no span": {SessionID: "s1", Exchange: 1, At: to, Kind: "heard", Text: "refused words"},
		"a said row with no span":  {SessionID: "s1", Exchange: 1, At: to, Kind: "said", Text: "refused words"},
		"a session not held":       spokenItem("no-such-session", "heard", "refused words", from, to),
	} {
		if id, inserted, err := store.AddVoiceItem(refused); err == nil || inserted {
			t.Errorf("%s: AddVoiceItem = %d, %v, %v; want an error", name, id, inserted, err)
		}
	}
	if rows := voiceRecordRows(t, store); len(rows) != len(want) {
		t.Errorf("the record holds %q after the refusals, want only the %d rows stored", rows, len(want))
	}
}

// TestAReplyDeliveredAgainIsStoredOnce fails if a reply Envoy delivers again
// (the same event id in the same session) is stored a second time, if the
// second delivery does not name the stored row, or if a reply with another
// event id is refused.
func TestAReplyDeliveredAgainIsStoredOnce(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	recordSessions(t, store, "s1")
	reply := VoiceItem{SessionID: "s1", Exchange: 1, At: recordStarted.Add(time.Minute), Kind: "reply", EventID: "evt-9", Text: "Done.", Held: true}

	first, inserted, err := store.AddVoiceItem(reply)
	if err != nil || !inserted {
		t.Fatalf("first delivery: %d, %v, %v; want it stored", first, inserted, err)
	}
	again, inserted, err := store.AddVoiceItem(reply)
	if err != nil || inserted || again != first {
		t.Errorf("second delivery: %d, %v, %v; want %d, not inserted, no error", again, inserted, err, first)
	}
	other := reply
	other.EventID = "evt-10"
	if id, inserted, err := store.AddVoiceItem(other); err != nil || !inserted || id == first {
		t.Errorf("control: another reply: %d, %v, %v; want a new row", id, inserted, err)
	}
	if rows := voiceRecordRows(t, store); !reflect.DeepEqual(rows, []string{"s1 reply Done.", "s1 reply Done."}) {
		t.Errorf("the record holds %q, want the two replies once each", rows)
	}
}

// TestSetVoiceItemRecordsStatusAndLink fails if a row's status or link is
// not set, if a status set with no link loses the link the row has, or if an
// id the record does not hold is taken.
func TestSetVoiceItemRecordsStatusAndLink(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	recordSessions(t, store, "s1")
	call := addVoiceItem(t, store, VoiceItem{SessionID: "s1", Exchange: 1, At: recordStarted, Kind: "call", Name: "dispatch_search", Status: "running"})
	write := addVoiceItem(t, store, VoiceItem{SessionID: "s1", Exchange: 1, At: recordStarted, Kind: "write", Name: "comment", Act: "a1", Status: "queued", Target: "INFRA-9"})

	for _, set := range []struct {
		id           int64
		status, link string
	}{{call, "ok", ""}, {write, "done", "dispatch://INFRA-9/comment/c1"}, {write, "undone", ""}} {
		if err := store.SetVoiceItem(set.id, &VoiceItemUpdate{Status: set.status, Link: set.link}); err != nil {
			t.Fatalf("SetVoiceItem(%d, %q, %q): %v", set.id, set.status, set.link, err)
		}
	}
	got, err := store.VoiceItems("s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Status != "ok" || got[0].Link != "" || got[1].Status != "undone" || got[1].Link != "dispatch://INFRA-9/comment/c1" {
		t.Errorf("rows = %+v, want the call ok with no link and the write undone keeping its link", got)
	}
	if err := store.SetVoiceItem(write+100, &VoiceItemUpdate{Status: "ok"}); err == nil {
		t.Error("SetVoiceItem of an id the record does not hold answered no error")
	}
}

func TestSetVoiceItemRejectsNilUpdate(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	if err := store.SetVoiceItem(1, nil); err == nil {
		t.Fatal("nil update succeeded; want an error")
	}
}

func TestSetVoiceItemTextKeepsOneSaidRow(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	recordSessions(t, store, "s1")
	item := spokenItem("s1", "said", "It ships Fri", recordStarted, recordStarted.Add(time.Second))
	id := addVoiceItem(t, store, item)
	for _, text := range []string{"It ships Friday", "It ships Friday."} {
		if err := store.SetVoiceItemText(id, text); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := store.VoiceItems("s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("revising a transcript made %d rows, want 1", len(rows))
	}
	item.ID, item.Text = id, "It ships Friday."
	if !reflect.DeepEqual(rows[0], item) {
		t.Fatalf("revised transcript = %+v, want %+v", rows[0], item)
	}
}

// A write retains its text while its cancellation reason or refusal code is
// updated; a late update cannot recreate a deleted write.
func TestSetVoiceItemRecordsWriteReasons(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	recordSessions(t, store, "s1", "deleted")
	paused := addVoiceItem(t, store, VoiceItem{SessionID: "s1", At: recordStarted, Kind: "write", Text: "comment"})
	refused := addVoiceItem(t, store, VoiceItem{SessionID: "s1", At: recordStarted, Kind: "write", Text: "question"})
	said := addVoiceItem(t, store, spokenItem("s1", "said", "spoken", recordStarted, recordStarted.Add(time.Second)))
	gone := addVoiceItem(t, store, VoiceItem{SessionID: "deleted", At: recordStarted, Kind: "write"})
	if _, err := store.DB().Exec("DELETE FROM sessions WHERE id = ?", "deleted"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetVoiceItem(paused, &VoiceItemUpdate{Status: "cancelled", Reason: "paused"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetVoiceItem(refused, &VoiceItemUpdate{Status: "error", Reason: "DENIED"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetVoiceItem(refused, &VoiceItemUpdate{Text: "sent text"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetVoiceItem(said, &VoiceItemUpdate{Text: "not a write"}); err == nil {
		t.Fatal("updated said text through write update")
	}
	if err := store.SetVoiceItem(gone, &VoiceItemUpdate{Status: "error", Reason: "DENIED"}); err == nil {
		t.Fatal("updated a deleted row")
	}
	rows, err := store.VoiceItems("s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 || rows[0].Reason != "paused" || rows[0].Text != "comment" || rows[1].Reason != "DENIED" || rows[1].Text != "sent text" || rows[2].Text != "spoken" {
		t.Fatalf("rows %+v", rows)
	}
}

func TestSetVoiceItemTextAfterErasureIsANoop(t *testing.T) {
	runParallel(t)
	for _, deletion := range []string{"session", "segment text", "segment text and audio"} {
		t.Run(deletion, func(t *testing.T) {
			store := newTestSQLiteStore(t)
			var id, kept int64
			segmentTestSessionWith(t, store, "s", func(started time.Time) {
				id = addVoiceItem(t, store, spokenItem("s", "said", "deleted words", started.Add(2500*time.Millisecond), started.Add(3500*time.Millisecond)))
				kept = addVoiceItem(t, store, spokenItem("s", "said", "kept words", started.Add(10*time.Second), started.Add(11*time.Second)))
			})
			var err error
			switch deletion {
			case "session":
				_, err = store.DeleteSession("s", t.TempDir())
			case "segment text":
				err = deleteRefinedTextTestSegment(t, store, "s", segmentID(t, store, "s", "deleted segment words"), TextDeletionSpan{AudioPath: "recording.mp3", Start: 2, End: 4, SHA256: "b"})
			default:
				err = deleteRefinedAudioTestSegment(t, store, "s", segmentID(t, store, "s", "deleted segment words"), DeletedSpan{AudioPath: "recording.mp3", Start: 2, End: 4, SHA256Before: "b", SHA256After: "a"})
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := store.SetVoiceItemText(id, "ERASED-LATE-TEXT"); err != nil {
				t.Fatalf("revising an erased row must do nothing: %v", err)
			}
			want := []string{}
			if deletion != "session" {
				if err := store.SetVoiceItemText(kept, "kept words revised"); err != nil {
					t.Fatal(err)
				}
				want = []string{"s said kept words revised"}
			}
			if got := voiceRecordRows(t, store); !slices.Equal(got, want) {
				t.Fatalf("late transcript after erasure = %q, want %q", got, want)
			}
		})
	}
}

// TestClearHeldEndsTheSessionsHeldResults fails if a held row of the ended
// recorder session stays held, or if another session's held row is cleared.
func TestClearHeldEndsTheSessionsHeldResults(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	recordSessions(t, store, "s1", "s2")
	for _, item := range []VoiceItem{
		{SessionID: "s1", Exchange: 1, At: recordStarted, Kind: "reply", EventID: "evt-1", Text: "held reply", Held: true},
		spokenItem("s1", "said", "held answer", recordStarted, recordStarted.Add(time.Second)),
		{SessionID: "s2", Exchange: 1, At: recordStarted, Kind: "reply", EventID: "evt-2", Text: "other held reply", Held: true},
	} {
		if item.Kind == "said" {
			item.Held = true
		}
		addVoiceItem(t, store, item)
	}

	if err := store.ClearHeld("s1"); err != nil {
		t.Fatal(err)
	}
	for session, wantHeld := range map[string]bool{"s1": false, "s2": true} {
		items, err := store.VoiceItems(session)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range items {
			if item.Held != wantHeld {
				t.Errorf("%s row %q held = %v, want %v", session, item.Text, item.Held, wantHeld)
			}
		}
	}
}

// TestAMessageIsFoundByItsEventID fails if a message row of any session is
// not found by its Envoy event id, if a row of another kind is, or if an
// unknown or empty id finds anything: a message not yet sent has no event id.
func TestAMessageIsFoundByItsEventID(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	recordSessions(t, store, "s1", "s2")
	addVoiceItem(t, store, VoiceItem{SessionID: "s1", Exchange: 1, At: recordStarted, Kind: "message", Act: "a1", Target: "session:agent-1", Status: "sending", Text: "not sent yet"})
	addVoiceItem(t, store, VoiceItem{SessionID: "s1", Exchange: 1, At: recordStarted, Kind: "reply", EventID: "evt-reply", Text: "a reply"})
	want := VoiceItem{SessionID: "s2", Exchange: 4, At: recordStarted.Add(time.Minute), Kind: "message", Name: "tell_agent", Act: "a3", Target: "role:release", Status: "sent", EventID: "evt-7", Text: "The release is out."}
	want.ID = addVoiceItem(t, store, want)

	got, found, err := store.VoiceItemByEvent("evt-7")
	if err != nil || !found || !reflect.DeepEqual(got, want) {
		t.Errorf("VoiceItemByEvent(evt-7) = %+v, %v, %v; want %+v", got, found, err, want)
	}
	for _, id := range []string{"", "evt-unknown", "evt-reply"} {
		if got, found, err := store.VoiceItemByEvent(id); err != nil || found {
			t.Errorf("VoiceItemByEvent(%q) = %+v, %v, %v; want nothing found", id, got, found, err)
		}
	}
}

func voiceArguments(value string) *string { return &value }

// recordOfEachKind stores, for session sessionID, a row of each kind whose
// text holds words (a call holds none), heard from from to to.
func recordOfEachKind(t *testing.T, store *SQLiteStore, sessionID, words string, from, to time.Time) {
	t.Helper()
	message := addVoiceItem(t, store, VoiceItem{SessionID: sessionID, Exchange: 1, At: to, HeardFrom: &from, HeardTo: &to, Kind: "message", Act: "a2", Target: "session:agent-7", Status: "sent", EventID: "evt-" + sessionID, Text: "message " + words, Arguments: voiceArguments(`{"text":"arguments ` + words + `"}`)})
	items := []VoiceItem{
		spokenItem(sessionID, "heard", "heard "+words, from, to),
		spokenItem(sessionID, "said", "said "+words, from, to),
		{SessionID: sessionID, Exchange: 1, At: to, HeardFrom: &from, HeardTo: &to, Kind: "call", Name: "dispatch_read", Status: "ok"},
		{SessionID: sessionID, Exchange: 1, At: to, HeardFrom: &from, HeardTo: &to, Kind: "write", Act: "a1", Name: "file_issue", Status: "done", Link: "dispatch://INFRA-9", Text: "write " + words, Arguments: voiceArguments(`{"title":"arguments ` + words + `"}`)},
		{SessionID: sessionID, Exchange: 1, At: to, Kind: "reply", EventID: "evt-reply-" + sessionID, ReplyTo: &message, Text: "reply " + words},
	}
	for i := range items {
		addVoiceItem(t, store, items[i])
	}
}

// TestSessionDeleteRemovesTheVoiceRecord fails if a person's delete of a
// merged session, GC's age delete, or a delete made outside the app (with
// foreign keys off, as the sqlite3 shell's connection is, followed by the
// next start) leaves a row of the deleted sessions' record, or takes one of
// a kept session.
func TestSessionDeleteRemovesTheVoiceRecord(t *testing.T) {
	runParallel(t)
	kept := []string{"kept message message of kept", "kept heard heard of kept", "kept said said of kept", "kept call ", "kept write write of kept", "kept reply reply of kept"}
	span := func(at time.Time) (time.Time, time.Time) { return at.Add(10 * time.Second), at.Add(12 * time.Second) }

	t.Run("a person's delete of a merged session", func(t *testing.T) {
		store := newTestSQLiteStore(t)
		for i, id := range []string{"a", "b", "kept"} {
			at := recordStarted.Add(time.Duration(i) * 5 * time.Minute)
			if err := store.CreateSession(id, at); err != nil {
				t.Fatal(err)
			}
			from, to := span(at)
			recordOfEachKind(t, store, id, "of "+id, from, to)
			if err := store.EndSession(id, at.Add(time.Minute), "", ""); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.MergeSessions("merged", []string{"a", "b"}, recordStarted, recordStarted.Add(15*time.Minute)); err != nil {
			t.Fatal(err)
		}
		addVoiceItem(t, store, VoiceItem{SessionID: "merged", Exchange: 1, At: recordStarted, Kind: "call", Name: "transcript", Status: "ok"})
		if _, err := store.DeleteSession("merged", t.TempDir()); err != nil {
			t.Fatalf("DeleteSession: %v", err)
		}
		if got := voiceRecordRows(t, store); !slices.Equal(got, kept) {
			t.Fatalf("the record after the delete = %q, want only the kept session's", got)
		}
	})

	t.Run("an age delete", func(t *testing.T) {
		store := newTestSQLiteStore(t)
		audioDir := t.TempDir()
		endedAndSynced(t, store, "old", filepath.Join(audioDir, "old.mp3"), RefinementCompleted)
		endedWith(t, store, "kept", filepath.Join(audioDir, "kept.mp3"), RefinementCompleted)
		from, to := span(recordStarted)
		recordOfEachKind(t, store, "old", "of old", from, to)
		recordOfEachKind(t, store, "kept", "of kept", from, to)
		if _, removed, err := store.DeleteEndedSessionAndSources("old", filepath.Join(audioDir, "old.mp3"), audioDir); err != nil || !removed {
			t.Fatalf("age delete = %v, %v; want deleted", removed, err)
		}
		if got := voiceRecordRows(t, store); !slices.Equal(got, kept) {
			t.Fatalf("the record after the age delete = %q, want only the kept session's", got)
		}
	})

	t.Run("a delete made outside the app", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "voice.db")
		store, err := openTestStore(path)
		if err != nil {
			t.Fatal(err)
		}
		recordSessions(t, store, "deleted", "kept")
		from, to := span(recordStarted)
		recordOfEachKind(t, store, "deleted", "of deleted", from, to)
		recordOfEachKind(t, store, "kept", "of kept", from, to)
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		outside, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := outside.Exec(`DELETE FROM sessions WHERE id = 'deleted'`); err != nil {
			t.Fatal(err)
		}
		var orphans int
		if err := outside.QueryRow(`SELECT count(*) FROM voice_record WHERE session_id = 'deleted'`).Scan(&orphans); err != nil || orphans != 6 {
			t.Fatalf("control: the outside delete left %d rows of the record (%v), want 6", orphans, err)
		}
		if err := outside.Close(); err != nil {
			t.Fatal(err)
		}

		store, err = openTestStore(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		if got := voiceRecordRows(t, store); !slices.Equal(got, kept) {
			t.Fatalf("the record after the start = %q, want only the kept session's", got)
		}
	})
}

// TestWALEraseCoversTheVoiceRecord fails if the text of any row of a deleted
// session's record is in a file of the database once the delete returns, the
// write-ahead log included, while a kept session's is (so the read can see
// text at all).
func TestWALEraseCoversTheVoiceRecord(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "voice.db")
	store, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for _, id := range []string{"deleted", "kept"} {
		if err := store.CreateSession(id, recordStarted); err != nil {
			t.Fatal(err)
		}
		if err := store.EndSession(id, recordStarted.Add(time.Minute), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	from, to := recordStarted.Add(time.Second), recordStarted.Add(2*time.Second)
	recordOfEachKind(t, store, "deleted", "deleted record words", from, to)
	recordOfEachKind(t, store, "kept", "kept record words", from, to)
	kinds := []string{"heard", "said", "write", "message", "reply"}
	log, err := os.ReadFile(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range kinds {
		if !bytes.Contains(log, []byte(kind+" deleted record words")) {
			t.Fatalf("control: the write-ahead log does not hold the %s text before the delete", kind)
		}
	}

	if _, err := store.DeleteSession("deleted", t.TempDir()); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	for _, kind := range kinds {
		assertDatabaseFilesLack(t, path, kind+" deleted record words", kind+" kept record words")
	}
}

// TestSegmentDeleteErasesItsVoiceText fails if "Delete text" or "Delete text
// and audio" of a segment leaves, in the record or in any file of the
// database, the room's words or the voice's of a heard or said row whose
// heard span overlaps the segment's span on the wall clock; or if it takes a
// heard row heard in another segment, or a row of another kind: a write's or
// a message's text is what was sent outside the unit, a call holds no words,
// and a reply is an agent's text.
func TestSegmentDeleteErasesItsVoiceText(t *testing.T) {
	runParallel(t)
	for _, deletion := range []string{"text", "text and audio"} {
		t.Run(deletion, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "voice.db")
			store, err := NewSQLiteStore(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			// "deleted segment words" is heard 10:00:02 to 10:00:04, "after
			// bridge" 10:00:04 to 10:00:06.
			segmentTestSessionWith(t, store, "s", func(started time.Time) {
				recordOfEachKind(t, store, "s", "in the deleted words", started.Add(2500*time.Millisecond), started.Add(3500*time.Millisecond))
				addVoiceItem(t, store, spokenItem("s", "heard", "heard after it", started.Add(5500*time.Millisecond), started.Add(5900*time.Millisecond)))
			})
			deleted := segmentID(t, store, "s", "deleted segment words")
			if deletion == "text" {
				err = deleteRefinedTextTestSegment(t, store, "s", deleted, TextDeletionSpan{AudioPath: "recording.mp3", Start: 2, End: 4, SHA256: "b"})
			} else {
				err = deleteRefinedAudioTestSegment(t, store, "s", deleted, DeletedSpan{AudioPath: "recording.mp3", Start: 2, End: 4, SHA256Before: "b", SHA256After: "a"})
			}
			if err != nil {
				t.Fatalf("delete the segment: %v", err)
			}
			want := []string{"s message message in the deleted words", "s call ", "s write write in the deleted words", "s reply reply in the deleted words", "s heard heard after it"}
			if got := voiceRecordRows(t, store); !slices.Equal(got, want) {
				t.Fatalf("the record after the delete = %q, want %q", got, want)
			}
			items, err := store.VoiceItems("s")
			if err != nil {
				t.Fatal(err)
			}
			foundArguments := map[string]bool{}
			for _, item := range items {
				if item.Kind == "write" && item.Arguments != nil && *item.Arguments == `{"title":"arguments in the deleted words"}` {
					foundArguments["write"] = true
				}
				if item.Kind == "message" && item.Arguments != nil && *item.Arguments == `{"text":"arguments in the deleted words"}` {
					foundArguments["message"] = true
				}
			}
			if !foundArguments["write"] || !foundArguments["message"] {
				t.Fatalf("segment delete removed write or message arguments: %v", foundArguments)
			}
			for _, kind := range []string{"heard", "said"} {
				assertDatabaseFilesLack(t, path, kind+" in the deleted words", "heard after it")
			}
		})
	}
}

// TestAHeardRowAfterItsSegmentWasDeletedIsRefused fails if a heard or said
// row whose write lands after a segment deletion took its words (the loop
// writes apart from the delete, and can come late) is stored, or is refused
// with any error but ErrVoiceItemErased; or if a heard row heard outside the
// segment, or a call row inside it, is refused.
func TestAHeardRowAfterItsSegmentWasDeletedIsRefused(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	var started time.Time
	segmentTestSessionWith(t, store, "s", func(at time.Time) { started = at })
	deleted := segmentID(t, store, "s", "deleted segment words")
	if err := deleteRefinedTextTestSegment(t, store, "s", deleted, TextDeletionSpan{AudioPath: "recording.mp3", Start: 2, End: 4, SHA256: "b"}); err != nil {
		t.Fatalf("delete the segment: %v", err)
	}
	inside, insideTo := started.Add(2500*time.Millisecond), started.Add(3500*time.Millisecond)

	for _, kind := range []string{"heard", "said"} {
		id, inserted, err := store.AddVoiceItem(spokenItem("s", kind, kind+" deleted-words-marker", inside, insideTo))
		if !errors.Is(err, ErrVoiceItemErased) || inserted || id != 0 {
			t.Errorf("a late %s row heard in the deleted segment: %d, %v, %v; want ErrVoiceItemErased", kind, id, inserted, err)
		}
	}
	addVoiceItem(t, store, spokenItem("s", "heard", "control: heard after it", started.Add(10*time.Second), started.Add(11*time.Second)))
	addVoiceItem(t, store, VoiceItem{SessionID: "s", Exchange: 1, At: insideTo, HeardFrom: &inside, HeardTo: &insideTo, Kind: "call", Name: "transcript", Status: "ok"})
	if got, want := voiceRecordRows(t, store), []string{"s heard control: heard after it", "s call "}; !slices.Equal(got, want) {
		t.Fatalf("the record = %q, want %q", got, want)
	}
}

// TestSegmentDeleteInAMergedSessionErasesByItsRecordingsTime: a segment of a
// merged session is placed on the wall clock by the start of the session
// that recorded it, not the merged session's: the room's words heard in that
// recording are erased, and those heard at the same offset into the merged
// session's start are kept.
func TestSegmentDeleteInAMergedSessionErasesByItsRecordingsTime(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	started := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	if err := store.CreateSession("first", started); err != nil {
		t.Fatal(err)
	}
	hearWords(t, store, "first", "at the merge's start", started.Add(200*time.Millisecond), started.Add(800*time.Millisecond))
	if err := store.EndSession("first", started.Add(time.Minute), "/audio/first.mp3", ""); err != nil {
		t.Fatal(err)
	}
	later := started.Add(time.Hour)
	if err := store.CreateSession("second", later); err != nil {
		t.Fatal(err)
	}
	hearWords(t, store, "second", "in the deleted words", later.Add(200*time.Millisecond), later.Add(800*time.Millisecond))
	if err := store.EndSession("second", later.Add(time.Minute), "/audio/second.mp3", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.MergeSessions("merged", []string{"first", "second"}, started, later.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	words := []RefinedWord{
		{RecordingPath: "/audio/first.mp3", RecordingSHA256: "first", RecordingOrdinal: 0, Ordinal: 0, Text: "Alpha words.", Start: 30, End: 31},
		{RecordingPath: "/audio/second.mp3", RecordingSHA256: "second", RecordingOrdinal: 1, Ordinal: 0, Text: "Bravo words.", Start: 0, End: 1},
	}
	revision, err := store.PublishRefinementAtGeneration("merged", RefinedTranscript(words), "test", words, BuildRefinedSegments(words), 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteRefinedSegmentText("merged", segmentID(t, store, "merged", "Bravo words."), revision); err != nil {
		t.Fatalf("delete the second recording's segment: %v", err)
	}
	if got := voiceRecordHeard(t, store); !slices.Equal(got, []string{"heard at the merge's start"}) {
		t.Fatalf("heard rows after the delete = %q, want only the one heard at the merge's start", got)
	}
}

// TestUntimedSegmentDeleteErasesTheWordsHeardInIt: an untimed segment, of a
// merged source with no recording, holds the time it was stored, just after
// its words: the room's words heard in it are erased, and those heard a
// minute later are kept.
func TestUntimedSegmentDeleteErasesTheWordsHeardInIt(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	started := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	if err := store.CreateSession("without-recording", started); err != nil {
		t.Fatal(err)
	}
	// Its words are said 09:00:00 to 09:00:02 and stored at 09:00:03.
	stored := started.Add(3 * time.Second)
	if err := store.AppendSegment("without-recording", transcribeSegment("alpha words without a recording", 0, stored)); err != nil {
		t.Fatal(err)
	}
	hearWords(t, store, "without-recording", "in the untimed words", started.Add(500*time.Millisecond), started.Add(2*time.Second))
	hearWords(t, store, "without-recording", "a minute later", started.Add(time.Minute), started.Add(61*time.Second))
	if err := store.EndSession("without-recording", started.Add(2*time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession("with-recording", started.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("with-recording", started.Add(61*time.Minute), "/audio/with-recording.mp3", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.MergeSessions("merged", []string{"without-recording", "with-recording"}, started, started.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	words := []RefinedWord{{RecordingPath: "/audio/with-recording.mp3", RecordingSHA256: "recording", Ordinal: 0, Text: "Bravo words.", Start: 0, End: 1}}
	if _, err := store.PublishRefinementAtGeneration("merged", RefinedTranscript(words), "test", words, BuildRefinedSegments(words), 0); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteRefinedSegmentText("merged", segmentID(t, store, "merged", "alpha words"), 0); err != nil {
		t.Fatalf("delete the untimed segment: %v", err)
	}
	if got := voiceRecordHeard(t, store); !slices.Equal(got, []string{"heard a minute later"}) {
		t.Fatalf("heard rows after the delete = %q, want only the one a minute later", got)
	}
}

// TestSegmentDeleteErasesTheVoiceTextFromAnOlderBackup fails if a segment
// deletion leaves the room's words of a heard row heard in the segment in
// the pre-migration backup, when a migration ran at this start and the
// backup, in the older schema, is scrubbed in place.
func TestSegmentDeleteErasesTheVoiceTextFromAnOlderBackup(t *testing.T) {
	runParallel(t)
	const words = "backed-up-record-words-5e1a"
	path := filepath.Join(t.TempDir(), "ghost-wispr.db")
	store, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	segmentTestSessionWith(t, store, "backed-up", func(started time.Time) {
		addVoiceItem(t, store, spokenItem("backed-up", "heard", words, started.Add(2500*time.Millisecond), started.Add(3500*time.Millisecond)))
	})
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	// The previous build's schema lacks a column this version adds.
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`ALTER TABLE sessions DROP COLUMN drive_replace_error`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	assertBackupHolds(t, path, words, true)
	if err := deleteRefinedAudioTestSegment(t, store, "backed-up", segmentID(t, store, "backed-up", "deleted segment words"), DeletedSpan{AudioPath: "recording.mp3", Start: 2, End: 4, SHA256Before: "b", SHA256After: "a"}); err != nil {
		t.Fatalf("delete the segment: %v", err)
	}
	assertBackupHolds(t, path, words, false)
}

func TestSetVoiceItemTextCannotReviseAReplacementForAnErasedRow(t *testing.T) {
	runParallel(t)
	for _, deletion := range []string{"session", "segment"} {
		t.Run(deletion, func(t *testing.T) {
			store := newTestSQLiteStore(t)
			var old int64
			var started time.Time
			segmentTestSessionWith(t, store, "s", func(at time.Time) {
				started = at
				old = addVoiceItem(t, store, spokenItem("s", "said", "deleted speech", at.Add(2500*time.Millisecond), at.Add(3500*time.Millisecond)))
			})
			if deletion == "session" {
				if _, err := store.DeleteSession("s", t.TempDir()); err != nil {
					t.Fatal(err)
				}
				recordSessions(t, store, "next")
			} else if err := deleteRefinedTextTestSegment(t, store, "s", segmentID(t, store, "s", "deleted segment words"), TextDeletionSpan{AudioPath: "recording.mp3", Start: 2, End: 4, SHA256: "b"}); err != nil {
				t.Fatal(err)
			}
			session := "s"
			if deletion == "session" {
				session = "next"
			}
			replacement := addVoiceItem(t, store, spokenItem(session, "said", "new speech", started.Add(10*time.Second), started.Add(11*time.Second)))
			if err := store.SetVoiceItemText(old, "ERASED-LATE-TEXT"); err != nil {
				t.Fatal(err)
			}
			rows, err := store.VoiceItems(session)
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || rows[0].ID != replacement || rows[0].Text != "new speech" {
				t.Fatalf("late update for erased row %d changed replacement %d: %+v", old, replacement, rows)
			}
		})
	}
}

func TestVoiceRecordIDMigrationKeepsRowsAndNeverReusesTheirIDs(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "voice.db")
	store, err := openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	var schema string
	if err := store.DB().QueryRow(`SELECT sql FROM sqlite_master WHERE name = 'voice_record'`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	// Build the old, reusable-rowid table even when new stores use AUTOINCREMENT.
	if _, err := store.DB().Exec(`DROP TABLE voice_record`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(strings.Replace(schema, "PRIMARY KEY AUTOINCREMENT", "PRIMARY KEY", 1)); err != nil {
		t.Fatal(err)
	}
	recordSessions(t, store, "s")
	recordOfEachKind(t, store, "s", "kept across migration", recordStarted, recordStarted.Add(time.Second))
	if err := store.EndSession("s", recordStarted.Add(time.Second), "", ""); err != nil {
		t.Fatal(err)
	}
	before, err := store.VoiceItems("s")
	if err != nil || len(before) != 6 {
		t.Fatalf("control: the old voice record = %+v, %v", before, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	after, err := store.VoiceItems("s")
	if err != nil || !reflect.DeepEqual(after, before) {
		t.Fatalf("migration changed the existing record: %+v, %v", after, err)
	}
	reply := before[len(before)-1]
	id, inserted, err := store.AddVoiceItem(reply)
	if err != nil || inserted || id != reply.ID {
		t.Fatalf("migration lost the reply uniqueness index: %d, %v, %v", id, inserted, err)
	}
	if _, err := store.DeleteSession("s", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	recordSessions(t, store, "next")
	next := addVoiceItem(t, store, spokenItem("next", "said", "new speech", recordStarted, recordStarted.Add(time.Second)))
	if next <= reply.ID {
		t.Fatalf("migration reused erased ids after restart: new %d, previous maximum %d", next, reply.ID)
	}
}

// A database made before reasons existed keeps its write and can record one.
func TestVoiceRecordReasonMigratesAnExistingDatabase(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "old.db")
	store, err := openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	recordSessions(t, store, "s1")
	id := addVoiceItem(t, store, VoiceItem{SessionID: "s1", At: recordStarted, Kind: "write", Text: "kept"})
	if _, err := store.DB().Exec(`ALTER TABLE voice_record DROP COLUMN reason`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.SetVoiceItem(id, &VoiceItemUpdate{Status: "cancelled", Reason: "paused"}); err != nil {
		t.Fatal(err)
	}
	rows, err := store.VoiceItems("s1")
	if err != nil || len(rows) != 1 || rows[0].Text != "kept" || rows[0].Reason != "paused" {
		t.Fatalf("rows %+v, error %v", rows, err)
	}
}

func TestVoiceRecordArgumentsMigrateAndDelete(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "voice.db")
	store, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	recordSessions(t, store, "old", "deleted", "kept")
	for _, id := range []string{"old", "deleted", "kept"} {
		if err := store.EndSession(id, recordStarted.Add(time.Minute), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	addVoiceItem(t, store, VoiceItem{SessionID: "old", At: recordStarted, Kind: "write", Text: "old write"})
	if _, err := store.DB().Exec(`ALTER TABLE voice_record DROP COLUMN arguments`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	old, err := store.VoiceItems("old")
	if err != nil || len(old) != 1 || old[0].Text != "old write" || old[0].Arguments != nil {
		t.Fatalf("old record after migration: %+v, %v", old, err)
	}
	for _, id := range []string{"deleted", "kept"} {
		addVoiceItem(t, store, VoiceItem{SessionID: id, At: recordStarted, Kind: "write", Arguments: voiceArguments(`{"title":"argument-` + id + `"}`)})
	}
	rows, err := store.VoiceItems("deleted")
	if err != nil || len(rows) != 1 || rows[0].Arguments == nil || *rows[0].Arguments != `{"title":"argument-deleted"}` {
		t.Fatalf("stored arguments: %+v, %v", rows, err)
	}
	log, err := os.ReadFile(path + "-wal")
	if err != nil || !bytes.Contains(log, []byte("argument-deleted")) {
		t.Fatalf("control: write-ahead log must contain deleted argument before delete: %v", err)
	}
	if _, err := store.DeleteSession("deleted", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	assertDatabaseFilesLack(t, path, "argument-deleted", "argument-kept")
}

func TestSessionDeleteErasesWriteArgumentsFromOlderBackup(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "voice.db")
	store, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	recordSessions(t, store, "deleted", "kept")
	for _, id := range []string{"deleted", "kept"} {
		addVoiceItem(t, store, VoiceItem{SessionID: id, At: recordStarted, Kind: "write",
			Arguments: voiceArguments(`{"title":"backup-argument-` + id + `"}`)})
		if err := store.EndSession(id, recordStarted.Add(time.Minute), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.DB().Exec(`ALTER TABLE sessions DROP COLUMN drive_replace_error`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	backup, err := sql.Open("sqlite", preMigrationBackupPath(path))
	if err != nil {
		t.Fatal(err)
	}
	var before int
	if err := backup.QueryRow(`SELECT count(*) FROM voice_record WHERE arguments LIKE '%backup-argument-%'`).Scan(&before); err != nil || before != 2 {
		t.Fatalf("control: backup held %d argument rows before delete: %v", before, err)
	}
	if err := backup.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DeleteSession("deleted", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	backup, err = sql.Open("sqlite", preMigrationBackupPath(path))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = backup.Close() }()
	var deleted, kept int
	err = backup.QueryRow(`SELECT count(*) FILTER (WHERE arguments LIKE '%backup-argument-deleted%'), count(*) FILTER (WHERE arguments LIKE '%backup-argument-kept%') FROM voice_record`).Scan(&deleted, &kept)
	if err != nil || deleted != 0 || kept != 1 {
		t.Fatalf("backup argument rows after delete: deleted %d kept %d: %v", deleted, kept, err)
	}
}

// TestHeldResultsKeepEachAnswerApart fails if two late answers of one
// exchange, told apart by their speech, are one held result, if one answer's
// pieces are not one result joined as the voice sent them, a held piece of
// unknown or pending delivery included, if a pending one alone makes it
// decided, or if a reply, a row the room heard or a row not held is part of one.
func TestHeldResultsKeepEachAnswerApart(t *testing.T) {
	runParallel(t)
	piece := func(id int64, exchange int, speech uint64, text string) VoiceItem {
		return VoiceItem{ID: id, Exchange: exchange, Speech: speech, At: recordStarted.Add(time.Duration(id) * time.Second), Kind: "said", Text: text, Held: true, Status: VoiceDeliveryHeld}
	}
	unknown := piece(4, 1, 5, " It holds.")
	unknown.Status = VoiceDeliveryUnknown
	pending := piece(9, 2, 5, " On Friday.")
	pending.Status = VoiceDeliveryPending
	alone := piece(12, 2, 6, "Maybe.")
	alone.Status = VoiceDeliveryPending
	ended := piece(6, 1, 6, " ended")
	ended.Held = false
	unheld := piece(10, 1, 5, " unsure")
	unheld.Status, unheld.Held = VoiceDeliveryUnknown, false
	heard := piece(11, 1, 6, " heard")
	heard.Status = ""
	items := []VoiceItem{
		piece(1, 1, 5, "The brid"), piece(2, 1, 6, "Zed"), piece(3, 1, 5, "ge is ready."), unknown,
		{ID: 5, Exchange: 1, At: recordStarted.Add(5 * time.Second), Kind: "reply", Text: " The build is green. ", Held: true},
		ended, piece(7, 1, 6, " closed."), unheld, heard, piece(8, 2, 5, "It ships."), pending,
		alone,
	}
	type result struct {
		Text    string
		IDs     []int64
		At      time.Time
		Decided bool
	}
	var got []result
	for _, r := range HeldResults(items) {
		got = append(got, result{r.Text, r.IDs, r.At, r.Decided})
	}
	want := []result{
		{"The bridge is ready. It holds.", []int64{1, 3, 4}, recordStarted.Add(time.Second), true},
		{"Zed closed.", []int64{2, 7}, recordStarted.Add(2 * time.Second), true},
		{"The build is green.", []int64{5}, recordStarted.Add(5 * time.Second), true},
		{"It ships. On Friday.", []int64{8, 9}, recordStarted.Add(8 * time.Second), true},
		{"Maybe.", []int64{12}, recordStarted.Add(12 * time.Second), false},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("held results =\n%+v\nwant\n%+v", got, want)
	}
}

// TestClearHeldResultEndsEachRowOfTheResultAndNoOther fails if ending a held
// result leaves one of its rows held, or ends a row of another result.
func TestClearHeldResultEndsEachRowOfTheResultAndNoOther(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	recordSessions(t, store, "s")
	from, to := recordStarted.Add(time.Second), recordStarted.Add(2*time.Second)
	var ids []int64
	for _, text := range []string{"Zed", " closed.", "Other answer."} {
		item := spokenItem("s", "said", text, from, to)
		item.Held, item.Status = true, VoiceDeliveryHeld
		ids = append(ids, addVoiceItem(t, store, item))
	}
	if err := store.ClearHeldResult(ids[:2]); err != nil {
		t.Fatal(err)
	}
	items, err := store.VoiceItems("s")
	if err != nil {
		t.Fatal(err)
	}
	held := map[string]bool{}
	for i := range items {
		held[items[i].Text] = items[i].Held
	}
	if want := map[string]bool{"Zed": false, " closed.": false, "Other answer.": true}; !reflect.DeepEqual(held, want) {
		t.Fatalf("held rows = %v, want %v", held, want)
	}
}

// A database made before speeches were recorded reads its said rows as of no
// known speech, and records a speech once migrated.
func TestVoiceRecordSpeechMigratesAnExistingDatabase(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "old.db")
	store, err := openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	recordSessions(t, store, "s1")
	from, to := recordStarted.Add(time.Second), recordStarted.Add(2*time.Second)
	addVoiceItem(t, store, spokenItem("s1", "said", "kept", from, to))
	if _, err := store.DB().Exec(`ALTER TABLE voice_record DROP COLUMN speech`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = openTestStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	item := spokenItem("s1", "said", "new", from, to)
	item.Speech = 7
	addVoiceItem(t, store, item)
	rows, err := store.VoiceItems("s1")
	if err != nil || len(rows) != 2 || rows[0].Text != "kept" || rows[0].Speech != 0 || rows[1].Text != "new" || rows[1].Speech != 7 {
		t.Fatalf("rows %+v, error %v", rows, err)
	}
}
