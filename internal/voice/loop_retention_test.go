package voice

import (
	"context"
	"fmt"
	"runtime"
	"testing"
	"time"
	"weak"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// TestEndedLoopExchangesAreNotKeptByTheirStoppedTimers fails if a timer the
// loop stopped, the quiet of an exchange or the check or cap of a talk, keeps
// an exchange that ended, or its talk once gone, reachable. The runtime keeps
// a stopped timer in its P's heap, its function with it, until the timer
// reaches the heap's head, a quarter of the heap's timers are stopped ones,
// or a timer's change makes it scan the heap (INFRA-1027, weakly). The test
// clock keeps every timer stopped before it ran, as Go's runtime may; the
// talk's cap, due two minutes after its exchange ended, is one of them. The
// fake voice keeps each conversation, and the fake function set each call and
// each talk's act hooks: the test drops them, so that what remains is the loop's. A call's
// Talk, which the function set can keep, does not keep its exchange either.
func TestEndedLoopExchangesAreNotKeptByTheirStoppedTimers(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, false, nil)
	r.clock.KeepStopped()
	const exchanges = 4
	var exs []weak.Pointer[loopExchange]
	var talks []weak.Pointer[talk]
	var said []func(int) tools.Talk
	for range exchanges {
		c := r.wake("what is happening?")
		c.call(t, "c1", r.clock.Now())
		said = append(said, r.tools.waitRun(t).Talk)
		r.l.mu.Lock()
		ex := r.l.ex
		tk := ex.talk
		r.l.mu.Unlock()
		exs, talks = append(exs, weak.Make(ex)), append(talks, weak.Make(tk))
		r.endExchange()
		eventually(t, "the exchange's session to close", c.isClosed)
		eventually(t, "the exchange's talk to be gone", func() bool {
			r.l.mu.Lock()
			defer r.l.mu.Unlock()
			return tk.isGone && r.l.ex == nil
		})
	}
	kept := r.clock.Kept()
	if kept < exchanges {
		t.Fatalf("control: the test clock kept %d stopped timers for %d exchanges", kept, exchanges)
	}
	r.tools.mu.Lock()
	r.tools.runs, r.tools.ctxs = nil, map[string]context.Context{}
	r.tools.mu.Unlock()
	n := reachable(r, func() (n int) {
		for i := range exs {
			if exs[i].Value() != nil {
				n++
			}
			if talks[i].Value() != nil {
				n++
			}
		}
		return n
	})
	for i, read := range said {
		if read == nil {
			t.Fatalf("the call of exchange %d has no Talk", i+1)
		}
		if lines := read(i + 1).Lines; len(lines) == 0 || lines[0] != (tools.Line{Seq: lines[0].Seq, Exchange: i + 1, Speaker: tools.SpeakerRoom, Words: "Wispr, what is happening?"}) {
			t.Errorf("Talk of ended exchange %d is %+v", i+1, lines)
		}
	}
	if n != 0 {
		t.Errorf("%d of %d ended exchanges and gone talks still reachable %v after, through %d stopped timers", n, 2*exchanges, testWait, kept)
	}
}

// reachable drops the fake voice's own list of conversations and counts what
// alive still finds of r's loop, which the collector has testWait to free.
func reachable(r *loopRig, alive func() int) int {
	r.voice.mu.Lock()
	r.voice.talks = nil
	r.voice.mu.Unlock()
	runtime.GC()
	n := alive()
	for deadline := time.Now().Add(testWait); n != 0 && time.Now().Before(deadline); n = alive() {
		time.Sleep(10 * time.Millisecond)
		runtime.GC()
	}
	runtime.KeepAlive(r)
	return n
}

