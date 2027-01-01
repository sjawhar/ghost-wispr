package voice

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// joinMessage is a JOIN as a delivery brings it, from agent-1.
func joinMessage() *envoy.Message {
	return &envoy.Message{EventID: "join-1", SourceSession: "agent-1", Text: "JOIN", IssuedAt: loopBase}
}

// joinLoop is a loop whose deliveries reach rig's roster, with LED 2 and the
// meeting record of the package's loop fakes.
func joinLoop(t *testing.T, rig *joinRig) (*loopRig, *heldRecorder, *fakeWaitingLight) {
	t.Helper()
	light := &fakeWaitingLight{}
	var rec *heldRecorder
	loop := newLoopRig(t, true, func(c *LoopConfig, r *loopRig) {
		rec = &heldRecorder{fakeLoopRecorder: r.rec}
		c.Recorder, c.Waiting, c.Joined = rec, light, rig.roster
		c.Red = func() bool { return true }
	})
	return loop, rec, light
}

func TestAJoinIsListedAndIsNoHeldResult(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.envoy.lives("agent-1", "the bridge agent")
	loop, rec, light := joinLoop(t, rig)
	loop.startSession("sess-1")

	if err := loop.l.Deliver(context.Background(), joinMessage()); err != nil {
		t.Fatalf("JOIN: %v", err)
	}

	listed := rig.listed("sess-1")
	if len(listed) != 1 || listed[0].Agent != "agent-1" || listed[0].Title != "the bridge agent" || listed[0].JoinedAt.IsZero() {
		t.Fatalf("the meeting lists %+v; want agent-1, titled by its Envoy session, with its join time", listed)
	}
	if rows := rec.all(); len(rows) != 0 {
		t.Errorf("the join left %d rows in the meeting record, want none: a join is no held result", len(rows))
	}
	if light.lit() || loop.count("answer_ready") != 0 || loop.count("answer_chime") != 0 {
		t.Errorf("the join lit LED 2 (%v) or played a sound (ready %d, chime %d); a join does neither",
			light.lit(), loop.count("answer_ready"), loop.count("answer_chime"))
	}
}

func TestAJoinWhileNothingRecordsAndAsAReplyIsAJoin(t *testing.T) {
	runParallel(t)
	for name, asReply := range map[string]bool{"on its own": false, "as a reply to the voice's request": true} {
		t.Run(name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.envoy.lives("agent-1", "the bridge agent")
			loop, rec, _ := joinLoop(t, rig)
			var notices int
			loop.l.cfg.Notice = func(context.Context, string, string, string) error { notices++; return nil }
			m := joinMessage()
			if asReply {
				m.InReplyTo = "ask-1"
			} else {
				// The recorder holds no session, so this JOIN meets the
				// voice's no-recording rule, which it must pass.
				loop.setSession("")
			}

			if err := loop.l.Deliver(context.Background(), m); err != nil {
				t.Fatalf("JOIN: %v", err)
			}

			if joins := rig.joins(); len(joins) != 1 || joins[0].Agent != "agent-1" || joins[0].SessionID != "" {
				t.Fatalf("the table holds %+v; want one open join of agent-1 waiting for a meeting", joins)
			}
			if notices != 0 {
				t.Errorf("the join drew %d notices; a join is no message the room must hear", notices)
			}
			if rows := rec.all(); len(rows) != 0 {
				t.Errorf("the join left %d rows in the meeting record, want none", len(rows))
			}
		})
	}
}

// TestOnlyTheWholeWordsJoinAndLeaveAreRead fails if the words an agent sends
// change, or if a message that merely reads like one stops being a held
// result for the room. The skill tells agents these two words and the
// acceptance step sends them, so nothing else may stand in for them.
func TestOnlyTheWholeWordsJoinAndLeaveAreRead(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.envoy.lives("agent-1", "the bridge agent")
	loop, rec, _ := joinLoop(t, rig)
	loop.startSession("sess-1")
	deliver := func(text, eventID string) {
		t.Helper()
		m := joinMessage()
		m.Text, m.EventID = text, eventID
		if err := loop.l.Deliver(context.Background(), m); err != nil {
			t.Fatalf("deliver %q: %v", text, err)
		}
	}

	deliver("JOIN", "join-1")
	if open := rig.openJoin("agent-1"); open.SessionID != "sess-1" {
		t.Fatalf("JOIN listens to %q, want sess-1", open.SessionID)
	}
	deliver("LEAVE", "leave-1")
	if listed := rig.listed("sess-1"); len(listed) != 1 || listed[0].LeaveReason != storage.LeaveMessage {
		t.Fatalf("after LEAVE the meeting lists %+v, want one agent left for %q", listed, storage.LeaveMessage)
	}
	if rows := rec.all(); len(rows) != 0 {
		t.Fatalf("the two words left %d rows in the meeting record, want none", len(rows))
	}

	deliver("join", "held-1")
	if rows := rec.all(); len(rows) != 1 {
		t.Errorf("a one-word answer left %d rows in the meeting record, want the held result", len(rows))
	}
	if listed := rig.listed("sess-1"); len(listed) != 1 || listed[0].LeaveReason != storage.LeaveMessage {
		t.Errorf("a one-word answer changed the roster: %+v", listed)
	}
}

// TestAJoinThatNamesNoSessionIsHeardByTheRoom fails if a message whose whole
// text is JOIN and which names no sender session is swallowed by the
// roster. A person's Dispatch message names none (internal/envoy,
// dispatchText), and the room is meant to hear it, whatever its words are;
// only an agent's own session can join, and a refusal would make Envoy
// bring the message again for ever.
func TestAJoinThatNamesNoSessionIsHeardByTheRoom(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	loop, rec, _ := joinLoop(t, rig)
	loop.startSession("sess-1")
	m := joinMessage()
	m.SourceSession = ""

	if err := loop.l.Deliver(context.Background(), m); err != nil {
		t.Fatalf("a JOIN with no sender session was refused, so Envoy would bring it again: %v", err)
	}

	if rows := rec.all(); len(rows) != 1 {
		t.Errorf("it left %d rows in the meeting record, want the held result the room can hear", len(rows))
	}
	if joins := rig.joins(); len(joins) != 0 {
		t.Errorf("the roster holds %+v, want nothing: there is no session to send a pointer to", joins)
	}
}

// TestADeletedMeetingEndsItsJoin fails if a join outlives the recorder
// session it listens to, or ends without its last pointer. Nothing else
// would ever end it, and while it stays open the agent's every later JOIN
// adds no row and reports success, so the agent would join again and again
// and hear nothing. The last pointer is what tells the agent its join is
// over (R3); the lines went with the meeting, so it names none: an empty
// range at the agent's cursor. It breaks if the sweep owes nothing for a
// deleted meeting.
func TestADeletedMeetingEndsItsJoin(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	cursor := rig.say("sess-1", "the bridge holds")
	rig.round()
	rig.onePointer("agent-1")

	// The unit was down when the meeting ended, so no hook ran and the join
	// is still open; the meeting is then deleted from its page.
	rig.endWrite("sess-1")
	rig.pause()
	rig.deleted("sess-1")

	if open, err := rig.store.OpenJoinedAgents(); err != nil || len(open) != 0 {
		t.Fatalf("the deleted meeting left %d joins open (%v); the agent could never join again", len(open), err)
	}
	stored := rig.envoy.to("agent-1")
	if len(stored) != 2 {
		t.Fatalf("after the deletion Envoy stored %d pointers for agent-1; want its first and the last pointer of sess-1:\n%s", len(stored), pointersOf(stored))
	}
	if last := stored[1]; last.field("session") != "sess-1" || last.field("ended") != "true" || last.number(t, "lines") != 0 ||
		last.number(t, "since") != cursor || last.number(t, "to_ms") != cursor {
		t.Errorf("the last pointer of the deleted meeting is session %q, ended %q, lines %d, since %d, to_ms %d; want sess-1, true, 0, %d, %d:\n%s",
			last.field("session"), last.field("ended"), last.number(t, "lines"), last.number(t, "since"), last.number(t, "to_ms"), cursor, cursor, last.text)
	}
	// Its text says the session is gone, and not where to see a refinement
	// of it, which no longer exists.
	if last := stored[1]; !strings.Contains(last.text, "\nThe recorder session sess-1 was deleted, so it has no lines to read.\n") ||
		strings.Contains(last.text, "refinement_status") {
		t.Errorf("the last pointer of the deleted meeting does not say the recorder session was deleted, or still names refinement_status:\n%s", last.text)
	}

	// The agent joins the next meeting, which the open join would have
	// swallowed.
	rig.record("sess-2")
	rig.join("agent-1")
	line := rig.say("sess-2", "another meeting")
	rig.round()

	stored = rig.envoy.to("agent-1")
	if len(stored) != 3 || stored[2].field("session") != "sess-2" || stored[2].number(t, "to_ms") != line {
		t.Errorf("after the deletion the agent got %d pointers, the last naming %q; want the first, the last of sess-1, and one for sess-2:\n%s",
			len(stored), stored[len(stored)-1].field("session"), pointersOf(stored))
	}
}

