package voice

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// These are R1's tests: the roster asks the recorder's phase two questions,
// joinTarget and liveMeeting, instead of reading one "a meeting records"
// flag. Each phase reader is a switch naming every phase with no default
// (TestEveryPhaseSwitchNamesEveryPhase).

// pointerOf is the pointer sent to an agent that names ms of session, and
// whether one was sent. A pointer names ms when ms is above its since and
// at or below its to_ms.
func pointerOf(t *testing.T, sent []sentPointer, session string, ms int64) (sentPointer, bool) {
	t.Helper()
	for _, p := range sent {
		if p.field("session") != session {
			continue
		}
		if p.number(t, "since") < ms && ms <= p.number(t, "to_ms") {
			return p, true
		}
	}
	return sentPointer{}, false
}

// TestLivePointersGoOnAfterAnEndThatFailedWithItsCloseTimeStored fails if
// the lines a meeting stores after an end of it failed, once that end stored
// when the recording closed, reach no joined agent (R-B1). Such a meeting
// goes on recording until the end's retry ends it at that close time
// (session.PhaseEndFailedRecording), so its lines are its joined agents'
// as every other line of it is.
//
// Its control is the same meeting with no failed end: the pointer must go
// in that case whatever the roster reads, which shows the rig, the round
// and the check can carry a live pointer at all.
func TestLivePointersGoOnAfterAnEndThatFailedWithItsCloseTimeStored(t *testing.T) {
	runParallel(t)
	for _, failed := range []bool{false, true} {
		name := "control: no end was tried"
		if failed {
			name = "an end that stored the close time and then failed"
		}
		t.Run(name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.record("m1")
			rig.join("agent-1")
			first := rig.say("m1", "the bridge holds")
			rig.round()
			if _, named := pointerOf(t, rig.envoy.to("agent-1"), "m1", first); !named {
				t.Fatalf("control: the first line %d is in no pointer to agent-1: %s", first, pointersOf(rig.envoy.to("agent-1")))
			}
			if failed {
				rig.failEndRecording("m1", rig.clock.Now())
			}
			rig.clock.Advance(time.Second)
			later := rig.say("m1", "the hinge is cut")
			rig.clock.Advance(time.Minute)
			rig.round()
			if _, named := pointerOf(t, rig.envoy.to("agent-1"), "m1", later); !named {
				t.Errorf("the line %d, stored after the end of m1 failed with its close time stored, is in no pointer to agent-1: %s", later, pointersOf(rig.envoy.to("agent-1")))
			}
		})
	}
}

// TestAJoinMadeAfterAFailedEndStoredItsCloseTimeWaits fails if a JOIN made
// after an end of the meeting stored when its recording closed is bound to
// that meeting, by the JOIN or by the round that follows it (N2, B5(a)'s
// second order). The retry of that end ends the meeting at the stored close
// time, which is before this JOIN, so a join bound to it would end at once,
// before it was made, and the agent would hear nothing of it. It waits for
// the next meeting instead.
//
// Two readers must agree for that: joinTarget, which names no meeting in
// PhaseEndFailedRecording, and the store, which admits an active row only
// when its closed_at is empty or after the join
// (storage.SQLiteStore.FirstSessionNotEndedBy). The round after the JOIN
// asks the second with live naming the meeting, so both are read here.
//
// This behaviour already holds at the commit before R1, so it was not red
// first; the two cut controls of R1's report, one per reader, prove the
// check can fail.
func TestAJoinMadeAfterAFailedEndStoredItsCloseTimeWaits(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("m1")
	rig.say("m1", "the bridge holds")
	rig.failEndRecording("m1", rig.clock.Now())
	rig.clock.Advance(time.Second)
	rig.join("agent-1")
	if got := rig.openJoin("agent-1").SessionID; got != "" {
		t.Errorf("the JOIN made after the end of m1 stored its close time listens to %q; want it waiting for the next meeting", got)
	}
	rig.clock.Advance(time.Minute)
	rig.round()
	if got := rig.openJoin("agent-1").SessionID; got != "" {
		t.Errorf("the round bound the join made after the end of m1 stored its close time to %q; want it still waiting: that end is retried at a time before the join", got)
	}
	// The control: the same JOIN while the meeting records is bound to it,
	// and a waiting join made before the close time binds to it in a round
	// (TestAWaitingJoinBindsToALiveMeetingWhoseCloseTimeIsAfterIt).
	rig.record("m2")
	rig.clock.Advance(time.Second)
	rig.join("agent-2")
	if got := rig.openJoin("agent-2").SessionID; got != "m2" {
		t.Errorf("control: the JOIN made while m2 records listens to %q, want m2", got)
	}
}

