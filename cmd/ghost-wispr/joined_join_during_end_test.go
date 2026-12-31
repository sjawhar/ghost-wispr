package main

import (
	"context"
	"testing"
	"time"
)

// TestAJoinDuringARealEndListensToTheNextMeeting is a JOIN during an end on
// the unit's own manager: the manager's end of the first meeting is held in
// the recorder, and meanwhile agent-2 sends its first JOIN and agent-1, which
// listens to that meeting, sends JOIN again. When the end goes on, agent-1
// must get the last pointer of the first meeting, the first meeting's page
// must not list agent-2, and both agents must get the next meeting's lines
// from its first one. It fails if joinTarget binds a meeting whose end is
// under way (internal/voice, PhaseEnding).
func TestAJoinDuringARealEndListensToTheNextMeeting(t *testing.T) {
	runParallel(t)
	recorder := &unitRecorder{}
	u := startJoinedUnit(t, joinedUnitConfig{hub: newJoinedHub(t), interval: "1s", recorder: recorder})
	first := u.record(t)
	u.tell(t, "agent-1", "JOIN")
	u.say(t, "the bridge holds")
	u.waitSends(t, "agent-1", 1)
	u.say(t, "the hinge is cut")
	entered, release := recorder.block()
	ended := make(chan error, 1)
	go func() { ended <- u.manager.ForceEndSession(context.Background()) }()
	select {
	case <-entered:
	case err := <-ended:
		t.Fatalf("the end was not held: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the end never reached the recorder")
	}
	u.tell(t, "agent-2", "JOIN")
	u.tell(t, "agent-1", "JOIN")
	close(release)
	if err := <-ended; err != nil {
		t.Fatalf("the end: %v", err)
	}
	waitForRig(t, "agent-1's last pointer of the first meeting", func() bool {
		for _, s := range u.hub.to("agent-1") {
			if s.done && s.accepted && s.field("session") == first && s.field("ended") == "true" {
				return true
			}
		}
		return false
	})
	if r := u.listed(t, first, "agent-2"); r.Agent != "" {
		t.Errorf("the first meeting lists agent-2, which joined during its end: %+v", r)
	}
	if r := u.listed(t, first, "agent-1"); r.Agent == "" || r.LeftAt.IsZero() || r.LeftAt.Before(r.JoinedAt) {
		t.Errorf("the first meeting lists agent-1 as %+v; want its join, ended by the meeting's end", r)
	}
	second := u.record(t)
	u.say(t, "the tower stands")
	for _, agent := range []string{"agent-1", "agent-2"} {
		waitForRig(t, agent+"'s pointer of the second meeting", func() bool {
			for _, s := range u.hub.to(agent) {
				if s.done && s.accepted && s.field("session") == second {
					return true
				}
			}
			return false
		})
		for _, s := range u.hub.to(agent) {
			if s.field("session") == second && s.num("since") != 0 {
				t.Errorf("%s's first pointer of the second meeting starts at %d, want 0:\n%s", agent, s.num("since"), s.text)
				break
			}
		}
	}
}