// TestTheLastPointerOfAMeetingDeletedAfterItsEndReadsAsOneText fails unless
// the last pointer of a meeting deleted after its end fixed a range of lines
// reads exactly as below: it says the recorder session was deleted, and does
// not tell the agent to read the lines that went with it, nor where their
// refinement shows. A short meeting the end discards, or one a person deletes
// before the pointer goes, is such a meeting. A meeting that is kept is the
// control, with its own exact text. It breaks if pointerText tells the agent
// of a deleted meeting to read its lines.
func TestTheLastPointerOfAMeetingDeletedAfterItsEndReadsAsOneText(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name        string
		deleted     bool
		prose, tail string
	}{
		{"control: the meeting is kept", false,
			"Ghost Wispr: the meeting sess-1 has ended, and your join with it. It stored 2 new lines since your last pointer. Read them; to hear a later meeting, join again.",
			"The meeting's refinement replaces these lines and their times once. GET /api/sessions/sess-1 reports refinement_status."},
		{"the meeting is deleted after its end", true,
			"Ghost Wispr: the meeting sess-1 has ended, and your join with it. To hear a later meeting, join again.",
			"The recorder session sess-1 was deleted, so it has no lines to read."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.record("sess-1")
			rig.join("agent-1")
			rig.say("sess-1", "the bridge holds")
			rig.clock.Advance(time.Millisecond)
			last := rig.say("sess-1", "the hinge is cut")
			rig.clock.Advance(time.Second)
			rig.endWrite("sess-1")
			rig.seal("sess-1")
			if tc.deleted {
				if _, err := rig.store.DeleteSession("sess-1", ""); err != nil {
					t.Fatal(err)
				}
			}
			rig.roster.SessionEnded("sess-1")
			rig.settled()

			want := fmt.Sprintf("%s\nsession: sess-1\nsince: 0\nto_ms: %d\nlines: 2\nended: true\nread: https://unit.example.test/api/sessions/sess-1/segments?since=0&until=%d&reader=agent-1\n%s\n",
				tc.prose, last, last, tc.tail)
			if got := rig.onePointer("agent-1").text; got != want {
				t.Errorf("the last pointer reads:\n%s\nwant exactly:\n%s", got, want)
			}
		})
	}
}

// TestAnEndWhileTheEnvoySessionIsClosedSendsNothingYet fails if a meeting's
// end tries its last pointer while the unit's Envoy session is closed. The
// end's writes go whatever Envoy does; the send waits for the round after
// the session opens.
func TestAnEndWhileTheEnvoySessionIsClosedSendsNothingYet(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.say("sess-1", "the bridge holds")
	rig.closeEnvoy()

	rig.end("sess-1")

	if tries := rig.envoy.tries("agent-1"); tries != 0 {
		t.Fatalf("the end tried %d sends while the voice's Envoy session was closed, want none", tries)
	}
	if listed := rig.listed("sess-1"); len(listed) != 1 || listed[0].LeaveReason != storage.LeaveMeetingEnded {
		t.Fatalf("the end left %+v, want the join ended for %q whatever Envoy does", listed, storage.LeaveMeetingEnded)
	}

	rig.openEnvoy()

	if stored := rig.envoy.to("agent-1"); len(stored) != 1 || stored[0].field("ended") != "true" {
		t.Errorf("once the session opened Envoy stored %d pointers, want the last pointer:\n%s", len(stored), pointersOf(stored))
	}
}

// TestAJoinedAgentGetsOnePointerAnInterval fails if new lines give an agent
// more than one round for new lines in an interval, if the lines stored
// inside the interval are not all named by one pointer when it ends, or if a
// round comes while no line was stored. Lines start the rounds (LinesStored):
// the first line's round goes at once, and a line stored inside the interval
// waits for its end.
func TestAJoinedAgentGetsOnePointerAnInterval(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.run()
	first := rig.say("sess-1", "the bridge holds")
	began := rig.clock.Now()
	rig.stored("sess-1")

	one := rig.onePointer("agent-1")
	if one.number(t, "since") != 0 || one.number(t, "to_ms") != first || one.number(t, "lines") != 1 {
		t.Fatalf("the first pointer is since %d, to_ms %d, lines %d; want 0, %d, 1:\n%s",
			one.number(t, "since"), one.number(t, "to_ms"), one.number(t, "lines"), first, one.text)
	}

	// Two lines inside the interval: neither gets a round of its own.
	rig.clock.Advance(time.Second)
	second := rig.say("sess-1", "the hinge is cut")
	rig.stored("sess-1")
	rig.clock.Advance(20 * time.Second)
	third := rig.say("sess-1", "the beam rests")
	rig.stored("sess-1")
	rig.clock.Advance(began.Add(time.Minute - time.Millisecond).Sub(rig.clock.Now()))
	rig.settled()
	if stored := rig.envoy.to("agent-1"); len(stored) != 1 {
		t.Fatalf("Envoy stored %d pointers inside the interval, want the first alone:\n%s", len(stored), pointersOf(stored))
	}

	// The interval ends: one round names both lines.
	rig.clock.Advance(time.Millisecond)
	rig.settled()
	stored := rig.envoy.to("agent-1")
	if len(stored) != 2 {
		t.Fatalf("Envoy stored %d pointers once the interval ended, want 2:\n%s", len(stored), pointersOf(stored))
	}
	if stored[1].number(t, "since") != first || stored[1].number(t, "to_ms") != third || stored[1].number(t, "lines") != 2 {
		t.Errorf("the next pointer is since %d, to_ms %d, lines %d; want %d, %d, 2",
			stored[1].number(t, "since"), stored[1].number(t, "to_ms"), stored[1].number(t, "lines"), first, third)
	}
	if stored[1].number(t, "to_ms") == second {
		t.Errorf("to_ms names the second line, not the newest the pointer counted")
	}

	// No new line: no round, however long.
	for range 5 {
		rig.clock.Advance(time.Minute)
		rig.settled()
	}
	if tries := rig.envoy.tries("agent-1"); tries != 2 {
		t.Errorf("Envoy saw %d sends to agent-1 after five intervals with no new line, want the 2 before", tries)
	}
}

// TestAPointerLeavesTheMillisecondThatRunsNow fails if a pointer counts a
// line of the millisecond its round reads in. A flush appends its segments
// one by one, each stamped as it is written, so a second line can land in
// that millisecond just after the read; the next range starts above to_ms,
// so that line would fall in no range at all and the agent would never be
// told of it.
func TestAPointerLeavesTheMillisecondThatRunsNow(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	at := rig.clock.Now().UTC()
	if err := rig.store.AppendSegment("sess-1", transcribe.Segment{Text: "the bridge holds", Timestamp: at}); err != nil {
		t.Fatal(err)
	}

	rig.round()
	if tries := rig.envoy.tries("agent-1"); tries != 0 {
		t.Fatalf("a round in the line's own millisecond sent %d pointers, want none", tries)
	}

	// The flush's second line lands in that same millisecond, after the
	// round read it.
	if err := rig.store.AppendSegment("sess-1", transcribe.Segment{Text: "the hinge is cut", Timestamp: at}); err != nil {
		t.Fatal(err)
	}
	rig.clock.Advance(time.Millisecond)
	rig.round()

	one := rig.onePointer("agent-1")
	if one.number(t, "lines") != 2 || one.number(t, "to_ms") != at.UnixMilli() {
		t.Errorf("the pointer names %d lines to to_ms %d; want both lines of the flush, to %d:\n%s",
			one.number(t, "lines"), one.number(t, "to_ms"), at.UnixMilli(), one.text)
	}
}

// TestAPointerNamesTheRangeInTheAddress fails if the address a pointer names
// is not the range's three parameters in their own order. The acceptance
// step on the Pi compares the whole address
// (deploy/pi/accept-voice.sh, the agent-join step), and an agent reads it as
// it stands, so the order is a contract and not a detail: url.Values.Encode
// would sort it to reader, since, until.
func TestAPointerNamesTheRangeInTheAddress(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	to := rig.say("sess-1", "the bridge holds")

	rig.round()

	one := rig.onePointer("agent-1")
	want := fmt.Sprintf("https://unit.example.test/api/sessions/sess-1/segments?since=0&until=%d&reader=agent-1", to)
	if got := one.field("read"); got != want {
		t.Errorf("the pointer reads\n  %s\nwant\n  %s", got, want)
	}
}

// TestARoundsIntervalRunsFromItsStart fails if an agent's interval is
// measured from its round's END: a round that takes half an interval would
// then put the next one half an interval late, and a line stored during
// that round would wait longer than R3's window on a unit whose rounds are
// slow. The rule is one round for new lines in each interval, measured from
// the start of the round before.
func TestARoundsIntervalRunsFromItsStart(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.run()
	rig.say("sess-1", "the bridge holds")
	started, release := rig.envoy.holdNextSend()
	begun := rig.clock.Now()
	rig.roster.LinesStored("sess-1")

	// The first round takes half an interval.
	rig.awaitSend(started, "the first round's pointer")
	rig.clock.Advance(30 * time.Second)
	close(release)
	rig.settled()
	if stored := rig.envoy.to("agent-1"); len(stored) != 1 {
		t.Fatalf("control: Envoy stored %d pointers after the first round, want 1:\n%s", len(stored), pointersOf(stored))
	}
	rig.say("sess-1", "the hinge is cut")
	rig.stored("sess-1")

	// One interval after the first round began, the next is due, and not
	// a millisecond before.
	rig.clock.Advance(begun.Add(time.Minute - time.Millisecond).Sub(rig.clock.Now()))
	rig.settled()
	if stored := rig.envoy.to("agent-1"); len(stored) != 1 {
		t.Fatalf("Envoy stored %d pointers before the interval from the first round's start ended, want 1", len(stored))
	}
	rig.clock.Advance(time.Millisecond)
	rig.settled()
	stored := rig.envoy.to("agent-1")
	if len(stored) != 2 {
		t.Fatalf("Envoy stored %d pointers one interval after the first round began, want 2: the line stored during the first round waits for no more", len(stored))
	}
	if at := stored[1].at; !at.Equal(begun.Add(time.Minute)) {
		t.Errorf("the second round sent at %s, want one interval after the first began, %s", at, begun.Add(time.Minute))
	}
}

// TestALineJustAfterAPointerIsNamedWithinTheInterval fails if a line stored
// just after a pointer waits more than one interval for the pointer that
// names it. The line starts no round of its own, as the agent's round for
// new lines started a second before; the end of that interval starts it.
func TestALineJustAfterAPointerIsNamedWithinTheInterval(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.run()
	rig.say("sess-1", "the bridge holds")
	rig.stored("sess-1")
	first := rig.onePointer("agent-1")
	started, release := rig.envoy.holdNextSend()
	rig.clock.Advance(time.Second)
	rig.say("sess-1", "the hinge is cut")
	rig.stored("sess-1")

	// To the last millisecond before the interval ends, then the step that
	// ends it, so the round reads the clock at its own due instant and not
	// at one the test jumped past.
	rig.clock.Advance(first.at.Add(time.Minute - time.Millisecond).Sub(rig.clock.Now()))
	rig.clock.Advance(time.Millisecond)

	// The next send itself is the signal, so nothing here waits on how
	// loaded the box is: the test holds that send, and the stamp it takes
	// is the clock the round read.
	rig.awaitSend(started, "the pointer one interval after the first")
	close(release)
	rig.settled()
	stored := rig.envoy.to("agent-1")
	if len(stored) != 2 {
		t.Fatalf("Envoy stored %d pointers, want the first and the one that names the line after it:\n%s", len(stored), pointersOf(stored))
	}
	if waited := stored[1].at.Sub(first.at); waited > time.Minute {
		t.Errorf("the line was named %s after the pointer before it, want at most 1m", waited)
	}
}

