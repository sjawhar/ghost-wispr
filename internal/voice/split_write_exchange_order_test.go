package voice

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
)

// The two tests here are split shapes the round's own tests do not cover,
// written by the lane's second checker: a rest whose final owner started TWO
// exchanges after the one that holds the row, and one speech split THREE
// ways across two exchanges. Each sends the meeting's end at every point of
// the loop's writes, as the round's own B3 tests do.

// TestARestWhoseFinalOwnerIsTwoExchangesLaterIsOneWrite is
// TestARestWhoseFinalOwnerIsInALaterExchangeIsOneWrite with the final owner
// started in the THIRD exchange of the talk, not the second: the walk
// prepareSplitRestLocked makes over the talk's exchanges must find the rest
// wherever it moved, not only one exchange on. The end after the loop's
// first write must still find the message's words in a row.
func TestARestWhoseFinalOwnerIsTwoExchangesLaterIsOneWrite(t *testing.T) {
	const arrival, owner = uint64(907), uint64(909)
	for _, point := range []string{afterFirstWrite, beforeFirstWrite, afterEveryWrite} {
		t.Run(point, func(t *testing.T) {
			store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
			recordMeeting(t, store, "sess-1")
			cut := &endBetweenWritesStore{SQLiteStore: store, point: point}
			r := newLoopRig(t, true, func(c *LoopConfig, _ *loopRig) {
				c.Recorder = cut
				c.Red = func() bool { return true }
			})
			c := r.wake("check the bridge")
			r.l.mu.Lock()
			tk := r.l.ex.talk
			r.l.mu.Unlock()
			if err := r.l.Deliver(context.Background(), &envoy.Message{EventID: "evt-1", SourceSession: "agent-1", Text: "The bridge is ready.", IssuedAt: r.clock.Now()}); err != nil {
				t.Fatal(err)
			}
			r.clock.Advance(time.Second)
			c.send(TalkEvent{Kind: SpeechStarted, Speech: arrival})
			c.send(TalkEvent{Kind: Said, Speech: arrival, Fragment: "a", Text: "One moment. "})
			c.send(TalkEvent{Kind: Said, Speech: arrival, Fragment: "b", Text: "The bridge is ready."})
			c.send(TalkEvent{Kind: SpeechEnded, Speech: arrival})
			c.barrier(t)
			r.quietPastWork()
			drainRecord(t, r)
			first := saidRowsOfSession(t, store)
			// Two more exchanges of the same talk, so the final owner's is
			// two on from the one that holds the row.
			var startAt time.Time
			for want := 2; want <= 3; want++ {
				r.hear("Wispr, another question", true)
				eventually(t, "exchange of the kept talk", func() bool {
					r.l.mu.Lock()
					defer r.l.mu.Unlock()
					return r.l.ex != nil && r.l.ex.n == want
				})
				r.l.mu.Lock()
				onTalk := r.l.ex.talk == tk
				startAt = r.clock.Now()
				r.l.mu.Unlock()
				if !onTalk {
					t.Fatalf("control: exchange %d left the kept talk; rows %q", want, first)
				}
				if want < 3 {
					r.quietPastWork()
					drainRecord(t, r)
				}
			}
			c.send(TalkEvent{Kind: SpeechStarted, Speech: owner, At: startAt})
			c.barrier(t)

			release := c.gate(func(g chan struct{}) { c.closeGate = g })
			defer release()
			r.closeGate()
			r.l.BeforeSessionEnd("sess-1")
			before := saidRowsOfSession(t, store)
			whole := false
			for _, row := range before {
				whole = whole || strings.HasPrefix(row, "One moment. The bridge is ready./")
			}
			if !whole {
				t.Fatalf("control: the record does not hold the whole answer after the end's wait: %q", before)
			}
			ended := make(chan error, 1)
			cut.end = func() { ended <- store.EndSession("sess-1", loopBase.Add(time.Hour), "", "") }
			cut.mu.Lock()
			cut.armed = true
			cut.mu.Unlock()
			c.send(TalkEvent{Kind: Delivered, Speech: arrival, Fragments: []string{"a"}, Outcome: OutcomeUnknown})
			c.send(TalkEvent{Kind: Delivered, Speech: owner, Fragments: []string{"b"}, Outcome: OutcomeUnknown})
			release()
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
			after := saidRowsOfSession(t, store)
			t.Logf("rows before %q; the loop wrote %q; said rows after: %q; the store owes %d notices, want 0", before, cut.wrote, after, len(owed))
			moved := false
			for _, row := range after {
				moved = moved || row == "The bridge is ready./delivery_unknown@3"
			}
			if !moved {
				t.Errorf("control: the rest did not move to exchange 3: %q", after)
			}
			if len(owed) != 0 {
				t.Errorf("the store owes %d notices for a message the voice said, want 0", len(owed))
			}
		})
	}
}

