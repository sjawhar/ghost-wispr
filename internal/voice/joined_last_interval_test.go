package voice

import (
	"testing"
	"time"
)

// TestALastPointersRoundStartsTheAgentsInterval fails if a round that sent
// only a last pointer does not start the agent's interval (spec v29, Design:
// a round for new lines runs once one interval has passed since the start
// of the agent's previous round, and only the first send of a last pointer
// is excepted). The agent hears the end of one meeting, joins again, and a
// line of the next meeting is stored 5 s after that end: it waits for the
// end of the interval the last pointer's round began, and goes then. R3's
// 90 s still holds for it: it waits at most one interval from that round's
// start, and that round's deadline bounds the round that names it.
//
// In the first scene the meeting that ends stored no line, so its last
// pointer's round is the agent's only one, as in the red team's scene (the
// next meeting's pointer came 5.001 s after the last pointer). In the second
// a live pointer went 5 s before the end, and the interval runs from the
// last pointer's round, the later one. The control in both is the last
// pointer itself, which waits for no interval: the end sends it at once.
func TestALastPointersRoundStartsTheAgentsInterval(t *testing.T) {
	runParallel(t)
	for _, scene := range []struct {
		name  string
		lines int
	}{{"the meeting that ends stored no line", 0}, {"a live pointer went 5 s before the end", 1}} {
		t.Run(scene.name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.record("sess-1")
			rig.join("a1")
			if scene.lines > 0 {
				rig.say("sess-1", "one")
				rig.stored("sess-1")
			}
			rig.clock.Advance(5 * time.Second)
			rig.end("sess-1")
			sent := rig.envoy.to("a1")
			if len(sent) != scene.lines+1 || sent[scene.lines].field("ended") != "true" || !sent[scene.lines].at.Equal(rig.clock.Now()) {
				t.Fatalf("control: the end left %d pointers, want %d live and then the last one at the end, %s, whose first send waits for no interval:\n%s",
					len(sent), scene.lines, rig.clock.Now().Format(time.RFC3339Nano), pointersOf(sent))
			}
			lastRound := sent[scene.lines].at

			rig.join("a1")
			rig.clock.Advance(5 * time.Second)
			rig.record("sess-2")
			rig.say("sess-2", "two")
			rig.stored("sess-2")
			interval := rig.roster.cfg.Interval
			early := func(when string) {
				t.Helper()
				if got := rig.envoy.to("a1"); len(got) != len(sent) {
					t.Fatalf("%s, a line of the next meeting was named %s after the round that sent only a last pointer began; want it to wait one interval from that round's start, %s:\n%s",
						when, got[len(got)-1].at.Sub(lastRound), interval, pointersOf(got))
				}
			}
			early("at its store")
			rig.clock.Advance(lastRound.Add(interval - time.Millisecond).Sub(rig.clock.Now()))
			rig.settled()
			early("one millisecond before that interval's end")
			rig.clock.Advance(time.Millisecond)
			rig.settled()
			got := rig.envoy.to("a1")
			if len(got) != len(sent)+1 || got[len(sent)].field("session") != "sess-2" || got[len(sent)].number(t, "lines") != 1 {
				t.Fatalf("one interval after the last pointer's round began, Envoy stored %d pointers for a1, want one more, naming the line of sess-2:\n%s", len(got), pointersOf(got))
			}
			if gap := got[len(sent)].at.Sub(lastRound); gap != interval {
				t.Errorf("the next meeting's first pointer came %s after the last pointer's round began, want one interval, %s", gap, interval)
			}
		})
	}
}
