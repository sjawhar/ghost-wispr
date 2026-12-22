package voice

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The rows of Sol's review of #316 that run on the loop and its fakes.

// TestADuplicateCallIDLeavesTheFirstCancellable fails if a second call with
// the ID of one still running takes its place in the loop: a pause then
// cancels the second, and the first, perhaps a write still summarizing,
// runs on and posts after the stop (finding 1). The duplicate is refused.
func TestADuplicateCallIDLeavesTheFirstCancellable(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	r.tools.hold = true
	c := r.wake("what is happening?")
	c.call(t, "same", r.clock.Now())
	r.tools.waitRun(t)
	first := r.tools.ctxOf("same")
	c.call(t, "same", r.clock.Now())
	refused := func() bool {
		return slices.ContainsFunc(c.answersNow(), func(a fakeAnswer) bool {
			return a.callID == "same" && a.result.Status == tools.StatusRefused
		})
	}
	eventually(t, "the duplicate refused or run", func() bool { return refused() || len(r.tools.runsNow()) == 2 })
	r.l.Stop("button")
	if first.Err() == nil {
		t.Fatal("the first call still runs after the stop: its duplicate took its cancel handle")
	}
	if n := len(r.tools.runsNow()); n != 1 || !refused() {
		t.Errorf("the function set ran %d calls with the ID, the duplicate refused %v: want the first alone, the duplicate refused", n, refused())
	}
}

// heldAnswer leaves "The bridge is ready." held in a heldRig: the voice's
// late answer, past its exchange's end.
func heldAnswer(t *testing.T, r *loopRig, c *fakeTalk, rec *heldRecorder) {
	t.Helper()
	c.setPending(1)
	r.quietPastWork()
	c.say(t, "The bridge is ready.")
	c.barrier(t)
	r.clock.Advance(loopSaidSettle)
	drainRecord(t, r)
	c.setPending(0)
	if !slices.ContainsFunc(heldRows(rec), func(i storage.VoiceItem) bool { return i.Text == "The bridge is ready." }) {
		t.Fatalf("control: the late answer is not held: %+v", rec.all())
	}
}

// TestAResultSaidInFragmentsEndsItsHold fails if the room hears a held
// result whose fragments GPT-Live confirmed one by one, a word split across
// two ("The brid", "ge is rea", "dy."), and the result still waits, with
// LED 2 on (finding 3). The control confirms the fragments at once.
func TestAResultSaidInFragmentsEndsItsHold(t *testing.T) {
	runParallel(t)
	for _, together := range []bool{false, true} {
		name := "fragments confirmed one by one"
		if together {
			name = "control: fragments confirmed together"
		}
		t.Run(name, func(t *testing.T) {
			r, rec, light := heldRig(t)
			c := r.wake("what happened")
			heldAnswer(t, r, c, rec)
			r.hear("Wispr, go ahead", true)
			eventually(t, "audio released for the next exchange", func() bool { return !c.isHeld() })
			const speech = 900
			c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
			var keys []string
			for i, text := range []string{"The brid", "ge is rea", "dy."} {
				key := fmt.Sprintf("split-%d", i)
				keys = append(keys, key)
				c.send(TalkEvent{Kind: Said, Speech: speech, Fragment: key, Text: text})
			}
			if together {
				c.send(TalkEvent{Kind: Delivered, Speech: speech, Fragments: keys, Outcome: OutcomeConfirmed})
			} else {
				for _, key := range keys {
					c.send(TalkEvent{Kind: Delivered, Speech: speech, Fragments: []string{key}, Outcome: OutcomeConfirmed})
				}
			}
			c.send(TalkEvent{Kind: SpeechEnded, Speech: speech})
			drainRecord(t, r)
			if slices.ContainsFunc(heldRows(rec), func(i storage.VoiceItem) bool { return i.Text == "The bridge is ready." }) {
				t.Fatal("the result the room heard still waits in the record")
			}
			if light.lit() {
				t.Fatal("LED 2 still flashes once the room heard the only held result")
			}
		})
	}
}

// TestAnOldKeptBackAnswerLeavesNewWorkCounted fails if an older exchange's
// answer, kept back for the newer exchange's end, makes the loop ignore all
// of the conversation's pending work, the newer question's delegation among
// it: the newer exchange then ends after its quiet, and its answer is held
// (finding 4). The control has only the old answer's work pending.
func TestAnOldKeptBackAnswerLeavesNewWorkCounted(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name    string
		pending int
		open    bool
	}{
		{"the newer question's delegation still runs", 2, true},
		{"control: only the old answer's work is pending", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			r.tools.hold = true
			c := r.wake("what is happening with INFRA-1027?")
			c.call(t, "old", r.clock.Now())
			r.tools.waitRun(t)
			c.setPending(1)
			c.say(t, "Let me check.")
			r.quietPastWork()
			eventually(t, "the first exchange to end", func() bool { return !r.exchangeOpen() })
			r.hear("Wispr, what is the budget?", true)
			eventually(t, "the second exchange", r.exchangeOpen)
			c.setPending(tc.pending)
			r.tools.release("old", okResult)
			eventually(t, "the old answer kept back", func() bool {
				r.l.mu.Lock()
				defer r.l.mu.Unlock()
				return r.l.ex != nil && len(r.l.ex.talk.keptBack) == 1
			})
			c.say(t, "Let me look.")
			r.quiet()
			if got := r.exchangeOpen(); got != tc.open {
				t.Fatalf("the newer exchange is open %v 10 s after the voice's last word, want %v", got, tc.open)
			}
		})
	}
}

// TestTheQuietStartsWhenTheWorkEnds fails if the 10 s quiet after the voice's
// work is counted from the last check that found the work, so the exchange
// ends a second after the work does (finding 5), or if it outlasts 10 s
// after the first check that finds the work done.
func TestTheQuietStartsWhenTheWorkEnds(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	c := r.wake("what is happening?")
	c.say(t, "Let me check.")
	c.setPending(1)
	r.clock.Advance(ExchangeQuietWait + 100*time.Millisecond) // the voice works
	r.clock.Advance(9 * time.Second)
	c.setPending(0) // its work ends, 19.1 s after its last word
	r.clock.Advance(time.Second)
	if !r.exchangeOpen() {
		t.Fatal("the exchange ended a second after the voice's work did: its quiet was counted during the work")
	}
	r.clock.Advance(ExchangeQuietWait - 300*time.Millisecond)
	if !r.exchangeOpen() {
		t.Fatal("the exchange ended before 10 s passed after the voice's work")
	}
	r.clock.Advance(400 * time.Millisecond)
	if r.exchangeOpen() {
		t.Fatal("the exchange stayed open more than 10 s after the first check that found the work done")
	}
}
