package storage

import (
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

// joinStarted is when the joined agents tests' joins begin.
var joinStarted = time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)

// addJoin adds agent's join of recorder session sessionID, "" while it waits
// for the next one, and returns the join's id. It fails unless a row went in.
func addJoin(t *testing.T, store *SQLiteStore, agent, title, sessionID string, at time.Time) int64 {
	t.Helper()
	added, err := store.AddJoinedAgent(agent, title, sessionID, at, MessageOrder{})
	if err != nil {
		t.Fatalf("add the join of %s: %v", agent, err)
	}
	if !added {
		t.Fatalf("the join of %s added no row", agent)
	}
	return openJoin(t, store, agent).ID
}

// landCursor moves join id's cursor to toMs of recorder session sessionID
// through the two writes that remain: a flight is stored on the row and then
// landed. Since the stored flight is the only record of a send, this is the
// only way a cursor moves, and a test that wants a join to have read up to a
// point says so here rather than writing since_ms behind the design's back.
// The flight begins at the join's current cursor, so the ranges tile with no
// gap, as a join's live pointers must.
func landCursor(t *testing.T, store *SQLiteStore, id int64, sessionID string, toMs int64) {
	t.Helper()
	since := joinRow(t, store, sessionID, id).SinceMs
	flight := PointerFlight{SinceMs: since, ToMs: toMs, Lines: 1}
	if stored, err := store.StoreJoinedAgentFlight(id, sessionID, flight); err != nil || !stored {
		t.Fatalf("store the flight that moves join %d's cursor to %d ms: stored %t, %v", id, toMs, stored, err)
	}
	if landed, err := store.LandJoinedAgentPointer(id, sessionID, since, toMs); err != nil || !landed {
		t.Fatalf("land the pointer that moves join %d's cursor to %d ms: landed %t, %v", id, toMs, landed, err)
	}
}

// openJoin is agent's open join; it fails unless the agent has one.
func openJoin(t *testing.T, store *SQLiteStore, agent string) JoinedAgent {
	t.Helper()
	open, err := store.OpenJoinedAgents()
	if err != nil {
		t.Fatalf("list the open joins: %v", err)
	}
	for i := range open {
		if open[i].Agent == agent {
			return open[i]
		}
	}
	t.Fatalf("agent %s has no open join; the open joins are %v", agent, describeJoins(open))
	return JoinedAgent{}
}

// joinRow is join id, read among the agents of the recorder session it
// listens to ("" while it waits for one), open or ended.
func joinRow(t *testing.T, store *SQLiteStore, sessionID string, id int64) JoinedAgent {
	t.Helper()
	joins, err := store.JoinedAgentsOf(sessionID)
	if err != nil {
		t.Fatalf("list the agents of recorder session %q: %v", sessionID, err)
	}
	for i := range joins {
		if joins[i].ID == id {
			return joins[i]
		}
	}
	t.Fatalf("join %d is not among the agents of recorder session %q: %v", id, sessionID, describeJoins(joins))
	return JoinedAgent{}
}

// describeJoins is each join as text, for a comparison and for a failure
// message: a %v of a join prints the addresses of the pointer it is owed and
// of the one whose send is out, not their ranges.
func describeJoins(joins []JoinedAgent) []string {
	described := make([]string, 0, len(joins))
	for i := range joins {
		join := &joins[i]
		owed := "nothing"
		if join.Owed != nil {
			owed = fmt.Sprintf("%d to %d ms, %d lines", join.Owed.SinceMs, join.Owed.ToMs, join.Owed.Lines)
		}
		flight := "nothing"
		if join.Flight != nil {
			flight = fmt.Sprintf("%d to %d ms, %d lines, over %t", join.Flight.SinceMs, join.Flight.ToMs, join.Flight.Lines, join.Flight.Ended)
		}
		left := "still open"
		if !join.LeftAt.IsZero() {
			left = fmt.Sprintf("left %s for %q", join.LeftAt.Format(time.RFC3339), join.LeaveReason)
		}
		described = append(described, fmt.Sprintf("join %d of %s %q in %q, joined %s, %s, since %d ms, owed %s, a flight of %s",
			join.ID, join.Agent, join.Title, join.SessionID, join.JoinedAt.Format(time.RFC3339), left, join.SinceMs, owed, flight))
	}
	return described
}

// TestJoinedAgentsTakeNoSecondJoinWhileOneIsOpen fails if a second JOIN from
// an agent whose join is open adds a row or reports that it added one: two
// JOINs from one agent can arrive together. It breaks if AddJoinedAgent's
// insert loses the NOT EXISTS of the agent's open join.
func TestJoinedAgentsTakeNoSecondJoinWhileOneIsOpen(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	first := addJoin(t, store, "agent-one", "Agent One", "s1", joinStarted)
	added, err := store.AddJoinedAgent("agent-one", "Agent One", "s1", joinStarted.Add(time.Minute), MessageOrder{})
	if err != nil {
		t.Fatalf("add the second join: %v", err)
	}
	if added {
		t.Error("the second JOIN added a row; want none while the agent's join is open")
	}
	open, err := store.OpenJoinedAgents()
	if err != nil {
		t.Fatalf("list the open joins: %v", err)
	}
	if len(open) != 1 || open[0].ID != first || !open[0].JoinedAt.Equal(joinStarted) {
		t.Errorf("the open joins are %v; want only join %d, joined at %s",
			describeJoins(open), first, joinStarted.Format(time.RFC3339))
	}
}

