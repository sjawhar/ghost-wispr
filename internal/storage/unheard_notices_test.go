package storage

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

// recordEndedSession records session id and ends it, as the session manager does.
func recordEndedSession(t *testing.T, store *SQLiteStore, id string) {
	t.Helper()
	recordSessions(t, store, id)
	endRecorded(t, store, id)
}

// holdReply records the message Envoy event eventID carried from agent
// session target as a held reply of recorder session sessionID, as a
// delivery does (internal/voice, Loop.Deliver), and returns its row's id.
func holdReply(t *testing.T, store *SQLiteStore, sessionID, target, eventID string) int64 {
	t.Helper()
	return addVoiceItem(t, store, VoiceItem{SessionID: sessionID, Kind: "reply", At: recordStarted, Text: "The bridge is ready.",
		EventID: eventID, Target: target, Held: true})
}

// endRecorded ends recorder session id, as the session manager does.
func endRecorded(t *testing.T, store *SQLiteStore, id string) {
	t.Helper()
	if err := store.EndSession(id, recordStarted.Add(time.Minute), "", ""); err != nil {
		t.Fatal(err)
	}
}

// owedNotices are the notices the store still owes.
func owedNotices(t *testing.T, store *SQLiteStore) []UnheardNotice {
	t.Helper()
	notices, err := store.PendingUnheardNotices()
	if err != nil {
		t.Fatal(err)
	}
	return notices
}