func TestTheSessionsEndSendsOneLastPointer(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.say("sess-1", "the bridge holds")
	rig.round()
	first := rig.onePointer("agent-1")
	rig.clock.Advance(time.Second)
	last := rig.say("sess-1", "the hinge is cut")
	rig.clock.Advance(time.Second)

	rig.end("sess-1")

	stored := rig.envoy.to("agent-1")
	if len(stored) != 2 {
		t.Fatalf("Envoy stored %d pointers, want the first and the last:\n%s", len(stored), pointersOf(stored))
	}
	end := stored[1]
	if end.field("ended") != "true" {
		t.Errorf("the last pointer says ended %q, want true:\n%s", end.field("ended"), end.text)
	}
	if end.field("session") != "sess-1" || end.number(t, "since") != first.number(t, "to_ms") || end.number(t, "to_ms") != last || end.number(t, "lines") != 1 {
		t.Errorf("the last pointer is session %q, since %d, to_ms %d, lines %d; want sess-1, %d, %d, 1",
			end.field("session"), end.number(t, "since"), end.number(t, "to_ms"), end.number(t, "lines"), first.number(t, "to_ms"), last)
	}
	if ended := rig.clock.Now().UnixMilli(); end.number(t, "to_ms") > ended {
		t.Errorf("the last pointer's to_ms %d is after the end %d", end.number(t, "to_ms"), ended)
	}
	if !strings.Contains(end.text, "refinement_status") {
		t.Errorf("the last pointer does not say where to see when the lines changed:\n%s", end.text)
	}

	rig.round()
	if stored := rig.envoy.to("agent-1"); len(stored) != 2 {
		t.Errorf("a round after the end stored %d pointers, want the same 2", len(stored))
	}
}

func TestTheSessionsEndEndsEachJoin(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.join("agent-2")
	rig.say("sess-1", "the bridge holds")
	rig.round()
	rig.clock.Advance(time.Minute)

	rig.end("sess-1")
	ended := rig.clock.Now()

	for _, agent := range []string{"agent-1", "agent-2"} {
		joined := rig.listed("sess-1")
		found := false
		for i := range joined {
			if joined[i].Agent != agent {
				continue
			}
			found = true
			if joined[i].LeaveReason != storage.LeaveMeetingEnded {
				t.Errorf("%s left for %q, want %q", agent, joined[i].LeaveReason, storage.LeaveMeetingEnded)
			}
			if !joined[i].LeftAt.Equal(ended) {
				t.Errorf("%s left at %s, want the meeting's end %s", agent, joined[i].LeftAt, ended)
			}
		}
		if !found {
			t.Errorf("the meeting does not list %s", agent)
		}
	}

	rig.record("sess-2")
	rig.say("sess-2", "another meeting")
	rig.clock.Advance(time.Minute)
	rig.round()

	for _, agent := range []string{"agent-1", "agent-2"} {
		for _, p := range rig.envoy.to(agent) {
			if p.field("session") == "sess-2" {
				t.Errorf("%s got a pointer of the next meeting without joining again:\n%s", agent, p.text)
			}
		}
	}
}

func TestALastPointerWithNoNewLineIsStoredOnce(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	line := rig.say("sess-1", "the bridge holds")
	rig.round()
	first := rig.onePointer("agent-1")
	rig.clock.Advance(time.Minute)

	rig.end("sess-1")

	stored := rig.envoy.to("agent-1")
	if len(stored) != 2 {
		t.Fatalf("Envoy stored %d pointers, want the first and a last that names no new line:\n%s", len(stored), pointersOf(stored))
	}
	last := stored[1]
	if last.field("ended") != "true" || last.number(t, "lines") != 0 || last.number(t, "since") != line || last.number(t, "to_ms") != line {
		t.Errorf("the last pointer is ended %q, lines %d, since %d, to_ms %d; want true, 0, %d, %d",
			last.field("ended"), last.number(t, "lines"), last.number(t, "since"), last.number(t, "to_ms"), line, line)
	}
	if last.key == first.key {
		t.Errorf("the last pointer carries the key of the pointer before it, so Envoy would take it for that one")
	}
}

// TestAFailedLastPointerIsSentAgain fails if a last pointer Envoy did not
// store is not sent again under its key in the agent's next round, one
// interval after the start of the round that sent it, until Envoy stores it;
// if it is sent again sooner, which only adds calls to an Envoy that fails;
// or if it is sent again once Envoy holds it.
func TestAFailedLastPointerIsSentAgain(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.run()
	rig.say("sess-1", "the bridge holds")
	rig.stored("sess-1")
	rig.onePointer("agent-1")
	rig.clock.Advance(time.Minute)
	rig.envoy.fails(errEnvoyDown)

	rig.end("sess-1")
	ended := rig.clock.Now()
	rig.clock.Advance(time.Minute - time.Millisecond)
	rig.settled()
	if tries := rig.envoy.tries("agent-1"); tries != 2 {
		t.Fatalf("Envoy saw %d sends to agent-1 before one interval passed since the failed last pointer, want 2: the first pointer and the failed last pointer", tries)
	}
	rig.clock.Advance(time.Millisecond)
	rig.settled()
	if stored := rig.envoy.to("agent-1"); len(stored) != 1 {
		t.Fatalf("Envoy stored %d pointers while every send failed, want the first alone", len(stored))
	}
	rig.envoy.fails(nil)
	rig.clock.Advance(time.Minute)
	rig.settled()

	stored := rig.envoy.to("agent-1")
	if len(stored) != 2 || stored[1].field("ended") != "true" {
		t.Fatalf("Envoy stored %d pointers once sends worked again, want the last pointer too:\n%s", len(stored), pointersOf(stored))
	}
	var tries []sentPointer
	keys := map[string]int{}
	for _, try := range rig.envoy.attempts("agent-1") {
		if try.field("ended") == "true" {
			keys[try.key]++
			tries = append(tries, try)
		}
	}
	if len(keys) != 1 {
		t.Errorf("the last pointer was sent under %d keys, want one: %v", len(keys), keys)
	}
	if len(tries) != 3 {
		t.Fatalf("the last pointer was sent %d times, want a send at the end and one in each next round until Envoy stored it", len(tries))
	}
	for i, try := range tries {
		if want := ended.Add(time.Duration(i) * time.Minute); !try.at.Equal(want) {
			t.Errorf("send %d of the last pointer went at %s, want %s: one interval after the start of the round before", i+1, try.at, want)
		}
	}

	// Envoy stores one message for each key, so a last pointer re-sent for
	// ever still reads as two stored: what must stop is the sending.
	settled := rig.envoy.tries("agent-1")
	for range 2 {
		rig.clock.Advance(time.Minute)
		rig.settled()
	}
	if tries := rig.envoy.tries("agent-1"); tries != settled {
		t.Errorf("two intervals after Envoy stored the last pointer sent it %d times more, want none", tries-settled)
	}
	if stored := rig.envoy.to("agent-1"); len(stored) != 2 {
		t.Errorf("Envoy stored %d pointers, want the first and the last", len(stored))
	}
}

func TestARecoveredSessionEndsEachJoin(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.say("sess-1", "the bridge holds")
	rig.round()

	// The unit stops without ending the meeting, and its next start ends it.
	next := rig.restart()
	next.envoy.lives("agent-1", "the bridge agent")
	next.recoverStaleSessions()
	next.run()
	next.record("sess-2")
	next.say("sess-2", "another meeting")
	next.stored("sess-2")

	stored := next.envoy.to("agent-1")
	if len(stored) != 1 {
		t.Fatalf("the start sent %d pointers, want the last pointer of the meeting the crash left open:\n%s", len(stored), pointersOf(stored))
	}
	if stored[0].field("ended") != "true" || stored[0].field("session") != "sess-1" {
		t.Errorf("the start's pointer is ended %q of %q; want true of sess-1:\n%s", stored[0].field("ended"), stored[0].field("session"), stored[0].text)
	}
	if open, err := next.store.OpenJoinedAgents(); err != nil || len(open) != 0 {
		t.Errorf("the start left %d joins open (%v), want none", len(open), err)
	}
}

func TestAnEndAfterTheStopIsEndedAtTheNextStart(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.say("sess-1", "the bridge holds")
	rig.round()
	rig.clock.Advance(time.Minute)
	// The end is written as the unit stops, so its hook never runs.
	rig.endWrite("sess-1")
	ended := rig.clock.Now()

	next := rig.restart()
	next.envoy.lives("agent-1", "the bridge agent")
	next.recoverStaleSessions()
	next.run()

	stored := next.envoy.to("agent-1")
	if len(stored) != 1 || stored[0].field("ended") != "true" || stored[0].field("session") != "sess-1" {
		t.Fatalf("the next start sent %d pointers, want one last pointer of sess-1:\n%s", len(stored), pointersOf(stored))
	}
	listed := next.listed("sess-1")
	if len(listed) != 1 || listed[0].LeaveReason != storage.LeaveMeetingEnded || !listed[0].LeftAt.Equal(ended) {
		t.Errorf("the meeting lists %+v; want agent-1 left at %s for %q", listed, ended, storage.LeaveMeetingEnded)
	}
}

