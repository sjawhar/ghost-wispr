package storage

import (
	"testing"
	"time"
)

// saidRow is a said row of recorder session sessionID, exchange 1: words of
// speech speech that the voice began at at, with delivery status status.
func saidRow(sessionID, text, status string, speech uint64, at time.Time) VoiceItem {
	item := spokenItem(sessionID, "said", text, at, at)
	item.Status, item.Speech, item.Held = status, speech, status == VoiceDeliveryHeld
	return item
}

// TestARecoveredMeetingsMessageTheVoiceSaidGetsNoNotice fails if the start's
// recovery of a meeting a crash left open tells an agent that nobody heard
// its held message when the voice's record holds the message's words, said
// after it arrived but never confirmed: pending when the crash came, which
// the recovery decides unknown, or unknown already. The control is the
// message the voice never said, which owes one notice.
func TestARecoveredMeetingsMessageTheVoiceSaidGetsNoNotice(t *testing.T) {
	runParallel(t)
	for _, c := range []struct {
		name   string
		status string // "" is no said row
		want   int
	}{
		{"control: the voice never said it", "", 1},
		{"its words were not decided when the crash came", VoiceDeliveryPending, 0},
		{"its words were decided unknown", VoiceDeliveryUnknown, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := newTestSQLiteStore(t)
			recordSessions(t, store, "sess-1")
			holdReply(t, store, "sess-1", "agent-1", "evt-1")
			if c.status != "" {
				addVoiceItem(t, store, saidRow("sess-1", " The bridge is ready.", c.status, 7, recordStarted.Add(time.Second)))
			}
			if ids, err := store.RecoverStaleSessions(t.TempDir(), ""); err != nil || len(ids) != 1 {
				t.Fatalf("the recovery ended %v, %v; want the one meeting", ids, err)
			}
			if owed := owedNotices(t, store); len(owed) != c.want {
				t.Fatalf("the recovery queued %+v, want %d notices", owed, c.want)
			}
			if held := heldKinds(t, store, "sess-1"); len(held) != 0 {
				t.Errorf("the recovery left %v held", held)
			}
		})
	}
}

// TestTheEndCountsAMessageSaidOnlyByTheVoicesWordsAfterIt fails if the end's
// write takes the wrong said words as the message's: it reads the voice's
// words that came after the message arrived, heard or not confirmed, and not
// held ones, which never played; and it joins the rows of one speech with
// nothing between them, as a piece can end or begin inside a word.
func TestTheEndCountsAMessageSaidOnlyByTheVoicesWordsAfterIt(t *testing.T) {
	runParallel(t)
	after := recordStarted.Add(time.Second)
	for _, c := range []struct {
		name string
		said []VoiceItem
		want int
	}{
		{"words the room heard", []VoiceItem{saidRow("sess-1", "The bridge is ready.", "", 7, after)}, 0},
		{"one speech in two rows that split a word", []VoiceItem{
			saidRow("sess-1", " The bri", VoiceDeliveryUnknown, 7, after),
			saidRow("sess-1", "dge is ready.", VoiceDeliveryPending, 7, after.Add(time.Second)),
		}, 0},
		{"the same pieces in two speeches", []VoiceItem{
			saidRow("sess-1", " The bri", VoiceDeliveryUnknown, 7, after),
			saidRow("sess-1", "dge is ready.", VoiceDeliveryPending, 8, after.Add(time.Second)),
		}, 1},
		{"words the voice said before the message came", []VoiceItem{
			saidRow("sess-1", "The bridge is ready.", VoiceDeliveryUnknown, 7, recordStarted.Add(-time.Second)),
		}, 1},
		{"words the voice said as the message came", []VoiceItem{
			saidRow("sess-1", "The bridge is ready.", VoiceDeliveryUnknown, 7, recordStarted),
		}, 1},
		{"words held, which never played", []VoiceItem{saidRow("sess-1", "The bridge is ready.", VoiceDeliveryHeld, 7, after)}, 1},
		{"other words", []VoiceItem{saidRow("sess-1", "The review moved to Friday.", VoiceDeliveryUnknown, 7, after)}, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := newTestSQLiteStore(t)
			recordSessions(t, store, "sess-1")
			holdReply(t, store, "sess-1", "agent-1", "evt-1")
			for _, row := range c.said {
				addVoiceItem(t, store, row)
			}
			endRecorded(t, store, "sess-1")
			if owed := owedNotices(t, store); len(owed) != c.want {
				t.Fatalf("the end queued %+v, want %d notices", owed, c.want)
			}
		})
	}
}

// unreadableTime makes the stored time of voice_record row id one the end
// cannot read, as a damaged row could hold.
func unreadableTime(t *testing.T, store *SQLiteStore, id int64) {
	t.Helper()
	if _, err := store.DB().Exec(`UPDATE voice_record SET at = 'not a time' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
}

// TestATimeTheEndCannotReadGivesNoFalseNotice fails if the end's write tells
// an agent that nobody heard its held message when the voice's record holds
// the message's words, but a stored time the end would compare cannot be
// read. A message whose time cannot be read is compared with every word the
// voice said in the meeting, with no time bound; words whose time cannot be
// read count as said after any message. Words held, which never played,
// still do not count. The controls are a message never said, and one said
// only by held words, which each owe one notice.
func TestATimeTheEndCannotReadGivesNoFalseNotice(t *testing.T) {
	runParallel(t)
	before, after := recordStarted.Add(-time.Second), recordStarted.Add(time.Second)
	for _, c := range []struct {
		name        string
		messageTime bool // the message's time can be read
		said        VoiceItem
		wordsTime   bool // the said row's time can be read
		want        int
	}{
		{"control: a message whose time cannot be read, never said", false,
			saidRow("sess-1", "The review moved to Friday.", VoiceDeliveryUnknown, 7, after), true, 1},
		{"a message whose time cannot be read, said after it came", false,
			saidRow("sess-1", "The bridge is ready.", VoiceDeliveryPending, 7, after), true, 0},
		{"a message whose time cannot be read, said by words timed before its stored time", false,
			saidRow("sess-1", "The bridge is ready.", VoiceDeliveryUnknown, 7, before), true, 0},
		{"a message whose time cannot be read, said by words whose time cannot be read", false,
			saidRow("sess-1", "The bridge is ready.", VoiceDeliveryPending, 7, after), false, 0},
		{"control: a message whose time cannot be read, said only by held words", false,
			saidRow("sess-1", "The bridge is ready.", VoiceDeliveryHeld, 7, after), true, 1},
		{"a message whose time reads, said by words whose time cannot be read", true,
			saidRow("sess-1", "The bridge is ready.", VoiceDeliveryUnknown, 7, after), false, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			store := newTestSQLiteStore(t)
			recordSessions(t, store, "sess-1")
			message := addVoiceItem(t, store, VoiceItem{SessionID: "sess-1", Kind: "reply", At: recordStarted, Text: "The bridge is ready.",
				EventID: "evt-1", Target: "agent-1", Held: true})
			if !c.messageTime {
				unreadableTime(t, store, message)
			}
			words := addVoiceItem(t, store, c.said)
			if !c.wordsTime {
				unreadableTime(t, store, words)
			}
			endRecorded(t, store, "sess-1")
			if owed := owedNotices(t, store); len(owed) != c.want {
				t.Fatalf("the end queued %+v, want %d notices", owed, c.want)
			}
		})
	}
}
