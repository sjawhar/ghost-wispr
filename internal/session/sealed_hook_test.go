package session

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/meeting"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// sealedState is what the sealed hook found when it ran.
type sealedState struct {
	sessionID string
	status    string
	lines     int
	recording string
	refining  int
	closed    bool
}

// TestTheSessionSealedHookRunsOnceTheLinesCanNoLongerChange fails if the
// sealed hook runs while a flush of the session has not stored its line, if
// the session is not ended in the store when it runs, if the roster could
// still take the session as the one recording, if the meeting voice was not
// told yet that no word goes to the session any more (meeting.Closed), or if
// the refinement that replaces the lines has started before it; and if the
// voice is not told of the end (meeting.Ended) once, after the result whose
// words the held flush stored: the last range of each join is fixed in the
// hook, over the lines the unit stored. It breaks if the hook moves before
// the EndSession write, before the wait for the flushes, before the last
// take, or after the refinement starts.
func TestTheSessionSealedHookRunsOnceTheLinesCanNoLongerChange(t *testing.T) {
	store := newStoreMock()
	recorder := &recorderMock{}
	entered := make(chan struct{}, 1)
	held := make(chan struct{})
	var once sync.Once
	store.appendHook = func() {
		once.Do(func() {
			entered <- struct{}{}
			<-held
		})
	}
	manager := NewManager(store, recorder, nil, nil, NewDetector(time.Hour), 0)
	refining := make(chan string, 1)
	manager.SetBatchTranscriber(batchTranscriberMock{transcript: "the refined line", calledPath: refining})
	var factsMu sync.Mutex
	var facts []Fact
	manager.SetMeetingSink(func(f Fact) {
		factsMu.Lock()
		facts = append(facts, f)
		factsMu.Unlock()
	})
	told := func() []Fact {
		factsMu.Lock()
		defer factsMu.Unlock()
		return slices.Clone(facts)
	}
	sealed := make(chan sealedState, 2)
	manager.SetSessionSealedHook(func(sessionID string) error {
		lines, err := store.GetSegments(sessionID)
		if err != nil {
			t.Errorf("the sealed hook could not read the lines: %v", err)
		}
		store.mu.Lock()
		status := store.status[sessionID]
		store.mu.Unlock()
		// MeetingPhase takes the manager's lock: a hook called under it
		// would not return.
		recording, _ := manager.MeetingPhase()
		sealed <- sealedState{
			sessionID: sessionID,
			status:    status,
			lines:     len(lines),
			recording: recording,
			refining:  len(refining),
			closed:    slices.Contains(told(), Fact(meeting.Closed{Session: sessionID})),
		}
		return nil
	})

	if err := manager.ensureSessionStarted(time.Now().UTC()); err != nil {
		t.Fatalf("start session: %v", err)
	}
	sessionID := manager.currentSession()
	line := spoken("the line the meeting ends on")
	line.IsFinal = true
	if kept, err := manager.MessageKept(line); err != nil || kept == nil {
		t.Fatalf("control: the manager kept %v of the line, with %v; want the line", kept, err)
	}
	flushed := make(chan error, 1)
	go func() { flushed <- manager.flushBuffer(context.Background()) }()
	<-entered

	ended := make(chan error, 1)
	go func() { ended <- manager.endCurrentSession(context.Background()) }()
	select {
	case state := <-sealed:
		t.Fatalf("the sealed hook ran with %d lines stored while a flush still held its insert", state.lines)
	case <-time.After(100 * time.Millisecond):
	}
	close(held)
	if err := <-flushed; err != nil {
		t.Fatalf("the held flush: %v", err)
	}
	if err := <-ended; err != nil {
		t.Fatalf("end session: %v", err)
	}

	var state sealedState
	select {
	case state = <-sealed:
	default:
		t.Fatal("the sealed hook did not run on the end path")
	}
	if len(sealed) != 0 {
		t.Errorf("the sealed hook ran %d times for one end; want once", 1+len(sealed))
	}
	if state.sessionID != sessionID {
		t.Errorf("the sealed hook heard %q; want %q", state.sessionID, sessionID)
	}
	if state.lines != 1 {
		t.Errorf("the sealed hook read %d lines; want the 1 the held flush stored", state.lines)
	}
	if state.status != "ended" {
		t.Errorf("the session was %q when the hook ran; want it ended in the store", state.status)
	}
	if state.recording != "" {
		t.Errorf("the manager still named %q as the session recording when the hook ran; want none", state.recording)
	}
	if state.refining != 0 {
		t.Errorf("when the hook ran the refinement had started %d times; want none", state.refining)
	}
	if !state.closed {
		t.Errorf("when the hook ran the voice had been told %v; want the session closed: no word goes to it after its last take", describeFacts(told()))
	}
	select {
	case <-refining:
	case <-time.After(2 * time.Second):
		t.Error("the refinement never started after the hook")
	}
	got := told()
	words := slices.IndexFunc(got, func(f Fact) bool {
		slot, ok := f.(*ResultFact)
		if !ok {
			return false
		}
		kept, _, _, ready := slot.Result()
		return ready && kept != nil && kept.Channel.Alternatives[0].Transcript == line.Channel.Alternatives[0].Transcript
	})
	var endedAt []int
	for i, f := range got {
		if f == Fact(meeting.Ended{Session: sessionID}) {
			endedAt = append(endedAt, i)
		}
	}
	if words < 0 || len(endedAt) != 1 || endedAt[0] < words {
		t.Errorf("the voice was told %v; want the end of %s once, after the result of the line the held flush stored", describeFacts(got), sessionID)
	}
	if err := manager.StopBackground(context.Background()); err != nil {
		t.Fatalf("stop the background work: %v", err)
	}
}