// A gone conversation that the loop keeps for an answer that waits for a start is
// let go with that answer, and not only when its limit's timer runs. One that a
// pause or the shutdown closes is not kept at all. No timer keeps it, one that was
// stopped included: the test clock keeps each of those. An answer that is recorded
// before its delivery was decided is the exception: the loop holds it until its
// late words settled (settling) and a wake in a later recording session, which
// forgets its notes (wakeCutsLocked).
//
// A settle timer that holds the words fails each undecided case that stops it: all
// but "it is recorded" and "its limit passes", where it has run before. A hold by
// every timer of the loop fails all cases.
func TestAConversationKeptForAStartIsLetGoWithItsAnswer(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name string
		open bool // the conversation is still open then
		do   func(*loopRig)
		// undecided ends what else holds an answer that was not decided.
		undecided func(*loopRig)
	}{
		{name: "it is recorded", do: func(r *loopRig) { r.startSession("sess-1") }, undecided: func(r *loopRig) {
			r.clock.Advance(loopSaidSettle)
			r.startSession("sess-2")
			r.wake("is anyone there?")
		}},
		{name: "it is recorded and its session deleted", do: func(r *loopRig) {
			r.startSession("sess-1")
			r.l.SessionsDeleted([]string{"sess-1"})
		}},
		{name: "its limit passes", do: func(r *loopRig) { r.clock.Advance(loopIdleClose) }},
		{name: "a pause drops it", do: (*loopRig).closeGate},
		{name: "a pause drops it as it closes the conversation", open: true, do: (*loopRig).closeGate},
		{name: "the mute button drops it", do: func(r *loopRig) { r.l.Stop("Jabra button") }},
		{name: "its session is deleted", do: func(r *loopRig) {
			r.setSession("sess-1")
			r.setSession("")
			r.l.SessionsDeleted([]string{"sess-1"})
		}},
		{name: "the shutdown drops it", do: func(r *loopRig) { r.l.Close() }},
		{name: "the shutdown drops it as it closes the conversation", open: true, do: func(r *loopRig) { r.l.Close() }},
	} {
		for _, decided := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/decided %v", tc.name, decided), func(t *testing.T) {
				r, _, c := waitingRig(t, true, decided)
				r.clock.KeepStopped()
				w, gone := weakTalk(r.talkOf(t, c))
				if !tc.open {
					c.endEvents()
					eventually(t, "the conversation gone", r.noTalks)
					r.l.mu.Lock()
					kept := len(r.l.unstarted)
					r.l.mu.Unlock()
					if kept != 1 {
						t.Fatalf("control: the loop keeps %d gone conversations, want 1", kept)
					}
				}
				tc.do(r)
				<-gone
				r.l.mu.Lock()
				closed := r.l.closed
				r.l.mu.Unlock()
				if !closed { // the shutdown ends the record's queue itself
					drainRecord(t, r)
				}
				if tc.undecided != nil && !decided {
					tc.undecided(r)
				}
				if reachable(r, func() int {
					if w.Value() != nil {
						return 1
					}
					return 0
				}) != 0 {
					t.Errorf("the conversation is still reachable %v after its answer went", testWait)
				}
			})
		}
	}
}

