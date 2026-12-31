package voice

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// openJoinsOf are agent's open joins, oldest first.
func (r *joinRig) openJoinsOf(agent string) []storage.JoinedAgent {
	r.t.Helper()
	open, err := r.store.OpenJoinedAgents()
	if err != nil {
		r.t.Fatal(err)
	}
	return slices.DeleteFunc(open, func(a storage.JoinedAgent) bool { return a.Agent != agent })
}

// retryEnd is the retry of an end that failed after it stored when the
// recording closed: it ends the session at that close time, and the end
// path's hooks run, the sealed hook and then the end's event
// (SessionEnded), and it waits for each round that event started.
func (r *joinRig) retryEnd(id string, closedAt time.Time) {
	r.t.Helper()
	if err := r.store.EndSession(id, closedAt, "", ""); err != nil {
		r.t.Fatal(err)
	}
	r.mu.Lock()
	if r.meeting == id {
		r.meeting, r.phase = "", PhaseNone
	}
	r.mu.Unlock()
	if err := r.roster.SessionSealed(id); err != nil {
		r.t.Fatal(err)
	}
	r.roster.SessionEnded(id)
	r.settled()
}

// TestAJoinAfterAMeetingsEndBeganListensToTheNextMeeting fails if a JOIN
// made after the end of the meeting the agent listens to began, or failed
// once it stored when the recording closed, is absorbed by the join that
// listens to that meeting. The JOIN is the agent's word that it wants to hear
// on; a JOIN made then listens to the next meeting (joinTarget, N2), and an
// absorbed one leaves the agent off the next meeting's page and without its
// pointers, though it joined after that end.
// The JOIN adds a waiting join beside the agent's open one, which keeps
// hearing the meeting whose end began until that end, or the retry of the
// failed one, ends it, and is then owed its last pointer exactly as it would
// be with no second JOIN: to the last line that meeting stored, the ones
// after the JOIN included.
//
// The control is the same second JOIN while the meeting still records: it is
// absorbed, as before, and the agent is on no later page until the meeting
// ends and it joins again, which is what the last pointer tells it to do
// ("To hear a later meeting, join again", pointerText).
func TestAJoinAfterAMeetingsEndBeganListensToTheNextMeeting(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name string
		// joinFirst makes the first JOIN while the meeting records, not
		// before it.
		joinFirst bool
		// end is how the end of m1 stands at the second JOIN; "" is no end
		// yet, the control.
		end string
	}{
		{name: "control: the meeting still records", end: ""},
		{name: "its join waited from before the meeting, and the end failed after the close", end: "failed"},
		{name: "its join was made while the meeting recorded, and the end failed after the close", joinFirst: true, end: "failed"},
		{name: "its join waited from before the meeting, and the end is under way", end: "claimed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			if !tc.joinFirst {
				rig.join("a1")
				rig.clock.Advance(time.Second)
			}
			rig.record("m1")
			if tc.joinFirst {
				rig.join("a1")
			}
			rig.say("m1", "one")
			rig.clock.Advance(time.Second)
			closedAt := rig.clock.Now()
			switch tc.end {
			case "failed":
				rig.failEndRecording("m1", closedAt)
			case "claimed":
				rig.claimEnd("m1")
			}
			rig.clock.Advance(time.Second)
			rig.say("m1", "two")
			rig.clock.Advance(time.Second)

			rig.join("a1")

			open := rig.openJoinsOf("a1")
			if tc.end == "" {
				if len(open) != 1 || open[0].SessionID != "m1" {
					t.Fatalf("control: after a second JOIN while m1 records, a1's open joins are %+v; want its one join of m1", open)
				}
			} else if len(open) != 2 || open[0].SessionID != "m1" || open[1].SessionID != "" {
				t.Fatalf("after a JOIN made once the end of m1 began, a1's open joins are %+v; want its join of m1 and a waiting join for the next meeting beside it", open)
			}
			rig.clock.Advance(time.Second)
			last := rig.say("m1", "three")
			end := closedAt
			if tc.end == "" {
				end = rig.clock.Now()
			}
			rig.retryEnd("m1", end)

			// m1's page and its last pointer are as they would be with no
			// second JOIN: one listing of a1, ended with the meeting, and
			// the last pointer to the last line m1 stored.
			listed := rig.listed("m1")
			if len(listed) != 1 || listed[0].Agent != "a1" || listed[0].LeaveReason != storage.LeaveMeetingEnded {
				t.Errorf("m1 lists %+v; want a1 once, its join ended with the meeting", listed)
			}
			var lastPointer *sentPointer
			for _, p := range rig.envoy.to("a1") {
				if p.field("session") == "m1" && p.field("ended") == "true" {
					lastPointer = &p
				}
			}
			if lastPointer == nil || lastPointer.number(t, "to_ms") != last {
				t.Errorf("a1's last pointer of m1 is %+v; want one to %d, the last line m1 stored:\n%s", lastPointer, last, pointersOf(rig.envoy.to("a1")))
			}

			rig.clock.Advance(time.Second)
			rig.record("m2")
			next := rig.say("m2", "four")
			rig.round()
			onM2 := slices.ContainsFunc(rig.listed("m2"), func(a storage.JoinedAgent) bool { return a.Agent == "a1" })
			var heard bool
			for _, p := range rig.envoy.to("a1") {
				if p.field("session") == "m2" && p.number(t, "to_ms") == next {
					heard = true
				}
			}
			if tc.end == "" {
				if onM2 || heard {
					t.Errorf("control: a1, whose second JOIN m1 absorbed, is listed on m2 (%t) or heard it (%t); want neither until it joins again", onM2, heard)
				}
				return
			}
			if !onM2 || !heard {
				t.Errorf("a1, which joined after the end of m1 began, is listed on m2: %t, and got m2's pointer to %d: %t; want both:\n%s", onM2, next, heard, pointersOf(rig.envoy.to("a1")))
			}
		})
	}
}