// TestJoinedAgentsTakeAJoinAfterTheAgentLeft fails if an agent that left
// cannot join again, if its leave is not kept with its time and reason, or
// if a second leave reports that it ended a join. It breaks if
// AddJoinedAgent's NOT EXISTS loses its left_at IS NULL, and if
// LeaveJoinedAgent loses its own.
func TestJoinedAgentsTakeAJoinAfterTheAgentLeft(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	first := addJoin(t, store, "agent-one", "Agent One", "s1", joinStarted)
	left := joinStarted.Add(time.Minute)
	ended, err := store.LeaveJoinedAgent("agent-one", left, MessageOrder{})
	if err != nil || !ended {
		t.Fatalf("the leave of agent-one: ended %v, %v; want one join ended", ended, err)
	}
	again, err := store.LeaveJoinedAgent("agent-one", left.Add(time.Minute), MessageOrder{})
	if err != nil || again {
		t.Fatalf("a second leave of agent-one: ended %v, %v; want no join ended", again, err)
	}
	second := addJoin(t, store, "agent-one", "Agent One", "s2", left.Add(2*time.Minute))
	if second == first {
		t.Fatalf("the join after the leave has the first join's id %d", first)
	}
	gone := joinRow(t, store, "s1", first)
	if !gone.LeftAt.Equal(left) || gone.LeaveReason != LeaveMessage {
		t.Errorf("the first join is %v; want it left at %s for %q",
			describeJoins([]JoinedAgent{gone}), left.Format(time.RFC3339), LeaveMessage)
	}
	open, err := store.OpenJoinedAgents()
	if err != nil {
		t.Fatalf("list the open joins: %v", err)
	}
	if len(open) != 1 || open[0].ID != second {
		t.Errorf("the open joins are %v; want only the second join %d", describeJoins(open), second)
	}
}

