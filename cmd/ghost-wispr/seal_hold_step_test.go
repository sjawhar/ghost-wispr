package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/logtest"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// The journal lines the Pi step seal-retry (deploy/pi/accept-voice.sh) reads,
// word for word: written out here, not taken from the code, so that a change
// of any of them fails this test, as it would blind the step.
const (
	sealWaitLine      = "the session's lines are not sealed for everything that counts them; its refinement waits until they are"
	sealStopLine      = "batch refinement not started: the stop came while it waited for the session's lines to be sealed"
	sealOwedLine      = "the start owes one automatic retry to a refinement the last stop cut off"
	sealSummaryLine   = "the start recovered the refinements the last stop cut off"
	sealRetryLine     = "retrying the refinement a stop cut off"
	sealCompletedLine = "batch refinement completed"
)

// sealHoldAgent is the test agent whose join the hold refuses to end: an Envoy
// session id of the form the hub gives, as the step's test agent has.
const sealHoldAgent = "3f9c2a1e-5b7d-4c8e-9a0f-1b2c3d4e5f60"

// sealHold is the step's hold (deploy/pi/seal-hold.sql) for agent, as the step
// writes it into the unit's database.
func sealHold(t *testing.T, agent string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "pi", "seal-hold.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "@AGENT@") {
		t.Fatal("deploy/pi/seal-hold.sql has no @AGENT@ for the test agent's id")
	}
	return strings.ReplaceAll(string(raw), "@AGENT@", agent)
}

// onTheUnitsDatabase runs stmt on the unit's database file at path through a
// connection of its own, as the step's python3 does beside the running unit.
func onTheUnitsDatabase(t *testing.T, path, stmt string) {
	t.Helper()
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(stmt); err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
}