func TestAStartSweepsAfterTheRecoveryAndBeforeTheFirstRound(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.say("sess-1", "the bridge holds")

	next := rig.restart()
	next.envoy.lives("agent-1", "the bridge agent")
	next.recoverStaleSessions()
	next.run()

	// The end of the start's sweep starts the agent's round: the last
	// pointer comes with no line, no end and no clock step to start it.
	if stored := next.envoy.to("agent-1"); len(stored) != 1 || stored[0].field("ended") != "true" {
		t.Fatalf("the start sent %d pointers, want the last pointer of the meeting the crash left open:\n%s", len(stored), pointersOf(stored))
	}
	open, err := next.store.OpenJoinedAgents()
	if err != nil || len(open) != 0 {
		t.Errorf("the start's sweep left %d joins open (%v), want none", len(open), err)
	}
}

func TestTheStartsLastPointersWaitForTheVoicesEnvoySession(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.say("sess-1", "the bridge holds")

	next := rig.restart()
	next.envoy.lives("agent-1", "the bridge agent")
	next.closeEnvoy()
	next.recoverStaleSessions()
	next.run()

	if tries := next.envoy.tries("agent-1"); tries != 0 {
		t.Fatalf("the start tried %d sends while the voice's Envoy session was closed, want none", tries)
	}
	if open, err := next.store.OpenJoinedAgents(); err != nil || len(open) != 0 {
		t.Errorf("the sweep left %d joins open (%v) while the session was closed; the sweep writes the store alone", len(open), err)
	}

	next.openEnvoy()

	stored := next.envoy.to("agent-1")
	if len(stored) != 1 || stored[0].field("ended") != "true" {
		t.Fatalf("once the session opened Envoy stored %d pointers, want the last pointer:\n%s", len(stored), pointersOf(stored))
	}
}

// TestAWaitingJoinIsEndedWhenEnvoyReportsItGone fails if a join that waits
// while nothing records, whose agent Envoy reports gone, is not ended at
// the agent's first round in the next recorder session that is not a test
// session, with its leave at the agent's last registration plus an hour, or
// if that recorder session's page lists it. While nothing records no round
// reads it (TestNoRoundRunsWhileNoAgentIsOwedAPointer), and a test recorder
// session starts no round for it: its lines never leave the unit.
func TestAWaitingJoinIsEndedWhenEnvoyReportsItGone(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.run()
	rig.join("agent-1")
	lastSeen := rig.clock.Now().Add(-90 * time.Minute)
	rig.envoy.gone("agent-1", lastSeen)

	rig.recordTest("test-1")
	rig.say("test-1", "testing the room")
	rig.stored("test-1")
	rig.end("test-1")
	if joins := rig.joins(); len(joins) != 1 || !joins[0].LeftAt.IsZero() {
		t.Fatalf("control: after a test recorder session the table holds %+v; want agent-1's join still open, as no round ran", joins)
	}

	rig.clock.Advance(time.Minute)
	rig.record("sess-1")
	rig.say("sess-1", "the bridge holds")
	rig.stored("sess-1")

	joins := rig.joins()
	if len(joins) != 1 || joins[0].LeaveReason != storage.LeaveSessionGone {
		t.Fatalf("the table holds %+v; want agent-1 ended for %q", joins, storage.LeaveSessionGone)
	}
	if want := lastSeen.Add(time.Hour); !joins[0].LeftAt.Equal(want) {
		t.Errorf("agent-1 left at %s, want its last registration plus an hour, %s", joins[0].LeftAt, want)
	}
	if listed := rig.listed("sess-1"); len(listed) != 0 {
		t.Errorf("the page of sess-1 lists %+v, want no agent: agent-1 went away before it began", listed)
	}
	if tries := rig.envoy.tries("agent-1"); tries != 0 {
		t.Errorf("a join that waited for a meeting drew %d sends, want none", tries)
	}
}

func TestAJoinListensToTheNextSessionThatIsNotATestSession(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.join("agent-1")
	if waiting := rig.openJoin("agent-1"); waiting.SessionID != "" {
		t.Fatalf("a join made while nothing records listens to %q, want nothing yet", waiting.SessionID)
	}

	rig.record("sess-1")
	line := rig.say("sess-1", "the bridge holds")
	rig.round()

	if bound := rig.openJoin("agent-1"); bound.SessionID != "sess-1" {
		t.Fatalf("the join listens to %q, want sess-1", bound.SessionID)
	}
	one := rig.onePointer("agent-1")
	if one.field("session") != "sess-1" || one.number(t, "since") != 0 || one.number(t, "to_ms") != line {
		t.Errorf("the first pointer is %q since %d to_ms %d; want sess-1, 0, %d, so the agent also gets the lines from before it joined",
			one.field("session"), one.number(t, "since"), one.number(t, "to_ms"), line)
	}
}

func TestAJoinAfterAnEndBeganListensToTheNextSession(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.say("sess-1", "the bridge holds")
	// The end is written and the unit still names sess-1 as the meeting it
	// records, as it does until the end clears it.
	rig.beginEnd("sess-1")

	rig.join("agent-1")

	if waiting := rig.openJoin("agent-1"); waiting.SessionID != "" {
		t.Fatalf("a join made after the end began listens to %q, want the next meeting", waiting.SessionID)
	}
	rig.round()
	rig.record("sess-2")
	line := rig.say("sess-2", "another meeting")
	rig.round()

	one := rig.onePointer("agent-1")
	if one.field("session") != "sess-2" || one.number(t, "to_ms") != line {
		t.Errorf("the pointer names %q to_ms %d, want sess-2 at %d:\n%s", one.field("session"), one.number(t, "to_ms"), line, one.text)
	}
}

func TestATestRecorderSessionEndsNoJoin(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.recordTest("test-1")
	rig.join("agent-1")
	rig.say("test-1", "a test recording")

	rig.end("test-1")

	if open := rig.openJoin("agent-1"); open.LeaveReason != "" {
		t.Fatalf("the end of a test recorder session left %s for %q", open.Agent, open.LeaveReason)
	}
	if tries := rig.envoy.tries("agent-1"); tries != 0 {
		t.Errorf("the end of a test recorder session drew %d sends, want none: its words never leave the unit", tries)
	}
}

func TestAJoinDuringATestRecorderSessionListensToTheNextOne(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.recordTest("test-1")
	rig.join("agent-1")
	rig.say("test-1", "a test recording")
	rig.round()
	rig.end("test-1")

	rig.record("sess-1")
	line := rig.say("sess-1", "the bridge holds")
	rig.round()

	stored := rig.envoy.to("agent-1")
	if len(stored) != 1 {
		t.Fatalf("Envoy stored %d pointers, want the one of the meeting that is no test:\n%s", len(stored), pointersOf(stored))
	}
	if stored[0].field("session") != "sess-1" || stored[0].number(t, "to_ms") != line {
		t.Errorf("the pointer names %q, want sess-1:\n%s", stored[0].field("session"), stored[0].text)
	}
	for _, p := range rig.envoy.sends {
		if p.field("session") == "test-1" {
			t.Errorf("a pointer named the test recorder session:\n%s", p.text)
		}
	}
}

func TestATestRecorderSessionSendsNoPointer(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.join("agent-1")
	rig.recordTest("test-1")
	rig.say("test-1", "a test recording")

	rig.round()
	rig.clock.Advance(time.Minute)
	rig.say("test-1", "more of the test recording")
	rig.round()

	if tries := rig.envoy.tries("agent-1"); tries != 0 {
		t.Errorf("a test recorder session drew %d pointers, want none", tries)
	}
	if open := rig.openJoin("agent-1"); open.SessionID != "" {
		t.Errorf("the join listens to %q, want nothing: a test recorder session is no meeting an agent hears", open.SessionID)
	}
}

func TestNoPointerAfterTheEndOrWhilePaused(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.say("sess-1", "the bridge holds")
	rig.pause()

	rig.round()
	if tries := rig.envoy.tries("agent-1"); tries != 0 {
		t.Fatalf("a paused meeting drew %d pointers, want none", tries)
	}

	rig.end("sess-1")
	last := rig.onePointer("agent-1")
	if last.field("ended") != "true" || last.number(t, "lines") != 1 {
		t.Fatalf("the last pointer is ended %q with %d lines, want true with the line stored before the pause:\n%s",
			last.field("ended"), last.number(t, "lines"), last.text)
	}

	rig.record("sess-2")
	rig.say("sess-2", "the meeting after the pause")
	rig.clock.Advance(time.Minute)
	rig.round()

	if stored := rig.envoy.to("agent-1"); len(stored) != 1 {
		t.Errorf("Envoy stored %d pointers after the end, want the last pointer alone:\n%s", len(stored), pointersOf(stored))
	}
}

// TestAPointerHoldsNoWords fails if a pointer holds anything beside the
// range it names: each pointer must be exactly its template, filled with the
// meeting's id, the range's bounds and count read as numbers, and the
// agent's address. A word of a stored line, of any length, is then a
// difference from the template, where a search for the line's words would
// miss a short one the template already holds ("the", "a") or one it skips.
// The lines hold words of every length from one letter up.
func TestAPointerHoldsNoWords(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	spoken := []string{"The drawbridge counterweight jammed.", "Marisol rewired the hoist.", "I saw Ed's ox, a yak and elk."}
	for _, line := range spoken {
		rig.say("sess-1", line)
		rig.clock.Advance(time.Second)
	}

	rig.round()
	rig.end("sess-1")

	lines, err := rig.store.SegmentsInRange("sess-1", 0, rig.clock.Now().UnixMilli())
	if err != nil || len(lines) != len(spoken) {
		t.Fatalf("the store holds %d lines (%v), want the %d the room spoke: the test must have words to look for", len(lines), err, len(spoken))
	}
	stored := rig.envoy.to("agent-1")
	if len(stored) != 2 {
		t.Fatalf("Envoy stored %d pointers, want the first and the last:\n%s", len(stored), pointersOf(stored))
	}
	newest := lines[len(lines)-1].Timestamp.UnixMilli()
	for i, want := range []struct {
		ended            bool
		since, to, count int64
	}{{false, 0, newest, int64(len(lines))}, {true, newest, newest, 0}} {
		p := stored[i]
		since, to, count := p.number(t, "since"), p.number(t, "to_ms"), p.number(t, "lines")
		if since != want.since || to != want.to || count != want.count {
			t.Errorf("pointer %d names since %d, to_ms %d and %d lines; want %d, %d and %d", i, since, to, count, want.since, want.to, want.count)
		}
		if template := pointerTemplate(want.ended, "sess-1", "agent-1", since, to, count); p.text != template {
			t.Errorf("pointer %d is not its template: it holds more than the range it names.\n--- the pointer ---\n%s--- its template ---\n%s", i, p.text, template)
		}
	}
}

