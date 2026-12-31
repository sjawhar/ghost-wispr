package voice

import (
	"context"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestAnUndecidedAnswerDoesNotKeepLED2On fails if LED 2 flashes on after the
// room heard the result it was lit for, because a late answer that nobody was
// told of is still undecided: when that answer then does not wait, nothing puts
// the light out until its minute is over. It also fails if an answer decided to
// wait no longer lights it. Its controls are a second result, and an answer
// decided in part, which both keep it on.
func TestAnUndecidedAnswerDoesNotKeepLED2On(t *testing.T) {
	runParallel(t)
	pieces := []string{"Posted:", " XYZ", "-three", " seven."}
	for _, tc := range []struct {
		name    string
		keeps   bool
		second  bool // another reply is held too
		decided int  // how many pieces are decided held before the wake
		outcome Outcome
		heard   bool // LED 2 is on once the room heard the reply
		after   bool // and once the answer is decided
	}{
		{"decided heard", true, false, 0, OutcomeConfirmed, false, false},
		{"decided held", false, false, 0, OutcomeHeld, false, true},
		{"left unknown after the wake", true, false, 0, OutcomeUnknown, false, true},
		{"left unknown after the wake, by an earlier session", false, false, 0, OutcomeUnknown, false, true},
		{"control: a second result waits", false, true, 0, OutcomeUnknown, true, true},
		{"control: a part of the answer waits", false, false, 2, OutcomeUnknown, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, rec, c := lateAnswerRig(t, tc.keeps)
			light := r.l.cfg.Waiting.(*fakeWaitingLight)
			reply := message()
			if err := r.l.Deliver(context.Background(), reply); err != nil {
				t.Fatal(err)
			}
			if tc.second {
				other := message()
				other.EventID, other.Text = "reply-2", "The budget went up."
				if err := r.l.Deliver(context.Background(), other); err != nil {
					t.Fatal(err)
				}
			}
			keys := sayUndecided(t, c, 709, pieces...)
			if tc.decided > 0 {
				decide(t, r, c, OutcomeHeld, keys[:tc.decided]...)
			}
			if !light.lit() {
				t.Fatal("control: LED 2 is off while a reply is held")
			}
			next := goAhead(t, r, c, tc.keeps).by
			eventually(t, "the audio released", func() bool { return !next.isHeld() })
			next.barrier(t)
			r.clock.Advance(time.Second) // the voice says it after it came
			next.say(t, reply.Text)
			drainRecord(t, r)
			items := rec.all()
			for _, result := range storage.HeldResults(items) {
				if result.Text == reply.Text {
					t.Fatalf("control: the room heard %q, and it still waits", reply.Text)
				}
			}
			if light.lit() != tc.heard {
				t.Fatalf("the room heard the reply: LED 2 on: %v, want %v; the record holds %q", !tc.heard, tc.heard, heldTexts(rec))
			}
			decide(t, r, c, tc.outcome, keys[tc.decided:]...)
			if light.lit() != tc.after {
				t.Fatalf("the late answer is decided: LED 2 on: %v, want %v; the record holds %q", !tc.after, tc.after, heldTexts(rec))
			}
		})
	}
}
