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
// the start is under way. No round binds it before the end, since the
// meeting is shorter than an interval. The second JOIN comes in the moment
// after the claim, before the close time is stored.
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