// pointerTemplate is the one text a pointer may be, written here apart from
// pointerText: what the spec lets a pointer hold, and nothing of a meeting's
// words.
func pointerTemplate(ended bool, sessionID, agent string, since, to, count int64) string {
	lines := "1 new line"
	if count != 1 {
		lines = fmt.Sprintf("%d new lines", count)
	}
	head := fmt.Sprintf("Ghost Wispr: the meeting %s stored %s. Read them, then keep to_ms as your cursor.\n", sessionID, lines)
	tail := ""
	if ended {
		head = fmt.Sprintf("Ghost Wispr: the meeting %s has ended, and your join with it. It stored %s since your last pointer. Read them; to hear a later meeting, join again.\n", sessionID, lines)
		tail = fmt.Sprintf("The meeting's refinement replaces these lines and their times once. GET /api/sessions/%s reports refinement_status.\n", sessionID)
	}
	return head + fmt.Sprintf("session: %s\nsince: %d\nto_ms: %d\nlines: %d\nended: %t\nread: https://unit.example.test/api/sessions/%s/segments?since=%d&until=%d&reader=%s\n",
		sessionID, since, to, count, ended, sessionID, since, to, agent) + tail
}

func TestEachAgentsPointerHasItsOwnKey(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.join("agent-2")
	rig.say("sess-1", "the bridge holds")

	rig.round()

	first, second := rig.onePointer("agent-1"), rig.onePointer("agent-2")
	if first.key == second.key {
		t.Fatalf("both agents' pointers carry the key %q, so Envoy would store one of them", first.key)
	}
	if first.number(t, "to_ms") != second.number(t, "to_ms") || first.number(t, "lines") != second.number(t, "lines") {
		t.Errorf("the two agents got different ranges: %s and %s", first.text, second.text)
	}
}

// TestALastPointerAfterALostAnswerHasItsOwnKey fails if the last pointer of
// a join and a live pointer of it with the same range share an idempotency
// key. Envoy stored the live pointer and its answer was lost, so the cursor
// did not move; the meeting then ends with no new line, and the last pointer
// names the same join, since and to_ms. Envoy stores one message for each
// key, so it would take the last pointer for the live one, and the agent
// would never hear that its join is over. It breaks if pointerKey leaves
// out whether the join is over.
func TestALastPointerAfterALostAnswerHasItsOwnKey(t *testing.T) {
	runParallel(t)
	// The key apart from the range: one join, one meeting, one range, and
	// the two pointers that can name it — the live one and the last one.
	// Envoy stores one message for each key, so one key for both would make
	// the hub take the last pointer for the live one and the agent would
	// never hear that its join is over.
	live := pointer{join: 7, agent: "agent-1", sessionID: "sess-1", since: 11, to: 22, lines: 1}
	last := live
	last.ended = true
	if pointerKey(live) == pointerKey(last) {
		t.Fatalf("the live pointer and the last pointer of one range share the key %s: pointerKey leaves out whether the join is over", pointerKey(live))
	}

	// End to end: the answer to the live send is lost, so the flight stays
	// and the agent's next round sends it again under its own key; the
	// meeting then ends with no new line, and the last pointer names the
	// empty range at the flight's end, under a key of its own.
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	line := rig.say("sess-1", "the bridge holds")
	rig.envoy.answers(&hubAnswer{stores: true, err: context.DeadlineExceeded})
	rig.round()
	rig.envoy.answers(nil)
	rig.clock.Advance(time.Second)

	rig.end("sess-1")
	rig.clock.Advance(time.Minute)
	rig.round()

	stored := rig.envoy.to("agent-1")
	if len(stored) != 2 || stored[1].field("ended") != "true" {
		t.Fatalf("Envoy stored %d pointers, want the live one and the last one:\n%s", len(stored), pointersOf(stored))
	}
	if stored[0].key == stored[1].key {
		t.Errorf("the live pointer and the last one share the key %s, so Envoy stores one of the two:\n%s", stored[0].key, pointersOf(stored))
	}
	if stored[1].number(t, "since") != line || stored[1].number(t, "to_ms") != line {
		t.Errorf("the last pointer is since %d to_ms %d, want the empty range at the flight's end %d: the last range is fixed from flight.to_ms (B3):\n%s",
			stored[1].number(t, "since"), stored[1].number(t, "to_ms"), line, stored[1].text)
	}
	if owed, err := rig.store.JoinedAgentsOwedAPointer(); err != nil || len(owed) != 0 {
		t.Errorf("the store still owes %+v (%v)", owed, err)
	}
}

func TestALeftOrGoneAgentGetsNoPointer(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.join("agent-2")
	rig.say("sess-1", "the bridge holds")
	rig.round()
	rig.onePointer("agent-1")
	rig.onePointer("agent-2")

	rig.leave("agent-1")
	left := rig.clock.Now()
	// agent-2 stops: Envoy has no live session for it, and its last
	// registration came after the round that read it live. Its hour passes.
	stopped := rig.clock.Now()
	rig.envoy.gone("agent-2", stopped)
	rig.clock.Advance(time.Hour + time.Minute)
	rig.say("sess-1", "the hinge is cut")
	rig.round()

	for _, agent := range []string{"agent-1", "agent-2"} {
		if stored := rig.envoy.to(agent); len(stored) != 1 {
			t.Errorf("%s got %d pointers, want the one from before it went", agent, len(stored))
		}
	}
	listed := rig.listed("sess-1")
	reasons := map[string]string{}
	for i := range listed {
		reasons[listed[i].Agent] = listed[i].LeaveReason
	}
	if reasons["agent-1"] != storage.LeaveMessage || reasons["agent-2"] != storage.LeaveSessionGone {
		t.Errorf("the meeting lists the leaves %v; want %q and %q", reasons, storage.LeaveMessage, storage.LeaveSessionGone)
	}
	for i := range listed {
		if listed[i].Agent == "agent-1" && !listed[i].LeftAt.Equal(left) {
			t.Errorf("agent-1 left at %s, want %s", listed[i].LeftAt, left)
		}
		if listed[i].Agent == "agent-2" && !listed[i].LeftAt.Equal(stopped.Add(time.Hour)) {
			t.Errorf("agent-2 left at %s, want its last registration plus an hour, %s", listed[i].LeftAt, stopped.Add(time.Hour))
		}
	}
}

// TestAGoneAgentGetsNoPointerWhenItsEndIsNotWritten fails if an agent Envoy
// reported gone draws a send in the round that read that answer, when the
// write that ends its join failed. The agent stopped listening an hour ago
// whatever the store did: the pointer would name lines it cannot read, and
// the end comes again at the next round, which would send again. agent-2,
// which is live, is the control: it gets the new line in the same round. It
// breaks if the round drops only the pointers of the agents whose end was
// written. (The architect's ruling of 2026-12-29.)
func TestAGoneAgentGetsNoPointerWhenItsEndIsNotWritten(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.join("agent-2")
	rig.say("sess-1", "the bridge holds")
	rig.round()
	rig.onePointer("agent-1")
	rig.onePointer("agent-2")

	stopped := rig.clock.Now()
	rig.envoy.gone("agent-1", stopped)
	rig.clock.Advance(time.Hour + time.Minute)
	line := rig.say("sess-1", "the hinge is cut")
	step := &failingStep{JoinedStore: rig.rounds, call: "end"}
	rig.useStore(step)
	rig.round()
	rig.useStore(rig.rounds)

	if !step.spent() {
		t.Fatal("control: no end write failed in that round, so the round never tried to end the join of the gone agent")
	}
	if stored := rig.envoy.to("agent-1"); len(stored) != 1 {
		t.Errorf("the gone agent got %d pointers, want the one from before it went:\n%s", len(stored), pointersOf(stored))
	}
	if open := rig.openJoin("agent-1"); open.SessionID != "sess-1" || !open.LeftAt.IsZero() {
		t.Errorf("control: the join of agent-1 is %+v; the failed write leaves it open and bound", open)
	}
	if stored := rig.envoy.to("agent-2"); len(stored) != 2 || stored[1].number(t, "to_ms") != line {
		t.Errorf("control: the live agent got:\n%swant its second pointer to %d", pointersOf(stored), line)
	}
}

func TestAStoppedAgentKeepsItsJoin(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	// Envoy stored the pointer and told the unit that the agent's process
	// is not subscribed: the agent reads it from its cursor when it runs
	// again.
	rig.envoy.state = "stopped"
	rig.record("sess-1")
	rig.join("agent-1")
	rig.say("sess-1", "the bridge holds")
	rig.round()

	rig.clock.Advance(time.Minute)
	rig.say("sess-1", "the hinge is cut")
	rig.round()

	if stored := rig.envoy.to("agent-1"); len(stored) != 2 {
		t.Fatalf("Envoy stored %d pointers for an agent whose process is stopped, want both:\n%s", len(stored), pointersOf(stored))
	}
	if open := rig.openJoin("agent-1"); open.SessionID != "sess-1" {
		t.Errorf("the join of a stopped agent listens to %q, want sess-1", open.SessionID)
	}
}

// silentRegistry is Envoy whose registry does not answer for one agent
// while silent is set. It counts the reads of that agent, answered or not.
type silentRegistry struct {
	*joinEnvoy
	agent  string
	silent atomic.Bool
	reads  atomic.Int32
}

func (e *silentRegistry) Lookup(ctx context.Context, id string) (envoy.SessionInfo, error) {
	if id == e.agent {
		e.reads.Add(1)
		if e.silent.Load() {
			return envoy.SessionInfo{}, errors.New("the registry did not answer")
		}
	}
	return e.joinEnvoy.Lookup(ctx, id)
}

