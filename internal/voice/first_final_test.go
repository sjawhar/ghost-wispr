package voice

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// TestAFirstWakeReadAfterItsMeetingWasDeletedReachesNoVoice fails if the
// first final of meeting A, a wake the session manager took before it started
// A for it, opens an exchange, or reaches a voice's seed or a function call,
// when the loop reads it only once A stopped and was deleted: the manager
// starts A in the call that hands the loop the result, and the callback can
// lose its CPU in between. The words are A's, deleted, and no start still to
// settle takes them. The next meeting's conversation holds none of them. The
// control is the same wake read before A stopped, whose conversation A's
// delete closes with no call run.
func TestAFirstWakeReadAfterItsMeetingWasDeletedReachesNoVoice(t *testing.T) {
	for _, control := range []bool{false, true} {
		name := "read once A was deleted"
		if control {
			name = "control: read before A stopped"
		}
		t.Run(name, func(t *testing.T) {
			runParallel(t)
			f := newManagerRig(t)
			l := f.l
			first := f.placed(t, "Wispr, FIRST-A-PRIVATE what was decided?")
			a := f.started(t)
			l.SessionStarted(a.id, a.seq)
			var c *fakeTalk
			if control {
				l.OnTranscript(first)
				c = f.waitOpen()
				c.toldAtOpen(t)
			}
			f.stop(t, a.id)
			l.SessionEnded(a.id)
			f.deleteMeeting(t, a.id, true)
			heardA := func() bool {
				return slices.ContainsFunc(f.tools.runsNow(), func(run tools.Call) bool { return strings.Contains(run.Heard, "FIRST-A-PRIVATE") })
			}
			if control {
				eventually(t, "the deleted meeting's conversation to close", c.isClosed)
				if runs := f.tools.runsNow(); len(runs) != 0 {
					t.Errorf("control: calls %+v ran in a deleted meeting", runs)
				}
				return
			}
			l.OnTranscript(first)
			if f.exchangeOpen() {
				t.Errorf("the first wake of %s, read once %s was deleted, opened an exchange", a.id, a.id)
				c = f.waitOpen()
				c.toldAtOpen(t)
				if seedHas(c.start.Seed, "FIRST-A-PRIVATE") {
					t.Errorf("a conversation opened after %s's delete was seeded with its words: %+v", a.id, c.start.Seed.Recent)
				}
				c.call(t, "after-delete", f.clock.Now())
				c.barrier(t)
				never(t, "a call heard the words of "+a.id+", deleted", 200*time.Millisecond, heardA)
				return
			}
			l.OnTranscript(f.placed(t, "B-FIRST words."))
			b := f.started(t)
			l.SessionStarted(b.id, b.seq)
			l.OnTranscript(f.placed(t, "Wispr, B-QUESTION please."))
			c = f.waitOpen()
			if c.start.SessionID != b.id || !seedHas(c.start.Seed, "B-QUESTION") {
				t.Fatalf("control: the conversation opened in %q seeded with %+v; want one of %s with its wake", c.start.SessionID, c.start.Seed.Recent, b.id)
			}
			if seedHas(c.start.Seed, "FIRST-A-PRIVATE") {
				t.Errorf("the conversation of %s was seeded with the words of %s, deleted: %+v", b.id, a.id, c.start.Seed.Recent)
			}
			c.call(t, "c1", f.clock.Now())
			if run := f.tools.waitRun(t); !strings.Contains(run.Heard, "B-QUESTION") || strings.Contains(run.Heard, "FIRST-A-PRIVATE") {
				t.Errorf("the call of %s's conversation heard %q; want its wake and none of the words of %s, deleted", b.id, run.Heard, a.id)
			}
		})
	}
}