// heldKinds are the kinds of the rows of recorder session sessionID that are
// still held.
func heldKinds(t *testing.T, store *SQLiteStore, sessionID string) []string {
	t.Helper()
	items, err := store.VoiceItems(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for i := range items {
		if items[i].Held {
			kinds = append(kinds, items[i].Kind)
		}
	}
	return kinds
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
	// The words are the unit's existing no-meeting notice, as round 10 item 3
	// names it and the Pi acceptance test pins it, written here as a literal
	// so a change of NoMeetingNotice fails this test.
	want := UnheardNotice{Key: unheardNoticeKey("evt-1"), Target: "agent-1", EventID: "evt-1",
		Text: "No meeting is recording on the office recorder, so nobody heard this message"}
	if got := notices[0]; got.Key != want.Key || got.Target != want.Target || got.EventID != want.EventID || got.Text != want.Text || got.QueuedAt.IsZero() {
		t.Fatalf("the store owes %+v, want %+v with its queued time", got, want)
	}
}

// TestOnlyAReplyAskedHeldAndStoredUnheldQueuesANotice fails if AddVoiceItem
// queues a notice the end's write would not (queueUnheardNotices): one for a
// test session, whose words never leave the unit, for a reply with no agent
// to tell or no message to answer, for a reply its meeting holds, whose
// notice the meeting's end decides, or for an item that is no reply, which
// the end's write never takes. The reply in an ended meeting is the control.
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
		{"a call, not a reply", func(t *testing.T, s *SQLiteStore) { recordEndedSession(t, s, "sess") },
			VoiceItem{Kind: "call", Name: "dispatch_read", Status: "ok", EventID: "evt-1", Target: "agent-1", Held: true}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := newTestSQLiteStore(t)
			c.meeting(t, store)
			reply := c.reply
			reply.SessionID, reply.At, reply.Text = "sess", recordStarted, "The bridge is ready."
			if reply.Kind == "" {
				reply.Kind = "reply"
			}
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

// TestANoticeIsQueuedInTheClearingWrite fails if the notice is queued beside
// the write that clears the held message instead of in it: an end that does
// not commit would leave a notice for a message the room can still hear, and
// an end that commits before the queue would lose the notice for good (R7).
func TestANoticeIsQueuedInTheClearingWrite(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	recordSessions(t, store, "sess-1")
	holdReply(t, store, "sess-1", "agent-1", "evt-1")
	// An answer the voice held for the room has no sender to tell.
	heard := recordStarted.Add(time.Second)
	if _, inserted, err := store.AddVoiceItem(VoiceItem{
		SessionID: "sess-1", Kind: "said", At: recordStarted, Text: "I will ask.",
		HeardFrom: &heard, HeardTo: &heard, Status: VoiceDeliveryHeld, Held: true,
	}); err != nil || !inserted {
		t.Fatalf("hold an answer: inserted %v, %v", inserted, err)
	}
	// A notice the store refuses stops the end whole: the queue runs inside
	// the end's write, so a meeting whose notice is not stored neither ends
	// nor loses the message the room can still hear.
	if _, err := store.DB().Exec(`CREATE TRIGGER refuse_notice BEFORE INSERT ON unheard_notices BEGIN SELECT RAISE(ABORT, 'notice refused'); END`); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("sess-1", recordStarted.Add(time.Minute), "", ""); err == nil {
		t.Fatal("the end succeeded though its notice could not be queued")
	}
	meeting, err := store.GetSession("sess-1")
	if err != nil || meeting.Status != SessionActive {
		t.Fatalf("the refused notice left the meeting %q, %v; want it recording still", meeting.Status, err)
	}
	if held := heldKinds(t, store, "sess-1"); len(held) != 2 {
		t.Fatalf("the refused notice left %v held, want the message and the answer", held)
	}
	if _, err := store.DB().Exec(`DROP TRIGGER refuse_notice`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`CREATE TRIGGER refuse_held_clear BEFORE UPDATE OF held ON voice_record BEGIN SELECT RAISE(ABORT, 'held clear refused'); END`); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession("sess-1", recordStarted.Add(time.Minute), "", ""); err == nil {
		t.Fatal("control: the end must fail while the held clear is refused")
	}
	if owed := owedNotices(t, store); len(owed) != 0 {
		t.Fatalf("the end that did not commit queued %v, want nothing", owed)
	}
	if _, err := store.DB().Exec(`DROP TRIGGER refuse_held_clear`); err != nil {
		t.Fatal(err)
	}
	endRecorded(t, store, "sess-1")
	owed := owedNotices(t, store)
	if len(owed) != 1 {
		t.Fatalf("the end queued %v, want the agent's notice alone", owed)
	}
	if owed[0].Target != "agent-1" || owed[0].EventID != "evt-1" || owed[0].Text == "" {
		t.Errorf("the queued notice is %+v, want agent-1's message evt-1 with words", owed[0])
	}
	if _, err := uuid.Parse(owed[0].Key); err != nil {
		t.Errorf("the notice's key %q is no UUID, which Envoy needs to count it a repeat: %v", owed[0].Key, err)
	}
	if held := heldKinds(t, store, "sess-1"); len(held) != 0 {
		t.Errorf("the end left %v held, so a notice names a message the room can still hear", held)
	}
	// The same message keeps its key across a restart, and another message
	// gets a key of its own, so Envoy stores each notice once and no notice
	// hides another.
	next := newTestSQLiteStore(t)
	recordSessions(t, next, "sess-2")
	holdReply(t, next, "sess-2", "agent-1", "evt-1")
	holdReply(t, next, "sess-2", "agent-2", "evt-2")
	endRecorded(t, next, "sess-2")
	keys := map[string]string{}
	for _, notice := range owedNotices(t, next) {
		keys[notice.EventID] = notice.Key
	}
	if keys["evt-1"] != owed[0].Key {
		t.Errorf("the restart keyed the notice of evt-1 %q, want its first key %q", keys["evt-1"], owed[0].Key)
	}
	if keys["evt-2"] == keys["evt-1"] {
		t.Errorf("two messages share the key %q, so Envoy would drop one notice", keys["evt-2"])
	}
}

// TestARecoveredMeetingsNoticeIsQueuedInItsClearingWrite fails if the start's
// recovery of a meeting a crash left open queues its notices beside the
// write that clears its held rows instead of in it (endStaleSession).
func TestARecoveredMeetingsNoticeIsQueuedInItsClearingWrite(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	recordSessions(t, store, "sess-1")
	holdReply(t, store, "sess-1", "agent-1", "evt-1")
	// A notice the store refuses stops the recovery whole: the queue runs
	// inside its write, so the meeting neither ends nor loses the message.
	if _, err := store.DB().Exec(`CREATE TRIGGER refuse_notice BEFORE INSERT ON unheard_notices BEGIN SELECT RAISE(ABORT, 'notice refused'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecoverStaleSessions(t.TempDir(), ""); err == nil {
		t.Fatal("the recovery succeeded though its notice could not be queued")
	}
	if meeting, err := store.GetSession("sess-1"); err != nil || meeting.Status != SessionActive {
		t.Fatalf("the refused notice left the meeting %q, %v; want it active still", meeting.Status, err)
	}
	if held := heldKinds(t, store, "sess-1"); len(held) != 1 {
		t.Fatalf("the refused notice left %v held, want the message", held)
	}
	if _, err := store.DB().Exec(`DROP TRIGGER refuse_notice`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`CREATE TRIGGER refuse_held_clear BEFORE UPDATE OF held ON voice_record BEGIN SELECT RAISE(ABORT, 'held clear refused'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecoverStaleSessions(t.TempDir(), ""); err == nil {
		t.Fatal("control: the recovery must fail while the held clear is refused")
	}
	if owed := owedNotices(t, store); len(owed) != 0 {
		t.Fatalf("the recovery that did not commit queued %v, want nothing", owed)
	}
	meeting, err := store.GetSession("sess-1")
	if err != nil || meeting.Status != SessionActive {
		t.Fatalf("the refused clear left the meeting %q, %v; want it active still", meeting.Status, err)
	}
	if _, err := store.DB().Exec(`DROP TRIGGER refuse_held_clear`); err != nil {
		t.Fatal(err)
	}
	if ids, err := store.RecoverStaleSessions(t.TempDir(), ""); err != nil || len(ids) != 1 {
		t.Fatalf("the recovery ended %v, %v; want the one meeting", ids, err)
	}
	owed := owedNotices(t, store)
	if len(owed) != 1 || owed[0].Target != "agent-1" || owed[0].EventID != "evt-1" {
		t.Fatalf("the recovery queued %v, want agent-1's notice for evt-1", owed)
	}
	if held := heldKinds(t, store, "sess-1"); len(held) != 0 {
		t.Errorf("the recovery left %v held", held)
	}
}

// TestAMessageWithNoSenderOrNoEventEndsTheMeetingAndQueuesNothing fails if a
// held reply that names no agent session or no Envoy event stops the end, or
// is queued as a notice nobody could read. Both columns are nullable
// (voiceRecordSchema), and the end scans them as plain strings: only the
// query's filter keeps such a row from the scan, whose error would fail the
// end's transaction. The meeting must end at a pause, a stop and the silence
// timeout whatever an agent sent.
func TestAMessageWithNoSenderOrNoEventEndsTheMeetingAndQueuesNothing(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	recordSessions(t, store, "sess-1")
	for _, item := range []VoiceItem{
		{SessionID: "sess-1", Kind: "reply", At: recordStarted, Text: "No event.", Target: "agent-1", Held: true},
		{SessionID: "sess-1", Kind: "reply", At: recordStarted, Text: "No sender.", EventID: "evt-2", Held: true},
		{SessionID: "sess-1", Kind: "reply", At: recordStarted, Text: "Neither.", Held: true},
	} {
		if _, inserted, err := store.AddVoiceItem(item); err != nil || !inserted {
			t.Fatalf("hold %q: inserted %v, %v", item.Text, inserted, err)
		}
	}
	endRecorded(t, store, "sess-1")
	if owed := owedNotices(t, store); len(owed) != 0 {
		t.Fatalf("the end queued %v, want nothing: no notice can name a sender or a message", owed)
	}
	if held := heldKinds(t, store, "sess-1"); len(held) != 0 {
		t.Errorf("the end left %v held", held)
	}
	// Control: a message with both reaches its agent, so the end does queue.
	recordSessions(t, store, "sess-2")
	holdReply(t, store, "sess-2", "agent-2", "evt-3")
	endRecorded(t, store, "sess-2")
	if owed := owedNotices(t, store); len(owed) != 1 || owed[0].Target != "agent-2" {
		t.Fatalf("the control end queued %v, want agent-2's notice", owed)
	}
}

// TestATestMeetingQueuesNoNotice fails if a test recorder session's end
// queues one: nothing of such a meeting leaves the unit, as its other events
// do not (storage, queueLifecycleEvent).
func TestATestMeetingQueuesNoNotice(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	if err := store.CreateTestSession("test-1", recordStarted); err != nil {
		t.Fatal(err)
	}
	holdReply(t, store, "test-1", "agent-1", "evt-1")
	endRecorded(t, store, "test-1")
	if owed := owedNotices(t, store); len(owed) != 0 {
		t.Fatalf("the test meeting's end queued %v, want nothing", owed)
	}
	if held := heldKinds(t, store, "test-1"); len(held) != 0 {
		t.Errorf("the test meeting's end left %v held", held)
	}
	// Control: a meeting that is not a test session queues its notice.
	recordSessions(t, store, "sess-1")
	holdReply(t, store, "sess-1", "agent-2", "evt-2")
	endRecorded(t, store, "sess-1")
	if owed := owedNotices(t, store); len(owed) != 1 || owed[0].Target != "agent-2" {
		t.Fatalf("the control end queued %v, want agent-2's notice", owed)
	}
}