// TestOneSpeechSplitThreeWaysAcrossTwoExchangesIsOneWrite splits one
// speech's three fragments three ways: the first stays in the exchange that
// holds the row, the second moves to a later exchange under a final owner
// that started there, and the third stays behind under the arrival speech
// but with an outcome of its own. The message's words are in the fragment
// that moves. Every row the shortening needs, in whichever exchange keeps
// it, must be in the shortening's own write.
func TestOneSpeechSplitThreeWaysAcrossTwoExchangesIsOneWrite(t *testing.T) {
	const arrival, owner = uint64(907), uint64(908)
	for _, point := range []string{afterFirstWrite, beforeFirstWrite, afterEveryWrite} {
		t.Run(point, func(t *testing.T) {
			store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
			recordMeeting(t, store, "sess-1")
			cut := &endBetweenWritesStore{SQLiteStore: store, point: point}
			r := newLoopRig(t, true, func(c *LoopConfig, _ *loopRig) {
				c.Recorder = cut
				c.Red = func() bool { return true }
			})
			c := r.wake("check the bridge")
			r.l.mu.Lock()
			tk := r.l.ex.talk
			r.l.mu.Unlock()
			if err := r.l.Deliver(context.Background(), &envoy.Message{EventID: "evt-1", SourceSession: "agent-1", Text: "The bridge is ready.", IssuedAt: r.clock.Now()}); err != nil {
				t.Fatal(err)
			}
			r.clock.Advance(time.Second)
			c.send(TalkEvent{Kind: SpeechStarted, Speech: arrival})
			c.send(TalkEvent{Kind: Said, Speech: arrival, Fragment: "a", Text: "One moment. "})
			c.send(TalkEvent{Kind: Said, Speech: arrival, Fragment: "b", Text: "The bridge is ready."})
			c.send(TalkEvent{Kind: Said, Speech: arrival, Fragment: "c", Text: " Anything else?"})
			c.send(TalkEvent{Kind: SpeechEnded, Speech: arrival})
			c.barrier(t)
			r.quietPastWork()
			drainRecord(t, r)
			first := saidRowsOfSession(t, store)
			r.hear("Wispr, another question", true)
			eventually(t, "second exchange", r.exchangeOpen)
			r.l.mu.Lock()
			ex2, n2 := r.l.ex, 0
			onTalk := ex2 != nil && ex2.talk == tk
			if ex2 != nil {
				n2 = ex2.n
			}
			startAt := r.clock.Now()
			r.l.mu.Unlock()
			if !onTalk || n2 != 2 {
				t.Fatalf("control: second exchange %d on the kept talk %v, want exchange 2 on it; rows %q", n2, onTalk, first)
			}
			c.send(TalkEvent{Kind: SpeechStarted, Speech: owner, At: startAt})
			c.barrier(t)

			release := c.gate(func(g chan struct{}) { c.closeGate = g })
			defer release()
			r.closeGate()
			r.l.BeforeSessionEnd("sess-1")
			before := saidRowsOfSession(t, store)
			whole := false
			for _, row := range before {
				whole = whole || strings.HasPrefix(row, "One moment. The bridge is ready. Anything else?/")
			}
			if !whole {
				t.Fatalf("control: the record does not hold the whole answer after the end's wait: %q", before)
			}
			ended := make(chan error, 1)
			cut.end = func() { ended <- store.EndSession("sess-1", loopBase.Add(time.Hour), "", "") }
			cut.mu.Lock()
			cut.armed = true
			cut.mu.Unlock()
			// Three runs: "a" stays under the arrival, "b" moves to
			// exchange 2 under its final owner, "c" stays behind with an
			// outcome of its own.
			c.send(TalkEvent{Kind: Delivered, Speech: arrival, Fragments: []string{"a"}, Outcome: OutcomeUnknown})
			c.send(TalkEvent{Kind: Delivered, Speech: owner, Fragments: []string{"b"}, Outcome: OutcomeUnknown})
			c.send(TalkEvent{Kind: Delivered, Speech: arrival, Fragments: []string{"c"}, Outcome: OutcomeConfirmed})
			release()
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
			after := saidRowsOfSession(t, store)
			t.Logf("rows before %q; the loop wrote %q; said rows after: %q; the store owes %d notices, want 0", before, cut.wrote, after, len(owed))
			moved := false
			for _, row := range after {
				moved = moved || row == "The bridge is ready./delivery_unknown@2"
			}
			if !moved {
				t.Errorf("control: the rest did not move to exchange 2: %q", after)
			}
			if len(owed) != 0 {
				t.Errorf("the store owes %d notices for a message the voice said, want 0", len(owed))
			}
		})
	}
}

