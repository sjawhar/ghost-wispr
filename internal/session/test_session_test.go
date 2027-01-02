package session

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// testSessionRig is a manager with every way a session's words leave the
// unit wired to a fake that reports each use: Envoy (publisher), the
// summarizer, the Drive syncer, and the batch transcriber, which reads the
// recording the recorder saves. recorder says how each recording started.
type testSessionRig struct {
	store       *storeMock
	recorder    *recorderMock
	manager     *Manager
	publisher   publisherMock
	summarizer  summarizerMock
	syncer      syncerMock
	transcriber batchTranscriberMock
}

func newTestSessionRig(t *testing.T) *testSessionRig {
	t.Helper()
	rig := &testSessionRig{
		store:       newStoreMock(),
		publisher:   publisherMock{called: make(chan string, 4), started: make(chan string, 4), ended: make(chan string, 4)},
		summarizer:  summarizerMock{called: make(chan string, 4)},
		syncer:      syncerMock{called: make(chan string, 4)},
		transcriber: batchTranscriberMock{transcript: "the refined words", model: "nova-3", calledPath: make(chan string, 4)},
	}
	rig.recorder = &recorderMock{recordingPath: filepath.Join(t.TempDir(), "recording.mp3")}
	rig.manager = NewManager(rig.store, rig.recorder, rig.summarizer, nil, NewDetector(time.Hour), 0)
	rig.manager.SetEventPublisher(rig.publisher)
	rig.manager.SetSyncer(rig.syncer)
	rig.manager.SetBatchTranscriber(rig.transcriber)
	rig.manager.SetRefinementWaitTimeout(200 * time.Millisecond)
	return rig
}

// testResume is the persistent controls' test resume as the manager sees it:
// the gate closes (PauseCapture), the resume arms the span, and the gate's
// opening takes the arm (ResumeCapture).
func testResume(t *testing.T, m *Manager) { testResumeWithDelay(t, m, 0) }

// testResumeWithDelay is testResume for a span armed with callDelay.
func testResumeWithDelay(t *testing.T, m *Manager, callDelay time.Duration) {
	t.Helper()
	m.PauseCapture()
	if err := m.ArmTestSessions(callDelay); err != nil {
		t.Fatalf("arm test sessions while paused: %v", err)
	}
	m.ResumeCapture()
}

// ordinaryResume is every other resume as the manager sees it: the gate
// closes, the resume ends any test span first, and the gate opens.
func ordinaryResume(m *Manager) {
	m.PauseCapture()
	m.EndTestSessions()
	m.ResumeCapture()
}

// record starts a session in the capture under way, gives it words and ends
// it, and returns its id and whether the store holds it as a test session.
func (rig *testSessionRig) record(t *testing.T) (string, bool) {
	t.Helper()
	if err := rig.manager.ensureSessionStarted(time.Now().UTC()); err != nil {
		t.Fatalf("start a session: %v", err)
	}
	id := rig.manager.currentSession()
	if err := rig.store.AppendSegment(id, transcribe.Segment{Text: "the loudspeaker said these words"}); err != nil {
		t.Fatalf("append a segment: %v", err)
	}
	if err := rig.manager.endCurrentSession(context.Background()); err != nil {
		t.Fatalf("end the session: %v", err)
	}
	test, err := rig.store.TestSession(id)
	if err != nil {
		t.Fatalf("read whether %s is a test session: %v", id, err)
	}
	return id, test
}

// TestATestSessionNeverLeavesTheUnit fails if a session started in a test
// span is not stored as a test session, or if its start or end reaches Envoy,
// or its end starts a refinement (the recording would go to the batch
// transcriber), a summary (the words would go to the summarizer, then Drive
// and Envoy) or a Drive sync, or if a refinement or a summary asked for it
// later runs. It breaks if ResumeCapture does not take the arm, if
// claimSessionLocked does not start a test session through CreateTestSession,
// or if endSession, RefineSession or generateSummary do not stop for one.
func TestATestSessionNeverLeavesTheUnit(t *testing.T) {
	rig := newTestSessionRig(t)
	testResume(t, rig.manager)
	id, test := rig.record(t)
	if !test {
		t.Fatalf("session %s of a test span is an ordinary session", id)
	}

	// Later requests of the same session: the page's retry of a refinement,
	// and a summary made again.
	if err := rig.manager.RefineSession(context.Background(), id, "data/audio/"+id+".mp3", time.Now()); !errors.Is(err, storage.ErrTestSession) {
		t.Errorf("RefineSession of the test session = %v, want storage.ErrTestSession", err)
	}
	if err := rig.manager.SummarizeSession(context.Background(), id, time.Now()); err != nil {
		t.Errorf("SummarizeSession of the test session: %v", err)
	}

	// Every piece of background work the end or the requests started has
	// ended once StopBackground returns: the publisher's sends and the
	// summary are such work, and the transcriber is called inside it.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rig.manager.StopBackground(ctx); err != nil {
		t.Fatalf("stop the background work: %v", err)
	}
	for name, used := range map[string]chan string{
		"Envoy session_started": rig.publisher.started,
		"Envoy session_ended":   rig.publisher.ended,
		"Envoy summary_ready":   rig.publisher.called,
		"the summarizer":        rig.summarizer.called,
		"the Drive syncer":      rig.syncer.called,
		"the batch transcriber": rig.transcriber.calledPath,
	} {
		select {
		case got := <-used:
			t.Errorf("%s was used for test session %s (%s)", name, id, got)
		default:
		}
	}
}