// TestAWaitingJoinOfAnAgentGoneBeforeTheMeetingIsNeverBoundToIt fails if a
// page lists an agent for a meeting that began after it went away. The
// round reads the registry before it binds a waiting join, and a join of an
// agent Envoy last saw more than an hour before the meeting began is not
// bound to it; one bound while the registry did not answer is unbound when
// it does, here at the page read of the meeting, which reads the agent of
// each open join on that page (Listed). With no last registration in the
// answer, the join ends unbound at the clock. agent-2, which is live, is the
// control: its join binds. It breaks if planAgent binds without the answer
// readAgent read, if the binding ignores that answer, and if
// applyAnswerLocked ends a join bound after its agent went away where
// checkBindingsLocked must unbind it.
func TestAWaitingJoinOfAnAgentGoneBeforeTheMeetingIsNeverBoundToIt(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name          string
		lastSeen      bool
		answeredFirst bool
	}{
		{"the registry answers before the meeting is bound", true, true},
		{"the registry answers once the meeting is bound", true, false},
		{"the answer names no last registration", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			registry := &silentRegistry{joinEnvoy: rig.envoy, agent: "agent-1"}
			rig.useEnvoy(registry)
			rig.join("agent-1")
			rig.join("agent-2")
			seen := time.Time{}
			if tc.lastSeen {
				seen = rig.clock.Now().Add(-3 * time.Hour)
			}
			rig.envoy.gone("agent-1", seen)
			registry.silent.Store(!tc.answeredFirst)
			rig.clock.Advance(time.Second)
			rig.record("sess-1")
			rig.say("sess-1", "the bridge holds")
			rig.round()
			if !tc.answeredFirst {
				registry.silent.Store(false)
				rig.clock.Advance(time.Minute)
				readThePage(t, rig, "sess-1")
			}
			ended := rig.clock.Now()

			if one := rig.onePointer("agent-2"); one.field("session") != "sess-1" {
				t.Errorf("control: the live agent's pointer names %q, want sess-1", one.field("session"))
			}
			for _, listed := range rig.listed("sess-1") {
				if listed.Agent == "agent-1" {
					t.Errorf("sess-1, which began %s, lists agent-1 (left %s for %q), which Envoy last saw at %s",
						rig.clock.Now().Format(time.RFC3339), listed.LeftAt.Format(time.RFC3339), listed.LeaveReason, seen.Format(time.RFC3339))
				}
			}
			var gone *storage.JoinedAgent
			joins := rig.joins()
			for i := range joins {
				if joins[i].Agent == "agent-1" {
					gone = &joins[i]
				}
			}
			if gone == nil || gone.SessionID != "" || gone.LeaveReason != storage.LeaveSessionGone {
				t.Fatalf("agent-1's join is %+v; want it ended unbound for %q", gone, storage.LeaveSessionGone)
			}
			want := ended
			if tc.lastSeen {
				want = seen.Add(time.Hour)
			}
			if !gone.LeftAt.Equal(want) {
				t.Errorf("agent-1 left at %s, want %s", gone.LeftAt.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
			}
			if tc.answeredFirst {
				if tries := rig.envoy.tries("agent-1"); tries != 0 {
					t.Errorf("the gone agent drew %d sends, want none", tries)
				}
			}
		})
	}
}

// endsUnanswered ends sess-1, with its last pointer stored, while the
// registry gives no answer for agent-1, so the round that sends that last
// pointer reads none for it, and checks agent-1's join is then bound to
// sess-1, ended and owed nothing: a row no round acts on, which only a page
// read of sess-1 reads the agent of (Listed).
func endsUnanswered(t *testing.T, rig *joinRig) {
	t.Helper()
	rig.say("sess-1", "the bridge holds")
	rig.clock.Advance(30 * time.Second)
	rig.say("sess-1", "the bridge still holds")
	rig.endWrite("sess-1")
	if err := rig.roster.SessionSealed("sess-1"); err != nil {
		t.Fatalf("SessionSealed: %v", err)
	}
	rig.roster.SessionEnded("sess-1")
	rig.settled()
	listed := rig.listed("sess-1")
	for i := range listed {
		if a := &listed[i]; a.Agent == "agent-1" {
			if a.LeftAt.IsZero() || a.Owed != nil {
				t.Fatalf("control: after the end agent-1's join is %+v; want it bound to sess-1, ended, owing nothing", *a)
			}
			return
		}
	}
	t.Fatalf("control: after the end sess-1 lists %+v, without agent-1; want agent-1's join bound to it", listed)
}

// readThePage is a read of the page of recorder session id
// (server.ControlHooks.JoinedAgents): it asks Envoy about the agent of each
// open join on that page and of each binding there no answer has checked,
// and the test waits for each round it started.
func readThePage(t *testing.T, rig *joinRig, id string) {
	t.Helper()
	if _, err := rig.roster.Listed(t.Context(), id); err != nil {
		t.Fatalf("the page read of %s: %v", id, err)
	}
	rig.settled()
}

// checkUnbound runs the page read that reads agent-1's answer, gone since
// three hours before sess-1 began, and checks its join ended unbound and
// sess-1 lists only agent-2.
func checkUnbound(t *testing.T, rig *joinRig, seen time.Time) {
	t.Helper()
	rig.clock.Advance(time.Minute)
	readThePage(t, rig, "sess-1")
	live := false
	listed := rig.listed("sess-1")
	for i := range listed {
		switch listed[i].Agent {
		case "agent-2":
			live = true
		case "agent-1":
			t.Errorf("sess-1 lists agent-1 (left %s for %q), which Envoy last saw at %s, three hours before sess-1 began",
				listed[i].LeftAt.Format(time.RFC3339), listed[i].LeaveReason, seen.Format(time.RFC3339))
		}
	}
	if !live {
		t.Error("control: sess-1 does not list agent-2, which is live")
	}
	joins := rig.joins()
	for i := range joins {
		if a := &joins[i]; a.Agent == "agent-1" && (a.SessionID != "" || a.LeaveReason != storage.LeaveSessionGone || !a.LeftAt.Equal(seen.Add(time.Hour))) {
			t.Errorf("agent-1's join is %+v; want it ended unbound for %q at %s", *a, storage.LeaveSessionGone, seen.Add(time.Hour).Format(time.RFC3339))
		}
	}
}

// TestAJoinBoundBeforeAnyAnswerIsUnboundAfterItsMeetingEnded fails if a page
// lists an agent for a meeting that began after it went away, when no answer
// for the agent was read before its join was bound, and the meeting ended,
// with the join's last pointer stored, while the registry still gave none:
// the round that sent that last pointer read no answer for the agent. Envoy
// stores a send to a session that is gone, so that last pointer counts as
// stored, and the row is then neither open nor owed one, so no round of the
// agent comes again to read it. The join must end unbound, an hour after the
// agent's last registration, once a page read of the meeting reads the
// agent (Listed). agent-2, which is live, is the control: sess-1 lists it.
// The binding is unchecked in the store from its bind, so a restart before
// that read does not lose it. It breaks if a bind marks the binding checked,
// if the page read does not read the agent of an unchecked binding on that
// page, if checkBindingsLocked checks only the rows it still acts on, and if
// the store lists only the open joins as unchecked. (RosterTester2's probes,
// RosterReviewer3, and the architect's ruling for the restart, round 13.)
func TestAJoinBoundBeforeAnyAnswerIsUnboundAfterItsMeetingEnded(t *testing.T) {
	runParallel(t)
	t.Run("the registry did not answer for the agent", func(t *testing.T) {
		rig := newJoinRig(t, "")
		registry := &silentRegistry{joinEnvoy: rig.envoy, agent: "agent-1"}
		rig.useEnvoy(registry)
		rig.join("agent-1")
		rig.join("agent-2")
		seen := rig.clock.Now().Add(-3 * time.Hour)
		rig.envoy.gone("agent-1", seen)
		registry.silent.Store(true)
		rig.clock.Advance(time.Second)
		rig.record("sess-1")
		rig.round() // no answer for agent-1: the round binds its waiting join
		endsUnanswered(t, rig)
		registry.silent.Store(false)
		checkUnbound(t, rig, seen)
	})
	t.Run("a JOIN Envoy brought late bound to the meeting recording", func(t *testing.T) {
		rig := newJoinRig(t, "")
		registry := &silentRegistry{joinEnvoy: rig.envoy, agent: "agent-1"}
		rig.useEnvoy(registry)
		rig.join("agent-2")
		seen := rig.clock.Now().Add(-3 * time.Hour)
		rig.envoy.gone("agent-1", seen)
		registry.silent.Store(true)
		rig.record("sess-1")
		// Sent before agent-1 went away, and brought now: rig.join would
		// register it live again.
		if err := rig.roster.deliver(context.Background(), joinText, "agent-1", storage.MessageOrder{}); err != nil {
			t.Fatalf("the late JOIN from agent-1: %v", err)
		}
		rig.settled()
		endsUnanswered(t, rig)
		registry.silent.Store(false)
		checkUnbound(t, rig, seen)
	})
	t.Run("the round after a restart read nobody, as Envoy was not open", func(t *testing.T) {
		first := newJoinRig(t, "")
		first.join("agent-1")
		first.join("agent-2")
		rig := first.restart()
		registry := &silentRegistry{joinEnvoy: rig.envoy, agent: "agent-1"}
		rig.useEnvoy(registry)
		rig.clock.Advance(4 * time.Hour)
		seen := rig.clock.Now().Add(-3 * time.Hour)
		rig.envoy.gone("agent-1", seen)
		rig.envoy.lives("agent-2", "agent agent-2")
		registry.silent.Store(true)
		rig.closeEnvoy()
		rig.round() // the unit's Envoy session is not open: the round reads nobody
		rig.openEnvoy()
		rig.record("sess-1")
		endsUnanswered(t, rig) // the sealed hook binds the waiting joins with no answer
		registry.silent.Store(false)
		checkUnbound(t, rig, seen)
	})
	t.Run("the unit restarted after the meeting ended, before any answer", func(t *testing.T) {
		first := newJoinRig(t, "")
		registry := &silentRegistry{joinEnvoy: first.envoy, agent: "agent-1"}
		first.useEnvoy(registry)
		first.join("agent-1")
		first.join("agent-2")
		seen := first.clock.Now().Add(-3 * time.Hour)
		first.envoy.gone("agent-1", seen)
		registry.silent.Store(true)
		first.clock.Advance(time.Second)
		first.record("sess-1")
		first.round() // no answer for agent-1: the round binds its waiting join
		endsUnanswered(t, first)
		rig := first.restart()
		rig.envoy.gone("agent-1", seen)
		rig.envoy.lives("agent-2", "agent agent-2")
		checkUnbound(t, rig, seen)
	})
}

