package voice

import (
	"context"
	"testing"
	"time"
)

// TestAJoinWhileAnEndIsUnderWayListensToTheNextMeeting fails if a JOIN that
// comes while a meeting's end runs joins that meeting. agent-1 listens to
// sess-1. While sess-1's end runs (claimed with its close time not yet
// stored, or written with its hook still to run), agent-1 sends JOIN again
// and agent-2 sends its first JOIN. agent-1 must still get the last pointer
// of sess-1; sess-1's page must not list agent-2, and no join on it may end
// before it was made; and both agents must hear sess-2 from its first line.
// It fails if joinTarget binds a meeting whose end is under way
// (PhaseEnding).
func TestAJoinWhileAnEndIsUnderWayListensToTheNextMeeting(t *testing.T) {
	runParallel(t)
	for _, written := range []bool{false, true} {
		name := "the end is claimed and its close time not yet stored"
		if written {
			name = "the end is written and its hook has not run"
		}
		t.Run(name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.record("sess-1")
			rig.join("agent-1")
			rig.say("sess-1", "the lantern is lit")
			rig.round()
			rig.clock.Advance(time.Second)
			last := rig.say("sess-1", "the harbour is calm")
			rig.clock.Advance(time.Second)
			if written {
				rig.beginEnd("sess-1")
			} else {
				rig.claimEnd("sess-1")
			}
			rig.clock.Advance(time.Second)
			joinedAt := rig.clock.Now()
			rig.join("agent-1")
			rig.join("agent-2")
			rig.clock.Advance(time.Second)
			if !written {
				// The end goes on: it stores the close time and writes the
				// end at the claim's time, which is before the two JOINs.
				if err := rig.store.EndSession("sess-1", joinedAt.Add(-time.Second), "", ""); err != nil {
					t.Fatal(err)
				}
			}
			rig.seal("sess-1")
			rig.pause()
			rig.roster.SessionEnded(context.Background(), "sess-1")

			stored1 := rig.envoy.to("agent-1")
			if len(stored1) != 2 || stored1[1].field("ended") != "true" || stored1[1].number(t, "to_ms") != last {
				t.Fatalf("agent-1 got:\n%swant the first pointer and the last pointer of sess-1 to %d", pointersOf(stored1), last)
			}
			if n := len(rig.envoy.to("agent-2")); n != 0 {
				t.Errorf("agent-2, which joined during the end, got %d pointers of sess-1", n)
			}
			for _, row := range rig.listed("sess-1") {
				if row.Agent == "agent-2" {
					t.Errorf("sess-1's page lists agent-2, which joined after its end began: %+v", row)
				}
				if !row.LeftAt.IsZero() && row.LeftAt.Before(row.JoinedAt) {
					t.Errorf("a join on sess-1 ended before it was made: %+v", row)
				}
			}

			rig.clock.Advance(time.Minute)
			rig.record("sess-2")
			line := rig.say("sess-2", "the orchard is green")
			rig.round()
			for _, agent := range []string{"agent-1", "agent-2"} {
				var got []sentPointer
				for _, p := range rig.envoy.to(agent) {
					if p.field("session") == "sess-2" {
						got = append(got, p)
					}
				}
				if len(got) != 1 || got[0].number(t, "since") != 0 || got[0].number(t, "to_ms") != line {
					t.Errorf("%s's pointers of sess-2:\n%swant one since 0 to %d: a JOIN during an end listens to the next meeting", agent, pointersOf(got), line)
				}
			}
			for _, row := range rig.listed("sess-2") {
				if row.JoinedAt.After(rig.clock.Now()) || (!row.LeftAt.IsZero() && row.LeftAt.Before(row.JoinedAt)) {
					t.Errorf("sess-2 lists %+v", row)
				}
			}
			if n := len(rig.listed("sess-2")); n != 2 {
				t.Errorf("sess-2 lists %d agents, want agent-1 and agent-2: %+v", n, rig.listed("sess-2"))
			}
		})
	}
}