// TestAnOrdinarySessionStillLeavesTheUnit is the control of
// TestATestSessionNeverLeavesTheUnit, with the same rig: a session of a
// capture no test resume opened, and one of a capture an ordinary resume
// opened after a test span, each reach Envoy, the batch transcriber, the
// summarizer and Drive. It fails if test sessions are made by turning all of
// that off, or if a test span outlasts the ordinary resume that ends it.
func TestAnOrdinarySessionStillLeavesTheUnit(t *testing.T) {
	for _, after := range []bool{false, true} {
		rig := newTestSessionRig(t)
		if after {
			testResume(t, rig.manager)
			if _, test := rig.record(t); !test {
				t.Fatal("the session of the test span is an ordinary session")
			}
			for _, drain := range []chan string{rig.publisher.started, rig.publisher.ended} {
				select {
				case got := <-drain:
					t.Fatalf("the test session %s reached Envoy", got)
				default:
				}
			}
			ordinaryResume(rig.manager)
		}
		id, test := rig.record(t)
		if test {
			t.Fatalf("after a test span %t: session %s is a test session, want an ordinary one", after, id)
		}
		for name, used := range map[string]chan string{
			"Envoy session_started": rig.publisher.started,
			"Envoy session_ended":   rig.publisher.ended,
			"the batch transcriber": rig.transcriber.calledPath,
			"the summarizer":        rig.summarizer.called,
			"the Drive syncer":      rig.syncer.called,
			"Envoy summary_ready":   rig.publisher.called,
		} {
			select {
			case got := <-used:
				if got != id && name != "the batch transcriber" {
					t.Errorf("after a test span %t: %s was used for %s, want %s", after, name, got, id)
				}
			case <-time.After(5 * time.Second):
				t.Errorf("after a test span %t: %s was never used for ordinary session %s", after, name, id)
			}
		}
	}
}

// TestATestSessionsRecordingStartsAsATestRecording fails if the manager
// starts the recording of a session of a test span with the recorder's
// StartSession, which saves it as MP3, rather than StartTestSession, which
// keeps it as WAV for the measurements that read it; or, its control, if it
// starts an ordinary session's recording as a test recording. It breaks if
// startSession picks the recorder's start by anything but the session's
// test flag, as it picks CreateTestSession.
func TestATestSessionsRecordingStartsAsATestRecording(t *testing.T) {
	rig := newTestSessionRig(t)
	testResume(t, rig.manager)
	test, isTest := rig.record(t)
	if !isTest {
		t.Fatalf("control: session %s of the test span is an ordinary session", test)
	}
	ordinaryResume(rig.manager)
	ordinary, isTest := rig.record(t)
	if isTest {
		t.Fatalf("control: session %s after the ordinary resume is a test session", ordinary)
	}

	rig.recorder.mu.Lock()
	started, testStarted := slices.Clone(rig.recorder.started), slices.Clone(rig.recorder.testStarted)
	rig.recorder.mu.Unlock()
	if !slices.Equal(started, []string{test, ordinary}) {
		t.Fatalf("recordings started %v, want %s then %s", started, test, ordinary)
	}
	if !slices.Equal(testStarted, []string{test}) {
		t.Errorf("test recordings started %v, want the test session %s alone", testStarted, test)
	}
}