// TestAJoinsOrderIsKeptWithItAcrossAReopen fails if the place of the newest
// JOIN or LEAVE is not written with it, is lost when the database is opened
// again, or is overwritten by a message with no place.
func TestAJoinsOrderIsKeptWithItAcrossAReopen(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "order.db")
	store, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if order, err := store.JoinOrderOf("agent-one"); err != nil || order != (MessageOrder{}) {
		t.Fatalf("an agent with no message has order %+v, %v; want none", order, err)
	}
	if _, err := store.AddJoinedAgent("agent-one", "Agent One", "s1", joinStarted, MessageOrder{StreamID: "stream-A", Seq: 4}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LeaveJoinedAgent("agent-one", joinStarted.Add(time.Minute), MessageOrder{StreamID: "stream-A", Seq: 9}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddJoinedAgent("agent-one", "Agent One", "s1", joinStarted.Add(2*time.Minute), MessageOrder{}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if order, err := reopened.JoinOrderOf("agent-one"); err != nil || order != (MessageOrder{StreamID: "stream-A", Seq: 9}) {
		t.Errorf("after a reopen agent-one's order is %+v, %v; want the LEAVE's, stream-A 9", order, err)
	}
}

// TestAFailedChangeStoresNoPlace fails if the place of a JOIN or LEAVE whose
// change could not be written is stored all the same. The roster refuses that
// message and Envoy brings it again; with its place stored, it would then be
// no newer than the stored place, and change nothing.
func TestAFailedChangeStoresNoPlace(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	if _, err := store.AddJoinedAgent("agent-one", "Agent One", "s1", joinStarted, MessageOrder{StreamID: "stream-A", Seq: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`CREATE TRIGGER refuse_the_leave BEFORE UPDATE ON joined_agents
		BEGIN SELECT RAISE(ABORT, 'the leave could not be written'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LeaveJoinedAgent("agent-one", joinStarted.Add(time.Minute), MessageOrder{StreamID: "stream-A", Seq: 2}); err == nil {
		t.Fatal("a LEAVE whose write failed reported success")
	}
	if order, err := store.JoinOrderOf("agent-one"); err != nil || order != (MessageOrder{StreamID: "stream-A", Seq: 1}) {
		t.Errorf("after the LEAVE's write failed agent-one's order is %+v, %v; want the JOIN's, stream-A 1, so the LEAVE is newer when it comes again", order, err)
	}
	if _, err := store.db.Exec(`DROP TRIGGER refuse_the_leave`); err != nil {
		t.Fatal(err)
	}
	if ended, err := store.LeaveJoinedAgent("agent-one", joinStarted.Add(2*time.Minute), MessageOrder{StreamID: "stream-A", Seq: 2}); err != nil || !ended {
		t.Errorf("the LEAVE that came again ended %v, %v; want agent-one's join ended", ended, err)
	}
}

// TestJoinedAgentsOfListsEachJoinOfAnEndedMeeting fails unless the agents of
// a recorder session that ended are listed, oldest join first, each with the
// title a lookup read and its join and leave times and reason, and unless an
// agent of another recorder session is left out. It breaks if JoinedAgentsOf
// takes only open joins or drops its recorder session condition, if
// EndJoinedAgent keeps neither the leave time nor the reason, and if
// SetJoinedAgentTitle writes no title.
func TestJoinedAgentsOfListsEachJoinOfAnEndedMeeting(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	joinedLater := joinStarted.Add(time.Minute)
	one := addJoin(t, store, "agent-one", "Agent One", "s1", joinStarted)
	two := addJoin(t, store, "agent-two", "", "s1", joinedLater)
	elsewhere := addJoin(t, store, "agent-three", "Agent Three", "s2", joinStarted.Add(2*time.Minute))
	if err := store.SetJoinedAgentTitle(two, "Agent Two"); err != nil {
		t.Fatalf("set the title of join %d: %v", two, err)
	}
	meetingEnded := joinStarted.Add(time.Hour)
	if err := store.EndJoinedAgent(one, meetingEnded, LeaveMeetingEnded, nil); err != nil {
		t.Fatalf("end join %d: %v", one, err)
	}
	sessionGone := joinStarted.Add(30 * time.Minute)
	if err := store.EndJoinedAgent(two, sessionGone, LeaveSessionGone, nil); err != nil {
		t.Fatalf("end join %d: %v", two, err)
	}
	listed, err := store.JoinedAgentsOf("s1")
	if err != nil {
		t.Fatalf("list the agents of s1: %v", err)
	}
	want := describeJoins([]JoinedAgent{
		{ID: one, Agent: "agent-one", Title: "Agent One", SessionID: "s1", JoinedAt: joinStarted, LeftAt: meetingEnded, LeaveReason: LeaveMeetingEnded},
		{ID: two, Agent: "agent-two", Title: "Agent Two", SessionID: "s1", JoinedAt: joinedLater, LeftAt: sessionGone, LeaveReason: LeaveSessionGone},
	})
	if got := describeJoins(listed); !slices.Equal(got, want) {
		t.Errorf("the agents of s1 are %v; want %v", got, want)
	}
	other, err := store.JoinedAgentsOf("s2")
	if err != nil {
		t.Fatalf("list the agents of s2: %v", err)
	}
	if len(other) != 1 || other[0].ID != elsewhere || !other[0].LeftAt.IsZero() {
		t.Errorf("the agents of s2 are %v; want only join %d, still open", describeJoins(other), elsewhere)
	}
}

// TestASecondEndOfAJoinedAgentKeepsItsFirstLeaveTimeAndOwedPointer fails if a
// second end of one join moves its leave time, changes its reason or
// replaces the last pointer it owes: a round that read the join before it
// ended must not end it again. It breaks if EndJoinedAgent loses its
// left_at IS NULL.
func TestASecondEndOfAJoinedAgentKeepsItsFirstLeaveTimeAndOwedPointer(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	id := addJoin(t, store, "agent-one", "Agent One", "s1", joinStarted)
	ended := joinStarted.Add(time.Hour)
	owed := OwedPointer{SinceMs: 1000, ToMs: 2000, Lines: 3}
	if err := store.EndJoinedAgent(id, ended, LeaveMeetingEnded, &owed); err != nil {
		t.Fatalf("end join %d: %v", id, err)
	}
	later := OwedPointer{SinceMs: 9000, ToMs: 9900, Lines: 7}
	if err := store.EndJoinedAgent(id, ended.Add(time.Hour), LeaveSessionGone, &later); err != nil {
		t.Fatalf("end join %d again: %v", id, err)
	}
	join := joinRow(t, store, "s1", id)
	if !join.LeftAt.Equal(ended) || join.LeaveReason != LeaveMeetingEnded || join.Owed == nil || *join.Owed != owed {
		t.Errorf("after a second end the join is %v; want it left at %s for %q, owed %d to %d ms, %d lines",
			describeJoins([]JoinedAgent{join}), ended.Format(time.RFC3339), LeaveMeetingEnded, owed.SinceMs, owed.ToMs, owed.Lines)
	}
}

// TestAnEndOfAJoinedAgentWithAnUnknownReasonChangesNothing fails if a reason
// that is none of the three a join ends for reaches the row, where a
// meeting's page would show it. It breaks if EndJoinedAgent drops its check
// of the reason.
func TestAnEndOfAJoinedAgentWithAnUnknownReasonChangesNothing(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	id := addJoin(t, store, "agent-one", "Agent One", "s1", joinStarted)
	if err := store.EndJoinedAgent(id, joinStarted.Add(time.Hour), "went away", nil); err == nil {
		t.Error(`an end with the reason "went away" was taken; want a refusal`)
	}
	join := openJoin(t, store, "agent-one")
	if join.ID != id || join.LeaveReason != "" {
		t.Errorf("after the refused end the join is %v; want join %d open, with no reason",
			describeJoins([]JoinedAgent{join}), id)
	}
}

// TestAnEndedJoinedAgentKeepsItsCursorAndTakesNoBinding fails if a binding
// made after the join ended gives it a recorder session, or if the end moves
// the cursor the join's last landed pointer set: a round that read the join
// before it ended must change nothing. It breaks if BindJoinedAgent loses
// its left_at IS NULL.
//
// It no longer holds that an ended join takes no cursor. The landing write
// reaches an ended join on purpose (ruling V1: no left_at IS NULL), so that
// a join whose meeting ended while its send was out does not keep that
// flight for ever; TestAPointerLandsOnAJoinWhoseMeetingEndedWhileItsSendWasOut
// holds that rule, in the opposite direction.
func TestAnEndedJoinedAgentKeepsItsCursorAndTakesNoBinding(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	listening := addJoin(t, store, "agent-one", "Agent One", "s1", joinStarted)
	waiting := addJoin(t, store, "agent-two", "Agent Two", "", joinStarted)
	landCursor(t, store, listening, "s1", 1500)
	ended := joinStarted.Add(time.Hour)
	if err := store.EndJoinedAgent(listening, ended, LeaveMeetingEnded, nil); err != nil {
		t.Fatalf("end join %d: %v", listening, err)
	}
	if err := store.EndJoinedAgent(waiting, ended, LeaveSessionGone, nil); err != nil {
		t.Fatalf("end join %d: %v", waiting, err)
	}
	if bound, err := store.BindJoinedAgent(waiting, "s2"); err != nil || bound {
		t.Fatalf("binding the ended join %d reported bound %t (%v); want false: an ended join is no row to bind", waiting, bound, err)
	}
	if join := joinRow(t, store, "s1", listening); join.SinceMs != 1500 {
		t.Errorf("the ended join's pointers run from %d ms; want the 1500 ms of its last pointer before the end", join.SinceMs)
	}
	if join := joinRow(t, store, "", waiting); join.SessionID != "" {
		t.Errorf("the ended join listens to %q; want no recorder session", join.SessionID)
	}
}

// TestABoundJoinedAgentKeepsItsRecorderSessionAndCursor fails if binding a
// join that already listens to a recorder session moves it to another one or
// starts its pointers again from 0. It breaks if BindJoinedAgent loses the
// condition that the join has no recorder session yet.
func TestABoundJoinedAgentKeepsItsRecorderSessionAndCursor(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	id := addJoin(t, store, "agent-one", "Agent One", "", joinStarted)
	if bound, err := store.BindJoinedAgent(id, "s1"); err != nil || !bound {
		t.Fatalf("binding join %d reported bound %t (%v); want true", id, bound, err)
	}
	landCursor(t, store, id, "s1", 2500)
	if bound, err := store.BindJoinedAgent(id, "s2"); err != nil || bound {
		t.Fatalf("binding join %d again reported bound %t (%v); want false: it already listens to s1", id, bound, err)
	}
	join := openJoin(t, store, "agent-one")
	if join.SessionID != "s1" || join.SinceMs != 2500 {
		t.Errorf(`the join is %v; want it listening to "s1" from 2500 ms`, describeJoins([]JoinedAgent{join}))
	}
}

// TestAJoinedAgentsOwedLastPointerSurvivesARestart fails if the last pointer
// a join is owed, or its range, is lost when the unit stops before Envoy
// stores it, if a join that is owed none is listed as owed one, or if the
// pointer stays owed once Envoy stored it. It breaks if EndJoinedAgent keeps
// the pointer anywhere but the row, if JoinedAgentsOwedAPointer takes only
// open joins or every join, and if ForgetOwedPointer clears nothing.
func TestAJoinedAgentsOwedLastPointerSurvivesARestart(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "joined.db")
	store, err := openTestStore(path)
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	owes := addJoin(t, store, "agent-one", "Agent One", "s1", joinStarted)
	stored := addJoin(t, store, "agent-two", "Agent Two", "s1", joinStarted)
	ended := joinStarted.Add(time.Hour)
	last := OwedPointer{SinceMs: 1000, ToMs: 4321, Lines: 5}
	if err := store.EndJoinedAgent(owes, ended, LeaveMeetingEnded, &last); err != nil {
		t.Fatalf("end join %d: %v", owes, err)
	}
	if err := store.EndJoinedAgent(stored, ended, LeaveMeetingEnded, nil); err != nil {
		t.Fatalf("end join %d: %v", stored, err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close the store: %v", err)
	}

	store, err = openTestStore(path)
	if err != nil {
		t.Fatalf("open the store again: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	owing, err := store.JoinedAgentsOwedAPointer()
	if err != nil {
		t.Fatalf("list the joins owed a last pointer: %v", err)
	}
	if len(owing) != 1 || owing[0].ID != owes || owing[0].Owed == nil || *owing[0].Owed != last {
		t.Fatalf("after the restart the joins owed a last pointer are %v; want only join %d, owed %d to %d ms, %d lines",
			describeJoins(owing), owes, last.SinceMs, last.ToMs, last.Lines)
	}
	if err := store.ForgetOwedPointer(owes); err != nil {
		t.Fatalf("forget the last pointer of join %d: %v", owes, err)
	}
	if owing, err = store.JoinedAgentsOwedAPointer(); err != nil || len(owing) != 0 {
		t.Errorf("once Envoy stored the last pointer the joins owed one are %v, %v; want none", describeJoins(owing), err)
	}
	join := joinRow(t, store, "s1", owes)
	if join.Owed != nil || !join.LeftAt.Equal(ended) {
		t.Errorf("the join is %v; want it owing nothing, left at %s",
			describeJoins([]JoinedAgent{join}), ended.Format(time.RFC3339))
	}
}

// TestAJoinWhileAnEndedMeetingsJoinIsOpenAddsNothingUntilItIsSettled fails if
// a JOIN that arrives while the agent's join of a meeting that has already
// ended is still open adds a row, or if it reports that it added one: the
// agent would be listed in the meeting that is over and hear nothing of the
// one that records now, and its caller could not tell. The caller ends the
// join of the meeting that is over first, and the JOIN after that adds its
// row, bound to the new meeting with its own cursor. It breaks if
// AddJoinedAgent stops reporting whether it added a row.
func TestAJoinWhileAnEndedMeetingsJoinIsOpenAddsNothingUntilItIsSettled(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	first := addJoin(t, store, "agent-one", "Agent One", "s1", joinStarted)
	landCursor(t, store, first, "s1", 4321)
	second := joinStarted.Add(time.Hour)
	added, err := store.AddJoinedAgent("agent-one", "Agent One", "s2", second, MessageOrder{})
	if err != nil {
		t.Fatalf("add the join of the second meeting: %v", err)
	}
	if added {
		t.Error("the JOIN added a row while the ended meeting's join was open; want none, and no success to report")
	}
	if err := store.EndJoinedAgent(first, second, LeaveMeetingEnded, &OwedPointer{SinceMs: 4321, ToMs: 5000, Lines: 2}); err != nil {
		t.Fatalf("end join %d: %v", first, err)
	}
	added, err = store.AddJoinedAgent("agent-one", "Agent One", "s2", second, MessageOrder{})
	if err != nil {
		t.Fatalf("add the join of the second meeting once the first was settled: %v", err)
	}
	if !added {
		t.Fatal("the JOIN added no row once the ended meeting's join was settled")
	}
	join := openJoin(t, store, "agent-one")
	if join.ID == first || join.SessionID != "s2" || join.SinceMs != 0 {
		t.Errorf("the open join is %v; want a new one in \"s2\" with its cursor at 0", describeJoins([]JoinedAgent{join}))
	}
	if owed := joinRow(t, store, "s1", first).Owed; owed == nil || owed.Lines != 2 {
		t.Errorf("the settled join of the first meeting is %v; want it still owed its last pointer of 2 lines",
			describeJoins([]JoinedAgent{joinRow(t, store, "s1", first)}))
	}
}

// TestTwentyJoinsAtOnceLeaveOneOpenRow fails if JOINs that arrive together
// add more than one open join for an agent, or if more than one of them
// reports that it added a row: the roster takes each JOIN as it is
// delivered, and several can be in flight. The direct insert at the end is
// the control: it bypasses AddJoinedAgent's condition, so the unique index
// alone must refuse it. It breaks if that index is dropped, and if
// AddJoinedAgent reads the open joins before it writes instead of in the
// same statement.
func TestTwentyJoinsAtOnceLeaveOneOpenRow(t *testing.T) {
	store := newTestSQLiteStore(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var added int
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := store.AddJoinedAgent("agent-one", "Agent One", "", joinStarted, MessageOrder{})
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if ok {
				added++
			}
		}()
	}
	wg.Wait()
	open, err := store.OpenJoinedAgents()
	if err != nil {
		t.Fatalf("list the open joins: %v", err)
	}
	if added != 1 || len(open) != 1 {
		t.Errorf("%d of 20 JOINs added a row and the open joins are %v; want one of each", added, describeJoins(open))
	}
	if _, err := store.DB().Exec(`INSERT INTO joined_agents(agent, joined_at) VALUES(?, ?)`,
		"agent-one", joinStarted.Format(time.RFC3339Nano)); err == nil {
		t.Error("control: a second open join inserted straight into the table was not refused")
	}
}

// uncheckedJoins is the id of each join the store lists as bound and not
// checked, in order.
func uncheckedJoins(t *testing.T, store *SQLiteStore) []int64 {
	t.Helper()
	rows, err := store.UncheckedJoinedAgents()
	if err != nil {
		t.Fatalf("list the unchecked bindings: %v", err)
	}
	ids := make([]int64, 0, len(rows))
	for i := range rows {
		ids = append(ids, rows[i].ID)
	}
	slices.Sort(ids)
	return ids
}

// TestABindingIsUncheckedFromItsBindUntilItsCheck fails if a join bound to a
// recorder session is not listed unchecked from its bind until a check marks
// it, across a reopen and after its join ended, or if a mark for another
// session, or an unbind, leaves the list as it was. The roster reads the
// agent of each unchecked binding until an answer from Envoy checks it, so a
// restart between must not lose it. It breaks if AddJoinedAgent or
// BindJoinedAgent marks a binding checked, if UncheckedJoinedAgents lists
// only open joins or ignores the mark, if CheckJoinedAgent marks a join bound
// to another session, and if UnbindJoinedAgent leaves the join listed.
func TestABindingIsUncheckedFromItsBindUntilItsCheck(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "joined.db")
	store, err := openTestStore(path)
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	joined := addJoin(t, store, "agent-one", "Agent One", "s1", joinStarted)
	waiting := addJoin(t, store, "agent-two", "Agent Two", "", joinStarted)
	unbound := addJoin(t, store, "agent-three", "Agent Three", "s1", joinStarted)
	if got, want := uncheckedJoins(t, store), []int64{joined, unbound}; !slices.Equal(got, want) {
		t.Fatalf("after the JOINs the unchecked bindings are %v; want %v: a join that waits has no binding", got, want)
	}
	if bound, err := store.BindJoinedAgent(waiting, "s1"); err != nil || !bound {
		t.Fatalf("binding join %d reported bound %t (%v); want true", waiting, bound, err)
	}
	ended := joinStarted.Add(time.Hour)
	if err := store.EndJoinedAgent(joined, ended, LeaveMeetingEnded, nil); err != nil {
		t.Fatalf("end join %d: %v", joined, err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close the store: %v", err)
	}

	store, err = openTestStore(path)
	if err != nil {
		t.Fatalf("open the store again: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	all := []int64{joined, waiting, unbound}
	if got := uncheckedJoins(t, store); !slices.Equal(got, all) {
		t.Fatalf("after the bind, the end and a reopen the unchecked bindings are %v; want %v", got, all)
	}
	if err := store.CheckJoinedAgent(joined, "s2"); err != nil {
		t.Fatalf("mark join %d checked for s2: %v", joined, err)
	}
	if got := uncheckedJoins(t, store); !slices.Equal(got, all) {
		t.Errorf("a mark of join %d for s2, a session it is not bound to, left the unchecked bindings %v; want %v", joined, got, all)
	}
	if err := store.CheckJoinedAgent(joined, "s1"); err != nil {
		t.Fatalf("mark join %d checked: %v", joined, err)
	}
	if _, err := store.UnbindJoinedAgent(unbound, "s1", ended); err != nil {
		t.Fatalf("unbind join %d: %v", unbound, err)
	}
	if got, want := uncheckedJoins(t, store), []int64{waiting}; !slices.Equal(got, want) {
		t.Errorf("after the mark of join %d and the unbind of join %d the unchecked bindings are %v; want %v", joined, unbound, got, want)
	}
}

// TestAnUnbindTakesOnlyItsSessionsJoinAndClearsWhatItOwes fails if
// UnbindJoinedAgent changes a join bound to another recorder session, or
// leaves the join it unbinds owed a last pointer: a round would send that
// pointer to an agent that went away, naming no meeting. It breaks if the
// unbind loses its session_id = ? or stops clearing the owed columns.
// (RosterTester3's survivors unbind-any-session and unbind-keeps-owed, round
// 13.)
func TestAnUnbindTakesOnlyItsSessionsJoinAndClearsWhatItOwes(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	id := addJoin(t, store, "agent-one", "Agent One", "s1", joinStarted)
	ended := joinStarted.Add(time.Hour)
	last := OwedPointer{SinceMs: 1000, ToMs: 4321, Lines: 5}
	if err := store.EndJoinedAgent(id, ended, LeaveMeetingEnded, &last); err != nil {
		t.Fatalf("end join %d: %v", id, err)
	}
	gone := joinStarted.Add(-time.Hour)
	if unbound, err := store.UnbindJoinedAgent(id, "s2", gone); err != nil || unbound {
		t.Fatalf("unbinding join %d from s2 reported %t (%v); want false: it listens to s1", id, unbound, err)
	}
	if join := joinRow(t, store, "s1", id); join.Owed == nil || !join.LeftAt.Equal(ended) {
		t.Errorf("after an unbind from s2 the join is %v; want it unchanged, left at %s and owed its last pointer",
			describeJoins([]JoinedAgent{join}), ended.Format(time.RFC3339))
	}
	if unbound, err := store.UnbindJoinedAgent(id, "s1", gone); err != nil || !unbound {
		t.Fatalf("unbinding join %d from s1 reported %t (%v); want true", id, unbound, err)
	}
	join := joinRow(t, store, "", id)
	if join.Owed != nil || !join.LeftAt.Equal(gone) || join.LeaveReason != LeaveSessionGone {
		t.Errorf("the unbound join is %v; want it left at %s for %q, owing nothing",
			describeJoins([]JoinedAgent{join}), gone.Format(time.RFC3339), LeaveSessionGone)
	}
	if owing, err := store.JoinedAgentsOwedAPointer(); err != nil || len(owing) != 0 {
		t.Errorf("after the unbind the joins owed a last pointer are %v, %v; want none", describeJoins(owing), err)
	}
}

// TestAStoredFlightIsReadWithItsJoinAndSurvivesARestart fails if the flight
// written before a send is not read back with its join, if its fields are
// not the ones written, or if it is lost when the unit stops between the
// send and its answer: the row is the only record of a flight, and whichever
// sender runs next for the agent rebuilds the same key and the same message
// from it. The join with nothing out is the control: a flight read where
// none was written would name lines to an agent waiting for none. It breaks
// if the flight columns are not written, not listed or not scanned.
func TestAStoredFlightIsReadWithItsJoinAndSurvivesARestart(t *testing.T) {
	runParallel(t)
	path := filepath.Join(t.TempDir(), "joined.db")
	store, err := openTestStore(path)
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	sending := addJoin(t, store, "agent-one", "Agent One", "s1", joinStarted)
	quiet := addJoin(t, store, "agent-two", "Agent Two", "s1", joinStarted)
	flight := PointerFlight{SinceMs: 1000, ToMs: 4321, Lines: 5}
	if stored, err := store.StoreJoinedAgentFlight(sending, "s1", flight); err != nil || !stored {
		t.Fatalf("store the flight of join %d: stored %t, %v; want it stored", sending, stored, err)
	}
	if join := joinRow(t, store, "s1", sending); join.Flight == nil || *join.Flight != flight {
		t.Errorf("the join is %v; want a flight of %d to %d ms, %d lines",
			describeJoins([]JoinedAgent{join}), flight.SinceMs, flight.ToMs, flight.Lines)
	}
	if join := joinRow(t, store, "s1", quiet); join.Flight != nil {
		t.Errorf("control: the join with no send out is %v; want no flight", describeJoins([]JoinedAgent{join}))
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close the store: %v", err)
	}

	store, err = openTestStore(path)
	if err != nil {
		t.Fatalf("open the store again: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if join := joinRow(t, store, "s1", sending); join.Flight == nil || *join.Flight != flight {
		t.Errorf("after the restart the join is %v; want a flight of %d to %d ms, %d lines",
			describeJoins([]JoinedAgent{join}), flight.SinceMs, flight.ToMs, flight.Lines)
	}
	if join := joinRow(t, store, "s1", quiet); join.Flight != nil {
		t.Errorf("control: after the restart the join with no send out is %v; want no flight", describeJoins([]JoinedAgent{join}))
	}
}

// TestAFlightIsStoredOnAnEndedJoinAndNotForAnotherMeeting fails if the
// flight of the last pointer, which goes after the join ended, is refused, or
// if a flight is stored for a meeting the join no longer listens to: a
// stored flight names its meeting through the row, so one written after an
// unbind would rebuild the key of a meeting the row no longer names, and
// nothing would clear it. It breaks if the write takes a left_at IS NULL, and
// if it loses its session_id.
func TestAFlightIsStoredOnAnEndedJoinAndNotForAnotherMeeting(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ending := addJoin(t, store, "agent-one", "Agent One", "s1", joinStarted)
	unbound := addJoin(t, store, "agent-two", "Agent Two", "s1", joinStarted)
	ended := joinStarted.Add(time.Hour)
	last := OwedPointer{SinceMs: 1000, ToMs: 4321, Lines: 5}
	if err := store.EndJoinedAgent(ending, ended, LeaveMeetingEnded, &last); err != nil {
		t.Fatalf("end join %d: %v", ending, err)
	}
	flight := PointerFlight{SinceMs: 1000, ToMs: 4321, Lines: 5, Ended: true}
	if stored, err := store.StoreJoinedAgentFlight(ending, "s1", flight); err != nil || !stored {
		t.Fatalf("store the last pointer's flight of the ended join %d: stored %t, %v; want it stored", ending, stored, err)
	}
	if join := joinRow(t, store, "s1", ending); join.Flight == nil || *join.Flight != flight {
		t.Errorf("the ended join is %v; want a flight of %d to %d ms, %d lines, over",
			describeJoins([]JoinedAgent{join}), flight.SinceMs, flight.ToMs, flight.Lines)
	}
	gone := joinStarted.Add(-time.Hour)
	if unbinding, err := store.UnbindJoinedAgent(unbound, "s1", gone); err != nil || !unbinding {
		t.Fatalf("unbinding join %d from s1 reported %t (%v); want true", unbound, unbinding, err)
	}
	if stored, err := store.StoreJoinedAgentFlight(unbound, "s1", flight); err != nil || stored {
		t.Fatalf("storing a flight of s1 on the unbound join %d reported %t (%v); want false: it listens to no meeting",
			unbound, stored, err)
	}
	if join := joinRow(t, store, "", unbound); join.Flight != nil {
		t.Errorf("the unbound join is %v; want no flight", describeJoins([]JoinedAgent{join}))
	}
}

// TestAPointerLandsOnAJoinWhoseMeetingEndedWhileItsSendWasOut fails if the
// answer to a send that was still out when the meeting ended does not record
// its pointer: the join's left_at is written by then, so a landing write
// that asked for an open join would leave the flight on the row for ever and
// the end hook would send that pointer again before the last one. The
// landing moves the join's cursor to where the sent range ends, clears the
// flight in the same statement, and leaves the last pointer the join is owed
// alone; a second answer to the same send lands nothing. It breaks if the
// landing write takes a left_at IS NULL (ruling V1's control), if it keeps
// the flight, and if it clears what the join is owed.
func TestAPointerLandsOnAJoinWhoseMeetingEndedWhileItsSendWasOut(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	id := addJoin(t, store, "agent-one", "Agent One", "s1", joinStarted)
	flight := PointerFlight{SinceMs: 1000, ToMs: 4321, Lines: 5}
	if stored, err := store.StoreJoinedAgentFlight(id, "s1", flight); err != nil || !stored {
		t.Fatalf("store the flight of join %d: stored %t, %v; want it stored", id, stored, err)
	}
	ended := joinStarted.Add(time.Hour)
	last := OwedPointer{SinceMs: 4321, ToMs: 9000, Lines: 2}
	if err := store.EndJoinedAgent(id, ended, LeaveMeetingEnded, &last); err != nil {
		t.Fatalf("end join %d: %v", id, err)
	}
	if join := joinRow(t, store, "s1", id); join.Flight == nil || *join.Flight != flight {
		t.Fatalf("after the meeting ended the join is %v; want its flight kept", describeJoins([]JoinedAgent{join}))
	}
	landed, err := store.LandJoinedAgentPointer(id, "s1", flight.SinceMs, flight.ToMs)
	if err != nil || !landed {
		t.Fatalf("landing the pointer of join %d reported %t (%v); want true: Envoy stored the send that was out", id, landed, err)
	}
	join := joinRow(t, store, "s1", id)
	if join.SinceMs != flight.ToMs || join.Flight != nil || join.Owed == nil || *join.Owed != last {
		t.Errorf("after the landing the join is %v; want its pointers running from %d ms, no flight, and its last pointer still owed",
			describeJoins([]JoinedAgent{join}), flight.ToMs)
	}
	if landed, err := store.LandJoinedAgentPointer(id, "s1", flight.SinceMs, flight.ToMs); err != nil || landed {
		t.Errorf("a second answer to the same send landed %t (%v); want false: that flight is over", landed, err)
	}
}

// TestALandingThatDoesNotNameTheStoredFlightChangesNothing fails if an
// answer lands a pointer the stored flight does not name: the flight is the
// only record of what was sent, so a cursor moved to a range nobody sent
// would leave the lines between them named to no one. Each case is an answer
// that reached the unit after the flight it belongs to was replaced, cleared
// or sent for another meeting. It breaks if the landing write loses its
// compare of the flight's since and to, its session_id, or its check that a
// flight is out at all.
func TestALandingThatDoesNotNameTheStoredFlightChangesNothing(t *testing.T) {
	runParallel(t)
	flight := PointerFlight{SinceMs: 1000, ToMs: 4321, Lines: 5}
	for _, tc := range []struct {
		name    string
		stored  bool
		session string
		sinceMs int64
		toMs    int64
	}{
		{name: "another range's start", stored: true, session: "s1", sinceMs: 2000, toMs: 4321},
		{name: "another range's end", stored: true, session: "s1", sinceMs: 1000, toMs: 9999},
		{name: "another meeting", stored: true, session: "s2", sinceMs: 1000, toMs: 4321},
		{name: "a flight that is over", session: "s1", sinceMs: 1000, toMs: 4321},
		{name: "the cleared columns of a flight that is over", session: "s1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestSQLiteStore(t)
			id := addJoin(t, store, "agent-one", "Agent One", "s1", joinStarted)
			landCursor(t, store, id, "s1", 1000)
			if tc.stored {
				if stored, err := store.StoreJoinedAgentFlight(id, "s1", flight); err != nil || !stored {
					t.Fatalf("store the flight of join %d: stored %t, %v; want it stored", id, stored, err)
				}
			}
			landed, err := store.LandJoinedAgentPointer(id, tc.session, tc.sinceMs, tc.toMs)
			if err != nil || landed {
				t.Fatalf("landing %d to %d ms of %q on join %d reported %t (%v); want false",
					tc.sinceMs, tc.toMs, tc.session, id, landed, err)
			}
			join := joinRow(t, store, "s1", id)
			if join.SinceMs != 1000 {
				t.Errorf("the join's pointers run from %d ms; want the 1000 ms of the last pointer that landed", join.SinceMs)
			}
			if tc.stored && (join.Flight == nil || *join.Flight != flight) {
				t.Errorf("the join is %v; want its flight of %d to %d ms kept",
					describeJoins([]JoinedAgent{join}), flight.SinceMs, flight.ToMs)
			}
			if !tc.stored && join.Flight != nil {
				t.Errorf("the join is %v; want no flight", describeJoins([]JoinedAgent{join}))
			}
		})
	}
}

// TestTheEndOfAJoinKeepsOrClearsItsFlight fails if an end leaves the wrong
// record of the send that is out. LEAVE, an unbind and an end because the
// agent is gone clear the flight, so no sender names its lines to an agent
// that is not listening; an end because the meeting ended keeps it, so that
// pointer goes again under its own key before the last one. The gone case
// runs again on a join that already ended, where the end itself changes
// nothing: that clear is its own statement and asks for no open join. It
// breaks if a clear is dropped, and if the clear reaches the end of a
// meeting.
func TestTheEndOfAJoinKeepsOrClearsItsFlight(t *testing.T) {
	runParallel(t)
	flight := PointerFlight{SinceMs: 1000, ToMs: 4321, Lines: 5}
	ended := joinStarted.Add(time.Hour)
	gone := joinStarted.Add(-time.Hour)
	for _, tc := range []struct {
		name    string
		end     func(t *testing.T, store *SQLiteStore, id int64)
		session string
		keeps   bool
	}{
		{
			name:    "a LEAVE message",
			session: "s1",
			end: func(t *testing.T, store *SQLiteStore, id int64) {
				if left, err := store.LeaveJoinedAgent("agent-one", ended, MessageOrder{}); err != nil || !left {
					t.Fatalf("the leave of agent-one ended %t (%v); want one join ended", left, err)
				}
			},
		},
		{
			name:    "an unbind",
			session: "",
			end: func(t *testing.T, store *SQLiteStore, id int64) {
				if unbound, err := store.UnbindJoinedAgent(id, "s1", gone); err != nil || !unbound {
					t.Fatalf("unbinding join %d from s1 reported %t (%v); want true", id, unbound, err)
				}
			},
		},
		{
			name:    "the meeting ended",
			session: "s1",
			keeps:   true,
			end: func(t *testing.T, store *SQLiteStore, id int64) {
				if err := store.EndJoinedAgent(id, ended, LeaveMeetingEnded, nil); err != nil {
					t.Fatalf("end join %d: %v", id, err)
				}
			},
		},
		{
			name:    "the agent is gone",
			session: "s1",
			end: func(t *testing.T, store *SQLiteStore, id int64) {
				if err := store.EndJoinedAgent(id, ended, LeaveSessionGone, nil); err != nil {
					t.Fatalf("end join %d: %v", id, err)
				}
			},
		},
		{
			name:    "the agent is gone after the meeting ended",
			session: "s1",
			end: func(t *testing.T, store *SQLiteStore, id int64) {
				if err := store.EndJoinedAgent(id, ended, LeaveMeetingEnded, nil); err != nil {
					t.Fatalf("end join %d: %v", id, err)
				}
				if err := store.EndJoinedAgent(id, ended.Add(time.Hour), LeaveSessionGone, nil); err != nil {
					t.Fatalf("end join %d again, the agent being gone: %v", id, err)
				}
				join := joinRow(t, store, "s1", id)
				if !join.LeftAt.Equal(ended) || join.LeaveReason != LeaveMeetingEnded {
					t.Errorf("the join is %v; want it left at %s for %q, as the first end wrote it",
						describeJoins([]JoinedAgent{join}), ended.Format(time.RFC3339), LeaveMeetingEnded)
				}
			},
		},
		{
			name:    "the unit forgets the flight",
			session: "s1",
			end: func(t *testing.T, store *SQLiteStore, id int64) {
				if err := store.ClearJoinedAgentFlight(id); err != nil {
					t.Fatalf("clear the flight of join %d: %v", id, err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestSQLiteStore(t)
			id := addJoin(t, store, "agent-one", "Agent One", "s1", joinStarted)
			if stored, err := store.StoreJoinedAgentFlight(id, "s1", flight); err != nil || !stored {
				t.Fatalf("store the flight of join %d: stored %t, %v; want it stored", id, stored, err)
			}
			tc.end(t, store, id)
			join := joinRow(t, store, tc.session, id)
			switch {
			case tc.keeps && (join.Flight == nil || *join.Flight != flight):
				t.Errorf("the join is %v; want its flight of %d to %d ms kept: that pointer goes again before the last one",
					describeJoins([]JoinedAgent{join}), flight.SinceMs, flight.ToMs)
			case !tc.keeps && join.Flight != nil:
				t.Errorf("the join is %v; want no flight: no pointer of it goes to an agent that is not listening",
					describeJoins([]JoinedAgent{join}))
			}
		})
	}
}
