package voice

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// failingMark is the store with the mark of one join's checked binding
// failing as many times as armed.
type failingMark struct {
	JoinedStore
	id    int64
	marks atomic.Int32
}

func (s *failingMark) CheckJoinedAgent(id int64, sessionID string) error {
	if id == s.id && s.marks.Add(-1) >= 0 {
		return errors.New("the mark was not written")
	}
	return s.JoinedStore.CheckJoinedAgent(id, sessionID)
}

// TestAFailedMarkIsCheckedAgainAtTheNextAnswer fails if a binding whose
// check is done, but whose mark the store did not write, is not checked
// again and marked by the next answer, or is read for good. agent-1's join
// is bound while the registry does not answer for it, and sess-1 ends with
// its last pointer stored; agent-1 heard sess-1 and went away after it, so
// the check keeps its meeting. The first mark fails. It breaks if the rounds
// read every bound join's agent, marked or not.
func TestAFailedMarkIsCheckedAgainAtTheNextAnswer(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	store := &failingMark{JoinedStore: rig.rounds}
	rig.roster.cfg.Store = store
	registry := &silentRegistry{joinEnvoy: rig.envoy, agent: "agent-1"}
	rig.roster.cfg.Envoy = registry
	rig.join("agent-1")
	rig.join("agent-2")
	registry.silent.Store(true)
	rig.clock.Advance(time.Second)
	rig.record("sess-1")
	rig.round() // no answer for agent-1: the round binds its waiting join
	endsUnanswered(t, rig)
	listed := rig.listed("sess-1")
	for i := range listed {
		if listed[i].Agent == "agent-1" {
			store.id = listed[i].ID
		}
	}
	wentAwayAfterTheMeeting(t, rig, time.Time{})
	registry.silent.Store(false)
	store.marks.Store(1)
	rig.clock.Advance(time.Minute)
	rig.round() // the check keeps agent-1's meeting, and its mark fails
	if store.marks.Load() != 0 {
		t.Fatal("control: the round that answered for agent-1 wrote no mark")
	}
	before := registry.reads.Load()
	rig.clock.Advance(time.Minute)
	rig.round()
	checked := registry.reads.Load()
	if checked == before {
		t.Error("the round after the failed mark did not read agent-1 to check its binding again")
	}
	for range 3 {
		rig.clock.Advance(time.Minute)
		rig.round()
	}
	if later := registry.reads.Load(); later != checked {
		t.Errorf("the three rounds after the mark read agent-1 %d more times; a checked binding is kept for good", later-checked)
	}
	found := false
	listed = rig.listed("sess-1")
	for i := range listed {
		found = found || listed[i].Agent == "agent-1"
	}
	if !found {
		t.Error("sess-1 does not list agent-1, which heard it")
	}
}
