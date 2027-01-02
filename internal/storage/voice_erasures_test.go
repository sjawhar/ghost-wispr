package storage

import (
	"reflect"
	"testing"
	"time"
)

// TestVoiceErasuresReadsTheSpansTheDeletesWrote fails if VoiceErasures does
// not return, for one session and in the order written, the spans segment
// deletions erased its heard words in, as the delete recorded them, with no
// lower bound read as a zero From: a line delete hands them to the meeting
// voice, which drops its items of the session whose words fall in one, and
// a span read wrong keeps a deleted word in a seed or a call.
func TestVoiceErasuresReadsTheSpansTheDeletesWrote(t *testing.T) {
	runParallel(t)
	t.Run("the rows as written", func(t *testing.T) {
		store := newTestSQLiteStore(t)
		for _, id := range []string{"s", "other"} {
			if err := store.CreateSession(id, time.Date(2031, 3, 4, 5, 0, 0, 0, time.UTC)); err != nil {
				t.Fatal(err)
			}
		}
		if spans, err := store.VoiceErasures("s"); err != nil || len(spans) != 0 {
			t.Fatalf("control: before any delete VoiceErasures = %v, %v; want none", spans, err)
		}
		first := ErasedSpan{From: time.Date(2031, 3, 4, 5, 0, 1, 500_000_000, time.UTC), To: time.Date(2031, 3, 4, 5, 0, 4, 0, time.UTC)}
		unbounded := ErasedSpan{To: time.Date(2031, 3, 4, 5, 0, 9, 250_000_000, time.UTC)}
		for _, row := range []struct {
			session, from, to string
		}{
			{"s", "2031-03-04T05:00:01.500000000Z", "2031-03-04T05:00:04.000000000Z"},
			{"other", "2031-03-04T05:00:02.000000000Z", "2031-03-04T05:00:03.000000000Z"},
			{"s", "", "2031-03-04T05:00:09.250000000Z"},
		} {
			if _, err := store.DB().Exec(`INSERT INTO voice_question_erasures(session_id, heard_from, heard_to) VALUES(?, ?, ?)`, row.session, row.from, row.to); err != nil {
				t.Fatal(err)
			}
		}
		spans, err := store.VoiceErasures("s")
		if err != nil {
			t.Fatal(err)
		}
		if want := []ErasedSpan{first, unbounded}; !reflect.DeepEqual(spans, want) {
			t.Errorf("VoiceErasures(s) = %+v; want %+v, s's spans in the order written", spans, want)
		}
	})
	t.Run("a delete's span", func(t *testing.T) {
		store := newTestSQLiteStore(t)
		var started time.Time
		segmentTestSessionWith(t, store, "s", func(at time.Time) { started = at })
		if spans, err := store.VoiceErasures("s"); err != nil || len(spans) != 0 {
			t.Fatalf("control: before the delete VoiceErasures = %v, %v; want none", spans, err)
		}
		id := segmentID(t, store, "s", "deleted segment words")
		if err := deleteRefinedTextTestSegment(t, store, "s", id, TextDeletionSpan{AudioPath: "recording.mp3", Start: 2, End: 4, SHA256: "b"}); err != nil {
			t.Fatal(err)
		}
		spans, err := store.VoiceErasures("s")
		if err != nil {
			t.Fatal(err)
		}
		from, to := started.Add(2*time.Second), started.Add(4*time.Second)
		if len(spans) != 1 || spans[0].From.IsZero() || spans[0].From.After(from) || spans[0].To.Before(to) {
			t.Errorf("after deleting the words said from %v to %v, VoiceErasures = %+v; want one span that holds them", from, to, spans)
		}
	})
}
