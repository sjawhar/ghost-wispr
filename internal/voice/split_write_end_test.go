package voice

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// endBetweenWritesStore is the loop's record with the meeting's own end
// written at a chosen point among the loop's own writes: before the first
// write it makes once the store is armed, or after it. The store has one
// connection, so the end's write runs between two of the loop's writes,
// never inside one.
type endBetweenWritesStore struct {
	*storage.SQLiteStore
	mu     sync.Mutex
	armed  bool
	point  string
	end    func()
	writes int
	wrote  []string
}

// at runs the end at point, once.
func (s *endBetweenWritesStore) at(point string) {
	s.mu.Lock()
	run := s.armed && s.point == point
	if run {
		s.armed = false
	}
	s.mu.Unlock()
	if run {
		s.end()
	}
}

// after counts one write of the loop, once the test has armed the store,
// and runs the end after the first of them when that is the point.
func (s *endBetweenWritesStore) after(what string) {
	s.mu.Lock()
	if !s.armed {
		s.mu.Unlock()
		return
	}
	s.writes++
	first := s.writes == 1
	s.wrote = append(s.wrote, what)
	s.mu.Unlock()
	if first {
		s.at(afterFirstWrite)
	}
}

func (s *endBetweenWritesStore) SetVoiceDelivery(id int64, text, status string, held bool, exchange int, speech uint64, from, to time.Time) (bool, error) {
	s.at(beforeFirstWrite)
	changed, err := s.SQLiteStore.SetVoiceDelivery(id, text, status, held, exchange, speech, from, to)
	s.after("shorten to " + text)
	return changed, err
}

func (s *endBetweenWritesStore) SetVoiceItemText(id int64, text string) error {
	s.at(beforeFirstWrite)
	err := s.SQLiteStore.SetVoiceItemText(id, text)
	s.after("rewrite to " + text)
	return err
}

//nolint:gocritic // hugeParam: Recorder's contract passes the row by value.
func (s *endBetweenWritesStore) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	if item.Kind == "said" {
		s.at(beforeFirstWrite)
	}
	id, inserted, err := s.SQLiteStore.AddVoiceItem(item)
	if item.Kind == "said" {
		s.after("insert " + item.Text)
	}
	return id, inserted, err
}

//nolint:gocritic // hugeParam: Recorder's contract passes the change by value.
func (s *endBetweenWritesStore) SplitSaidRow(change storage.SaidRowChange, rest []storage.VoiceItem) (bool, []storage.VoiceItemInsert, error) {
	s.at(beforeFirstWrite)
	changed, added, err := s.SQLiteStore.SplitSaidRow(change, rest)
	s.after("split: shorten to " + change.Text + ", then insert the rest")
	return changed, added, err
}

// waitForLoopWrites waits until the loop has made a write of a said row
// since the store was armed. The control "after every write of the loop"
// runs the meeting's end after the loop's writes; without this wait it can
// run before any of them, and then it passes while saying nothing.
func waitForLoopWrites(t *testing.T, cut *endBetweenWritesStore) {
	t.Helper()
	eventually(t, "the loop's own writes of the split", func() bool {
		cut.mu.Lock()
		defer cut.mu.Unlock()
		return len(cut.wrote) > 0
	})
}

// The points at which the meeting's end writes. "After the loop's first
// write" is the point that decides this test: while a split is two writes
// it falls between them, and the message's words are then in no row. The
// other two are controls, where the record holds the whole answer or both
// rows of the split.
const (
	beforeFirstWrite = "the end writes before the loop's first write"
	afterFirstWrite  = "the end writes after the loop's first write"
	afterEveryWrite  = "control: the end writes after every write of the loop"
)

// TestAMessageTheVoiceSaidGetsNoNoticeWhenTheEndWritesBetweenTheRowsOfASplit
// fails if an agent is told nobody heard a message the voice said, because
// the meeting's end wrote while the loop was splitting the row that holds
// the words. The message came first and the voice said it in the second
// fragment of one speech. The end waited for the loop (BeforeSessionEnd
// returned, and the record holds the whole answer), and then the closing
// voice decides each fragment alone, as a close does: the loop shortens the
// row it stored and stores the rest of the words as a row of their own.
// While those are two writes, the end between them finds the message's
// words in no row at all; as one write there is no moment between them.
// The controls are the same schedule with the end's write before the loop's
// writes and after all of them, and each of the three with a message the
// voice never said, which owes its notice. Ported from the red team's probe
// at bc1cabe5.
func TestAMessageTheVoiceSaidGetsNoNoticeWhenTheEndWritesBetweenTheRowsOfASplit(t *testing.T) {
	points := []string{beforeFirstWrite, afterFirstWrite, afterEveryWrite}
	for _, said := range []bool{true, false} {
		for _, point := range points {
			name := point
			second, want := "The bridge is ready.", 0
			if !said {
				name, second, want = "control: the voice never said it/"+point, "I am still looking.", 1
			}
			t.Run(name, func(t *testing.T) {
				store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
				recordMeeting(t, store, "sess-1")
				cut := &endBetweenWritesStore{SQLiteStore: store, point: point}
				r := newLoopRig(t, true, func(c *LoopConfig, _ *loopRig) {
					c.Recorder = cut
					c.Red = func() bool { return true }
				})
				c := r.wake("check the bridge")
				if err := r.l.Deliver(context.Background(), &envoy.Message{EventID: "evt-1", SourceSession: "agent-1", Text: "The bridge is ready.", IssuedAt: r.clock.Now()}); err != nil {
					t.Fatal(err)
				}
				r.clock.Advance(time.Second)
				const speech = 907
				c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
				c.send(TalkEvent{Kind: Said, Speech: speech, Fragment: "a", Text: "One moment. "})
				c.send(TalkEvent{Kind: Said, Speech: speech, Fragment: "b", Text: second})
				c.barrier(t)

				// A pause: the gate's close ends the exchange and writes its
				// row; the voice's close waits, as for the server's last word.
				release := c.gate(func(g chan struct{}) { c.closeGate = g })
				defer release()
				r.closeGate()
				r.l.BeforeSessionEnd("sess-1")
				before, err := store.VoiceItems("sess-1")
				if err != nil {
					t.Fatal(err)
				}
				whole := false
				for i := range before {
					whole = whole || before[i].Kind == "said" && before[i].Text == "One moment. "+second
				}
				if !whole {
					t.Fatalf("control: the record does not hold the whole answer after the end's wait: %+v", before)
				}
				ended := make(chan error, 1)
				cut.end = func() { ended <- store.EndSession("sess-1", loopBase.Add(time.Hour), "", "") }
				cut.mu.Lock()
				cut.armed = true
				cut.mu.Unlock()
				for _, fragment := range []string{"a", "b"} {
					c.send(TalkEvent{Kind: Delivered, Speech: speech, Fragments: []string{fragment}, Outcome: OutcomeUnknown})
				}
				release() // the voice's events end, and the loop writes its decisions
				if point == afterEveryWrite {
					drainRecord(t, r)
					waitForLoopWrites(t, cut)
					cut.end()
				}
				select {
				case err := <-ended:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("control: the end's write never ran at this point")
				}
				drainRecord(t, r)
				owed := owedNotices(t, store)
				t.Logf("the loop wrote %q; the store owes %d notices, want %d", cut.wrote, len(owed), want)
				if len(owed) != want {
					t.Errorf("the store owes %d notices, want %d", len(owed), want)
				}
			})
		}
	}
}