// TestTheSessionSealedHookRunsForAMeetingDiscardedAsTooShort fails if a
// meeting with too few lines to keep reaches no sealed hook, or reaches one
// after it was discarded: each join of it is still owed its last pointer,
// and the hook is where the unit fixes it. It breaks if the hook moves below
// the discard, or out of the too-short path; the segment count may be read
// before the hook, since reading it changes no line. The session-ended hook
// (publishSessionEnded) runs after the sealed hook returned, as on the path
// that keeps the meeting: the sealed hook waits 200 ms for one started
// before it.
func TestTheSessionSealedHookRunsForAMeetingDiscardedAsTooShort(t *testing.T) {
	store := newStoreMock()
	manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 2)
	endedHook := make(chan string, 2)
	manager.SetSessionEndedHook(func(sessionID string) { endedHook <- sessionID })
	sealed := make(chan string, 1)
	status := make(chan string, 1)
	endedDuring := make(chan string, 1)
	manager.SetSessionSealedHook(func(sessionID string) error {
		store.mu.Lock()
		sealed <- sessionID
		status <- store.status[sessionID]
		store.mu.Unlock()
		select {
		case id := <-endedHook:
			endedDuring <- id
		case <-time.After(200 * time.Millisecond):
		}
		return nil
	})
	if err := manager.ensureSessionStarted(time.Now().UTC()); err != nil {
		t.Fatalf("start session: %v", err)
	}
	sessionID := manager.currentSession()
	plant(manager, spokenWord("one line only"))
	if err := manager.flushBuffer(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if err := manager.endCurrentSession(context.Background()); err != nil {
		t.Fatalf("end session: %v", err)
	}
	select {
	case got := <-sealed:
		if got != sessionID {
			t.Errorf("the sealed hook heard %q; want %q", got, sessionID)
		}
	default:
		t.Fatal("the sealed hook did not run for a meeting discarded as too short")
	}
	if got := <-status; got != "ended" {
		t.Errorf("the session was %q when the hook ran; want it ended, not yet discarded", got)
	}
	select {
	case id := <-endedDuring:
		t.Errorf("the session-ended hook ran for %s while the sealed hook ran; want it after the sealed hook returned", id)
	default:
	}
	select {
	case <-endedHook:
	case <-time.After(2 * time.Second):
		t.Error("the session-ended hook never ran after the sealed one")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if got := store.status[sessionID]; got != "discarded" {
		t.Errorf("control: the short meeting is %q once the end returned; want it discarded", got)
	}
}

// TestAnEndAnnouncesItsEndOnceBeforeTheSealedHook fails if an end tells the
// page the session ended other than once, or after the sealed hook: the end
// reads the segment count and broadcasts the end, neither of which replaces
// a line, and then runs the hook, on the path that keeps the meeting and on
// the one that discards it as too short.
func TestAnEndAnnouncesItsEndOnceBeforeTheSealedHook(t *testing.T) {
	for _, tc := range []struct {
		name    string
		minSegs int
		status  string
	}{
		{"a meeting kept", 1, "ended"},
		{"a meeting discarded as too short", 2, "discarded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newStoreMock()
			hub := &hubMock{}
			manager := NewManager(store, nil, nil, hub, NewDetector(time.Hour), tc.minSegs)
			atHook := make(chan int, 1)
			manager.SetSessionSealedHook(func(string) error {
				hub.mu.Lock()
				defer hub.mu.Unlock()
				atHook <- hub.endedCount
				return nil
			})
			sessionID := endedMeeting(t, manager)
			if err := manager.StopBackground(context.Background()); err != nil {
				t.Fatalf("stop the background work: %v", err)
			}
			var before int
			select {
			case before = <-atHook:
			default:
				t.Fatal("control: the sealed hook did not run")
			}
			hub.mu.Lock()
			ended := hub.endedCount
			hub.mu.Unlock()
			store.mu.Lock()
			status := store.status[sessionID]
			store.mu.Unlock()
			t.Logf("ended broadcasts before the hook %d, in all %d; the session is %q", before, ended, status)
			if status != tc.status {
				t.Errorf("control: the session is %q; want %q", status, tc.status)
			}
			if before != 1 || ended != 1 {
				t.Errorf("FAULT: the end was announced %d times before the sealed hook and %d in all; want once, before the hook", before, ended)
			}
		})
	}
}

