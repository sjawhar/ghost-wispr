package voice

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// These tests hold the meeting's lines to the ranges the sealed hook fixes.
// The recorder's manager starts the batch refinement, which replaces a
// meeting's lines and their times, once the hook reports every last range of
// the meeting fixed (session.Manager.SetSessionSealedHook). A range fixed
// later would count the refined lines: three lines the room spoke reach the
// agent as one.

// seal runs the sealed hook for meeting id, as the manager's end does, and
// fails the test unless it reports the meeting's last ranges fixed.
func (r *joinRig) seal(id string) {
	r.t.Helper()
	if err := r.roster.SessionSealed(id); err != nil {
		r.t.Fatalf("the sealed hook of %s: %v", id, err)
	}
}

// refine replaces meeting id's lines with one refined line, as the batch
// refinement does.
func (r *joinRig) refine(id string) {
	r.t.Helper()
	segments := []storage.RefinedSegment{{RecordingPath: "meeting.wav", RecordingSHA256: "0123", FirstWordOrdinal: 0, LastWordOrdinal: 0, Text: "the refined line", Start: 1, End: 2}}
	if _, err := r.store.PublishRefinementAtGeneration(id, "the refined line", "refinement-model", nil, segments, 0); err != nil {
		r.t.Fatalf("refine %s: %v", id, err)
	}
}

// threeLines stores the three lines the seal tests' meeting holds, and
// returns the stored time of the last.
func (r *joinRig) threeLines(id string) int64 {
	r.t.Helper()
	r.say(id, "the bridge holds")
	r.say(id, "the hinge is cut")
	return r.say(id, "the door is open")
}

// lastOfThree fails the test unless agent's one pointer is the last pointer
// of the three lines the room spoke, to last, and none of the refinement.
func (r *joinRig) lastOfThree(agent string, last int64) {
	r.t.Helper()
	p := r.onePointer(agent)
	if p.field("ended") != "true" || p.number(r.t, "lines") != 3 || p.number(r.t, "to_ms") != last {
		r.t.Errorf("the last pointer is ended %q, %d lines to_ms %d; want true, 3 lines to %d, the lines the room spoke:\n%s",
			p.field("ended"), p.number(r.t, "lines"), p.number(r.t, "to_ms"), last, p.text)
	}
}

// TestTheSealedHookFixesTheLastRangeOfAJoinThatWaitedForTheMeeting fails if
// the sealed hook leaves the range of a join that waited for the meeting
// unfixed: no round had bound it before the meeting ended, so the hook must
// bind it and end it with the meeting. A bind that fails on every try of one
// call must make the hook report an error, which holds the refinement, and a
// later call fixes the range. The join a round bound before the end is the
// control. It breaks if the hook fixes only the joins already bound, and if
// it reports nil while a join of the meeting still waits for it.
func TestTheSealedHookFixesTheLastRangeOfAJoinThatWaitedForTheMeeting(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name       string
		boundFirst bool
		bindFails  int
	}{
		{"control: a join a round bound", true, 0},
		{"a join that still waits", false, 0},
		{"a join whose bind fails on every try", false, sealAttempts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.join("agent-1")
			rig.clock.Advance(time.Millisecond)
			rig.record("sess-1")
			last := rig.threeLines("sess-1")
			if tc.boundFirst {
				// The round binds the join; the send fails, so the cursor
				// stays at the meeting's start.
				rig.envoy.fails(errEnvoyDown)
				rig.round()
				rig.envoy.fails(nil)
				if bound := rig.openJoin("agent-1"); bound.SessionID != "sess-1" {
					t.Fatalf("control: the round left the join listening to %q, want sess-1", bound.SessionID)
				}
			}
			rig.endWrite("sess-1")

			if tc.bindFails > 0 {
				rig.roster.cfg.Store = &failingStep{JoinedStore: rig.rounds, call: "bind", times: tc.bindFails}
				err := rig.roster.SessionSealed("sess-1")
				rig.roster.cfg.Store = rig.rounds
				if err == nil {
					t.Fatal("the sealed hook reported the last ranges fixed while every bind of the waiting join failed")
				}
			}
			rig.seal("sess-1")
			rig.refine("sess-1")
			rig.roster.SessionEnded(context.Background(), "sess-1")
			rig.round()

			rig.lastOfThree("agent-1", last)
		})
	}
}