// TestAJoinBoundBeforeARestartIsUnboundByTheFirstAnswerAfterIt fails if a
// join bound before a restart, with no answer for its agent, is left bound
// once the answers after the restart say the agent went away before the
// meeting began. After the restart the agent is owed nothing, so no round of
// its own reads it: the first answer is the page read of its meeting
// (Listed), which reads the agent of each open join on that page. It ends
// the join, as for any agent that went away, before the check: a meeting
// read or an unbind write that fails there must leave the binding unchecked
// for the next answer, the next page read, also across a second restart,
// which stands for a crash between the end write and the unbind write. It
// breaks if the check marks a binding whose meeting it could not read, or
// whose unbind it could not write, and if the page read never unbinds.
// (RosterReviewer3, round 13.)
func TestAJoinBoundBeforeARestartIsUnboundByTheFirstAnswerAfterIt(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name         string
		failedRead   bool
		failedUnbind bool
		restart      bool
	}{
		{name: "every read answers"},
		{name: "the meeting could not be read in the first page read", failedRead: true},
		{name: "the meeting could not be read in the first page read, and the unit restarted", failedRead: true, restart: true},
		{name: "the unbind was not written in the first page read, and the unit restarted", failedUnbind: true, restart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := newJoinRig(t, "")
			registry := &silentRegistry{joinEnvoy: first.envoy, agent: "agent-1"}
			first.useEnvoy(registry)
			first.join("agent-1")
			first.join("agent-2")
			seen := first.clock.Now().Add(-3 * time.Hour)
			first.envoy.gone("agent-1", seen)
			registry.silent.Store(true)
			first.clock.Advance(time.Second)
			first.record("sess-1")
			first.say("sess-1", "the bridge holds")
			first.round() // no answer for agent-1: the round binds its waiting join
			if open := first.openJoin("agent-1"); open.SessionID != "sess-1" {
				t.Fatalf("control: before the restart agent-1's join listens to %q, want sess-1", open.SessionID)
			}

			rig := first.restart()
			store := &failingCheck{JoinedStore: rig.rounds, meeting: "sess-1"}
			rig.useStore(store)
			rig.envoy.gone("agent-1", seen)
			rig.envoy.lives("agent-2", "agent agent-2")
			if tc.failedRead || tc.failedUnbind {
				if tc.failedRead {
					// Every read of sess-1 in this page read fails: its
					// sweep reads it before the check does.
					store.reads.Store(1 << 20)
				}
				if tc.failedUnbind {
					// Every unbind in this page read fails: it checks the
					// binding once for each answer it read.
					store.unbinds.Store(1 << 20)
				}
				readThePage(t, rig, "sess-1")
				store.reads.Store(0)
				store.unbinds.Store(0)
				var kept *storage.JoinedAgent
				listed := rig.listed("sess-1")
				for i := range listed {
					if listed[i].Agent == "agent-1" {
						kept = &listed[i]
					}
				}
				if kept == nil {
					t.Fatal("control: the page read whose check failed unbound agent-1 all the same; the failure hit another path")
				}
				if kept.LeaveReason != storage.LeaveSessionGone {
					t.Fatalf("control: after the page read whose check failed agent-1's join is %+v; want it ended for %q by the answer it read, and still bound to sess-1", *kept, storage.LeaveSessionGone)
				}
				if tc.restart {
					rig = rig.restart()
					rig.envoy.gone("agent-1", seen)
					rig.envoy.lives("agent-2", "agent agent-2")
				}
				rig.clock.Advance(time.Minute)
			}
			readThePage(t, rig, "sess-1")
			listed := rig.listed("sess-1")
			for i := range listed {
				if listed[i].Agent == "agent-1" {
					t.Errorf("after the restart sess-1 lists agent-1 (left %s for %q), which Envoy last saw at %s, three hours before sess-1 began",
						listed[i].LeftAt.Format(time.RFC3339), listed[i].LeaveReason, seen.Format(time.RFC3339))
				}
			}
		})
	}
}

// TestAKeptBindingIsCheckedOnce fails if the check of a binding no answer had
// checked takes a join from a meeting its agent may have heard, or keeps the
// binding once its check is done, so that every page read of the meeting
// reads that agent again. agent-1's join is bound while the registry does
// not answer for it, and sess-1 ends with its last pointer stored, so agent-1
// is owed nothing, no round of its own reads it, and only the kept binding
// has a page read of sess-1 read agent-1 (Listed). Each case is one way the
// check ends: an agent that is live, that stopped within its hour, that heard
// the meeting and went away after it, or whose answer names no last
// registration keeps its meeting; one that went away before the meeting
// began is unbound; and the binding of a deleted meeting has nothing left to
// check. A failed meeting read is no answer to the check: the next page read
// checks again. The three page reads after the check must not read agent-1.
// agent-2, which is live, is the control. (RosterTester3, round 13.)
func TestAKeptBindingIsCheckedOnce(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name     string
		answer   func(t *testing.T, rig *joinRig, began time.Time)
		failRead bool
		listed   bool
		deleted  bool
	}{
		{name: "agent-1 is live", answer: func(*testing.T, *joinRig, time.Time) {}, listed: true},
		{name: "agent-1 stopped ten minutes before the meeting began, within its hour", answer: func(_ *testing.T, rig *joinRig, began time.Time) {
			rig.envoy.gone("agent-1", began.Add(-10*time.Minute))
		}, listed: true},
		{name: "agent-1 heard the meeting and went away after it", answer: wentAwayAfterTheMeeting, listed: true},
		{name: "agent-1 heard the meeting; its first check could not read it", answer: wentAwayAfterTheMeeting, failRead: true, listed: true},
		{name: "the answer names no last registration", answer: func(_ *testing.T, rig *joinRig, _ time.Time) {
			rig.envoy.gone("agent-1", time.Time{})
		}, listed: true},
		{name: "agent-1 went away three hours before the meeting began", answer: func(_ *testing.T, rig *joinRig, began time.Time) {
			rig.envoy.gone("agent-1", began.Add(-3*time.Hour))
		}},
		{name: "the meeting was deleted", answer: func(t *testing.T, rig *joinRig, began time.Time) {
			if _, err := rig.store.DeleteSession("sess-1", ""); err != nil {
				t.Fatal(err)
			}
			rig.envoy.gone("agent-1", began.Add(-3*time.Hour))
		}, deleted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			store := &failingCheck{JoinedStore: rig.rounds, meeting: "sess-1"}
			rig.useStore(store)
			registry := &silentRegistry{joinEnvoy: rig.envoy, agent: "agent-1"}
			rig.useEnvoy(registry)
			rig.join("agent-1")
			rig.join("agent-2")
			registry.silent.Store(true)
			rig.clock.Advance(time.Second)
			rig.record("sess-1")
			began := rig.clock.Now()
			rig.round() // no answer for agent-1: the round binds its waiting join
			endsUnanswered(t, rig)
			tc.answer(t, rig, began)
			registry.silent.Store(false)
			checkListed := func(after string) {
				t.Helper()
				found, live := false, false
				listed := rig.listed("sess-1")
				for i := range listed {
					switch listed[i].Agent {
					case "agent-2":
						live = true
					case "agent-1":
						found = true
						if !tc.listed {
							t.Errorf("sess-1 lists agent-1 (left %s for %q), which went away before it began, after %s",
								listed[i].LeftAt.Format(time.RFC3339), listed[i].LeaveReason, after)
						}
					}
				}
				if tc.listed && !found {
					t.Errorf("sess-1 does not list agent-1, which keeps its meeting, after %s", after)
				}
				if !live {
					t.Errorf("control: sess-1 does not list agent-2, which is live, after %s", after)
				}
			}
			if tc.failRead {
				const armed = 1 << 20
				store.reads.Store(armed)
				rig.clock.Advance(time.Minute)
				readThePage(t, rig, "sess-1")
				if store.reads.Swap(0) == armed {
					t.Fatal("control: the page read that answered for agent-1 did not read sess-1")
				}
				checkListed("a check that could not read the meeting")
			}
			rig.clock.Advance(time.Minute)
			before := registry.reads.Load()
			readThePage(t, rig, "sess-1") // the check
			checked := registry.reads.Load()
			if checked == before {
				t.Fatal("control: the page read after the end did not read agent-1 for its kept binding")
			}
			for range 3 {
				rig.clock.Advance(time.Minute)
				readThePage(t, rig, "sess-1")
			}
			if later := registry.reads.Load(); later != checked {
				t.Errorf("the three page reads after the check read agent-1 %d more times; a checked binding is kept for good", later-checked)
			}
			if !tc.deleted {
				checkListed("the check")
			}
		})
	}
}

// wentAwayAfterTheMeeting has agent-1 last register as sess-1 ends, and the
// registry answer two hours later, when it is gone: it heard the meeting.
func wentAwayAfterTheMeeting(_ *testing.T, rig *joinRig, _ time.Time) {
	rig.envoy.gone("agent-1", rig.clock.Now())
	rig.clock.Advance(2 * time.Hour)
}