// TestAWaitingJoinBindsToALiveMeetingWhoseCloseTimeIsAfterIt fails if a join
// made before an end stored the meeting's close time does not bind to that
// meeting (B5(a)'s first order). The end that failed ends the meeting at
// that close time, which is after this join, so the join heard the meeting
// and is owed its lines.
//
// Its control is the other order, in the test above: a join made after the
// close time waits.
func TestAWaitingJoinBindsToALiveMeetingWhoseCloseTimeIsAfterIt(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	// The join waits: no meeting records when it is made.
	rig.join("agent-1")
	if got := rig.openJoin("agent-1").SessionID; got != "" {
		t.Fatalf("control: the JOIN made while no meeting records listens to %q, want it waiting", got)
	}
	rig.clock.Advance(time.Second)
	rig.record("m1")
	line := rig.say("m1", "the bridge holds")
	rig.failEndRecording("m1", rig.clock.Now())
	rig.clock.Advance(time.Second)
	rig.round()
	if got := rig.openJoin("agent-1").SessionID; got != "m1" {
		t.Fatalf("the join made before m1's end stored its close time listens to %q, want m1", got)
	}
	if _, named := pointerOf(t, rig.envoy.to("agent-1"), "m1", line); !named {
		t.Errorf("the line %d of m1 is in no pointer to agent-1: %s", line, pointersOf(rig.envoy.to("agent-1")))
	}
}

// TestTheRoundBindsByTheMeetingItReadsAtTheBind fails if the round binds a
// waiting join by a meeting it read before its registry read, and not by the
// one it reads at the bind, under r.mu (B5(b)). Between the two the end of
// the meeting is claimed: the manager still names it, and the store still
// holds it active with no close time, so a round that bound by the earlier
// read would bind the join to a meeting whose end time is already before it.
//
// The control is the same round with no end claimed: the join binds.
func TestTheRoundBindsByTheMeetingItReadsAtTheBind(t *testing.T) {
	runParallel(t)
	for _, claimed := range []bool{false, true} {
		name := "control: no end is claimed while the read is held"
		if claimed {
			name = "the end of the meeting is claimed while the read is held"
		}
		t.Run(name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			// agent-1's join waits: no meeting records when it is made.
			rig.join("agent-1")
			rig.clock.Advance(time.Second)
			rig.record("m1")
			rig.say("m1", "the bridge holds")
			started, release := rig.envoy.holdNextLookupOf("agent-1")
			done := make(chan struct{})
			go func() { defer close(done); rig.round() }()
			select {
			case <-started:
			case <-time.After(10 * time.Second):
				t.Fatal("the round's registry read of agent-1 did not start within 10 s")
			}
			if claimed {
				rig.claimEnd("m1")
			}
			close(release)
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the round did not return within 10 s of the read being let go")
			}
			got := rig.openJoin("agent-1").SessionID
			if !claimed {
				if got != "m1" {
					t.Fatalf("control: with no end claimed the waiting join listens to %q, want m1", got)
				}
				return
			}
			if got != "" {
				t.Errorf("the round bound the waiting join to %q, read before its registry read; want it waiting: the end of m1 was claimed before the bind, and ends it at a time before this join", got)
			}
		})
	}
}