// TestAJoinMadeWhileAnEndRunsIsNoneOfThatMeeting fails if a join made after
// an end was claimed is bound to the meeting that end ends, where a second
// JOIN of the agent comes while the same end still runs. The JOIN that made
// the row came after the time that end ends the meeting at, so the meeting
// would list it as left before it joined (N2), and the lines it would be
// told of are the ones it joined too late to hear.
//
// It is the boundary of the binding a JOIN makes through an end under way
// (bindWaitingThroughEndLocked), which must bind only a join that waited
// from before the end was claimed: for a moment after the claim the store
// holds no close time to refuse the join itself.
func TestAJoinMadeWhileAnEndRunsIsNoneOfThatMeeting(t *testing.T) {
	runParallel(t)
	for _, second := range []bool{false, true} {
		name := "the agent joined once, while the end ran"
		if second {
			name = "the agent joined twice, both while the end ran"
		}
		t.Run(name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.record("m1")
			first := rig.say("m1", "one")
			rig.clock.Advance(time.Second)
			closedAt := rig.clock.Now()
			rig.claimEnd("m1")
			rig.clock.Advance(time.Second)

			rig.join("a1")
			if second {
				rig.clock.Advance(time.Second)
				rig.join("a1")
			}

			open := rig.openJoinsOf("a1")
			if len(open) != 1 || open[0].SessionID != "" {
				t.Fatalf("a1's open joins are %+v; want its one waiting join: it joined after the end of m1 was claimed", open)
			}
			rig.retryEnd("m1", closedAt)
			if listed := rig.listed("m1"); len(listed) != 0 {
				t.Errorf("m1 lists %+v; want nobody: a1 joined after the time m1 ended at", listed)
			}
			for _, p := range rig.envoy.to("a1") {
				if p.field("session") == "m1" {
					t.Errorf("a1 was told of m1, whose line %d it joined too late to hear:\n%s", first, pointersOf(rig.envoy.to("a1")))
					break
				}
			}

			rig.clock.Advance(time.Second)
			rig.record("m2")
			next := rig.say("m2", "two")
			rig.round()
			var heard bool
			for _, p := range rig.envoy.to("a1") {
				if p.field("session") == "m2" && p.number(t, "to_ms") == next {
					heard = true
				}
			}
			if !heard {
				t.Errorf("a1 did not get m2's pointer to %d, the meeting its JOIN listens to:\n%s", next, pointersOf(rig.envoy.to("a1")))
			}
		})
	}
}

