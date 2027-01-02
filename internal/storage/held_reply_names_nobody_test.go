package storage

import (
	"log/slog"
	"slices"
	"strings"
	"testing"
)

// heldReplyNamesNobodyLine is the message of the line the end writes for a
// held message that names nobody to tell, as a reader of the unit's journal
// greps for it. It is written out here, not read from the code, so a change
// of the line's form fails this test.
const heldReplyNamesNobodyLine = "the end clears a held message that names nobody to tell, so nobody is told that nobody heard it"

// TestAHeldReplyThatNamesNobodyIsLoggedAndQueuesNoNotice fails if the end's
// write queues a notice for a held message that names nobody to tell, or
// clears it with no line in the journal. Such a message is an event of
// Dispatch's the unit only follows, the one a person's answer to an ask the
// voice opened comes as: it names no Envoy session and no Dispatch delivery,
// so the unit cannot tell anyone that nobody heard it, and the journal is the
// only place that says so. The line names the session and the event, never
// the words. A held message with an agent to tell, in the same meeting, is
// the control: its notice is queued and no such line names it.
func TestAHeldReplyThatNamesNobodyIsLoggedAndQueuesNoNotice(t *testing.T) {
	// No runParallel: the journal is the process's default logger.
	store := newTestSQLiteStore(t)
	recordSessions(t, store, "sess-1")
	const nobody = "9a8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d"
	const words = "Thursday, Friday - either day works, but only after lunch."
	addVoiceItem(t, store, VoiceItem{SessionID: "sess-1", Kind: "reply", At: recordStarted, Text: words, EventID: nobody, Held: true})
	holdReply(t, store, "sess-1", "agent-1", "evt-agent")
	text, lines := journalOf(t, slog.LevelInfo)
	endRecorded(t, store, "sess-1")

	owed := owedNotices(t, store)
	if len(owed) != 1 || owed[0].Target != "agent-1" || owed[0].EventID != "evt-agent" {
		t.Fatalf("the store owes %+v, want only the agent's notice", owed)
	}
	if held := heldKinds(t, store, "sess-1"); len(held) != 0 {
		t.Fatalf("the end left %v held, want nothing", held)
	}
	found := lines(heldReplyNamesNobodyLine)
	if len(found) != 1 {
		t.Fatalf("%d lines %q in the journal, want one for the message that names nobody: %s", len(found), heldReplyNamesNobodyLine, text())
	}
	line := found[0]
	if line["session_id"] != "sess-1" || line["event_id"] != nobody {
		t.Errorf("the line names %v, want session sess-1 and event %s", line, nobody)
	}
	for key := range line {
		if !slices.Contains([]string{"event_id", "level", "message", "session_id", "timestamp"}, key) {
			t.Errorf("the line carries %q: %v; want only the session and the event", key, line)
		}
	}
	if strings.Contains(text(), "either day works") {
		t.Errorf("the journal holds the message's words: %s", text())
	}
}