// endedMeeting starts a meeting on manager, stores one line of it and ends
// it, and returns its id.
func endedMeeting(t *testing.T, manager *Manager) string {
	t.Helper()
	if err := manager.ensureSessionStarted(time.Now().UTC()); err != nil {
		t.Fatalf("start session: %v", err)
	}
	sessionID := manager.currentSession()
	plant(manager, spokenWord("the line the meeting ends on"))
	if err := manager.flushBuffer(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if err := manager.endCurrentSession(context.Background()); err != nil {
		t.Fatalf("end session: %v", err)
	}
	return sessionID
}

// lateSession stores a session that ended long before with its recording
// saved, as one RefineSession refines, and returns its id and the
// recording's path.
func lateSession(t *testing.T, store *storeMock) (sessionID, audioPath string) {
	t.Helper()
	sessionID = "sess-late"
	if err := store.CreateSession(sessionID, time.Now().UTC()); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	audioPath = filepath.Join(t.TempDir(), "sess-late.mp3")
	if err := os.WriteFile(audioPath, []byte("recorded audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession(sessionID, time.Now().UTC(), audioPath, ""); err != nil {
		t.Fatalf("EndSession: %v", err)
	}
	return sessionID, audioPath
}

// failingSealedHook is a sealed hook that reports the lines unsealed on its
// first failures calls and sealed on every call after, and fails the test
// when the refinement, which sends its recording to refining, had started by
// a call that reported them unsealed. calls is how many times it has run.
func failingSealedHook(t *testing.T, failures int, refining chan string) (hook func(string) error, calls func() int) {
	var mu sync.Mutex
	ran := 0
	hook = func(string) error {
		mu.Lock()
		defer mu.Unlock()
		ran++
		if ran <= failures {
			if len(refining) != 0 {
				t.Errorf("the refinement had started by the hook's call %d, which still reports the lines unsealed", ran)
			}
			return errors.New("the last ranges could not be fixed")
		}
		return nil
	}
	calls = func() int {
		mu.Lock()
		defer mu.Unlock()
		return ran
	}
	return hook, calls
}

// TestARefinementWaitsUntilTheSealedHookReportsTheLinesSealed fails if a
// meeting's refinement starts while the sealed hook still reports that it
// could not do its work with the lines, or never starts once the hook
// reports it done. The roster of joined agents fixes each join's last range
// in the hook, over the lines the unit stored; a refinement that replaced
// them first would leave a last pointer counting the refined lines, and a
// refinement that waited for ever would leave the meeting unrefined. It
// breaks if the end starts the refinement whatever the hook answered, and if
// the wait never calls the hook again.
func TestARefinementWaitsUntilTheSealedHookReportsTheLinesSealed(t *testing.T) {
	store := newStoreMock()
	manager := NewManager(store, &recorderMock{}, nil, nil, NewDetector(time.Hour), 0)
	refining := make(chan string, 1)
	manager.SetBatchTranscriber(batchTranscriberMock{transcript: "the refined line", calledPath: refining})
	failures := 3
	hook, calls := failingSealedHook(t, failures, refining)
	manager.SetSessionSealedHook(hook)
	endedMeeting(t, manager)
	select {
	case <-refining:
	case <-time.After(30 * time.Second):
		t.Fatal("the refinement never started once the sealed hook reported the lines sealed")
	}
	if got := calls(); got != failures+1 {
		t.Errorf("the sealed hook ran %d times before the refinement started; want %d, the last of them reporting the lines sealed", got, failures+1)
	}
	if err := manager.StopBackground(context.Background()); err != nil {
		t.Fatalf("stop the background work: %v", err)
	}
}

// TestARefinementTheStopFindsWaitingForTheSealedHookDoesNotStart fails if
// the stop starts a refinement whose sealed hook never reported the lines
// sealed, or waits for one that never will. It breaks if the wait for the
// hook does not end with the stop.
func TestARefinementTheStopFindsWaitingForTheSealedHookDoesNotStart(t *testing.T) {
	store := newStoreMock()
	manager := NewManager(store, &recorderMock{}, nil, nil, NewDetector(time.Hour), 0)
	refining := make(chan string, 1)
	manager.SetBatchTranscriber(batchTranscriberMock{transcript: "the refined line", calledPath: refining})
	called := make(chan struct{}, 16)
	manager.SetSessionSealedHook(func(string) error {
		select {
		case called <- struct{}{}:
		default:
		}
		return errors.New("the last ranges could not be fixed")
	})
	endedMeeting(t, manager)
	// The end's own call, then one call of the wait: the refinement is
	// waiting when the stop comes.
	for range 2 {
		select {
		case <-called:
		case <-time.After(30 * time.Second):
			t.Fatal("the sealed hook was not called again while the refinement waited")
		}
	}
	stopped := make(chan error, 1)
	go func() { stopped <- manager.StopBackground(context.Background()) }()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("stop the background work: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the stop waited for a refinement whose lines are never sealed")
	}
	if len(refining) != 0 {
		t.Error("the stop started the refinement of a meeting whose lines the sealed hook never reported sealed")
	}
}

// TestALaterRefinementWaitsUntilTheSealedHookReportsTheLinesSealed fails if
// RefineSession, which refines a session that ended long before (a
// recording saved late, or a refinement tried again), replaces the
// session's lines while the sealed hook still reports that it could not do
// its work with them. An end that saved no recording starts no refinement,
// so nothing else holds this one. It breaks if RefineSession refines without
// asking the hook.
func TestALaterRefinementWaitsUntilTheSealedHookReportsTheLinesSealed(t *testing.T) {
	store := newStoreMock()
	id, audioPath := lateSession(t, store)
	manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	refining := make(chan string, 1)
	manager.SetBatchTranscriber(batchTranscriberMock{transcript: "the refined line", calledPath: refining})
	failures := 2
	hook, calls := failingSealedHook(t, failures, refining)
	manager.SetSessionSealedHook(hook)

	if err := manager.RefineSession(context.Background(), id, audioPath, time.Time{}); err != nil {
		t.Fatalf("RefineSession: %v", err)
	}

	if got := calls(); got != failures+1 {
		t.Errorf("the sealed hook ran %d times before the refinement; want %d, the last of them reporting the lines sealed", got, failures+1)
	}
	if len(refining) != 1 {
		t.Error("control: the refinement never ran once the sealed hook reported the lines sealed")
	}
}

// TestARefinementThatWaitsForTheSealedHookIsMarkedWhenItsWaitBegins fails if
// a refinement, at a meeting's end or in RefineSession, is not marked owed in
// the store before the first call of the sealed hook: by the end's own write
// (storage.OwesRefinement, "owed"), or by RefineSession's start
// (Store.StartRefinement, "start", which writes the attempt's mark). The end
// starts its attempt after that first call, so its wait's calls follow both.
// A stop or an exit during the wait then leaves it pending, and no start
// runs it. It fails if anything but the claim ends the mark (the store
// records no end of a wait), also when the claim is refused because the
// recording is gone (that attempt's commit records the failure,
// ErrRefinementFailed), or if a stop during the wait ends the mark.
func TestARefinementThatWaitsForTheSealedHookIsMarkedWhenItsWaitBegins(t *testing.T) {
	for _, tc := range []struct {
		name     string
		later    bool // RefineSession, not the end's refinement
		gone     bool // RefineSession names a recording the session no longer has
		stop     bool // the stop comes during the wait
		failures int
	}{
		{name: "end waits", failures: 1},
		{name: "later refinement waits", later: true, failures: 1},
		{name: "later refinement waits and its recording is gone", later: true, gone: true, failures: 1},
		{name: "end waits and the stop comes", stop: true, failures: 1 << 30},
		{name: "later refinement waits and the stop comes", later: true, stop: true, failures: 1 << 30},
		{name: "end sealed at once"},
		{name: "later refinement sealed at once", later: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newStoreMock()
			manager := NewManager(store, &recorderMock{}, nil, nil, NewDetector(time.Hour), 0)
			t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
			refining := make(chan string, 1)
			manager.SetBatchTranscriber(batchTranscriberMock{transcript: "the refined line", calledPath: refining})
			var mu sync.Mutex
			var logAtCall [][]string
			called := make(chan struct{}, 16)
			manager.SetSessionSealedHook(func(string) error {
				log := store.sealWaits()
				mu.Lock()
				defer mu.Unlock()
				logAtCall = append(logAtCall, log)
				select {
				case called <- struct{}{}:
				default:
				}
				if len(logAtCall) <= tc.failures {
					return errors.New("the last ranges could not be fixed")
				}
				return nil
			})
			var sessionID string
			refined := make(chan error, 1)
			if tc.later {
				var refine string
				sessionID, refine = lateSession(t, store)
				if tc.gone {
					refine += ".gone"
				}
				if tc.stop {
					go func() { refined <- manager.RefineSession(context.Background(), sessionID, refine, time.Time{}) }()
				} else if err := manager.RefineSession(context.Background(), sessionID, refine, time.Time{}); err != nil && (!tc.gone || !errors.Is(err, ErrRefinementFailed)) {
					t.Fatalf("RefineSession: %v", err)
				}
			} else {
				sessionID = endedMeeting(t, manager)
			}
			// The marks before the wait: RefineSession's start; or the end's
			// write, which precedes the end's first call of the hook, and its
			// start, which precedes the wait's calls.
			start := "start " + sessionID
			first, marks := []string{start}, []string{start}
			if !tc.later {
				first, marks = []string{"owed " + sessionID}, []string{"owed " + sessionID, start}
			}
			claim := "claim " + sessionID
			want := append(slices.Clone(marks), claim)
			switch {
			case tc.stop:
				for range 2 { // the end's call, and one by the wait
					select {
					case <-called:
					case <-time.After(30 * time.Second):
						t.Fatal("control: the sealed hook was not called again while the refinement waited")
					}
				}
				if err := manager.StopBackground(context.Background()); err != nil {
					t.Fatalf("stop the background work: %v", err)
				}
				if tc.later {
					select {
					case err := <-refined:
						if !errors.Is(err, ErrRefinementWaitEnded) {
							t.Fatalf("RefineSession, stopped during its wait: %v, want an error that wraps ErrRefinementWaitEnded: it refined nothing, and the refinement stays owed", err)
						}
					case <-time.After(30 * time.Second):
						t.Fatal("RefineSession did not return once the stop came during its wait")
					}
				}
				want = marks
			case tc.gone:
				if len(refining) != 0 {
					t.Fatal("control: the refinement ran on a recording the session no longer has")
				}
			default:
				select {
				case <-refining:
				case <-time.After(30 * time.Second):
					t.Fatal("control: the refinement never started once the sealed hook reported the lines sealed")
				}
			}
			if got := store.sealWaits(); !slices.Equal(got, want) {
				t.Fatalf("the store recorded %q, want %q", got, want)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(logAtCall) == 0 || !slices.Equal(logAtCall[0], first) {
				t.Fatalf("the store had recorded %q by each call of the hook, want %q by the first", logAtCall, first)
			}
			if tc.failures == 1 && (len(logAtCall) < 2 || !slices.Equal(logAtCall[1], marks)) {
				t.Fatalf("the store had recorded %q by each call of the hook, want the marks %q alone by the wait's call", logAtCall, marks)
			}
		})
	}
}

// recordedLog is a log handler that keeps the message, level and
// attributes of each record.
type recordedLog struct {
	mu      sync.Mutex
	records []logRecord
}

type logRecord struct {
	message string
	level   slog.Level
	attrs   map[string]string
}

func (*recordedLog) Enabled(context.Context, slog.Level) bool { return true }

//nolint:gocritic // slog.Handler's Handle takes the record by value.
func (h *recordedLog) Handle(_ context.Context, r slog.Record) error {
	record := logRecord{message: r.Message, level: r.Level, attrs: map[string]string{}}
	r.Attrs(func(a slog.Attr) bool {
		record.attrs[a.Key] = a.Value.String()
		return true
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, record)
	return nil
}

func (h *recordedLog) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordedLog) WithGroup(string) slog.Handler      { return h }

// operations are the "operation" fields of the records with message, in the
// order they were logged.
func (h *recordedLog) operations(message string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var operations []string
	for _, record := range h.records {
		if record.message == message {
			operations = append(operations, record.attrs["operation"])
		}
	}
	return operations
}

// TestTheSealedWaitLogsThePathThatWaitsAndWhatEndedIt fails if a
// refinement's wait for the sealed hook logs another operation than the path
// that waits, or another reason than the one that ended it. Each retry, and
// a wait's end with no refinement, names end_session for an end's refinement
// and refine_session for RefineSession, as the path's first warning, its
// mark and its wait's end say: an operator who reads one operation would see
// the wait of a RefineSession begin with none of its retries, and the
// retries of an end that never happened. A wait that ends with no
// refinement says whether the stop came or RefineSession's caller's context
// ended: logged as the stop, a caller's context names a stop that never ran.
// The first warning of each path is the control: it shows the handler reads
// the field. It breaks if awaitSessionSealed names one operation for both
// paths, or one reason for both ends of the wait.
func TestTheSealedWaitLogsThePathThatWaitsAndWhatEndedIt(t *testing.T) {
	const (
		first   = "the session's lines are not sealed for everything that counts them; its refinement waits until they are"
		retry   = "the session's lines are still not sealed; its refinement waits"
		stopped = "batch refinement not started: the stop came while it waited for the session's lines to be sealed"
		gaveUp  = "batch refinement not started: its caller's context ended while it waited for the session's lines to be sealed"
	)
	for _, tc := range []struct {
		name      string
		operation string
		later     bool   // RefineSession, not the end's refinement
		end       string // what the wait's end logs: stopped, gaveUp, or "" when the hook reports the lines sealed
	}{
		{name: "end sealed after a retry", operation: "end_session"},
		{name: "later refinement sealed after a retry", operation: "refine_session", later: true},
		{name: "end waits and the stop comes", operation: "end_session", end: stopped},
		{name: "later refinement waits and the stop comes", operation: "refine_session", later: true, end: stopped},
		{name: "later refinement waits and its caller's context ends", operation: "refine_session", later: true, end: gaveUp},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newStoreMock()
			logs := &recordedLog{}
			manager := NewManager(store, &recorderMock{}, nil, nil, NewDetector(time.Hour), 0, slog.New(logs))
			t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
			refining := make(chan string, 1)
			manager.SetBatchTranscriber(batchTranscriberMock{transcript: "the refined line", calledPath: refining})
			// The path's own call fails, and so does the wait's first, which
			// logs a retry; a wait that something else ends is never sealed.
			failures := 2
			if tc.end != "" {
				failures = 1 << 30
			}
			hook, _ := failingSealedHook(t, failures, refining)
			called := make(chan struct{}, 16)
			manager.SetSessionSealedHook(func(sessionID string) error {
				err := hook(sessionID)
				select {
				case called <- struct{}{}:
				default:
				}
				return err
			})
			caller, giveUp := context.WithCancel(context.Background())
			defer giveUp()
			refined := make(chan error, 1)
			if tc.later {
				sessionID, audioPath := lateSession(t, store)
				go func() { refined <- manager.RefineSession(caller, sessionID, audioPath, time.Time{}) }()
			} else {
				endedMeeting(t, manager)
			}
			if tc.end != "" {
				for range 2 { // the path's own call, and one by the wait
					select {
					case <-called:
					case <-time.After(30 * time.Second):
						t.Fatal("control: the sealed hook was not called again while the refinement waited")
					}
				}
				if tc.end == gaveUp {
					giveUp()
				} else if err := manager.StopBackground(context.Background()); err != nil {
					t.Fatalf("stop the background work: %v", err)
				}
			}
			if tc.later {
				select {
				case err := <-refined:
					if tc.end == "" && err != nil {
						t.Fatalf("RefineSession: %v", err)
					}
					if tc.end != "" && !errors.Is(err, ErrRefinementWaitEnded) {
						t.Fatalf("RefineSession, whose wait ended (%q): %v, want an error that wraps ErrRefinementWaitEnded: it refined nothing, and the refinement stays owed", tc.end, err)
					}
				case <-time.After(30 * time.Second):
					t.Fatal("RefineSession did not return")
				}
			}
			if tc.end == "" {
				select {
				case <-refining:
				case <-time.After(30 * time.Second):
					t.Fatal("control: the refinement never started once the sealed hook reported the lines sealed")
				}
			}

			if got := logs.operations(first); !slices.Equal(got, []string{tc.operation}) {
				t.Fatalf("control: the path's first warning logged the operations %q, want %q", got, tc.operation)
			}
			retries := logs.operations(retry)
			if len(retries) == 0 {
				t.Fatal("control: the wait logged no retry, so no retry's operation was read")
			}
			for _, got := range retries {
				if got != tc.operation {
					t.Errorf("a retry of the wait logged the operation %q, want %q: the operations of its retries are %q", got, tc.operation, retries)
					break
				}
			}
			for _, end := range []string{stopped, gaveUp} {
				var want []string
				if end == tc.end {
					want = []string{tc.operation}
				}
				if got := logs.operations(end); !slices.Equal(got, want) {
					t.Errorf("the wait logged %q with the operations %q, want %q", end, got, want)
				}
			}
		})
	}
}

