package voice

import (
	"testing"
	"time"
)

// TestTheEndDecidesWithoutWaitingForTheLoopsQueue fails if a meeting's end
// waits for the voice loop's queued record writes before it decides which
// held messages the voice said, or decides them from those writes: the
// queue is held for the whole end, as a slow disk would hold it, and the
// before-end hook must return at once and still mark the message the voice
// said, whether the room's hearing of its words was confirmed, never
// confirmed, or not decided yet. The control is the message the voice never
// said, which owes one notice.
func TestTheEndDecidesWithoutWaitingForTheLoopsQueue(t *testing.T) {
	const speech = 906
	for _, c := range []struct {
		name    string
		words   string
		outcome Outcome
		owed    int
	}{
		{"its words confirmed heard", " The bridge is ready.", OutcomeConfirmed, 0},
		{"its words never confirmed", " The bridge is ready.", OutcomeUnknown, 0},
		{"its words not decided yet", " The bridge is ready.", 0, 0},
		{"control: never said", " The review moved to Friday.", OutcomeUnknown, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			runParallel(t)
			m := newMidSpeech(t)
			m.deliver("evt-1", "agent-1", "The bridge is ready.")
			m.r.clock.Advance(time.Second)
			drainRecord(t, m.r)
			release := make(chan struct{})
			m.r.l.effects.push(func() { <-release })
			defer close(release)
			m.say(voiceWord{"a", c.words, speech, c.outcome})
			m.c.barrier(t)
			returned := make(chan struct{})
			go func() {
				defer close(returned)
				m.r.l.BeforeSessionEnd("sess-1")
			}()
			select {
			case <-returned:
			case <-time.After(2 * time.Second):
				t.Fatal("the before-end hook did not return within 2 s while the loop's queue was held")
			}
			if err := m.store.EndSession("sess-1", loopBase.Add(time.Hour), "", ""); err != nil {
				t.Fatal(err)
			}
			var owed []string
			for _, notice := range owedNotices(t, m.store) {
				owed = append(owed, notice.Target)
			}
			if len(owed) != c.owed {
				t.Errorf("the store owes notices to %q, want %d", owed, c.owed)
			}
		})
	}
}