// The words of a conversation that is gone are written loopSaidSettle after the
// last of them was decided, as those of an open one are, when the write at its
// close failed. Only the loop's settling keeps them until then, also while the timer
// waits again for a later decision: a timer holds what it runs on weakly, and writes
// nothing for an exchange that is not in settling. The control takes the exchange out
// of it: the collector frees the conversation, and the words stay unwritten.
func TestTheWordsOfAGoneConversationAreStillWritten(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name   string
		again  bool // a decision comes while the timer waits
		letGo  bool
		stored string
	}{
		{"the timer waits once", false, false, " XYZ"},
		{"the timer waits again", true, false, " XYZ"},
		{"control: settling lets go of them", false, true, "XYZ"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &writeFailRecorder{}
			r, _, c := lateAnswerRigOver(t, true, func(h *heldRecorder) Recorder {
				rec.heldRecorder = h
				return rec
			})
			said := func() string {
				rows := rec.all()
				return rows[len(rows)-1].Text
			}
			keys := sayUndecided(t, c, 741, "Posted", " ", "XYZ")
			decide(t, r, c, OutcomeHeld, keys[2])
			if got := said(); got != "XYZ" {
				t.Fatalf("with its conversation open, the last row holds %q, want the decided word", got)
			}
			// The space before the word gets no row of its own, so it goes to the word's.
			rec.failText.Store(true)
			for i, outcome := range []Outcome{OutcomeConfirmed, OutcomeUnknown} {
				if i == 1 && tc.again {
					r.clock.Advance(loopSaidSettle / 2)
				}
				if !c.send(TalkEvent{Kind: Delivered, Fragments: keys[i : i+1], Outcome: outcome}) {
					t.Fatal("the loop did not take the decision")
				}
			}
			w, _ := weakTalk(r.talkOf(t, c))
			c.endEvents()
			eventually(t, "the conversation gone", r.noTalks)
			drainRecord(t, r)
			if got, failed := said(), rec.failed.Load(); got != "XYZ" || failed != 2 {
				t.Fatalf("control: after the close the last row holds %q and %d writes failed, want %q and both tries", got, failed, "XYZ")
			}
			r.l.mu.Lock()
			settling := len(r.l.settling)
			r.l.mu.Unlock()
			if settling != 1 {
				t.Fatalf("settling keeps %d exchanges of the gone conversation, want 1", settling)
			}
			rec.failText.Store(false)
			if tc.letGo {
				r.l.mu.Lock()
				clear(r.l.settling)
				r.l.mu.Unlock()
				if reachable(r, func() int {
					if w.Value() != nil {
						return 1
					}
					return 0
				}) != 0 {
					t.Errorf("control: the conversation is still reachable %v after settling let go of it", testWait)
				}
			}
			r.clock.Advance(loopSaidSettle)
			drainRecord(t, r)
			if got := said(); got != tc.stored {
				t.Errorf("the last row holds %q, want %q", got, tc.stored)
			}
		})
	}
}

// weakTalk is tk, not kept, and its channel that closes as it is gone.
func weakTalk(tk *talk) (w weak.Pointer[talk], gone <-chan struct{}) { return weak.Make(tk), tk.gone }

// A pause leaves no word of a conversation that had no session: not in its
// exchanges, which wait to write them, and not in the notes for the next wake. So
// it is for an answer that waited, also when another conversation takes the next
// start before this one is gone, and for words that the room heard. The control:
// the voice turned off and on, which keeps the answer.
func TestAPauseLeavesNoWordSaidWithNoSession(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name string
		do   func(t *testing.T, r *loopRig, c *fakeTalk, keys []string)
		kept bool
	}{
		{"its close outlasts the next start", func(t *testing.T, r *loopRig, c *fakeTalk, _ []string) {
			closed := c.gate(func(g chan struct{}) { c.closeGate = g })
			r.closeGate()
			openAnother(t, r, true)
			r.startSession("sess-1")
			closed()
		}, false},
		{"the room heard it after a wake", func(t *testing.T, r *loopRig, c *fakeTalk, keys []string) {
			goAhead(t, r, c, true)
			decide(t, r, c, OutcomeConfirmed, keys...)
			r.closeGate()
		}, false},
		{"the room just heard it", func(t *testing.T, r *loopRig, c *fakeTalk, keys []string) {
			c.send(TalkEvent{Kind: Delivered, Fragments: keys, Outcome: OutcomeConfirmed})
			c.barrier(t)
			r.closeGate()
		}, false},
		{"control: the voice off and on", func(_ *testing.T, r *loopRig, _ *fakeTalk, _ []string) {
			r.setEnabled(false)
			r.setEnabled(true)
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, c := lateAnswerRig(t, true, noSession)
			keys := sayUndecided(t, c, 3301, unboundAnswer)
			tk := r.talkOf(t, c)
			tc.do(t, r, c, keys)
			<-tk.gone
			r.l.mu.Lock()
			defer r.l.mu.Unlock()
			var left []string
			for _, ex := range tk.exchanges {
				for _, said := range ex.said {
					left = append(left, "said: "+said.joined())
				}
				if r.l.settling[ex] != nil {
					left = append(left, "a timer that writes it")
				}
			}
			for session, cut := range r.l.cutNotes {
				for f := range cut {
					if tk.fragments[f.key] == f {
						left = append(left, fmt.Sprintf("a note of %+v: %s", session, f.text))
					}
				}
			}
			if kept := len(left) > 0; kept != tc.kept {
				t.Errorf("the loop holds %q of the conversation, want some: %v", left, tc.kept)
			}
		})
	}
}

