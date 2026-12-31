package session

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// takenRecorder refuses to start a recording for a session whose id names a
// recording already on disk, as the audio recorder does, and records the
// sessions it started.
type takenRecorder struct {
	mu      sync.Mutex
	taken   map[string]bool
	started []string
}

func (r *takenRecorder) StartSession(sessionID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.taken[sessionID] {
		return fmt.Errorf("a recording of session %s is on disk: %w", sessionID, os.ErrExist)
	}
	r.started = append(r.started, sessionID)
	return nil
}

func (r *takenRecorder) StartTestSession(sessionID string) error { return r.StartSession(sessionID) }

func (*takenRecorder) CloseSession(string) error { return nil }

func (*takenRecorder) EndSession(string) (string, error) { return "", nil }

func (*takenRecorder) DiscardUnsaved() string { return "" }

func (*takenRecorder) HoldPreroll(time.Duration) {}

func (*takenRecorder) ReleasePreroll() {}

func (*takenRecorder) SetLookback(time.Duration) {}

func (*takenRecorder) Pending() time.Duration { return 0 }

func (*takenRecorder) SinceClose() (time.Duration, bool) { return 0, false }

func openIDStore(t *testing.T) *storage.SQLiteStore {
	t.Helper()
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// endedSession creates session id, ended with recording, and returns it as
// the store has it.
func endedSession(t *testing.T, store *storage.SQLiteStore, id string, startedAt time.Time, recording string) storage.Session {
	t.Helper()
	if err := store.CreateSession(id, startedAt); err != nil {
		t.Fatalf("create session %s: %v", id, err)
	}
	if err := store.EndSession(id, startedAt.Add(time.Minute), recording, ""); err != nil {
		t.Fatalf("end session %s: %v", id, err)
	}
	sess, err := store.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

// expectUnchanged fails the test unless session before.ID is as it was.
func expectUnchanged(t *testing.T, store *storage.SQLiteStore, before *storage.Session) {
	t.Helper()
	after, err := store.GetSession(before.ID)
	if err != nil {
		t.Fatalf("session %s is gone: %v", before.ID, err)
	}
	if after.Status != before.Status || after.AudioPath != before.AudioPath || !after.StartedAt.Equal(before.StartedAt) ||
		after.EndedAt == nil || before.EndedAt == nil || !after.EndedAt.Equal(*before.EndedAt) {
		t.Errorf("session %s changed: %+v, was %+v", before.ID, after, before)
	}
}

// A session start never reuses an id another session has. With the clock set
// back (a Pi that started before its clock was synchronized) the second a new
// session starts at can name a session that exists, in the store or as a
// recording on disk. The start takes the next free id, and the session that
// has the id keeps its row and its recording.
func TestASessionStartTakesTheNextIDWhenOneIsTaken(t *testing.T) {
	store := openIDStore(t)
	started := time.Date(2026, 11, 6, 14, 9, 30, 0, time.UTC)
	const inStore, onDisk, free = "20261106140930", "20261106140931", "20261106140932"
	earlier := endedSession(t, store, inStore, started.Add(-time.Hour), "/audio/"+inStore+".mp3")
	recorder := &takenRecorder{taken: map[string]bool{onDisk: true}}
	manager := NewManager(store, recorder, nil, nil, NewDetector(time.Hour), 0)

	if err := manager.ensureSessionStarted(started); err != nil {
		t.Fatalf("a session start at a second whose id is taken = %v, want the next free id", err)
	}
	if id, _ := manager.ActiveSession(); id != free {
		t.Errorf("the session started as %q, want %q, the first id no session has", id, free)
	}
	if !slices.Equal(recorder.started, []string{free}) {
		t.Errorf("recordings started %v, want only %s", recorder.started, free)
	}
	expectUnchanged(t, store, &earlier)
	listed, err := store.GetSessionsByDate("2026-11-06", false)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i := range listed {
		ids = append(ids, listed[i].ID)
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{inStore, free}) {
		t.Errorf("the day lists sessions %v, want %s and %s", ids, inStore, free)
	}
}

// gatedRecorder is a takenRecorder whose start of a taken id waits for
// release, after telling entered, so a test can look while a session start
// is under way.
type gatedRecorder struct {
	takenRecorder
	entered chan string
	release chan struct{}
}

func (r *gatedRecorder) StartSession(sessionID string) error {
	if r.taken[sessionID] {
		r.entered <- sessionID
		<-r.release
	}
	return r.takenRecorder.StartSession(sessionID)
}

// TestTheSettledSessionIsNoneWhileItsStartMayMoveIt fails if SettledSession
// names a session whose start is still under way: the start may find its id
// taken and move to the next, and what took the first id would name a
// session that never existed. ActiveSession names the candidate meanwhile.
func TestTheSettledSessionIsNoneWhileItsStartMayMoveIt(t *testing.T) {
	store := openIDStore(t)
	started := time.Date(2026, 11, 6, 14, 9, 30, 0, time.UTC)
	const onDisk, free = "20261106140930", "20261106140931"
	recorder := &gatedRecorder{takenRecorder: takenRecorder{taken: map[string]bool{onDisk: true}}, entered: make(chan string, 1), release: make(chan struct{})}
	manager := NewManager(store, recorder, nil, nil, NewDetector(time.Hour), 0)
	done := make(chan error, 1)
	go func() { done <- manager.ensureSessionStarted(started) }()
	select {
	case <-recorder.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the session start never reached the recorder")
	}
	if id, _ := manager.ActiveSession(); id != onDisk {
		t.Fatalf("control: while the start is under way ActiveSession = %q, want the candidate %q", id, onDisk)
	}
	if id := manager.SettledSession(); id != "" {
		t.Errorf("while the start is under way SettledSession = %q, want none: the start may move it", id)
	}
	if id, starts := manager.SessionMark(); id != "" || starts != 0 {
		t.Errorf("while the start is under way SessionMark = (%q, %d), want (\"\", 0): no session and no settled start yet", id, starts)
	}
	close(recorder.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if id := manager.SettledSession(); id != free {
		t.Errorf("once the start is done SettledSession = %q, want %q", id, free)
	}
	if id, starts := manager.SessionMark(); id != free || starts != 1 {
		t.Errorf("once the start is done SessionMark = (%q, %d), want (%q, 1)", id, starts, free)
	}
	if id, forgotten := manager.SessionOfStart(1); id != free || forgotten {
		t.Errorf("SessionOfStart(1) = (%q, forgotten %v), want the id the start settled on, %q, and not forgotten", id, forgotten, free)
	}
}

// TestTheSessionStartedHookGetsTheSessionAsItStarted fails if the
// session-started hook does not run once for each start, automatic and
// manual, with the id the start settled on and its sequence number, which
// counts settled starts from 1 with no gaps: the voice binds a session to the
// exchange that opened just before it by that sequence.
func TestTheSessionStartedHookGetsTheSessionAsItStarted(t *testing.T) {
	store := openIDStore(t)
	started := time.Date(2026, 11, 6, 14, 9, 30, 0, time.UTC)
	const onDisk, free = "20261106140930", "20261106140931"
	manager := NewManager(store, &takenRecorder{taken: map[string]bool{onDisk: true}}, nil, nil, NewDetector(time.Hour), 0)
	type start struct {
		id  string
		seq uint64
	}
	got := make(chan start, 4)
	manager.SetSessionStartedHook(func(id string, seq uint64) { got <- start{id, seq} })
	if err := manager.ensureSessionStarted(started); err != nil {
		t.Fatal(err)
	}
	if err := manager.endCurrentSession(context.Background()); err != nil {
		t.Fatal(err)
	}
	manual, err := manager.ManualStartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	bySeq := map[uint64]string{}
	for range 2 {
		select {
		case s := <-got:
			bySeq[s.seq] = s.id
		case <-time.After(5 * time.Second):
			t.Fatalf("the hook ran for %v, want both starts %s (sequence 1) and %s (sequence 2)", bySeq, free, manual)
		}
	}
	if bySeq[1] != free || bySeq[2] != manual || len(bySeq) != 2 {
		t.Errorf("the hook ran for %v, want sequence 1 -> %s and sequence 2 -> %s", bySeq, free, manual)
	}
	select {
	case s := <-got:
		t.Errorf("the hook ran again, for %+v", s)
	case <-time.After(50 * time.Millisecond):
	}
	// The record keeps each start's id by its number, the ended one too.
	for seq, want := range map[uint64]string{1: free, 2: manual, 3: ""} {
		if id, forgotten := manager.SessionOfStart(seq); id != want || forgotten {
			t.Errorf("SessionOfStart(%d) = (%q, forgotten %v), want %q and not forgotten", seq, id, forgotten, want)
		}
	}
	if id, starts := manager.SessionMark(); id != manual || starts != 2 {
		t.Errorf("SessionMark = (%q, %d), want (%q, 2)", id, starts, manual)
	}
}

// TestTheRecordOfStartsKeepsEveryStartOfABurstAndTellsForgottenFromNotYet
// fails if the record SessionOfStart and SessionOfFiling read drops a start
// or a filing event that is still within its keep window, however many
// meetings started in between, or if a reader cannot tell a record that is
// forgotten from one that has not come yet. A count bound fails the first:
// a burst of meetings passes any count in seconds, while a voice still holds
// a final for minutes. The record drops a start only by its age, and says so
// when it has.
func TestTheRecordOfStartsKeepsEveryStartOfABurstAndTellsForgottenFromNotYet(t *testing.T) {
	manager := NewManager(openIDStore(t), &takenRecorder{}, nil, nil, NewDetector(time.Hour), 1)
	// More meetings in one burst than any count a record could keep, and
	// more than one voice could ever hold a final across. The test reads no
	// count from the code.
	const burst = 300
	base := time.Now().UTC().Add(-burst * time.Second).Truncate(time.Second)
	ids := make(map[uint64]string, burst)
	for i := range uint64(burst) {
		if err := manager.ensureSessionStarted(base.Add(time.Duration(i) * time.Second)); err != nil {
			t.Fatalf("start %d: %v", i+1, err)
		}
		id, seq := manager.SessionMark()
		if want := i + 1; seq != want {
			t.Fatalf("start %d settled as number %d, want %d", i+1, seq, want)
		}
		ids[seq] = id
		if err := manager.endCurrentSession(context.Background()); err != nil {
			t.Fatalf("end %d: %v", i+1, err)
		}
	}
	for seq := uint64(1); seq <= burst; seq++ {
		if got, forgotten := manager.SessionOfStart(seq); got != ids[seq] || forgotten {
			t.Fatalf("after a burst of %d meetings SessionOfStart(%d) = (%q, forgotten %v), want %q and not forgotten", burst, seq, got, forgotten, ids[seq])
		}
	}
	if got, forgotten := manager.SessionOfFiling(0); got != ids[1] || forgotten {
		t.Fatalf("after a burst of %d meetings the first filing event names (%q, forgotten %v), want the first meeting %q and not forgotten", burst, got, forgotten, ids[1])
	}
	if got, forgotten := manager.SessionOfStart(burst + 1); got != "" || forgotten {
		t.Errorf("a start that has not settled reads (%q, forgotten %v), want no id and not forgotten", got, forgotten)
	}
	if got, forgotten := manager.SessionOfFiling(burst); got != "" || forgotten {
		t.Errorf("a filing event that has not come reads (%q, forgotten %v), want no session and not forgotten", got, forgotten)
	}
	// Far past any keep window, so every record above has aged out; the
	// test names no window of its own.
	manager.mu.Lock()
	manager.forgetOldRecordsLocked(time.Now().UTC().Add(24 * time.Hour))
	manager.mu.Unlock()
	for _, seq := range []uint64{1, burst} {
		if got, forgotten := manager.SessionOfStart(seq); got != "" || !forgotten {
			t.Errorf("once the record aged out SessionOfStart(%d) = (%q, forgotten %v), want no id and forgotten", seq, got, forgotten)
		}
	}
	if got, forgotten := manager.SessionOfFiling(0); got != "" || !forgotten {
		t.Errorf("once the record aged out the first filing event reads (%q, forgotten %v), want no session and forgotten", got, forgotten)
	}
	if got, forgotten := manager.SessionOfFiling(burst); got != "" || forgotten {
		t.Errorf("a filing event that has not come still reads (%q, forgotten %v) once older records aged out, want no session and not forgotten", got, forgotten)
	}
}

// A manual start refuses a taken id the same way.
func TestAManualStartTakesTheNextIDWhenOneIsTaken(t *testing.T) {
	store := openIDStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	taken := map[string]storage.Session{}
	for offset := -2; offset <= 30; offset++ {
		at := now.Add(time.Duration(offset) * time.Second)
		id := at.Format("20060102150405")
		taken[id] = endedSession(t, store, id, at, "/audio/"+id+".mp3")
	}
	manager := NewManager(store, &takenRecorder{}, nil, nil, NewDetector(time.Hour), 0)

	id, err := manager.ManualStartSession(context.Background(), "")
	if err != nil {
		t.Fatalf("a manual start at a second whose id is taken = %v, want the next free id", err)
	}
	if _, reused := taken[id]; reused {
		t.Errorf("the manual start took id %s, which a session has", id)
	}
	for _, before := range taken {
		expectUnchanged(t, store, &before)
	}
}

// TestTheRecordOfStartsAndFilingsIsTimedByAClockNoStepCanMove: the record
// forgets a start or a filing event by its age (recordsKept). It must
// measure that age with Go's monotonic reading, which no change of the wall
// clock moves: the Pi sets its clock when NTP first syncs, and a forward
// step of more than recordsKept measured on the wall clock alone would
// forget every record at once, so the loop would drop the waiting finals of
// meetings that are under way. The records read here are the ones a real
// start and its filing event wrote. The control is a calendar time, which
// carries no monotonic reading and which this check rejects.
func TestTheRecordOfStartsAndFilingsIsTimedByAClockNoStepCanMove(t *testing.T) {
	manager := NewManager(openIDStore(t), &takenRecorder{}, nil, nil, NewDetector(time.Hour), 1)
	if err := manager.ensureSessionStarted(time.Now().UTC()); err != nil {
		t.Fatalf("start the meeting: %v", err)
	}
	_, seq := manager.SessionMark()
	manager.mu.Lock()
	start, startKept := manager.startIDs[seq]
	filing, filingKept := manager.filedTo[manager.filings]
	manager.mu.Unlock()
	if !startKept || !filingKept {
		t.Fatalf("control: the meeting left no record to read: start kept %v, filing kept %v", startKept, filingKept)
	}
	// A time with a monotonic reading prints a final field "m=±<value>"
	// (time.Time.String), and a calendar time prints none.
	monotonic := func(at time.Time) bool { return strings.Contains(at.String(), " m=") }
	for _, c := range []struct {
		what string
		at   time.Time
	}{
		{"the record of a start", start.at},
		{"the record of a filing event", filing.at},
	} {
		if !monotonic(c.at) {
			t.Errorf("%s is timed by the wall clock alone, so a clock step ages it: %v", c.what, c.at)
		}
	}
	if monotonic(time.Now().UTC()) {
		t.Errorf("control: a calendar time still carries a monotonic reading, so this check cannot fail")
	}
}
