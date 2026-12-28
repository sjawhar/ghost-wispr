package storage

import (
	"slices"
	"testing"
	"time"
)

// recordEndedSession records session id and ends it, as the session manager does.
func recordEndedSession(t *testing.T, store *SQLiteStore, id string) {
	t.Helper()
	recordSessions(t, store, id)
	if err := store.EndSession(id, recordStarted.Add(time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
}

// TestAReplyStoredAsItsMeetingEndedHasItsNoticeInTheSameWrite fails if
// AddVoiceItem can store a reply asked held, which it stores unheld because
// its meeting has ended, without the notice the agent is owed for it: the
// row and its notice are one write, so a notice the store refuses leaves no
// row, and the redelivery of the message finds none and is stored again.
func TestAReplyStoredAsItsMeetingEndedHasItsNoticeInTheSameWrite(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	recordEndedSession(t, store, "ended")
	if _, err := store.DB().Exec(`CREATE TRIGGER refuse_notice BEFORE INSERT ON unheard_notices BEGIN SELECT RAISE(ABORT, 'notice refused'); END`); err != nil {
		t.Fatal(err)
	}
	reply := VoiceItem{SessionID: "ended", Kind: "reply", At: recordStarted, Text: "The bridge is ready.", EventID: "evt-1", Target: "agent-1", Held: true}
	if _, _, err := store.AddVoiceItem(reply); err == nil {
		t.Fatal("the reply was stored with its notice refused, want the write to fail")
	}
	if items, err := store.VoiceItems("ended"); err != nil || len(items) != 0 {
		t.Fatalf("after the refused notice the record holds %+v, %v; want no row", items, err)
	}
	if _, err := store.DB().Exec(`DROP TRIGGER refuse_notice`); err != nil {
		t.Fatal(err)
	}
	addVoiceItem(t, store, reply)
	notices, err := store.PendingUnheardNotices()
	if err != nil {
		t.Fatal(err)
	}
	if len(notices) != 1 {
		t.Fatalf("the store owes %+v, want the reply's notice", notices)
	}
	want := UnheardNotice{Key: unheardNoticeKey("evt-1"), Target: "agent-1", EventID: "evt-1", Text: NoMeetingNotice}
	if got := notices[0]; got.Key != want.Key || got.Target != want.Target || got.EventID != want.EventID || got.Text != want.Text || got.QueuedAt.IsZero() {
		t.Fatalf("the store owes %+v, want %+v with its queued time", got, want)
	}
}

// TestOnlyAReplyAskedHeldAndStoredUnheldQueuesANotice fails if AddVoiceItem
// queues a notice the end's write would not (queueUnheardNotices): one for a
// test session, whose words never leave the unit, for a reply with no agent
// to tell or no message to answer, or for a reply its meeting holds, whose
// notice the meeting's end decides. The reply in an ended meeting is the
// control.
func TestOnlyAReplyAskedHeldAndStoredUnheldQueuesANotice(t *testing.T) {
	runParallel(t)
	for _, c := range []struct {
		name    string
		meeting func(*testing.T, *SQLiteStore)
		reply   VoiceItem
		want    []string
	}{
		{"control: a reply in an ended meeting", func(t *testing.T, s *SQLiteStore) { recordEndedSession(t, s, "sess") },
			VoiceItem{EventID: "evt-1", Target: "agent-1", Held: true}, []string{"agent-1"}},
		{"a test session", func(t *testing.T, s *SQLiteStore) {
			if err := s.CreateTestSession("sess", recordStarted); err != nil {
				t.Fatal(err)
			}
			if err := s.EndSession("sess", recordStarted.Add(time.Minute), "", ""); err != nil {
				t.Fatal(err)
			}
		}, VoiceItem{EventID: "evt-1", Target: "agent-1", Held: true}, nil},
		{"no agent", func(t *testing.T, s *SQLiteStore) { recordEndedSession(t, s, "sess") },
			VoiceItem{EventID: "evt-1", Held: true}, nil},
		{"no message", func(t *testing.T, s *SQLiteStore) { recordEndedSession(t, s, "sess") },
			VoiceItem{Target: "agent-1", Held: true}, nil},
		{"not asked held", func(t *testing.T, s *SQLiteStore) { recordEndedSession(t, s, "sess") },
			VoiceItem{EventID: "evt-1", Target: "agent-1"}, nil},
		{"held in a recording meeting", func(t *testing.T, s *SQLiteStore) { recordSessions(t, s, "sess") },
			VoiceItem{EventID: "evt-1", Target: "agent-1", Held: true}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := newTestSQLiteStore(t)
			c.meeting(t, store)
			reply := c.reply
			reply.SessionID, reply.Kind, reply.At, reply.Text = "sess", "reply", recordStarted, "The bridge is ready."
			addVoiceItem(t, store, reply)
			notices, err := store.PendingUnheardNotices()
			if err != nil {
				t.Fatal(err)
			}
			var to []string
			for i := range notices {
				to = append(to, notices[i].Target)
			}
			if !slices.Equal(to, c.want) {
				t.Fatalf("the store owes notices to %v, want %v", to, c.want)
			}
		})
	}
}