// sampledMeeting is the store with the first read of a meeting's row held
// open after the read, so a test can end the meeting between a JOIN's read
// of what records and the JOIN's write.
type sampledMeeting struct {
	JoinedStore
	once    atomic.Bool
	sampled chan struct{}
	release chan struct{}
}

func (s *sampledMeeting) GetSession(id string) (storage.Session, error) {
	row, err := s.JoinedStore.GetSession(id)
	if s.once.CompareAndSwap(false, true) {
		close(s.sampled)
		<-s.release
	}
	return row, err
}

// TestAJoinThatReadTheMeetingBeforeItsEndHasItsLastRangeFixed fails if a
// JOIN that read the meeting as recording, and wrote its row after the
// sealed hook ran, holds a join whose last range nobody fixed: the
// refinement then replaces the lines before any sweep counts them. The JOIN
// reads the meeting under the roster's lock, which the hook takes, so the
// hook waits for the row and ends it with the meeting. It breaks if Join
// reads what records before it takes the lock.
//
// The hook is given a moment to run before the JOIN goes on, and with the
// read under the lock it cannot: the moment decides only whether the hook
// runs first where the read is outside the lock, never whether the test
// passes.
func TestAJoinThatReadTheMeetingBeforeItsEndHasItsLastRangeFixed(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	last := rig.threeLines("sess-1")
	sampled := &sampledMeeting{JoinedStore: rig.rounds, sampled: make(chan struct{}), release: make(chan struct{})}
	rig.roster.cfg.Store = sampled
	rig.envoy.lives("agent-1", "the bridge agent")
	joined := make(chan error, 1)
	go func() { joined <- rig.roster.Join(context.Background(), "agent-1", storage.MessageOrder{}) }()
	select {
	case <-sampled.sampled:
	case <-time.After(30 * time.Second):
		t.Fatal("the JOIN never read the meeting that records")
	}

	rig.endWrite("sess-1")
	sealed := make(chan error, 1)
	go func() { sealed <- rig.roster.SessionSealed("sess-1") }()
	select {
	case err := <-sealed:
		sealed <- err
	case <-time.After(200 * time.Millisecond):
	}
	close(sampled.release)
	if err := <-joined; err != nil {
		t.Fatalf("JOIN: %v", err)
	}
	if err := <-sealed; err != nil {
		t.Fatalf("the sealed hook: %v", err)
	}
	rig.roster.cfg.Store = rig.rounds
	rig.refine("sess-1")
	rig.roster.SessionEnded(context.Background(), "sess-1")
	rig.round()

	rig.lastOfThree("agent-1", last)
}

// TestASealedHookThatCannotCountTheLinesSaysSoUntilItCan fails if the
// sealed hook reports a meeting's last ranges fixed while a read of the
// lines failed on every try, or lets one failed read through to the
// refinement. The manager holds the refinement while the hook reports an
// error and calls it again (session.Manager.awaitSessionSealed), so the
// range is still counted over the lines the room spoke. One failed read is
// tried again within the hook. It breaks if the hook tries once, if it
// reports nil whatever the sweep left open, and if a call after the store
// recovers does not fix the range.
func TestASealedHookThatCannotCountTheLinesSaysSoUntilItCan(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name  string
		fails int
	}{
		{"control: no read fails", 0},
		{"one read fails", 1},
		{"every try of one call fails", sealAttempts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.record("sess-1")
			rig.join("agent-1")
			last := rig.threeLines("sess-1")
			rig.endWrite("sess-1")

			rig.roster.cfg.Store = &failingStep{JoinedStore: rig.rounds, call: "lines", times: tc.fails}
			err := rig.roster.SessionSealed("sess-1")
			rig.roster.cfg.Store = rig.rounds
			if tc.fails < sealAttempts {
				if err != nil {
					t.Fatalf("the sealed hook reported %v after %d failed reads; want the range fixed on a later try", err, tc.fails)
				}
			} else {
				if err == nil {
					t.Fatal("the sealed hook reported the last ranges fixed while every read of the lines failed")
				}
				if open := rig.openJoin("agent-1"); open.SessionID != "sess-1" {
					t.Fatalf("after the failed hook the join is %+v; want it open and bound to sess-1", open)
				}
				rig.seal("sess-1")
			}
			rig.refine("sess-1")
			rig.roster.SessionEnded(context.Background(), "sess-1")
			rig.round()

			rig.lastOfThree("agent-1", last)
		})
	}
}

