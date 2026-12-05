package main

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
)

// spanLog records, in order, the capture gate's closings and openings, as
// session.Manager's PauseCapture and ResumeCapture see them, and the test
// span calls the persistent controls make (testSpans).
type spanLog struct {
	mu     sync.Mutex
	events []string
}

func (l *spanLog) add(event string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, event)
}

func (l *spanLog) read() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.events)
}

func (l *spanLog) ArmTestSessions() error { l.add("arm"); return nil }

func (l *spanLog) EndTestSessions() { l.add("end") }

// waitFor waits until the log reads want.
func (l *spanLog) waitFor(t *testing.T, what string, want []string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !slices.Equal(l.read(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: the log reads %v, want %v", what, l.read(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestATestResumeArmsTheSpanAndEveryOtherResumeEndsIt fails if the test
// resume (POST /api/resume?test_session=true) does not arm the test span
// before the gate opens, so that the opening is not a test span; if it arms
// one while the unit records, so that a person's meeting under way would
// become one; or if a resume that is not a test resume, a person's from the
// page, a button or the paused listener's phrase, does not end the span
// before its opening, so that a person's capture after a test would keep
// its words on the unit. It runs the real capture gate and persistent
// controls; the log stands for session.Manager, whose own tests hold what
// an arm, an end and an opening do to its sessions.
func TestATestResumeArmsTheSpanAndEveryOtherResumeEndsIt(t *testing.T) {
	log := &spanLog{}
	capture := newCaptureGate(func() { log.add("close") }, nil, func() { log.add("open") })
	capture.Pause()
	controls := newPersistentControls(&pauseStoreFake{}, capture.Pause, capture, nil)
	controls.useTestSessions(log)

	if err := controls.ResumeTestSession(); err != nil {
		t.Fatalf("test resume of a paused unit: %v", err)
	}
	log.waitFor(t, "the test resume", []string{"close", "arm", "open"})

	if err := controls.ResumeTestSession(); !errors.Is(err, session.ErrCaptureNotPaused) {
		t.Fatalf("test resume of a unit that records = %v, want session.ErrCaptureNotPaused", err)
	}
	if got := log.read(); !slices.Equal(got, []string{"close", "arm", "open"}) {
		t.Fatalf("a refused test resume changed the span or the gate: the log reads %v", got)
	}

	if err := controls.Pause(); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if err := controls.Resume(); err != nil {
		t.Fatalf("a person's resume: %v", err)
	}
	log.waitFor(t, "a person's resume after the test", []string{"close", "arm", "open", "close", "end", "open"})
}

// TestATestResumeIsRefusedWithoutTheSessionManager fails if a build whose
// controls have no test spans (useTestSessions never ran) resumes on a test
// resume: its capture would be an ordinary one, whose words leave the unit.
func TestATestResumeIsRefusedWithoutTheSessionManager(t *testing.T) {
	capture := newCaptureGate(nil, nil, nil)
	capture.Pause()
	controls := newPersistentControls(&pauseStoreFake{}, capture.Pause, capture, nil)
	if err := controls.ResumeTestSession(); !errors.Is(err, errNoTestSessions) {
		t.Fatalf("test resume with no test spans = %v, want errNoTestSessions", err)
	}
	if !capture.IsPaused() {
		t.Fatal("a refused test resume resumed capture")
	}
}
