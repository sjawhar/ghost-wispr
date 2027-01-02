package voice

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/storage/storagetest"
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
// refinement does. The rig's meetings end with no recording, and the store
// starts a refinement only of a session that names one, so the meeting first
// gets the recording its refinement reads (RecordKeptRecording).
func (r *joinRig) refine(id string) {
	r.t.Helper()
	if _, recorded, err := r.store.RecordKeptRecording(id, "meeting.wav", nil); err != nil || !recorded {
		r.t.Fatalf("give %s its recording: recorded %t, %v", id, recorded, err)
	}
	segments := []storage.RefinedSegment{{RecordingPath: "meeting.wav", RecordingSHA256: "0123", FirstWordOrdinal: 0, LastWordOrdinal: 0, Text: "the refined line", Start: 1, End: 2}}
	if _, _, err := storagetest.PublishRefinement(r.store, id, "the refined line", "refinement-model", nil, segments); err != nil {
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

// lastOfThree fails the test unless the pointers agent got name the three
// lines the room spoke once between them and none of the refinement, and the
// last of them says the join is over, at last.
//
// One pointer is the shape where no live pointer of the meeting went. Where
// a live send was out when the meeting ended, that pointer's flight is
// resent first — the agent reads its lines from Envoy's copy — and the last
// pointer is the empty range at its end (B3), so two pointers name the three
// lines once between them.
func (r *joinRig) lastOfThree(agent string, last int64) {
	r.t.Helper()
	stored := r.envoy.to(agent)
	if len(stored) == 0 {
		r.t.Fatalf("Envoy stored no pointer for %s, want the last pointer of the three lines the room spoke", agent)
	}
	lines := int64(0)
	for _, p := range stored {
		lines += p.number(r.t, "lines")
	}
	end := stored[len(stored)-1]
	if lines != 3 || end.field("ended") != "true" || end.number(r.t, "to_ms") != last {
		r.t.Errorf("%s got %d lines over %d pointers, the last ended %q at to_ms %d; want the 3 lines the room spoke, named once, and a last pointer to %d:\n%s",
			agent, lines, len(stored), end.field("ended"), end.number(r.t, "to_ms"), last, pointersOf(stored))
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
				rig.useStore(&failingStep{JoinedStore: rig.rounds, call: "bind", times: tc.bindFails})
				err := rig.roster.SessionSealed("sess-1")
				rig.useStore(rig.rounds)
				if err == nil {
					t.Fatal("the sealed hook reported the last ranges fixed while every bind of the waiting join failed")
				}
			}
			rig.seal("sess-1")
			rig.refine("sess-1")
			rig.roster.SessionEnded("sess-1")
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
	rig.useStore(sampled)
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
	rig.useStore(rig.rounds)
	rig.refine("sess-1")
	rig.roster.SessionEnded("sess-1")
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

			rig.useStore(&failingStep{JoinedStore: rig.rounds, call: "lines", times: tc.fails})
			err := rig.roster.SessionSealed("sess-1")
			rig.useStore(rig.rounds)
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
			rig.roster.SessionEnded("sess-1")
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

	rig.useStore(&unreadableMeeting{JoinedStore: rig.rounds, sessionID: "sess-1"})
	err := rig.roster.deliver(context.Background(), joinText, "agent-1", onStreamA(2))
	rig.useStore(rig.rounds)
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

// landAtTheEnd has a live pointer of sess-1 to agent-1 land once the meeting
// has ended and its last range is fixed. The pointer's flight is on the join's
// row while the seal runs, so the seal fixes the last range from its to_ms and
// waits for no send (B3). The store's call named fails while the pointer
// lands; with "", none does. It returns the stored time of the meeting's
// last line, which the live pointer did not name.
func (r *joinRig) landAtTheEnd(call string) int64 {
	r.t.Helper()
	r.record("sess-1")
	r.join("agent-1")
	r.say("sess-1", "the bridge holds")
	started, release := r.envoy.holdNextSend()
	round := make(chan struct{})
	go func() { defer close(round); r.round() }()
	r.awaitSend(started, "the live pointer")
	r.clock.Advance(time.Second)
	tail := r.say("sess-1", "the hinge is cut")
	r.endWrite("sess-1")
	r.seal("sess-1")
	if call != "" {
		r.useStore(&failingStep{JoinedStore: r.rounds, call: call})
	}
	close(release)
	<-round
	r.useStore(r.rounds)
	return tail
}

// lastAfterLive fails the test unless stored is the live pointer and then
// the last pointer from its to_ms to tail: the one line it did not name.
//
// Envoy stores one message for each idempotency key, so a pointer sent again
// under a key already stored is one message. A restart gives the test a new
// fake hub, which holds nothing of the one before it, so the keys are
// counted here instead.
func lastAfterLive(t *testing.T, stored []sentPointer, tail int64) {
	t.Helper()
	var once []sentPointer
	seen := map[string]bool{}
	for _, p := range stored {
		if !seen[p.key] {
			seen[p.key] = true
			once = append(once, p)
		}
	}
	stored = once
	if len(stored) != 2 {
		t.Fatalf("Envoy stored %d pointers, want the live one and the last:\n%s", len(stored), pointersOf(stored))
	}
	live, end := stored[0], stored[1]
	if end.field("ended") != "true" || end.number(t, "since") != live.number(t, "to_ms") || end.number(t, "to_ms") != tail || end.number(t, "lines") != 1 {
		t.Errorf("the last pointer is ended %q, since %d, to_ms %d, %d lines; want true, since %d (the live pointer's to_ms), to %d, 1 line:\n%s",
			end.field("ended"), end.number(t, "since"), end.number(t, "to_ms"), end.number(t, "lines"), live.number(t, "to_ms"), tail, pointersOf(stored))
	}
}

// envoyDownAfterOneStore is Envoy going down once it has taken one send:
// each send after it is refused, and the hub stores nothing of it.
type envoyDownAfterOneStore struct {
	*joinEnvoy
	sends atomic.Int32
}

func (e *envoyDownAfterOneStore) Send(ctx context.Context, request *envoy.SendRequest) (envoy.SendResult, error) {
	if e.sends.Add(1) > 1 {
		return envoy.SendResult{}, errEnvoyDown
	}
	return e.joinEnvoy.Send(ctx, request)
}

// owesTheLastPointer fails the test unless agent's ended join is still owed
// its last pointer.
func (r *joinRig) owesTheLastPointer(agent string) {
	r.t.Helper()
	owed, err := r.store.JoinedAgentsOwedAPointer()
	if err != nil {
		r.t.Fatal(err)
	}
	for i := range owed {
		if owed[i].Agent == agent && owed[i].Owed != nil {
			return
		}
	}
	r.t.Fatalf("control: %s is owed no last pointer before the restart, so the unit that comes up has none to send: %+v", agent, owed)
}

// TestAFailedRaiseOfALastPointerNamesNoLineTwice fails if a live pointer
// Envoy stored while the meeting ended has its lines named again by the last
// pointer. The last range is fixed from the flight's to_ms, and the landing
// write that moves the cursor there matches the flight and not an open join
// (ruling V1), so a landing write that fails leaves the flight on the row and
// the pointer is sent again under its own key; the last pointer still begins
// where the live one ended. The run where that write goes through is the
// control. It breaks if the last range is fixed from the row's cursor, and if
// a landing write that failed drops the flight.
func TestAFailedRaiseOfALastPointerNamesNoLineTwice(t *testing.T) {
	runParallel(t)
	for name, call := range map[string]string{"control: the pointer lands": "", "the landing write fails": "cursor"} {
		t.Run(name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			tail := rig.landAtTheEnd(call)
			rig.roster.SessionEnded("sess-1")
			rig.settled()
			rig.clock.Advance(time.Minute)
			rig.round()

			lastAfterLive(t, rig.envoy.to("agent-1"), tail)
		})
	}
}

// TestTheRowCarriesTheFlightAndTheLastRangeAcrossARestart fails if what the last
// pointer begins at is held in memory alone, which a restart loses: the row
// holds the flight and the range the end fixed from it, so the unit that
// comes up after that round still sends the last pointer from the live
// pointer's to_ms. Envoy goes down once it has stored the live pointer, so
// each send the agent's rounds make after it is refused, and the last
// pointer is still owed at the restart. The run where the landing write goes
// through is the control. It breaks if any part of a flight is kept in
// memory.
func TestTheRowCarriesTheFlightAndTheLastRangeAcrossARestart(t *testing.T) {
	runParallel(t)
	for name, call := range map[string]string{"control: the pointer lands": "", "the landing write fails": "cursor"} {
		t.Run(name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.useEnvoy(&envoyDownAfterOneStore{joinEnvoy: rig.envoy})
			tail := rig.landAtTheEnd(call)
			rig.clock.Advance(time.Minute)
			rig.round()
			rig.owesTheLastPointer("agent-1")

			after := rig.restart()
			after.envoy.lives("agent-1", "agent agent-1")
			after.round()
			lastAfterLive(t, append(rig.envoy.to("agent-1"), after.envoy.to("agent-1")...), tail)
		})
	}
}

// TestAFailedReadOfTheOwedJoinsCostsTheLastPointerNothing fails if the last
// pointer a meeting's end fixed names the lines of a live pointer Envoy
// stored while the joins owed a last pointer could not be read. The landing
// write needs no such read: it matches the row's own flight and moves the
// cursor to where that range ends in one statement, so a read that failed
// costs the pointer nothing. The run where the read goes through is the
// control. It breaks if the landing of a pointer is decided by a read of
// what the joins are owed.
func TestAFailedReadOfTheOwedJoinsCostsTheLastPointerNothing(t *testing.T) {
	runParallel(t)
	for name, call := range map[string]string{"control: the read goes through": "", "the read of what the joins are owed fails": "read"} {
		t.Run(name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			tail := rig.landAtTheEnd(call)
			rig.roster.SessionEnded("sess-1")
			rig.settled()
			rig.clock.Advance(time.Minute)
			rig.round()

			lastAfterLive(t, rig.envoy.to("agent-1"), tail)
		})
	}
}

