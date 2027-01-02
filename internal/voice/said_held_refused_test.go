package voice

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestWordsDecidedHeldStayUnsaidWhenTheStoreRefusesTheDecision fails if an
// agent whose message the voice said only in words it then decided held is
// told nothing because the store refused to write that decision: the words'
// row was written pending as their exchange ended, the voice decides them
// held once the next exchange is open, and the store refuses the decision
// and its fallback to unknown. Held words never played, so each way a
// meeting ends owes the message its notice. The control is the same script
// with every row taken, which owes the same notice.
func TestWordsDecidedHeldStayUnsaidWhenTheStoreRefusesTheDecision(t *testing.T) {
	const speech = 908
	for _, how := range midSpeechEnds {
		for _, refused := range []bool{true, false} {
			name := how
			if !refused {
				name += "/control: every row taken"
			}
			t.Run(name, func(t *testing.T) {
				runParallel(t)
				m := newMidSpeech(t)
				m.deliver("evt-1", "agent-1", "The bridge is ready.")
				m.r.clock.Advance(time.Second)
				m.say(voiceWord{"a", " The bridge is ready.", speech, 0})
				m.c.send(TalkEvent{Kind: SpeechEnded, Speech: speech})
				m.openExchange(2)
				drainRecord(t, m.r)
				items, err := m.store.VoiceItems("sess-1")
				if err != nil {
					t.Fatal(err)
				}
				pending := false
				for i := range items {
					pending = pending || items[i].Kind == "said" && items[i].Status == storage.VoiceDeliveryPending
				}
				if !pending {
					t.Fatalf("control: the ended exchange wrote no pending said row: %+v", items)
				}
				if refused {
					m.refuseSaidRows()
				}
				m.decided(speech, OutcomeHeld, "a")
				// The ended exchange writes the decision once its late
				// transcript has settled.
				m.r.clock.Advance(loopSaidSettle + 50*time.Millisecond)
				drainRecord(t, m.r)
				fellBack := slices.ContainsFunc(m.r.logsNow(), func(line string) bool {
					return strings.Contains(line, "mark undecided delivery unknown")
				})
				if fellBack != refused {
					t.Fatalf("control: the store refused the held decision and its fallback: %v, want %v: %q", fellBack, refused, m.r.logsNow())
				}
				if refused {
					dropRefusals(t, m.store)
				}
				owed, record := m.end(how)
				t.Logf("the store owes notices to %q; the record holds %q", owed, record)
				if !slices.Equal(owed, []string{"agent-1"}) {
					t.Errorf("the store owes notices to %q, want agent-1's one: the voice said the message only in words it held", owed)
				}
			})
		}
	}
}