// TestARestWhoseFinalOwnerIsInAnEarlierExchangeIsOneWrite is the shape the
// round's own tests leave out: the row lives in the LATER exchange and the
// rest moves BACK to an earlier one, which a speech that started there
// takes (talk.speechStartedLocked maps a speech to the exchange its start
// lies in, and a close names it as the final owner). A close flushes the
// talk's exchanges in their own order (closeTalkLocked), so the earlier
// exchange is flushed before the one that holds the row. The claim under
// test is that the shortening and the row the rest needs are ONE write,
// however the close cuts the run.
func TestARestWhoseFinalOwnerIsInAnEarlierExchangeIsOneWrite(t *testing.T) {
	const arrival, owner = uint64(907), uint64(905)
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	recordMeeting(t, store, "sess-1")
	cut := &endBetweenWritesStore{SQLiteStore: store, point: afterEveryWrite}
	r := newLoopRig(t, true, func(c *LoopConfig, _ *loopRig) {
		c.Recorder = cut
		c.Red = func() bool { return true }
	})
	c := r.wake("check the bridge")
	r.l.mu.Lock()
	tk := r.l.ex.talk
	r.l.mu.Unlock()
	// A speech that starts in exchange 1: a later Delivered naming it as
	// the final owner moves that fragment back here.
	c.send(TalkEvent{Kind: SpeechStarted, Speech: owner})
	c.send(TalkEvent{Kind: SpeechEnded, Speech: owner})
	c.barrier(t)
	r.quietPastWork()
	drainRecord(t, r)
	r.hear("Wispr, another question", true)
	eventually(t, "second exchange", func() bool {
		r.l.mu.Lock()
		defer r.l.mu.Unlock()
		return r.l.ex != nil && r.l.ex.n == 2
	})
	r.l.mu.Lock()
	onTalk := r.l.ex.talk == tk
	startAt := r.clock.Now()
	r.l.mu.Unlock()
	if !onTalk {
		t.Fatal("control: the second exchange left the kept talk")
	}
	if err := r.l.Deliver(context.Background(), &envoy.Message{EventID: "evt-1", SourceSession: "agent-1", Text: "The bridge is ready.", IssuedAt: r.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	r.clock.Advance(time.Second)
	c.send(TalkEvent{Kind: SpeechStarted, Speech: arrival, At: startAt})
	c.send(TalkEvent{Kind: Said, Speech: arrival, Fragment: "a", Text: "One moment. "})
	c.send(TalkEvent{Kind: Said, Speech: arrival, Fragment: "b", Text: "The bridge is ready."})
	c.send(TalkEvent{Kind: SpeechEnded, Speech: arrival})
	c.barrier(t)

	release := c.gate(func(g chan struct{}) { c.closeGate = g })
	defer release()
	r.closeGate()
	r.l.BeforeSessionEnd("sess-1")
	before := saidRowsOfSession(t, store)
	whole := false
	for _, row := range before {
		whole = whole || strings.HasPrefix(row, "One moment. The bridge is ready./")
	}
	if !whole {
		t.Fatalf("control: the record does not hold the whole answer in exchange 2 after the end's wait: %q", before)
	}
	ended := make(chan error, 1)
	cut.end = func() { ended <- store.EndSession("sess-1", loopBase.Add(time.Hour), "", "") }
	cut.mu.Lock()
	cut.armed = true
	cut.mu.Unlock()
	c.send(TalkEvent{Kind: Delivered, Speech: arrival, Fragments: []string{"a"}, Outcome: OutcomeUnknown})
	c.send(TalkEvent{Kind: Delivered, Speech: owner, Fragments: []string{"b"}, Outcome: OutcomeUnknown})
	release()
	drainRecord(t, r)
	waitForLoopWrites(t, cut)
	cut.end()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("control: the end's write never ran")
	}
	drainRecord(t, r)
	owed := owedNotices(t, store)
	after := saidRowsOfSession(t, store)
	cut.mu.Lock()
	wrote := append([]string(nil), cut.wrote...)
	cut.mu.Unlock()
	t.Logf("rows before %q; the loop wrote %q; said rows after: %q; the store owes %d notices", before, wrote, after, len(owed))
	moved := false
	for _, row := range after {
		moved = moved || row == "The bridge is ready./delivery_unknown@1"
	}
	if !moved {
		t.Fatalf("control: the rest did not move back to exchange 1: %q", after)
	}
	split := false
	for _, w := range wrote {
		split = split || strings.HasPrefix(w, "split:")
	}
	if !split {
		t.Errorf("the loop wrote the split as %q: the shortening and the row the rest needs are not one write when the final owner's exchange comes before the row's", wrote)
	}
	if len(owed) != 0 {
		t.Errorf("the store owes %d notices for a message the voice said, want 0", len(owed))
	}
}