// TestAJoinBoundByAStaleLiveAnswerIsUnboundAfterItsMeetingEnded fails if a
// join the round bound by an answer that said its agent was live, read
// before the agent went away, stays listed once a later answer says it went
// away before the meeting began. The registry stopped answering for the agent,
// so the round binds by the answer before (goneBeforeLocked), and the meeting
// ends, with its last pointer stored, before the registry answers again. It
// breaks if the roster keeps only the bindings it made with no answer.
// (RosterTester3, round 13.)
func TestAJoinBoundByAStaleLiveAnswerIsUnboundAfterItsMeetingEnded(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	registry := &silentRegistry{joinEnvoy: rig.envoy, agent: "agent-1"}
	rig.useEnvoy(registry)
	rig.join("agent-1")
	rig.join("agent-2")
	rig.round() // both answer live: the roster keeps agent-1's answer
	seen := rig.clock.Now()
	rig.envoy.gone("agent-1", seen)
	registry.silent.Store(true)
	rig.clock.Advance(3 * time.Hour)
	rig.record("sess-1")
	rig.round() // no new answer for agent-1: the round binds by the live one
	endsUnanswered(t, rig)
	registry.silent.Store(false)
	checkUnbound(t, rig, seen)
}

// TestARejoinedAgentIsBoundWhileItsRegistryReadFails fails if an answer read
// in an earlier round refuses the bind of an agent that came back and joined
// again. Envoy reported agent-1 gone, and the round that read that ended its
// join; the agent registered again and sent a JOIN, which waits for the next
// meeting. The registry does not answer for it at the round that binds, and
// no answer of an earlier round may decide that bind: the JOIN is the agent's
// own word that it is there, and the meeting began after it. agent-2 is the
// control: it is read live and binds in the same round. It breaks if the
// roster keeps a registry answer past the round that read it. (R-B2, round
// 14.)
func TestARejoinedAgentIsBoundWhileItsRegistryReadFails(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	registry := &silentRegistry{joinEnvoy: rig.envoy, agent: "agent-1"}
	rig.useEnvoy(registry)
	rig.join("agent-1")
	rig.join("agent-2")
	rig.envoy.gone("agent-1", rig.clock.Now().Add(-3*time.Hour))
	rig.round() // the answer: gone three hours ago, so its join ends
	rig.clock.Advance(time.Minute)
	rig.join("agent-1") // it is back: the JOIN waits for the next meeting
	registry.silent.Store(true)
	rig.clock.Advance(time.Second)
	rig.record("sess-1")
	line := rig.say("sess-1", "the bridge holds")
	rig.clock.Advance(time.Minute)
	rig.round() // no answer for agent-1 in this round

	if one := rig.onePointer("agent-2"); one.field("session") != "sess-1" {
		t.Errorf("control: the live agent's pointer names %q, want sess-1", one.field("session"))
	}
	if open := rig.openJoin("agent-1"); open.SessionID != "sess-1" {
		t.Errorf("the join agent-1 made when it came back listens to %q, want sess-1", open.SessionID)
	}
	stored := rig.envoy.to("agent-1")
	if len(stored) != 1 || stored[0].field("session") != "sess-1" || stored[0].number(t, "to_ms") != line {
		t.Errorf("the agent that joined again got:\n%swant the one live pointer of sess-1 to %d", pointersOf(stored), line)
	}
	if listed := rig.listed("sess-1"); len(listed) != 2 {
		t.Errorf("sess-1 lists %+v, want both agents", listed)
	}
}

// failingCheck is the store with the meeting read and the unbind write of a
// join's check failing as many times as armed.
type failingCheck struct {
	JoinedStore
	meeting        string
	reads, unbinds atomic.Int32
}

func (s *failingCheck) GetSession(id string) (storage.Session, error) {
	if id == s.meeting && s.reads.Add(-1) >= 0 {
		return storage.Session{}, errors.New("the meeting could not be read")
	}
	return s.JoinedStore.GetSession(id)
}

func (s *failingCheck) UnbindJoinedAgent(id int64, sessionID string, at time.Time) (bool, error) {
	if s.unbinds.Add(-1) >= 0 {
		return false, errors.New("the unbind was not written")
	}
	return s.JoinedStore.UnbindJoinedAgent(id, sessionID, at)
}

// TestAKeptBindingIsCheckedAgainAfterAFailedStep fails if a binding no
// answer had checked is dropped when its check could not read the meeting or
// write the unbind: its join has ended and owes nothing, so no round of its
// agent comes to read it, only a page read of its meeting does (Listed), and
// that page would list the agent for a meeting that began after it went
// away. The first page read fails the step and leaves agent-1 listed, which
// shows the failure hit the check; the next one unbinds it. (RosterTester3's
// probe, round 13.)
func TestAKeptBindingIsCheckedAgainAfterAFailedStep(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name string
		arm  func(*failingCheck)
	}{
		{"the meeting could not be read", func(s *failingCheck) { s.reads.Store(1) }},
		{"the unbind was not written", func(s *failingCheck) { s.unbinds.Store(1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newJoinRig(t, "")
			store := &failingCheck{JoinedStore: rig.rounds, meeting: "sess-1"}
			rig.useStore(store)
			registry := &silentRegistry{joinEnvoy: rig.envoy, agent: "agent-1"}
			rig.useEnvoy(registry)
			rig.join("agent-1")
			rig.join("agent-2")
			seen := rig.clock.Now().Add(-3 * time.Hour)
			rig.envoy.gone("agent-1", seen)
			registry.silent.Store(true)
			rig.clock.Advance(time.Second)
			rig.record("sess-1")
			rig.round() // no answer for agent-1: the round binds its waiting join
			endsUnanswered(t, rig)
			registry.silent.Store(false)
			tc.arm(store)
			rig.clock.Advance(time.Minute)
			readThePage(t, rig, "sess-1")
			if store.reads.Load() > 0 || store.unbinds.Load() > 0 {
				t.Fatal("control: the page read never reached the step of the check that was set to fail")
			}
			listed := false
			for _, a := range rig.listed("sess-1") { //nolint:gocritic // a short test list
				listed = listed || a.Agent == "agent-1"
			}
			if !listed {
				t.Fatal("control: the page read whose check failed unbound agent-1 all the same; the failure hit another path")
			}
			checkUnbound(t, rig, seen)
		})
	}
}

// TestAnAgentThatStoppedKeepsItsJoinForAnHour fails if a join ends as soon
// as Envoy has no live session for its agent, or not once the hour after
// its last registration has passed. An agent that stops cleanly deletes its
// registration, and Envoy answers it as it answers one gone: no live
// session, and when it last registered. The Design gives it the hour after
// that registration; its pointers go meanwhile, for it to read when it runs
// again, and a registration that comes back starts the hour again. It
// breaks if goneAt reads every answer with no live session as gone now.
func TestAnAgentThatStoppedKeepsItsJoinForAnHour(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.say("sess-1", "the bridge holds")
	rig.round()

	rig.envoy.gone("agent-1", rig.clock.Now())
	rig.clock.Advance(time.Minute)
	rig.say("sess-1", "the hinge is cut")
	rig.round()
	if open := rig.openJoin("agent-1"); open.SessionID != "sess-1" {
		t.Fatalf("a minute after the agent stopped its join listens to %q, want sess-1", open.SessionID)
	}
	if stored := rig.envoy.to("agent-1"); len(stored) != 2 {
		t.Fatalf("Envoy stored %d pointers for the stopped agent, want 2:\n%s", len(stored), pointersOf(stored))
	}

	// It runs again, and stops again.
	rig.envoy.lives("agent-1", "agent agent-1")
	rig.clock.Advance(30 * time.Minute)
	rig.say("sess-1", "the door is open")
	rig.round()
	stopped := rig.clock.Now()
	rig.envoy.gone("agent-1", stopped)
	rig.clock.Advance(time.Hour - time.Second)
	rig.say("sess-1", "the lamp is lit")
	rig.round()
	if open := rig.openJoin("agent-1"); open.SessionID != "sess-1" {
		t.Fatalf("a second before its hour was over the join listens to %q, want sess-1", open.SessionID)
	}
	before := len(rig.envoy.to("agent-1"))

	rig.clock.Advance(time.Second)
	rig.say("sess-1", "the road is long")
	rig.round()

	rig.noOpenJoin("agent-1")
	listed := rig.listed("sess-1")
	if len(listed) != 1 || listed[0].LeaveReason != storage.LeaveSessionGone || !listed[0].LeftAt.Equal(stopped.Add(time.Hour)) {
		t.Errorf("sess-1 lists %+v; want agent-1 gone at %s, its last registration plus an hour", listed, stopped.Add(time.Hour))
	}
	if stored := rig.envoy.to("agent-1"); len(stored) != before {
		t.Errorf("the round that found the hour over sent %d more pointers, want none:\n%s", len(stored)-before, pointersOf(stored))
	}
}

func TestAPastRecorderSessionListsItsAgents(t *testing.T) {
	runParallel(t)
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	rig.join("agent-1")
	rig.join("agent-2")
	joined := rig.clock.Now()
	rig.say("sess-1", "the bridge holds")
	rig.round()
	rig.clock.Advance(time.Minute)
	rig.leave("agent-1")
	rig.clock.Advance(time.Minute)
	rig.end("sess-1")

	rig.record("sess-2")
	rig.join("agent-3")
	rig.round()

	past := rig.listed("sess-1")
	if len(past) != 2 {
		t.Fatalf("the ended meeting lists %d agents, want the two whose join overlapped it: %+v", len(past), past)
	}
	for i := range past {
		if past[i].Agent == "agent-3" {
			t.Errorf("the ended meeting lists an agent that joined the next one")
		}
		if !past[i].JoinedAt.Equal(joined) || past[i].LeftAt.IsZero() {
			t.Errorf("%s is listed joined %s, left %s; want its join and leave times", past[i].Agent, past[i].JoinedAt, past[i].LeftAt)
		}
		if past[i].Title != "agent "+past[i].Agent {
			t.Errorf("%s is listed as %q, want its Envoy session title", past[i].Agent, past[i].Title)
		}
	}
	if next := rig.listed("sess-2"); len(next) != 1 || next[0].Agent != "agent-3" {
		t.Errorf("the meeting that records lists %+v, want agent-3 alone", next)
	}
}
