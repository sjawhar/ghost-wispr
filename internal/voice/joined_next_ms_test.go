package voice

import (
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// TestALineStoredInTheMillisecondThatRunsIsNamedOnceItPasses fails if no
// check is armed for a line stored in the millisecond that runs. A round
// names no line of that millisecond (rangeCap), since a flush can still
// store one in it, so such a line is past the range, and only the check
// armed for the next millisecond (dueWork.nextMs, arm) names it before the
// next event, which may be the meeting's end. On the unit the clock runs on
// its own, and the check that the store of a line starts often reads it in
// that line's own millisecond.
//
// The line is stored at the clock's time and its event comes with the clock
// still in that millisecond; the test then moves the clock one millisecond
// and starts no round itself, so the roster's own timer must name the line.
// The control is the store's event: it sends nothing. A bound join reads it
// in its live range (agentWorkLocked), and a join that waits for the meeting
// in what its bind would owe it (dueOf).
func TestALineStoredInTheMillisecondThatRunsIsNamedOnceItPasses(t *testing.T) {
	runParallel(t)
	for _, join := range []string{"bound", "waiting"} {
		t.Run(join+" join", func(t *testing.T) {
			rig := newJoinRig(t, "")
			if join == "bound" {
				rig.record("m1")
				rig.join("a1")
			} else {
				rig.join("a1")
				rig.record("m1")
			}
			at := rig.clock.Now()
			if err := rig.store.AppendSegment("m1", transcribe.Segment{Text: "the beam rests", Timestamp: at}); err != nil {
				t.Fatal(err)
			}
			rig.stored("m1")
			if n := rig.envoy.allSends(); n != 0 {
				t.Fatalf("control: the store's event in the line's own millisecond sent %d pointers, want none: a round names no line of the millisecond that runs", n)
			}
			rig.clock.Advance(time.Millisecond)
			rig.settled()
			sent := rig.envoy.to("a1")
			if len(sent) != 1 || sent[0].number(t, "to_ms") != at.UnixMilli() || sent[0].number(t, "lines") != 1 {
				t.Fatalf("once the line's millisecond passed, with no event and no round of the test's, Envoy stored %d pointers for a1; want one naming the line stored at %d:\n%s", len(sent), at.UnixMilli(), pointersOf(sent))
			}
		})
	}
}