// holdsOnTheUnitsDatabase counts the triggers named as the hold's on the
// unit's database file at path.
func holdsOnTheUnitsDatabase(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'trigger' AND name = 'accept_voice_seal_retry_hold'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// sealReadings are the journal's lines of one session, each as the step
// counts it, with the index of the first one of each kind in the journal (-1
// for none).
type sealReadings struct {
	wait, stop, owed, owedRunning, retry, completed int
	first                                           map[string]int
}

func sealReadingsOf(records []logtest.Record, id string) sealReadings {
	r := sealReadings{first: map[string]int{}}
	seen := func(kind string, i int) {
		if _, ok := r.first[kind]; !ok {
			r.first[kind] = i
		}
	}
	for i, rec := range records {
		if rec.Attrs["session_id"] != id {
			continue
		}
		switch {
		case rec.Message == sealWaitLine && rec.Attrs["operation"] == "end_session":
			r.wait++
			seen("wait", i)
		case rec.Message == sealStopLine && rec.Attrs["operation"] == "end_session":
			r.stop++
			seen("stop", i)
		case rec.Message == sealOwedLine && rec.Attrs["refinement_was"] == "owed":
			r.owed++
			seen("owed", i)
		case rec.Message == sealOwedLine && rec.Attrs["refinement_was"] == "running":
			r.owedRunning++
		case rec.Message == sealRetryLine:
			r.retry++
			seen("retry", i)
		case rec.Message == sealCompletedLine:
			r.completed++
			seen("completed", i)
		}
	}
	return r
}

func (r sealReadings) String() string {
	return fmt.Sprintf("wait %d, stop %d, owed %d (and %d as running), retry %d, completed %d",
		r.wait, r.stop, r.owed, r.owedRunning, r.retry, r.completed)
}

// summaries are the start's recovery summary lines, each as its owed count.
func summaries(records []logtest.Record) []float64 {
	var owed []float64
	for _, rec := range records {
		if rec.Message == sealSummaryLine {
			n, _ := rec.Attrs["owed"].(float64)
			owed = append(owed, n)
		}
	}
	return owed
}

// TestTheSealRetryStepsHoldKeepsAMeetingsRefinementWaitingUntilTheStop is the
// repeatable way to reach the wait that the Pi step seal-retry uses, run on a
// real unit: the roster, the manager, the store and the stop recovery, wired
// by main's own functions (startJoinedUnit). A test agent joins a meeting,
// the step's hold (deploy/pi/seal-hold.sql) goes into the unit's database
// beside it, and the meeting ends. The end cannot seal the meeting's lines,
// since the hold refuses the end of the agent's join, so the refinement
// waits: the journal says so, with the path, and the join stays open. The stop
// then cuts the wait off, and says so. With the hold dropped, the next start's
// recovery owes that refinement one retry and logs it, the retry runs once,
// and the refinement completes, in that order. These are the four readings
// the step correlates by session id, and the completion it waits for.
//
// Its control, in the same unit: a meeting the same agent joins with no hold
// ends as any meeting does, with no wait line, refines once, and the restart
// after its refinement completed owes it nothing. It breaks if the hold
// refuses nothing (no wait line), if it refuses more than the agent's join
// (the control waits too), if the start's recovery writes no line for the
// refinement it owes, or if a line the step greps changes its words, which
// the last part checks against the step itself.
func TestTheSealRetryStepsHoldKeepsAMeetingsRefinementWaitingUntilTheStop(t *testing.T) {
	if runInOwnProcess(t) {
		return
	}
	logged := logtest.Capture(t)
	dir := t.TempDir()
	path := joinedUnitPath(t)
	hub := newJoinedHub(t)
	transcriber := &transcriptions{}
	u := startJoinedUnit(t, joinedUnitConfig{path: path, hub: hub, interval: "1s", recorder: &savingRecorder{&unitRecorder{}, dir}})
	u.manager.SetBatchTranscriber(transcriber)

	// The control: the agent joins, nothing holds its end, and the meeting
	// refines as any does.
	control := u.record(t)
	u.tell(t, sealHoldAgent, "JOIN")
	waitForRig(t, "the agent listed in the control meeting", func() bool { return u.listed(t, control, sealHoldAgent).Agent != "" })
	u.say(t, "a line of the control meeting")
	u.end(t)
	// The manager stores completed before it logs the completion line
	// (Manager.commitRefinement), so the wait is for both, as the step's is.
	waitForRig(t, "the control meeting refined, and its completion line", func() bool {
		s, err := u.store.GetSession(control)
		return err == nil && s.RefinementStatus == storage.RefinementCompleted && sealReadingsOf(logged.Records(), control).completed > 0
	})
	if r := sealReadingsOf(logged.Records(), control); r.wait != 0 || r.stop != 0 || r.completed != 1 {
		t.Fatalf("control: the meeting no hold held reads %s; want no wait, no stop and 1 completion", r)
	}

	// The run: the agent joins the next meeting, and the hold goes in before
	// the meeting ends.
	held := u.record(t)
	u.tell(t, sealHoldAgent, "JOIN")
	waitForRig(t, "the agent listed in the held meeting", func() bool { return u.listed(t, held, sealHoldAgent).Agent != "" })
	u.say(t, "a line of the held meeting")
	onTheUnitsDatabase(t, path, sealHold(t, sealHoldAgent))
	if n := holdsOnTheUnitsDatabase(t, path); n != 1 {
		t.Fatalf("the unit's database holds %d holds after the step's statement, want 1", n)
	}
	u.end(t)
	waitForRig(t, "the wait line of the held meeting", func() bool { return sealReadingsOf(logged.Records(), held).wait == 1 })
	if s, err := u.store.GetSession(held); err != nil || s.RefinementStatus == storage.RefinementCompleted {
		t.Fatalf("the held meeting's refinement reads %q (%v) while the hold stands; want it waiting", s.RefinementStatus, err)
	}
	if r := u.row(t, sealHoldAgent); r.Agent == "" || r.SessionID != held {
		t.Fatalf("the agent's join is %+v while the hold stands; want it open, in %s", r, held)
	}

	u.stop()
	if r := sealReadingsOf(logged.Records(), held); r.stop != 1 {
		t.Fatalf("after the stop the held meeting reads %s; want the stop to have cut its wait off once", r)
	}
	// The step drops the hold while the unit is stopped, and starts it again.
	onTheUnitsDatabase(t, path, "DROP TRIGGER IF EXISTS accept_voice_seal_retry_hold")
	if n := holdsOnTheUnitsDatabase(t, path); n != 0 {
		t.Fatalf("the unit's database holds %d holds after the drop, want 0", n)
	}
	before := len(summaries(logged.Records()))
	u2 := startJoinedUnit(t, joinedUnitConfig{path: path, hub: hub, interval: "1s", recorder: &savingRecorder{&unitRecorder{}, dir}})
	u2.manager.SetBatchTranscriber(transcriber)
	warnings := newWarningsRegistry()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	u2.recovery.retry(ctx, warnings, retryRunner(u2.store, func() string { return dir }, nothingToRestore, u2.manager.RefineSession, warnings).retryRefinement)
	waitForRig(t, "the held meeting refined after the restart, and its completion line", func() bool {
		s, err := u2.store.GetSession(held)
		return err == nil && s.RefinementStatus == storage.RefinementCompleted && sealReadingsOf(logged.Records(), held).completed > 0
	})

	records := logged.Records()
	owed := summaries(records)
	if len(owed) != before+1 || owed[len(owed)-1] != 1 {
		t.Errorf("the restart's recovery summaries count %v owed (the first %d before it); want one more, counting 1", owed, before)
	}
	r := sealReadingsOf(records, held)
	if r.wait != 1 || r.stop != 1 || r.owed != 1 || r.owedRunning != 0 || r.retry != 1 || r.completed != 1 {
		t.Errorf("the held meeting reads %s; want wait 1, stop 1, owed 1 (0 as running), retry 1, completed 1", r)
	}
	order := []string{"wait", "stop", "owed", "retry", "completed"}
	for i := 1; i < len(order); i++ {
		a, okA := r.first[order[i-1]]
		b, okB := r.first[order[i]]
		if !okA || !okB || a >= b {
			t.Errorf("the held meeting's %s line (at %d, %t) does not come before its %s line (at %d, %t)", order[i-1], a, okA, order[i], b, okB)
		}
	}
	if c := sealReadingsOf(records, control); c.owed != 0 || c.owedRunning != 0 || c.retry != 0 {
		t.Errorf("control: the restart after the control meeting refined reads %s for it; want nothing owed and no retry", c)
	}
	if got := transcriber.list(); !slices.Contains(got, held+".mp3") {
		t.Errorf("the batch transcriber transcribed %v; want %s among them", got, held+".mp3")
	}
	if row := u2.listed(t, held, sealHoldAgent); row.LeaveReason != storage.LeaveMeetingEnded {
		t.Errorf("after the restart the agent's join of the held meeting is %+v; want it ended with the meeting", row)
	}

	// The step greps each of these lines and fields by the same words.
	driver, err := os.ReadFile(filepath.Join("..", "..", "deploy", "pi", "accept-voice.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, words := range []string{sealWaitLine, sealStopLine, sealOwedLine, sealSummaryLine, sealRetryLine, sealCompletedLine,
		".refinement_was", ".operation", "end_session", "accept_voice_seal_retry_hold"} {
		if !strings.Contains(string(driver), words) {
			t.Errorf("deploy/pi/accept-voice.sh does not hold %q, which the step must read the journal by", words)
		}
	}
}
