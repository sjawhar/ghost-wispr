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

// endBetweenWritesStore is the loop's record with a point at which the
// meeting's own end writes: before the write that shortens a said row, after
// it, or after the write that stores the rest of its words as a row of their
// own. The store has one connection, so the end's write runs between two of
// the loop's writes, never inside one.
type endBetweenWritesStore struct {
	*storage.SQLiteStore
	mu    sync.Mutex
	armed bool
	point string
	end   func()
	wrote []string
}

func (s *endBetweenWritesStore) at(point, what string) {
	s.mu.Lock()
	run := s.armed && s.point == point
	if s.armed && what != "" {
		s.wrote = append(s.wrote, what)
	}
	if run {
		s.armed = false
	}
	s.mu.Unlock()
	if run {
		s.end()
	}
}

func (s *endBetweenWritesStore) SetVoiceDelivery(id int64, text, status string, held bool, exchange int, speech uint64, from, to time.Time) (bool, error) {
	s.at("before the row is shortened", "")
	changed, err := s.SQLiteStore.SetVoiceDelivery(id, text, status, held, exchange, speech, from, to)
	s.at("between the two writes", "shorten to "+text)
	return changed, err
}

func (s *endBetweenWritesStore) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	id, inserted, err := s.SQLiteStore.AddVoiceItem(item)
	if item.Kind == "said" {
		s.at("after the rest is stored", "insert "+item.Text)
	}
	return id, inserted, err
}

// TestAMessageTheVoiceSaidGetsNoNoticeWhenTheEndWritesBetweenTheRowsOfASplit
// fails if an agent is told nobody heard a message the voice said, because
// the meeting's end wrote while the loop was splitting the row that holds
// the words. The message came first and the voice said it in the second
// fragment of one speech. The end waited for the loop (BeforeSessionEnd
// returned, and the record holds the whole answer), and then the closing
// voice decides each fragment alone, as a close does: the loop shortens the
// stored row and stores the rest as a row of its own. While those are two
// writes, an end between them sees the message's words in no row at all. The
// controls are the same schedule with the end's write before and after both,
// and each of the three with a message the voice never said, which owes its
// notice. Ported from the red team's probe at bc1cabe5.
func TestAMessageTheVoiceSaidGetsNoNoticeWhenTheEndWritesBetweenTheRowsOfASplit(t *testing.T) {
	points := []string{"before the row is shortened", "between the two writes", "after the rest is stored"}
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
				t.Logf("the loop wrote %q up to the end; the store owes %d notices, want %d", cut.wrote, len(owed), want)
				if len(owed) != want {
					t.Errorf("the store owes %d notices, want %d", len(owed), want)
				}
			})
		}
	}
}