// TestALeaveEndsBothOpenJoinsOfAnAgent fails if, while an agent holds the
// join of a meeting whose end failed and the waiting join its later JOIN
// added beside it, a LEAVE ends only one of them. The LEAVE is the agent's
// word that it hears nothing more: the failed meeting lists it as left by
// that word and owes it no last pointer, and the next meeting does not list
// it at all. A LEAVE that came only after the retry ended the failed meeting
// drops the last pointer that meeting owed, as for any agent that left, and
// ends the waiting join.
func TestALeaveEndsBothOpenJoinsOfAnAgent(t *testing.T) {
	runParallel(t)
	for _, afterRetry := range []bool{false, true} {
		name := "the LEAVE comes while the failed meeting still records"
		if afterRetry {
			name = "the LEAVE comes after the retry ended the failed meeting"
		}
		t.Run(name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.join("a1")
			rig.clock.Advance(time.Second)
			rig.record("m1")
			rig.say("m1", "one")
			rig.clock.Advance(time.Second)
			closedAt := rig.clock.Now()
			rig.failEndRecording("m1", closedAt)
			rig.clock.Advance(time.Second)
			rig.join("a1")
			if open := rig.openJoinsOf("a1"); len(open) != 2 {
				t.Fatalf("control: a1's open joins are %+v; want its join of m1 and the waiting one beside it", open)
			}
			rig.say("m1", "two")
			rig.clock.Advance(time.Second)
			if afterRetry {
				// The end's round cannot run: the unit's Envoy session is
				// closed, so the last pointer is still owed at the LEAVE.
				rig.closeEnvoy()
				rig.retryEnd("m1", closedAt)
			}
			before := len(rig.envoy.to("a1"))

			rig.leave("a1")

			if open := rig.openJoinsOf("a1"); len(open) != 0 {
				t.Errorf("after the LEAVE a1's open joins are %+v; want none: the LEAVE ends every join of the agent", open)
			}
			if !afterRetry {
				rig.retryEnd("m1", closedAt)
			}
			if afterRetry {
				rig.openEnvoy()
			}
			rig.clock.Advance(time.Second)
			rig.record("m2")
			rig.say("m2", "three")
			rig.round()

			listed := rig.listed("m1")
			want := storage.LeaveMessage
			if afterRetry {
				want = storage.LeaveMeetingEnded
			}
			if len(listed) != 1 || listed[0].Agent != "a1" || listed[0].LeaveReason != want {
				t.Errorf("m1 lists %+v; want a1 once, its join ended by %q", listed, want)
			}
			if slices.ContainsFunc(rig.listed("m2"), func(a storage.JoinedAgent) bool { return a.Agent == "a1" }) {
				t.Errorf("m2 lists a1, which left before m2 began")
			}
			if sent := rig.envoy.to("a1")[before:]; len(sent) != 0 {
				t.Errorf("a1 got %d pointers after its LEAVE, want none:\n%s", len(sent), pointersOf(sent))
			}
		})
	}
}

// TestAJoinPastAnEndWhoseWriteFailsIsRefused fails if a JOIN made after a
// meeting's end failed, whose write of the waiting join beside the agent's
// open one fails, reports success. Envoy then never brings the JOIN again,
// and the agent is on no later page though it joined. The JOIN must be
// refused, change nothing, and take effect when it comes again.
//
// The failure goes in the store the roster really calls for that write,
// AddJoinedAgentBeside (failingStep, at its "join" step): a store that
// served it from the embedded store would let the write through, and the
// test would then fail on the first JOIN's success.
func TestAJoinPastAnEndWhoseWriteFailsIsRefused(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.join("a1")
	rig.clock.Advance(time.Second)
	rig.record("m1")
	rig.say("m1", "one")
	rig.clock.Advance(time.Second)
	rig.failEndRecording("m1", rig.clock.Now())
	rig.clock.Advance(time.Second)

	rig.roster.cfg.Store = &failingStep{JoinedStore: rig.rounds, call: "join"}
	err := rig.roster.Join(context.Background(), "a1", storage.MessageOrder{})
	rig.roster.cfg.Store = rig.rounds
	if err == nil {
		t.Fatal("a JOIN past the failed end of m1, whose waiting join could not be written, was taken as delivered, so Envoy would never bring it again")
	}
	if open := rig.openJoinsOf("a1"); len(open) != 1 || open[0].SessionID != "m1" {
		t.Fatalf("after the refused JOIN a1's open joins are %+v; want only its join of m1", open)
	}

	if err := rig.roster.Join(context.Background(), "a1", storage.MessageOrder{}); err != nil {
		t.Fatalf("the JOIN that came again: %v", err)
	}
	if open := rig.openJoinsOf("a1"); len(open) != 2 || open[0].SessionID != "m1" || open[1].SessionID != "" {
		t.Errorf("after the JOIN came again a1's open joins are %+v; want its join of m1 and a waiting join beside it", open)
	}
}