// TestAnEndOwesTheNextStartARefinementOnlyWhenItHasOne fails if a session's
// end leaves the next start (storage.SQLiteStore.RecoverStaleRefinements) a
// refinement retry it should not, or none when it should. An end with no
// recording, or while batch transcription is off, starts no refinement, so
// no refinement of it waits for the sealed lines or is refused by the stop:
// its refinement must stay as the end left it, with no retry owed, also for
// the ordinary end of a unit with no batch transcriber, whose refinements
// read pending for good. The start would make that refinement failed and owe
// it a retry that cannot run. An end with both, whose refinement the stop
// refused, must be owed that retry: before, one whose lines the hook
// reported sealed at once was not, and its refinement stayed pending for
// good. It breaks if the end marks a refinement owed (storage.OwesRefinement)
// without checking that it has one to start, or does not mark one it has.
func TestAnEndOwesTheNextStartARefinementOnlyWhenItHasOne(t *testing.T) {
	for _, tc := range []struct {
		name       string
		recording  bool   // the recorder saves the session's recording
		batch      bool   // batch transcription is on
		stopped    bool   // the stop has run when the session ends
		sealed     bool   // the sealed hook reports the lines sealed at the end
		refinement string // the refinement's status after the next start's recovery
		owed       bool   // the next start owes the refinement one retry
	}{
		{name: "no recording, lines not sealed", batch: true, refinement: storage.RefinementNoAudio},
		{name: "no batch transcription", recording: true, sealed: true, refinement: storage.RefinementPending},
		{name: "no batch transcription, lines not sealed", recording: true, refinement: storage.RefinementPending},
		{name: "no recording, ended after the stop", batch: true, stopped: true, sealed: true, refinement: storage.RefinementNoAudio},
		{name: "no batch transcription, ended after the stop", recording: true, stopped: true, sealed: true, refinement: storage.RefinementPending},
		{name: "refined", recording: true, batch: true, sealed: true, refinement: storage.RefinementCompleted},
		{name: "refused by the stop, lines sealed", recording: true, batch: true, stopped: true, sealed: true, refinement: storage.RefinementFailed, owed: true},
		{name: "refused by the stop, lines not sealed", recording: true, batch: true, stopped: true, refinement: storage.RefinementFailed, owed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := openStore(t, "ghost-wispr.db")
			var recorder Recorder
			if tc.recording {
				recorder = &recorderMock{recordingPath: filepath.Join(t.TempDir(), "meeting.mp3")}
			}
			manager := NewManager(store, recorder, nil, nil, NewDetector(time.Hour), 0)
			t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
			if tc.batch {
				manager.SetBatchTranscriber(batchTranscriberMock{transcript: "the refined line"})
			}
			manager.SetSessionSealedHook(func(string) error {
				if tc.sealed {
					return nil
				}
				return errors.New("the last ranges could not be fixed")
			})
			id, err := manager.ManualStartSession(context.Background(), "")
			if err != nil {
				t.Fatalf("start session: %v", err)
			}
			if tc.stopped {
				if err := manager.StopBackground(context.Background()); err != nil {
					t.Fatalf("stop the background work: %v", err)
				}
			}
			if err := manager.ForceEndSession(context.Background()); err != nil {
				t.Fatalf("end session: %v", err)
			}
			if tc.refinement == storage.RefinementCompleted {
				deadline := time.Now().Add(30 * time.Second)
				for {
					session, err := store.GetSession(id)
					if err != nil {
						t.Fatalf("GetSession: %v", err)
					}
					if session.RefinementStatus == storage.RefinementCompleted {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("control: the end's refinement is %q, never completed", session.RefinementStatus)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			// The stop: the end's background work ends before the store closes.
			if err := manager.StopBackground(context.Background()); err != nil {
				t.Fatalf("stop the background work: %v", err)
			}
			if tc.batch {
				expectNonePendingUnmarked(t, store, "the end and the stop")
			}

			if err := store.RecoverStaleRefinements(); err != nil { // the next start
				t.Fatalf("RecoverStaleRefinements: %v", err)
			}
			session, err := store.GetSession(id)
			if err != nil {
				t.Fatalf("GetSession: %v", err)
			}
			var resume string
			if err := store.DB().QueryRow(`SELECT refinement_resume FROM sessions WHERE id = ?`, id).Scan(&resume); err != nil {
				t.Fatalf("read refinement_resume: %v", err)
			}
			pending, exhausted, err := store.RefinementResumes()
			if err != nil {
				t.Fatalf("RefinementResumes: %v", err)
			}
			var want []string
			if tc.owed {
				want = []string{id}
			}
			if session.RefinementStatus != tc.refinement || !slices.Equal(pending, want) || len(exhausted) != 0 || (!tc.owed && resume != "") {
				t.Fatalf("after the next start's recovery the refinement is %q with refinement_resume %q, and the start owes pending %v and exhausted %v; want %q, owed %v", session.RefinementStatus, resume, pending, exhausted, tc.refinement, want)
			}
		})
	}
}