// TestATestSpanStartsOnlyWhilePausedAndEndsOnlyAtAnOrdinaryResume fails if
// capture can be armed while it records, so that a meeting under way would
// lose its summary and upload; if a hold's closing and reopening (the gate
// closes and opens again with no resume) ends the span, so that the room's
// words after it go to an ordinary session that leaves the unit; or if a
// span, or an arm no opening took, reaches the capture an ordinary resume
// opens, so that a person's meeting would be a test session.
func TestATestSpanStartsOnlyWhilePausedAndEndsOnlyAtAnOrdinaryResume(t *testing.T) {
	rig := newTestSessionRig(t)
	if err := rig.manager.ArmTestSessions(0); !errors.Is(err, ErrCaptureNotPaused) {
		t.Fatalf("ArmTestSessions while capture records = %v, want ErrCaptureNotPaused", err)
	}
	if id, test := rig.record(t); test {
		t.Fatalf("session %s after a refused arm is a test session", id)
	}

	testResume(t, rig.manager)
	if id, test := rig.record(t); !test {
		t.Fatalf("session %s of the test span is an ordinary session", id)
	}
	// A hold for the light or the call's link: the gate closes and opens
	// again with the switch on, and no resume.
	rig.manager.PauseCapture()
	rig.manager.ResumeCapture()
	if id, test := rig.record(t); !test {
		t.Fatalf("session %s after a hold's release is an ordinary session: the hold ended the test span", id)
	}

	ordinaryResume(rig.manager)
	if id, test := rig.record(t); test {
		t.Fatalf("session %s after an ordinary resume is a test session", id)
	}

	// A test resume whose opening never came (the light refused it), then a
	// person's resume.
	rig.manager.PauseCapture()
	if err := rig.manager.ArmTestSessions(0); err != nil {
		t.Fatalf("ArmTestSessions: %v", err)
	}
	rig.manager.EndTestSessions()
	rig.manager.ResumeCapture()
	if id, test := rig.record(t); test {
		t.Fatalf("session %s of a person's resume after an untaken arm is a test session", id)
	}
}

// TestATestSpansCallDelayReachesOnlyItsOwnTestSessions fails if a call delay
// that a test span was armed with (ArmTestSessions) is given for any session
// but a current test session of that span: an ordinary session after it, a
// session another id names, a session that ended, a session of a test span
// armed with none, or the session of a person's resume after an arm no
// opening took. A delay there would hold every answer of a meeting's voice.
// Its control is the span's own sessions, which must get the delay, a hold's
// release included. It breaks if TestCallDelay reads the span and not the
// session, if ResumeCapture does not carry the arm's delay into the span, or
// if EndTestSessions or an ordinary session's start leaves it set.
func TestATestSpansCallDelayReachesOnlyItsOwnTestSessions(t *testing.T) {
	const delay = 90 * time.Second
	rig := newTestSessionRig(t)
	m := rig.manager
	// start starts a session in the capture under way and returns its id,
	// and end ends it.
	start := func() string {
		t.Helper()
		if err := m.ensureSessionStarted(time.Now().UTC()); err != nil {
			t.Fatalf("start a session: %v", err)
		}
		return m.currentSession()
	}
	end := func() {
		t.Helper()
		if err := m.endCurrentSession(context.Background()); err != nil {
			t.Fatalf("end the session: %v", err)
		}
	}
	want := func(what, id string, d time.Duration) {
		t.Helper()
		if got := m.TestCallDelay(id); got != d {
			t.Errorf("%s: TestCallDelay(%q) = %v, want %v", what, id, got, d)
		}
	}

	meeting := start()
	want("a meeting before any test span", meeting, 0)
	end()

	testResumeWithDelay(t, m, delay)
	test := start()
	want("a session of the test span", test, delay)
	want("another session's id", meeting, 0)
	want("no session", "", 0)
	end()
	want("the test session once it ended", test, 0)
	// A hold for the light or the call's link: the same span, the same delay.
	m.PauseCapture()
	m.ResumeCapture()
	held := start()
	want("a session of the span after a hold's release", held, delay)
	end()

	ordinaryResume(m)
	after := start()
	want("a meeting after the test span", after, 0)
	end()

	testResume(t, m)
	plain := start()
	want("a session of a test span armed with no delay", plain, 0)
	end()

	// A test resume whose opening never came (the light refused it), then a
	// person's resume.
	m.PauseCapture()
	if err := m.ArmTestSessions(delay); err != nil {
		t.Fatalf("ArmTestSessions: %v", err)
	}
	m.EndTestSessions()
	m.ResumeCapture()
	person := start()
	want("a person's session after an untaken arm", person, 0)
	end()
}