// TestAJoinIsRefusedWhileItsOldJoinCannotBeEnded fails if a JOIN is taken
// as delivered, and its place in the stream written, while the agent's old
// join of a meeting that has ended could not be ended. The store adds no row
// beside an open one, so the JOIN would add nothing, and Envoy would never
// bring it again: the agent would hear no meeting. Refused, the JOIN comes
// again once the old meeting can be read. It breaks if Join ignores the
// sweep's failure for the agent.
func TestAJoinIsRefusedWhileItsOldJoinCannotBeEnded(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.joinAt("agent-1", onStreamA(1))
	rig.say("sess-1", "the bridge holds")
	rig.endWrite("sess-1")
	rig.record("sess-2")
	rig.say("sess-2", "another meeting")

	rig.roster.cfg.Store = &unreadableMeeting{JoinedStore: rig.rounds, sessionID: "sess-1"}
	err := rig.roster.deliver(context.Background(), joinText, "agent-1", onStreamA(2))
	rig.roster.cfg.Store = rig.rounds
	if err == nil {
		t.Fatal("a JOIN whose agent's old join could not be ended was taken as delivered, so Envoy would never bring it again")
	}
	if order, err := rig.store.JoinOrderOf("agent-1"); err != nil || order != onStreamA(1) {
		t.Errorf("after the refused JOIN the agent's newest place is %+v (%v); want %+v, the JOIN unwritten", order, err, onStreamA(1))
	}

	// Envoy brings the refused JOIN again.
	rig.joinAt("agent-1", onStreamA(2))
	if listed := rig.listed("sess-2"); len(listed) != 1 || listed[0].Agent != "agent-1" {
		t.Errorf("sess-2 lists %+v once the JOIN came again; want agent-1", listed)
	}
}

// TestAFailedRaiseOfALastPointerNamesNoLineTwice fails if a live pointer
// Envoy stored while the meeting ended has its lines named again by the last
// pointer because the write that moves the last pointer on failed. The raise
// is kept in memory and written again, as a failed cursor write is. The run
// where the write goes through is the control. It breaks if a failed raise
// is dropped.
func TestAFailedRaiseOfALastPointerNamesNoLineTwice(t *testing.T) {
	runParallel(t)
	for name, fails := range map[string]bool{"control: the raise is written": false, "the raise's write fails": true} {
		t.Run(name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.record("sess-1")
			rig.join("agent-1")
			rig.say("sess-1", "the bridge holds")
			started, release := rig.envoy.holdNextSend()
			round := make(chan struct{})
			go func() { defer close(round); rig.round() }()
			rig.awaitSend(started, "the live pointer")
			rig.clock.Advance(time.Second)
			tail := rig.say("sess-1", "the hinge is cut")
			rig.endWrite("sess-1")
			rig.seal("sess-1")
			if fails {
				rig.roster.cfg.Store = &failingStep{JoinedStore: rig.rounds, call: "raise"}
			}
			close(release)
			<-round
			rig.roster.cfg.Store = rig.rounds
			rig.roster.SessionEnded(context.Background(), "sess-1")
			rig.clock.Advance(time.Minute)
			rig.round()

			stored := rig.envoy.to("agent-1")
			if len(stored) != 2 {
				t.Fatalf("Envoy stored %d pointers, want the live one and the last:\n%s", len(stored), pointersOf(stored))
			}
			live, end := stored[0], stored[1]
			if end.field("ended") != "true" || end.number(t, "since") != live.number(t, "to_ms") || end.number(t, "to_ms") != tail || end.number(t, "lines") != 1 {
				t.Errorf("the last pointer is ended %q, since %d, to_ms %d, %d lines; want true, since %d (the live pointer's to_ms), to %d, 1 line:\n%s",
					end.field("ended"), end.number(t, "since"), end.number(t, "to_ms"), end.number(t, "lines"), live.number(t, "to_ms"), tail, pointersOf(stored))
			}
		})
	}
}
