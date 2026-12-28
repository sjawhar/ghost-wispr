package main

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// stuckVoiceRecord is the voice's record whose first ClearHeld does not
// return until release closes: the voice's queue of record writes waits
// behind it, so a meeting's end that waits for that queue
// (voice.Loop.BeforeSessionEnd) waits for its whole bound.
type stuckVoiceRecord struct {
	*storage.SQLiteStore
	once             sync.Once
	entered, release chan struct{}
}

func (s *stuckVoiceRecord) ClearHeld(sessionID string) error {
	stuck := false
	s.once.Do(func() { stuck = true })
	if stuck {
		close(s.entered)
		<-s.release
	}
	return s.SQLiteStore.ClearHeld(sessionID)
}

// endWaitSeen is the voice, with a note of the first end that waits for it.
type endWaitSeen struct {
	*voice.Loop
	once    sync.Once
	waiting chan struct{}
}

func (v *endWaitSeen) BeforeSessionEnd(sessionID string, cut <-chan struct{}) {
	v.once.Do(func() { close(v.waiting) })
	v.Loop.BeforeSessionEnd(sessionID, cut)
}

// TestAResumeDoesNotWaitForTheEndsWaitForTheVoice fails if a resume pressed
// while the paused meeting's end waits for the voice's queued record writes
// (voice.Loop.BeforeSessionEnd) opens the gate only after that wait: the
// gate stays closed until the end is done, and every word spoken meanwhile is
// dropped at it, so it reaches neither Deepgram nor the recording nor the
// next meeting. It runs the real session.Manager, capture gate and voice
// loop, wired as main wires them (wireVoiceToCapture, wireVoiceSessionHooks),
// with the voice's queue stuck and its clock still, so that wait would hold
// the gate for good. At the press, /api/status must read the switch on
// (paused false) and capture resuming; then the gate must open, every word
// written after it opened must pass it, the paused meeting must be ended, and
// speech after the resume must open a new meeting. The test logs how long the
// gate stayed closed after the press and how many words it dropped meanwhile.
func TestAResumeDoesNotWaitForTheEndsWaitForTheVoice(t *testing.T) {
	runParallel(t)
	db, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	recorder := audio.NewRecorder(t.TempDir())
	manager := session.NewManager(db, recorder, nil, nil, session.NewDetector(time.Hour), 0)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testWait)
		defer cancel()
		_ = manager.StopBackground(ctx)
	})
	capture := newSessionCaptureGate(t.Context(), manager, recorder, func() deepgramFinalizer { return nil }, time.Hour, testEndRetry, nopLogf)
	capture.background = manager
	mic := capture.Writer(recorder.Writer(io.Discard))

	record := &stuckVoiceRecord{SQLiteStore: db, entered: make(chan struct{}), release: make(chan struct{})}
	loop := voice.NewLoop(&voice.LoopConfig{Recorder: record, Clock: fakeclock.New(t, time.Now().UTC()), Logf: nopLogf})
	t.Cleanup(loop.Close)
	t.Cleanup(func() { close(record.release) }) // before the loop's close, which waits for its queue
	seen := &endWaitSeen{Loop: loop, waiting: make(chan struct{})}
	var link voiceLink
	link.set(seen)
	wireVoiceToCapture(capture, &link)
	wireVoiceSessionHooks(manager, &link)

	// The voice's queue of record writes waits behind a write that does not
	// return.
	loop.SessionEnded("an-earlier-meeting")
	awaitClosed(t, record.entered, "the voice's stuck record write")

	before, err := manager.ManualStartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	word := make([]byte, 640) // 20 ms of 16 kHz, 16-bit mono audio
	if _, err := mic.Write(word); err != nil {
		t.Fatalf("control: a word before the pause: %v", err)
	}
	capture.Pause()
	awaitClosed(t, seen.waiting, "the paused meeting's end to wait for the voice")

	pressed := time.Now()
	if err := capture.RequestResume(); err != nil {
		t.Fatal(err)
	}
	if capture.IsPaused() {
		t.Error("at the press /api/status reads paused, want the switch on")
	}
	if got := capture.captureState(fakeMicState(true)); got != captureResuming {
		t.Errorf("at the press /api/status reads capture %q, want %q", got, captureResuming)
	}

	// Words spoken from the press on, one every 20 ms, until ten have passed
	// the gate.
	dropped, passed := 0, 0
	var opened time.Duration
	deadline := pressed.Add(testWait)
	for passed < 10 {
		_, err := mic.Write(word)
		switch {
		case err == nil:
			if passed == 0 {
				opened = time.Since(pressed)
			}
			passed++
		case errors.Is(err, errGateClosed) && passed == 0:
			dropped++
		default:
			t.Fatalf("word %d after the press, %d of them past the gate: %v", dropped+passed+1, passed, err)
		}
		if passed == 0 && time.Now().After(deadline) {
			t.Fatalf("the gate stayed closed %v after the press, dropping all %d words spoken since: the resume waits for the end's wait for the voice", time.Since(pressed), dropped)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Logf("the gate opened %v after the press; it dropped %d of the 20 ms words spoken meanwhile", opened, dropped)

	got, err := db.GetSession(before)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != storage.SessionEnded {
		t.Errorf("the paused meeting %s is %q once the gate opened, want %q", before, got.Status, storage.SessionEnded)
	}
	if err := manager.Message(speechFinal(t, "said after the resume")); err != nil {
		t.Fatal(err)
	}
	if after, _ := manager.ActiveSession(); after == "" || after == before {
		t.Errorf("speech after the resume went to meeting %q, want a new one, not the paused %s", after, before)
	}
}
