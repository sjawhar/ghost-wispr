package voice

import (
	"context"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestAHeldRoundSendsNothingToAnAgentAPageReadFoundGone fails if a round
// that planned an agent's pointers before a page read found the agent gone
// still sends them, when the write that ends the agent's join failed. The
// agent stopped listening an hour ago whatever the store did (R5: a left
// agent gets no pointer). agent-1 owes the last pointer of sess-0, whose
// send is held on its way, and its live pointer of sess-1 waits behind it in
// the same round. The page read of sess-1 then reads agent-1 gone, and the
// write that ends its open join fails, so the row the held round reads before
// the live pointer's send still owes that pointer. The send already on its
// way cannot be called back; the live pointer behind it must not start, and
// the agent's next round, at the end of the interval the held round's last
// pointer started, ends the join at the leave time the page read gave.
func TestAHeldRoundSendsNothingToAnAgentAPageReadFoundGone(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.oweLastPointer("agent-1", "sess-0")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.say("sess-1", "the bridge holds")
	step := &failingStep{JoinedStore: rig.rounds}
	rig.useStore(step)
	held, release := rig.envoy.holdNextSendTo("agent-1")
	round := make(chan struct{})
	go func() { defer close(round); rig.round() }()
	rig.awaitSend(held, "agent-1's last pointer of sess-0")

	stopped := rig.clock.Now().Add(-2 * time.Hour)
	rig.envoy.gone("agent-1", stopped)
	step.arm("end")
	if _, err := rig.roster.Listed(context.Background(), "sess-1"); err != nil {
		t.Fatalf("the page read of sess-1: %v", err)
	}
	if !step.spent() {
		t.Fatal("control: the page read made no write to end the join of agent-1, so it never found the agent gone")
	}
	if open := rig.openJoin("agent-1"); open.SessionID != "sess-1" || !open.LeftAt.IsZero() {
		t.Fatalf("control: the join of agent-1 is %+v; the failed write must leave it open and bound to sess-1", open)
	}
	close(release)
	<-round
	rig.settled()
	// The held round sent the last pointer of sess-0, which starts the
	// agent's interval (spec v29, Design), so the agent's next check that
	// can send sess-1's line comes at that interval's end.
	rig.clock.Advance(rig.roster.cfg.Interval)
	rig.settled()

	attempts := rig.envoy.attempts("agent-1")
	var sess0, sess1 []sentPointer
	for _, p := range attempts {
		switch p.field("session") {
		case "sess-0":
			sess0 = append(sess0, p)
		case "sess-1":
			sess1 = append(sess1, p)
		}
	}
	if len(sess1) != 0 {
		t.Errorf("after the page read found agent-1 gone, the held round sent it:\n%s\nwant no pointer of sess-1 (R5)", pointersOf(sess1))
	}
	if n := len(sess0); n == 0 || sess0[n-1].field("ended") != "true" {
		t.Errorf("control: agent-1's sends of sess-0 are:\n%s\nwant the last pointer that was on its way", pointersOf(sess0))
	}
	ended, open := rig.goneJoinsOf("agent-1")
	if len(ended) != 1 || len(open) != 0 || !ended[0].LeftAt.Equal(stopped.Add(time.Hour)) {
		t.Errorf("once the held round was over, agent-1 has in sess-1 the ended joins %+v and the open ones %+v; want its join ended at %s, its last registration plus an hour, with the reason %q", ended, open, stopped.Add(time.Hour), storage.LeaveSessionGone)
	}
}

// markedGone joins agent-1 to sess-1, stores its first pointer, and then
// lets a round read it gone while the write that ends its join fails: the
// store still holds the join open, and a line waits for it. It returns when
// Envoy last saw the agent, and the store, whose next failure the caller
// arms.
func (r *joinRig) markedGone() (stopped time.Time, step *failingStep) {
	r.t.Helper()
	r.record("sess-1")
	r.join("agent-1")
	r.say("sess-1", "the bridge holds")
	r.round()
	r.onePointer("agent-1")
	stopped = r.clock.Now()
	r.envoy.gone("agent-1", stopped)
	r.clock.Advance(time.Hour + time.Minute)
	r.say("sess-1", "the hinge is cut")
	step = &failingStep{JoinedStore: r.rounds}
	r.useStore(step)
	step.arm("end")
	r.round()
	if !step.spent() {
		r.t.Fatal("control: the round made no write to end the join of agent-1, so it never read the agent gone")
	}
	if open := r.openJoin("agent-1"); !open.LeftAt.IsZero() {
		r.t.Fatalf("control: the join of agent-1 is %+v; the failed write must leave it open", open)
	}
	if tries := r.envoy.attempts("agent-1"); len(tries) != 1 {
		r.t.Fatalf("control: the round that read agent-1 gone sent it:\n%s\nwant only the pointer from before it went", pointersOf(tries))
	}
	return stopped, step
}

// goneJoinsOf are agent's joins in the page of sess-1: those that ended as
// Envoy reported the agent gone, and those still open.
func (r *joinRig) goneJoinsOf(agent string) (ended, open []storage.JoinedAgent) {
	r.t.Helper()
	rows := r.listed("sess-1")
	for i := range rows {
		a := &rows[i]
		switch {
		case a.Agent != agent:
		case a.LeftAt.IsZero():
			open = append(open, *a)
		case a.LeaveReason == storage.LeaveSessionGone:
			ended = append(ended, *a)
		}
	}
	return ended, open
}

// TestAGoneMarkHoldsUntilTheEndOfTheJoinIsWritten fails if an agent that an
// answer read gone, while the write that ends its join failed, gets a
// pointer before a later write ends that join, or keeps its old join past
// that write. The agent stopped listening at its last registration plus an
// hour whatever the store did (R5), so the end that answer gave is written
// again at each later chance, whatever the later answer says, and until it
// goes through no pointer goes to the agent.
//
// A round whose registry read does not answer, or answers that the agent is
// live again, would otherwise plan the agent's live pointer from the open
// row and send it; and a live answer would bind a waiting join of the agent
// to a meeting that began after it went away, which the gone answer refused.
// A JOIN from the agent, come back, would otherwise be absorbed into the old
// open join, which the next written end then closes, and the agent would
// hear nothing after it joined: the old join's end is written before the
// JOIN counts the agent's rows, and the JOIN is refused while it does not go
// through, so Envoy brings it again. An agent that joins again once the end
// is written hears the lines of its new join.
func TestAGoneMarkHoldsUntilTheEndOfTheJoinIsWritten(t *testing.T) {
	runParallel(t)
	for _, silent := range []bool{true, false} {
		name, answer := "a round that reads no answer", "no answer for agent-1"
		if !silent {
			name, answer = "a round that reads the agent live again", "agent-1 live"
		}
		t.Run(name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			stopped, step := rig.markedGone()
			registry := &silentRegistry{joinEnvoy: rig.envoy, agent: "agent-1"}
			registry.silent.Store(silent)
			rig.useEnvoy(registry)
			rig.envoy.lives("agent-1", "agent agent-1")
			rig.say("sess-1", "the gate is shut")
			step.arm("end")
			reads := registry.reads.Load()

			rig.round()

			if registry.reads.Load() == reads {
				t.Fatal("control: no round read agent-1, so none could send it anything")
			}
			if tries := rig.envoy.attempts("agent-1"); len(tries) != 1 {
				t.Errorf("the end of agent-1's join is not written, and a round that read %s sent it:\n%s\nwant only the pointer from before it went", answer, pointersOf(tries))
			}
			if !step.spent() {
				t.Errorf("the round that read %s made no write to end its join; want the end the gone answer gave written again", answer)
			}
			if ended, open := rig.goneJoinsOf("agent-1"); len(ended) != 0 || len(open) != 1 {
				t.Fatalf("control: after the second failed write agent-1 has the ended joins %+v and the open ones %+v; want its one join still open", ended, open)
			}

			// The store takes the end now; the registry answers as before.
			rig.round()

			if tries := rig.envoy.attempts("agent-1"); len(tries) != 1 {
				t.Errorf("a round that read %s and whose end of agent-1's join went through sent it:\n%s\nwant only the pointer from before it went", answer, pointersOf(tries))
			}
			ended, open := rig.goneJoinsOf("agent-1")
			if len(ended) != 1 || len(open) != 0 || !ended[0].LeftAt.Equal(stopped.Add(time.Hour)) {
				t.Fatalf("agent-1 has the ended joins %+v and the open ones %+v; want its join ended at %s, its last registration plus an hour, with the reason %q", ended, open, stopped.Add(time.Hour), storage.LeaveSessionGone)
			}

			rig.join("agent-1")
			line := rig.say("sess-1", "the way is open")
			rig.round()
			if stored := rig.envoy.to("agent-1"); stored[len(stored)-1].number(t, "to_ms") != line {
				t.Errorf("control: agent-1 joined again once its old join's end was written, and got:\n%s\nwant a pointer of its new join to %d", pointersOf(stored), line)
			}
		})
	}
	t.Run("a JOIN", func(t *testing.T) {
		rig := newJoinRig(t, "")
		stopped, step := rig.markedGone()
		rig.envoy.lives("agent-1", "agent agent-1")
		step.arm("end")

		err := rig.roster.deliver(context.Background(), joinText, "agent-1", storage.MessageOrder{})
		rig.settled()

		if err == nil {
			t.Errorf("agent-1's JOIN was taken while the end of its old join, which Envoy reported gone, could not be written; want it refused, so Envoy brings it again")
		}
		if !step.spent() {
			t.Errorf("the JOIN made no write to end agent-1's old join; want the end the gone answer gave written first")
		}
		if ended, open := rig.goneJoinsOf("agent-1"); len(ended) != 0 || len(open) != 1 {
			t.Errorf("control: after the refused JOIN agent-1 has the ended joins %+v and the open ones %+v; want its old join still open, and no new one", ended, open)
		}

		// Envoy brings the JOIN again, and the store takes the end now.
		rig.join("agent-1")

		ended, open := rig.goneJoinsOf("agent-1")
		if len(ended) != 1 || !ended[0].LeftAt.Equal(stopped.Add(time.Hour)) {
			t.Errorf("agent-1's joins that Envoy ended are %+v; want its old join ended at %s, its last registration plus an hour", ended, stopped.Add(time.Hour))
		}
		if len(open) != 1 || !open[0].JoinedAt.Equal(rig.clock.Now()) {
			t.Errorf("agent-1's open joins are %+v; want one, made by the JOIN at %s", open, rig.clock.Now())
		}
		line := rig.say("sess-1", "the way is open")
		rig.round()
		if stored := rig.envoy.to("agent-1"); stored[len(stored)-1].number(t, "to_ms") != line {
			t.Errorf("agent-1 joined again once its old join's end was written, and got:\n%s\nwant a pointer of its new join to %d", pointersOf(stored), line)
		}
	})
	t.Run("a waiting join, and a round that reads the agent live again", func(t *testing.T) {
		rig := newJoinRig(t, "")
		rig.join("agent-1")
		stopped := rig.clock.Now()
		rig.envoy.gone("agent-1", stopped)
		rig.clock.Advance(time.Hour + time.Minute)
		rig.record("sess-1")
		rig.say("sess-1", "the bridge holds")
		step := &failingStep{JoinedStore: rig.rounds}
		rig.useStore(step)
		step.arm("end")
		rig.round()
		if !step.spent() {
			t.Fatal("control: the round made no write to end the waiting join of agent-1, so it never read the agent gone")
		}
		if open := rig.openJoin("agent-1"); open.SessionID != "" {
			t.Fatalf("control: the join of agent-1 is %+v; agent-1 went away before sess-1 began, so the answer must leave it waiting", open)
		}

		rig.envoy.lives("agent-1", "agent agent-1")
		rig.round()

		if tries := rig.envoy.attempts("agent-1"); len(tries) != 0 {
			t.Errorf("Envoy reported agent-1 gone before sess-1 began, and it was sent:\n%s\nwant nothing", pointersOf(tries))
		}
		for _, a := range rig.listed("sess-1") {
			if a.Agent == "agent-1" {
				t.Errorf("the page of sess-1 lists agent-1 as %+v; Envoy last saw it more than an hour before sess-1 began, so want no row there", a)
			}
		}
		var ended []storage.JoinedAgent
		for _, a := range rig.joins() {
			if a.Agent == "agent-1" && !a.LeftAt.IsZero() {
				ended = append(ended, a)
			}
		}
		if len(ended) != 1 || ended[0].SessionID != "" || ended[0].LeaveReason != storage.LeaveSessionGone || !ended[0].LeftAt.Equal(stopped.Add(time.Hour)) {
			t.Errorf("agent-1's ended joins are %+v; want its waiting join ended unbound at %s, with the reason %q", ended, stopped.Add(time.Hour), storage.LeaveSessionGone)
		}
	})
}
