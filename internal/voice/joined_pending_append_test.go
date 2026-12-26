package voice

import (
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// TestAPointerStopsBelowALineTheRecorderHasNotStoredYet fails if a round
// hands an agent a cursor above a line the recorder has stamped and not yet
// written. A flush stamps each line with the clock and writes it after
// (session.Manager.flushBuffer), so a line can land in the store under one
// it already holds, and under a cursor a round has already issued: the next
// range begins above that cursor, so the line would fall in no range at all
// and no later round would name it.
func TestAPointerStopsBelowALineTheRecorderHasNotStoredYet(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	at := rig.clock.Now().UTC()
	if err := rig.store.AppendSegment("sess-1", transcribe.Segment{Text: "the bridge holds", Timestamp: at}); err != nil {
		t.Fatal(err)
	}
	// A second flush stamped its line in that same millisecond and is still
	// writing it.
	delayed := transcribe.Segment{Text: "the hinge is cut", Timestamp: at}
	rig.stamping(at)
	rig.clock.Advance(2 * time.Millisecond)

	rig.round()

	// Reported, not fatal: the test goes on to the line that matters, which
	// is whether the delayed line is named at all.
	if tries := rig.envoy.tries("agent-1"); tries != 0 {
		t.Errorf("a round sent %d pointers while the recorder held a line of that millisecond, want none", tries)
	}
	if err := rig.store.AppendSegment("sess-1", delayed); err != nil {
		t.Fatal(err)
	}
	rig.flushed()
	rig.clock.Advance(time.Minute)
	rig.round()
	rig.end("sess-1")

	var named int64
	for _, p := range rig.envoy.to("agent-1") {
		named += p.number(t, "lines")
	}
	lines, err := rig.store.SegmentsInRange("sess-1", 0, rig.clock.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 2 {
		t.Fatalf("the meeting stored %d lines, want the 2 the test wrote: the test must have the delayed line it looks for", len(lines))
	}
	if named != int64(len(lines)) {
		t.Errorf("the pointers named %d of the meeting's %d lines, want every line named once:\n%s", named, len(lines), pointersOf(rig.envoy.to("agent-1")))
	}
}
