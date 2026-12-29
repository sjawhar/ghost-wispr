package voice

import (
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestALeaveBindsTheWaitingJoinToTheMeetingItWaitedThrough fails if a LEAVE
// ends an agent's waiting join unbound when a meeting ran while it waited:
// that meeting's page must list the agent (R1), whose JOIN came before the
// meeting and which was there until the LEAVE. A JOIN binds the agent's own
// waiting row before it writes anything (Join, bindWaitingOfLocked), since
// it is the agent's own word that it is there; a LEAVE is that word too.
//
// Without the bind at the LEAVE, the page lists the agent only when a round
// or the sealed hook bound its row first, and neither need come: an end the
// unit's stop cut off runs no hook, and after the restart the agent's LEAVE
// can come before the first round (random worlds, seeds 80 and 446 of 600).
//
// The control is the same meeting with a round before the LEAVE: the round
// binds the row, and the page lists the agent. The case where the meeting
// still records is the same rule over the live meeting.
func TestALeaveBindsTheWaitingJoinToTheMeetingItWaitedThrough(t *testing.T) {
	runParallel(t)
	for _, c := range []struct {
		name          string
		ended, rounds bool
	}{
		{"control: a round binds the waiting join before the LEAVE", true, true},
		{"the meeting ended with no hook, and the LEAVE comes before any round", true, false},
		{"the meeting still records, and the LEAVE comes before any round", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.join("agent-1")
			if got := rig.openJoin("agent-1").SessionID; got != "" {
				t.Fatalf("control: the JOIN made while no meeting records listens to %q, want it waiting", got)
			}
			rig.clock.Advance(time.Second)
			rig.record("m1")
			rig.say("m1", "the bridge holds")
			rig.clock.Advance(time.Second)
			if c.ended {
				rig.endWrite("m1")
			}
			if c.rounds {
				rig.round()
			}
			rig.clock.Advance(time.Second)
			rig.leave("agent-1")
			listed := rig.listed("m1")
			if !slices.ContainsFunc(listed, func(a storage.JoinedAgent) bool { return a.Agent == "agent-1" }) {
				t.Errorf("m1 lists %+v; want agent-1, whose JOIN came before m1 and which was there until its LEAVE: the joins that ended while they waited are %+v", listed, rig.listed(""))
			}
		})
	}
}

// TestALeaveWhoseOwnBindIsNotWrittenIsRefused fails if a LEAVE reports
// success while the write that binds the agent's own waiting row failed.
// The row would end unbound, and the meeting it waited through would never
// list the agent; refused, the LEAVE comes from Envoy again. The control is
// the same failure on another agent's waiting row: a LEAVE binds no row but
// its own, so that write is never made and the LEAVE goes through.
func TestALeaveWhoseOwnBindIsNotWrittenIsRefused(t *testing.T) {
	runParallel(t)
	for _, own := range []bool{true, false} {
		name := "the bind of the leaving agent's own waiting join fails"
		if !own {
			name = "control: the bind that fails is another agent's"
		}
		t.Run(name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.join("agent-1")
			rig.join("agent-2")
			rig.clock.Advance(time.Second)
			rig.record("sess-1")
			rig.say("sess-1", "the bridge holds")
			failing := rig.openJoin("agent-1").ID
			if !own {
				failing = rig.openJoin("agent-2").ID
			}
			store := &failingBind{JoinedStore: rig.rounds, id: failing}
			rig.roster.cfg.Store = store

			err := rig.roster.Leave("agent-1", storage.MessageOrder{})
			rig.roster.cfg.Store = rig.rounds

			if own {
				if err == nil {
					t.Fatal("the LEAVE reported success while the write that binds its own waiting join failed; Envoy sends a refused LEAVE again")
				}
				if !store.tried.Load() {
					t.Fatal("control: the bind of the leaving agent's own row was never written, so the failure hit another call")
				}
				return
			}
			if err != nil {
				t.Fatalf("the LEAVE was refused by another agent's failed bind: %v", err)
			}
			if store.tried.Load() {
				t.Error("the LEAVE wrote the bind of another agent's waiting join; only its own row is its to bind")
			}
			if listed := rig.listed("sess-1"); !slices.ContainsFunc(listed, func(a storage.JoinedAgent) bool { return a.Agent == "agent-1" }) {
				t.Errorf("sess-1 lists %+v, want the agent whose LEAVE bound its own waiting row", listed)
			}
		})
	}
}
