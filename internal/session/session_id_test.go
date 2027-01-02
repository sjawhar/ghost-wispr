package session

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/meeting"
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

// startLog records the starts a manager tells the meeting voice of
// (meeting.Started), in the order it appends them to its sink.
type startLog struct {
	mu     sync.Mutex
	starts []meeting.Started
}

// listen makes manager append its facts to l, which keeps the starts.
func (l *startLog) listen(manager *Manager) *startLog {
	manager.SetMeetingSink(func(f Fact) {
		if s, ok := f.(meeting.Started); ok {
			l.mu.Lock()
			l.starts = append(l.starts, s)
			l.mu.Unlock()
		}
	})
	return l
}

// got returns the starts told so far.
func (l *startLog) got() []meeting.Started {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.starts)
}

// TestTheMeetingNamesNoSessionWhileItsStartMayMoveIt fails if MeetingPhase
// names a session whose start is still under way, or if the meeting voice is
// told of the start (meeting.Started) before it settled: the start may find
// its id taken and move to the next, and what took the first id would name a
// session that never existed. ActiveSession names the candidate meanwhile.
func TestTheMeetingNamesNoSessionWhileItsStartMayMoveIt(t *testing.T) {
	store := openIDStore(t)
	started := time.Date(2026, 11, 6, 14, 9, 30, 0, time.UTC)
	const onDisk, free = "20261106140930", "20261106140931"
	recorder := &gatedRecorder{takenRecorder: takenRecorder{taken: map[string]bool{onDisk: true}}, entered: make(chan string, 1), release: make(chan struct{})}
	manager := NewManager(store, recorder, nil, nil, NewDetector(time.Hour), 0)
	starts := new(startLog).listen(manager)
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
	if id, phase := manager.MeetingPhase(); id != "" || phase != PhaseStarting {
		t.Errorf("while the start is under way MeetingPhase = (%q, %s), want no session, %s: the start may move it", id, phase, PhaseStarting)
	}
	if got := starts.got(); len(got) != 0 {
		t.Errorf("while the start is under way the voice was told of the starts %+v, want none: no session and no settled start yet", got)
	}
	close(recorder.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if id, phase := manager.MeetingPhase(); id != free || phase != PhaseRecording {
		t.Errorf("once the start is done MeetingPhase = (%q, %s), want (%q, %s)", id, phase, free, PhaseRecording)
	}
	if got := starts.got(); len(got) != 1 || got[0].Session != free || got[0].Seq != 1 {
		t.Errorf("once the start is done the voice was told of the starts %+v, want one, numbered 1, of the id the start settled on, %q", got, free)
	}
}

// TestEachStartIsToldOnceWithTheSessionAsItStarted fails if the meeting
// voice is not told of each start, automatic and manual, once
// (meeting.Started), with the id the start settled on, its sequence number,
// which counts settled starts from 1 with no gaps, and the time it settled on
// the manager's clock (SetClock), which is not the time that names the
// session: the voice resolves the words a start decides by that start, and
// compares the time with its own clock's.
func TestEachStartIsToldOnceWithTheSessionAsItStarted(t *testing.T) {
	store := openIDStore(t)
	started := time.Date(2026, 11, 6, 14, 9, 30, 0, time.UTC)
	const onDisk, free = "20261106140930", "20261106140931"
	manager := NewManager(store, &takenRecorder{taken: map[string]bool{onDisk: true}}, nil, nil, NewDetector(time.Hour), 0)
	var clock atomic.Pointer[time.Time]
	manager.SetClock(func() time.Time { return *clock.Load() })
	first, second := time.Date(2031, 3, 4, 5, 6, 7, 0, time.UTC), time.Date(2031, 3, 4, 5, 9, 0, 0, time.UTC)
	starts := new(startLog).listen(manager)
	clock.Store(&first)
	if err := manager.ensureSessionStarted(started); err != nil {
		t.Fatal(err)
	}
	if err := manager.endCurrentSession(context.Background()); err != nil {
		t.Fatal(err)
	}
	clock.Store(&second)
	manual, err := manager.ManualStartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	got := starts.got()
	bySeq := map[uint64]meeting.Started{}
	for _, s := range got {
		bySeq[s.Seq] = s
	}
	if len(got) != 2 || len(bySeq) != 2 || bySeq[1].Session != free || bySeq[2].Session != manual {
		t.Fatalf("the voice was told of the starts %+v, want two, once each: sequence 1 -> %s and sequence 2 -> %s", got, free, manual)
	}
	if _, third := bySeq[3]; third {
		t.Errorf("the voice was told of a start numbered 3, %+v: no third start", bySeq[3])
	}
	// And when each settled, on the manager's clock, which is not the time
	// that names the session.
	if at := bySeq[1].SettledAt; !at.Equal(first) {
		t.Errorf("start 1 settled at %v, want %v, the manager's clock as it settled", at, first)
	}
	if at := bySeq[2].SettledAt; !at.Equal(second) || !at.After(bySeq[1].SettledAt) {
		t.Errorf("start 2 settled at %v, want %v, after the first start, %v", at, second, bySeq[1].SettledAt)
	}
	if last := got[len(got)-1]; last.Session != manual || last.Seq != 2 {
		t.Errorf("the last start told is %+v, want the manual one, %s, numbered 2", last, manual)
	}
	if id, _ := manager.MeetingPhase(); id != manual {
		t.Errorf("MeetingPhase names %q, want the manual start's %q", id, manual)
	}
}

// TestTheStartSequenceGoesOnAcrossTheCounterWrapping fails if a start's
// sequence number (meeting.Started.Seq) does not follow the one before it
// once the counter wraps past its largest value, or if a start is told with
// another session than the one it settled on. The manager keeps no record of
// past starts to bound: the voice keeps what it was told, within its own
// bound.
func TestTheStartSequenceGoesOnAcrossTheCounterWrapping(t *testing.T) {
	manager := NewManager(openIDStore(t), &takenRecorder{}, nil, nil, NewDetector(time.Hour), 1)
	const total = 2*64 + 3
	seed := ^uint64(0) - 64 - 2 // the counter wraps at the 67th start
	manager.mu.Lock()
	manager.sessionSeq = seed
	manager.mu.Unlock()
	starts := new(startLog).listen(manager)
	base := time.Now().UTC().Add(-total * time.Second).Truncate(time.Second)
	ids := make(map[uint64]string, total)
	for i := range uint64(total) {
		if err := manager.ensureSessionStarted(base.Add(time.Duration(i) * time.Second)); err != nil {
			t.Fatalf("start %d: %v", i+1, err)
		}
		got := starts.got()
		if len(got) != int(i)+1 {
			t.Fatalf("after start %d the voice was told of %d starts, want %d", i+1, len(got), i+1)
		}
		s := got[i]
		if want := seed + i + 1; s.Seq != want {
			t.Fatalf("start %d settled as number %d, want %d", i+1, s.Seq, want)
		}
		if id, _ := manager.ActiveSession(); s.Session != id || id == "" {
			t.Fatalf("start %d was told as %q, want the session it settled on, %q", i+1, s.Session, id)
		}
		if earlier, twice := ids[s.Seq]; twice {
			t.Fatalf("start %d was told with number %d, which %s already had", i+1, s.Seq, earlier)
		}
		ids[s.Seq] = s.Session
		if err := manager.endCurrentSession(context.Background()); err != nil {
			t.Fatalf("end %d: %v", i+1, err)
		}
	}
	if last := starts.got()[total-1].Seq; last != seed+total {
		t.Errorf("the last start was told as number %d, want %d, past the wrap", last, seed+total)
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