// TestAFailedReadOfTheOwedJoinsCostsThePointerNothingAcrossARestart fails if what the
// last pointer begins at, after a round whose read of the owed joins failed,
// stays in memory alone, which a restart loses: the row holds it, so the unit
// that comes up after that round still sends the last pointer from the live
// pointer's to_ms. Envoy goes down once it has stored the live pointer, so
// the last pointer is refused and still owed at the restart. The run where
// the read goes through is the control.
func TestAFailedReadOfTheOwedJoinsCostsThePointerNothingAcrossARestart(t *testing.T) {
	runParallel(t)
	for name, call := range map[string]string{"control: the read goes through": "", "the read of what the joins are owed fails": "read"} {
		t.Run(name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.useEnvoy(&envoyDownAfterOneStore{joinEnvoy: rig.envoy})
			tail := rig.landAtTheEnd(call)
			rig.clock.Advance(time.Minute)
			rig.round()
			rig.owesTheLastPointer("agent-1")

			after := rig.restart()
			after.envoy.lives("agent-1", "agent agent-1")
			after.round()
			lastAfterLive(t, append(rig.envoy.to("agent-1"), after.envoy.to("agent-1")...), tail)
		})
	}
}

// TestALivePointerNoReadCouldPlaceNamesItsLinesOnce fails if the next live
// pointer of a join names the lines of one Envoy stored while the open joins
// could not be read: that read says where the join's next range starts, and
// one that failed must not lose the range the stored pointer named. The
// cursor is written as soon as the pointer lands (holdLandedLocked). The run
// where the read goes through is the control.
func TestALivePointerNoReadCouldPlaceNamesItsLinesOnce(t *testing.T) {
	runParallel(t)
	for name, call := range map[string]string{"control: the read goes through": "", "the read of the open joins fails": "open"} {
		t.Run(name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.record("sess-1")
			rig.join("agent-1")
			first := rig.say("sess-1", "the bridge holds")
			started, release := rig.envoy.holdNextSend()
			round := make(chan struct{})
			go func() { defer close(round); rig.round() }()
			rig.awaitSend(started, "the live pointer")
			if call != "" {
				rig.useStore(&failingStep{JoinedStore: rig.rounds, call: call})
			}
			close(release)
			<-round
			rig.useStore(rig.rounds)

			rig.clock.Advance(time.Minute)
			next := rig.say("sess-1", "the hinge is cut")
			rig.clock.Advance(time.Second)
			rig.round()

			stored := rig.envoy.to("agent-1")
			if len(stored) != 2 {
				t.Fatalf("Envoy stored %d pointers, want one of each line:\n%s", len(stored), pointersOf(stored))
			}
			if stored[1].number(t, "since") != first || stored[1].number(t, "to_ms") != next || stored[1].number(t, "lines") != 1 {
				t.Errorf("the next live pointer is since %d, to_ms %d, %d lines; want since %d (the pointer before it), to %d, 1 line:\n%s",
					stored[1].number(t, "since"), stored[1].number(t, "to_ms"), stored[1].number(t, "lines"), first, next, pointersOf(stored))
			}
		})
	}
}