// TestEveryPhaseSwitchNamesEveryPhase fails if a switch over MeetingPhase in
// this package names fewer than every phase, or has a default: a phase added
// later must be decided by each reader, and not read as an old one by
// accident. It is the roster's copy of internal/session's test of the same
// name, over the phases the roster declares.
//
// It fails too if it read fewer than two such switches, so a rename that
// hides them from it cannot pass as a clean run.
func TestEveryPhaseSwitchNamesEveryPhase(t *testing.T) {
	runParallel(t)
	want := make([]string, 0, len(meetingPhases))
	for _, p := range meetingPhases {
		want = append(want, phaseConstName(p))
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	read := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			sw, ok := n.(*ast.SwitchStmt)
			if !ok {
				return true
			}
			named, hasDefault := phaseCases(sw)
			if len(named) == 0 {
				return true
			}
			read++
			if hasDefault {
				t.Errorf("%s: a switch over the meeting's phase has a default; every phase must be named, so a phase added later is decided and not read as an old one", file)
			}
			for _, name := range want {
				if !slices.Contains(named, name) {
					t.Errorf("%s: a switch over the meeting's phase does not name %s; it names %v", file, name, named)
				}
			}
			return true
		})
	}
	if read < 2 {
		t.Errorf("read %d switches over the meeting's phase in %d files, want at least 2 (joinTarget, liveMeeting, String): the test found none to check", read, len(files))
	}
}

// phaseCases are the phase names a switch's cases hold, and whether it has a
// default. A switch is one over the meeting's phase when a case names a
// phase constant of this package.
func phaseCases(sw *ast.SwitchStmt) (named []string, hasDefault bool) {
	for _, stmt := range sw.Body.List {
		clause, ok := stmt.(*ast.CaseClause)
		if !ok {
			continue
		}
		if clause.List == nil {
			hasDefault = true
			continue
		}
		for _, expr := range clause.List {
			ident, ok := expr.(*ast.Ident)
			if !ok {
				continue
			}
			if slices.ContainsFunc(meetingPhases, func(p MeetingPhase) bool { return phaseConstName(p) == ident.Name }) {
				named = append(named, ident.Name)
			}
		}
	}
	if len(named) == 0 {
		return nil, false
	}
	return named, hasDefault
}

// phaseConstName is the Go name of a phase's constant.
func phaseConstName(p MeetingPhase) string {
	switch p {
	case PhaseNone:
		return "PhaseNone"
	case PhaseStarting:
		return "PhaseStarting"
	case PhaseRecording:
		return "PhaseRecording"
	case PhaseEnding:
		return "PhaseEnding"
	case PhaseEndFailedRecording:
		return "PhaseEndFailedRecording"
	case PhaseEndFailedSealed:
		return "PhaseEndFailedSealed"
	}
	return ""
}

// TestEveryPhaseHasAnAnswerToBothQuestions fails if joinTarget or
// liveMeeting answers a phase with neither the meeting nor none, and names
// the answer each phase has, so a change of one is a change of this list.
func TestEveryPhaseHasAnAnswerToBothQuestions(t *testing.T) {
	runParallel(t)
	const id = "m1"
	for _, c := range []struct {
		phase        MeetingPhase
		target, live string
	}{
		{PhaseNone, "", ""},
		{PhaseStarting, "", ""},
		{PhaseRecording, id, id},
		{PhaseEnding, "", ""},
		{PhaseEndFailedRecording, "", id},
		{PhaseEndFailedSealed, "", id},
	} {
		t.Run(c.phase.String(), func(t *testing.T) {
			if got := joinTarget(id, c.phase); got != c.target {
				t.Errorf("joinTarget(%q, %s) = %q, want %q", id, c.phase, got, c.target)
			}
			if got := liveMeeting(id, c.phase); got != c.live {
				t.Errorf("liveMeeting(%q, %s) = %q, want %q", id, c.phase, got, c.live)
			}
		})
	}
	if len(meetingPhases) != 6 {
		t.Errorf("the roster has %d phases, and this test names 6: give the new one both answers", len(meetingPhases))
	}
}
