package storage

import (
	"slices"
	"testing"
	"time"
)

// unreadableTime makes the stored time of voice_record row id one no read can
// parse, as a damaged row could hold.
func unreadableTime(t *testing.T, store *SQLiteStore, id int64) {
	t.Helper()
	if _, err := store.DB().Exec(`UPDATE voice_record SET at = 'not a time' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
}

// The rows a mark in TestTheEndOwesNoNoticeForAMessageMarkedSaid names.
const (
	replyRow = iota + 1
	saidRow
)

// TestTheEndOwesNoNoticeForAMessageMarkedSaid fails if the end's write, or the
// start's recovery of a meeting a crash left open, queues a notice for a held
// message the voice marked said (SetHeldSaid), or none for one it did not
// mark or marked and then unmarked. A mark asked for a row that is no reply
// marks nothing. The control is the message with no mark, which owes one
// notice.
func TestTheEndOwesNoNoticeForAMessageMarkedSaid(t *testing.T) {
	runParallel(t)
	for _, end := range []string{"end", "recovery"} {
		for _, c := range []struct {
			name  string
			marks [][]int64 // the ids SetHeldSaid is given, in order, by the row each names
			want  int
		}{
			{"control: no mark", nil, 1},
			{"the message marked said", [][]int64{{replyRow}}, 0},
			{"the message marked, then unmarked", [][]int64{{replyRow}, nil}, 1},
			{"the message unmarked, then marked", [][]int64{nil, {replyRow}}, 0},
			{"control: a mark asked only for a said row", [][]int64{{saidRow}}, 1},
		} {
			t.Run(end+"/"+c.name, func(t *testing.T) {
				store := newTestSQLiteStore(t)
				recordSessions(t, store, "sess-1")
				reply := holdReply(t, store, "sess-1", "agent-1", "evt-1")
				said := addVoiceItem(t, store, spokenItem("sess-1", "said", "The bridge is ready.", recordStarted.Add(time.Second), recordStarted.Add(time.Second)))
				rows := map[int64]int64{replyRow: reply, saidRow: said}
				for _, mark := range c.marks {
					var ids []int64
					for _, row := range mark {
						ids = append(ids, rows[row])
					}
					if err := store.SetHeldSaid("sess-1", ids); err != nil {
						t.Fatal(err)
					}
				}
				if end == "end" {
					endRecorded(t, store, "sess-1")
				} else if ids, err := store.RecoverStaleSessions(t.TempDir(), ""); err != nil || len(ids) != 1 {
					t.Fatalf("the recovery ended %v, %v; want the one meeting", ids, err)
				}
				if owed := owedNotices(t, store); len(owed) != c.want {
					t.Fatalf("the %s queued %+v, want %d notices", end, owed, c.want)
				}
				if held := heldKinds(t, store, "sess-1"); len(held) != 0 {
					t.Errorf("the %s left %v held", end, held)
				}
			})
		}
	}
}

// TestTheUnsaidHeldMessagesAreThoseAnEndWouldNotice fails if HeldReplies
// lists another set than the held messages the end's write queues a notice
// for unless they are marked: it lists a message marked said, with its mark,
// and one whose stored time cannot be read, with the reason and the zero
// time, so a bad row hides no message; it leaves out one the room heard, a
// message of a test session and one of another session. A mark of another
// session's message changes nothing.
func TestTheUnsaidHeldMessagesAreThoseAnEndWouldNotice(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	recordSessions(t, store, "sess-1", "sess-2")
	if err := store.CreateTestSession("test-1", recordStarted); err != nil {
		t.Fatal(err)
	}
	unsaid := holdReply(t, store, "sess-1", "agent-1", "evt-1")
	marked := holdReply(t, store, "sess-1", "agent-2", "evt-2")
	heard := holdReply(t, store, "sess-1", "agent-3", "evt-3")
	untimed := holdReply(t, store, "sess-1", "agent-4", "evt-4")
	holdReply(t, store, "test-1", "agent-5", "evt-5")
	holdReply(t, store, "sess-2", "agent-6", "evt-6")
	other := holdReply(t, store, "sess-2", "agent-7", "evt-7")
	if err := store.SetHeldSaid("sess-1", []int64{marked, other}); err != nil {
		t.Fatal(err)
	}
	if err := store.ClearHeldResult([]int64{heard}); err != nil {
		t.Fatal(err)
	}
	unreadableTime(t, store, untimed)
	replies, err := store.HeldReplies("sess-1")
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, reply := range replies {
		ids = append(ids, reply.ID)
		if reply.Said != (reply.ID == marked) {
			t.Errorf("message %d reads its mark as %v", reply.ID, reply.Said)
		}
		switch reply.ID {
		case unsaid:
			if !reply.At.Equal(recordStarted) || reply.AtErr != nil || reply.Text != "The bridge is ready." {
				t.Errorf("the unsaid message reads %+v, want its text and time", reply)
			}
		case untimed:
			if !reply.At.IsZero() || reply.AtErr == nil {
				t.Errorf("the message whose time cannot be read reads %+v, want the zero time and a reason", reply)
			}
		}
	}
	if want := []int64{unsaid, marked, untimed}; !slices.Equal(ids, want) {
		t.Fatalf("the held messages are %v, want %v", ids, want)
	}
	// The end queues a notice for exactly the messages listed unmarked, and
	// the other session's mark was not set.
	endRecorded(t, store, "sess-1")
	var targets []string
	for _, notice := range owedNotices(t, store) {
		targets = append(targets, notice.Target)
	}
	if want := []string{"agent-1", "agent-4"}; !slices.Equal(targets, want) {
		t.Errorf("the end queued notices to %v, want %v", targets, want)
	}
	endRecorded(t, store, "sess-2")
	if owed := owedNotices(t, store); !slices.ContainsFunc(owed, func(n UnheardNotice) bool { return n.Target == "agent-7" }) {
		t.Errorf("the other session's end queued %+v, want agent-7's notice", owed)
	}
}

// TestAMarkTheStoreRefusesReportsItsError fails if SetHeldSaid reports
// success when the store did not write the mark: the voice then tries again,
// or the end's notice stands. The control is the same mark on an open store.
func TestAMarkTheStoreRefusesReportsItsError(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	recordSessions(t, store, "sess-1")
	reply := holdReply(t, store, "sess-1", "agent-1", "evt-1")
	if err := store.SetHeldSaid("sess-1", []int64{reply}); err != nil {
		t.Fatalf("control: the mark on an open store: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.SetHeldSaid("sess-1", []int64{reply}); err == nil {
		t.Fatal("a mark on a closed store reported no error")
	}
}
