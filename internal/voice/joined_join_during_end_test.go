package voice

import (
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestAJoinDuringAnEndIsNotAbsorbedByAWaitingJoinMadeAfterTheStart fails if a
// JOIN made after a meeting's end was claimed is absorbed by the agent's own
// waiting join, which then ends with that meeting, so the JOIN never listens
// to the next meeting. Spec v17 Design: a JOIN that arrives after the unit
// begins to end a recorder session listens to the next recorder session that
// is not a test session.
//
// The waiting join was made before the end's claim, so the end's seal binds
// it to the meeting that ends. Two ways make one at or after the meeting's
// start: the start's preroll dates the meeting back before the JOIN (5 s,
// and more while a hold keeps the first words), and a JOIN that comes while
// the start is under way. No round binds it before the end: no event checks
// a1 while m1 records, as when no flush stores m1's lines before the end, or
// the unit's Envoy session is closed until it. The second JOIN comes in the
// moment after the claim, before the close time is stored.
//
// The control is a waiting join made before the meeting's start, which the
// JOIN bound to the ending meeting before this test was written.
func TestAJoinDuringAnEndIsNotAbsorbedByAWaitingJoinMadeAfterTheStart(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name string
		// preroll is how far the meeting's started_at is dated back before
		// the first JOIN; negative dates it after.
		preroll time.Duration
		// starting makes the first JOIN while the start is under way
		// (PhaseStarting), its session row already stored.
		starting bool
	}{
		{name: "control: the waiting join predates the meeting's start", preroll: -time.Second},
		{name: "the start's preroll dates the meeting before the first JOIN", preroll: 5 * time.Second},
		{name: "the first JOIN comes while the start is under way", preroll: 5 * time.Second, starting: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			if tc.starting {
				if err := rig.store.CreateSession("m1", rig.clock.Now().Add(-tc.preroll)); err != nil {
					t.Fatal(err)
				}
				rig.mu.Lock()
				rig.meeting, rig.phase = "", PhaseStarting
				rig.mu.Unlock()
			}
			// JOIN 1 while nothing records: a waiting join.
			rig.join("a1")
			joinedAt := rig.clock.Now()
			rig.clock.Advance(2 * time.Second)
			if !tc.starting {
				// The start claims m1 now and dates its start back by the preroll.
				if err := rig.store.CreateSession("m1", joinedAt.Add(-tc.preroll)); err != nil {
					t.Fatal(err)
				}
			}
			rig.mu.Lock()
			rig.meeting, rig.phase = "m1", PhaseRecording
			rig.mu.Unlock()
			rig.say("m1", "one")
			rig.clock.Advance(time.Second)
			closedAt := rig.clock.Now()
			// No round ran while m1 recorded. Its end is claimed now, and its
			// close time is not stored yet.
			rig.claimEnd("m1")
			rig.clock.Advance(time.Second)
			// JOIN 2, made after the end began: it must listen to the next meeting.
			rig.join("a1")
			open := rig.openJoinsOf("a1")
			t.Logf("open joins of a1 after JOIN 2: %+v", open)
			if len(open) != 2 || open[0].SessionID != "m1" || open[1].SessionID != "" {
				t.Errorf("after a JOIN made once the end of m1 was claimed, a1's open joins are %+v; want its waiting join bound to m1 and a waiting join for the next meeting beside it", open)
			}
			rig.retryEnd("m1", closedAt)

			// m1 lists a1 once, ended with the meeting: the waiting join made
			// before the claim heard m1.
			if listed := rig.listed("m1"); len(listed) != 1 || listed[0].Agent != "a1" || listed[0].LeaveReason != storage.LeaveMeetingEnded {
				t.Errorf("m1 lists %+v; want a1 once, its join ended with the meeting", listed)
			}

			rig.clock.Advance(time.Second)
			rig.record("m2")
			next := rig.say("m2", "two")
			rig.round()
			onM2 := slices.ContainsFunc(rig.listed("m2"), func(a storage.JoinedAgent) bool { return a.Agent == "a1" })
			var heard bool
			for _, p := range rig.envoy.to("a1") {
				if p.field("session") == "m2" && p.number(t, "to_ms") == next {
					heard = true
				}
			}
			if !onM2 || !heard {
				t.Errorf("a1 sent JOIN after the end of m1 began: listed on m2 = %t, got m2's pointer to %d = %t; want both:\n%s", onM2, next, heard, pointersOf(rig.envoy.to("a1")))
			}
		})
	}
}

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
			rig.roster.SessionEnded("sess-1")
			rig.settled()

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