// A delete reaches the exchanges of the conversations that are left. One that
// is gone can leave its exchange with the loop, until its late words are written
// (settling), so the close forgets what the room said in it: the finals, and an
// interim that no final ended, with its line. The control: until the close, the
// exchange holds both.
func TestADeleteLeavesNoWordsOfAGoneConversation(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, func(cfg *LoopConfig, r *loopRig) { cfg.Recorder = &heldRecorder{fakeLoopRecorder: r.rec} })
	c := r.wake("post a note on XYZ-37")
	c.barrier(t) // wake returns before the loop has the conversation
	c.toldAtOpen(t)
	r.hear("about the kestrel", false)
	kept := func(ex *loopExchange) (words string, line bool) {
		words, _, _ = ex.heardText()
		return words, ex.heard != nil
	}
	r.l.mu.Lock()
	words, line := kept(r.l.ex)
	r.l.mu.Unlock()
	if words != "Wispr, post a note on XYZ-37 about the kestrel" || !line {
		t.Fatalf("control: the open exchange holds %q, and the interim's line %v", words, line)
	}
	c.setPending(1)
	r.quietPastWork()
	sayUndecided(t, c, 741, "Posted")
	c.endEvents()
	eventually(t, "the conversation gone", r.noTalks)
	r.l.SegmentsDeleted("sess-1")
	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	if len(r.l.settling) != 1 {
		t.Fatalf("control: settling keeps %d exchanges of the gone conversation, want 1", len(r.l.settling))
	}
	for ex := range r.l.settling {
		if words, line := kept(ex); words != "" || line {
			t.Errorf("after the delete the exchange holds %q, and an interim's line %v", words, line)
		}
	}
}

// The loop's notes for the next wake hold no word of a deleted session, whether
// the conversation that left the word undecided is gone at the deletion or still
// closes, whether its words were written by then, and whether the loop knows by
// then that the session started. The controls: nothing is deleted.
func TestADeletedSessionLeavesNoNoteOfItsWords(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name            string
		closes, deleted bool
		early           bool // the deletion comes before the loop is told of the session's start
		written         bool // the loop wrote the late words before the deletion (saidSettled)
		notes           int
	}{
		{"its conversation is gone", false, true, false, false, 0},
		{"its conversation is gone, its words written", false, true, false, true, 0},
		{"its conversation still closes", true, true, false, false, 0},
		{"control: no deletion", false, false, false, true, 1},
		{"its conversation is gone, its start not known yet", false, true, true, false, 0},
		{"its conversation still closes, its start not known yet", true, true, true, false, 0},
		{"control: no deletion, its start not known yet", true, false, true, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var changes []func(*loopRig)
			if tc.early {
				changes = append(changes, noSession)
			}
			r, _, c := lateAnswerRig(t, true, changes...)
			sayUndecided(t, c, 3301, "A late answer.")
			closed := c.gate(func(g chan struct{}) { c.closeGate = g })
			if tc.early {
				tk := r.talkOf(t, c)
				c.endEvents()
				<-tk.eventsDone
			}
			if !tc.closes {
				closed()
				c.endEvents()
				eventually(t, "the conversation gone", r.noTalks)
			}
			if tc.early {
				startSettles(r)
			}
			if tc.written {
				r.clock.Advance(loopSaidSettle)
				r.l.mu.Lock()
				settling := len(r.l.settling)
				r.l.mu.Unlock()
				if settling != 0 {
					t.Fatalf("control: %d exchanges still settle, want none", settling)
				}
			}
			if tc.deleted {
				r.l.SessionsDeleted([]string{"sess-1"})
			}
			closed()
			eventually(t, "the conversation gone", r.noTalks)
			r.l.mu.Lock()
			notes, waiting := 0, len(r.l.unstarted)
			for _, cut := range r.l.cutNotes {
				notes += len(cut)
			}
			r.l.mu.Unlock()
			if notes != tc.notes {
				t.Errorf("the loop has %d notes, want %d", notes, tc.notes)
			}
			if tc.deleted && waiting != 0 {
				t.Errorf("%d conversations still wait for the deleted session's start", waiting)
			}
		})
	}
}
