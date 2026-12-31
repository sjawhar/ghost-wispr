package voice

import (
	"errors"
	"sync/atomic"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// owedReadFails fails the one read of the joins owed a last pointer that
// follows a read of the meeting it names: a round reads the meeting of a
// last pointer (meetingDeleted) just before it writes that pointer's
// flight, and the write first reads the joins owed a last pointer
// (beginFlight, owesPointerLocked).
type owedReadFails struct {
	JoinedStore
	meeting string
	armed   atomic.Bool
	failed  atomic.Int32
}

func (s *owedReadFails) GetSession(id string) (storage.Session, error) {
	if id == s.meeting {
		s.armed.Store(true)
	}
	return s.JoinedStore.GetSession(id)
}

func (s *owedReadFails) JoinedAgentsOwedAPointer() ([]storage.JoinedAgent, error) {
	if s.armed.CompareAndSwap(true, false) {
		s.failed.Add(1)
		return nil, errors.New("database is locked")
	}
	return s.JoinedStore.JoinedAgentsOwedAPointer()
}

// TestAFailedOwedReadHoldsTheNewerPointerBehindTheResend fails if a read of
// the joins owed a last pointer that fails, just before the resend of a last
// pointer whose answer proved nothing, lets the next meeting's pointer go
// before that resend. Spec v17: after an answer that is not 200, the unit
// sends the pointer again under the same key, before any newer pointer to
// that agent. A failed read says nothing of the row, so the resend and the
// pointers behind it wait for the agent's next round, which sends them in
// order.
//
// The meeting's last pointer went out and its answer was lost, so its flight
// stays on the row; the agent then joins the next meeting, whose line makes
// a live pointer. The round's queue for the agent is the resend, then the
// live pointer. The one read that fails is the owed read of the resend's
// flight write; the round after it reads the store as it is. The control is
// the same two rounds with no read failing.
func TestAFailedOwedReadHoldsTheNewerPointerBehindTheResend(t *testing.T) {
	runParallel(t)
	for _, fail := range []bool{false, true} {
		name := "control: no read fails"
		if fail {
			name = "the owed read before the resend's flight write fails"
		}
		t.Run(name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.record("sess-1")
			rig.join("agent-1")
			rig.say("sess-1", "one")
			rig.envoy.fails(errEnvoyDown)
			rig.end("sess-1")
			rig.envoy.fails(nil)
			owed, err := rig.store.JoinedAgentsOwedAPointer()
			if err != nil || len(owed) != 1 || owed[0].Flight == nil || !owed[0].Flight.Ended {
				t.Fatalf("setup: want one join owed sess-1's last pointer with its flight out (a resend), got %+v (%v)", owed, err)
			}
			rig.record("sess-2")
			rig.join("agent-1")
			rig.say("sess-2", "two")

			if fail {
				store := &owedReadFails{JoinedStore: rig.rounds, meeting: "sess-1"}
				rig.roster.cfg.Store = store
				rig.round()
				rig.roster.cfg.Store = rig.rounds
				if n := store.failed.Load(); n != 1 {
					t.Fatalf("setup: %d owed reads failed in the round; want the one before the resend's flight write", n)
				}
			} else {
				rig.round()
			}
			rig.round()

			var order []string
			resent := -1
			for i, p := range rig.envoy.to("agent-1") {
				order = append(order, p.field("session")+"/ended="+p.field("ended"))
				if resent < 0 && p.field("session") == "sess-1" && p.field("ended") == "true" {
					resent = i
				}
			}
			t.Logf("Envoy stored for agent-1, in order: %v", order)
			if resent != 0 {
				t.Errorf("Envoy stored %v for agent-1; want sess-1's last pointer first and stored: its resend goes before any newer pointer to that agent", order)
			}
		})
	}
}
