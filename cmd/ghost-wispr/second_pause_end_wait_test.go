package main

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// TestASecondPauseDuringThePausedMeetingsEndLosesTheWordsSinceTheResume pins
// a known limit, so that a change to it shows: when the voice's record write
// is stuck, and capture pauses, resumes and pauses again while the paused
// meeting's end waits for the voice, the words spoken between the resume and
// the second pause reach no meeting. They wait in the session manager's
// buffer while the paused meeting is sealed; when its end is done, capture is
// paused again, so no meeting opens for them and the flush drops them.
// With a healthy queue the end is done in milliseconds and the words reach
// the next meeting. The control is the same resume with no second pause: the
// words open the next meeting. The reviewer of PR #347 found this
// (TestZZProbeASecondPauseDuringTheEndsWaitKeepsTheWordsAfterTheResume).
//
// It runs the harness of TestAResumeDuringThePausedMeetingsEndLosesNoWord:
// the real session.Manager, capture gate and voice loop, wired as main wires
// them, with the voice's queue stuck until the test frees it.
func TestASecondPauseDuringThePausedMeetingsEndLosesTheWordsSinceTheResume(t *testing.T) {
	runParallel(t)
	for _, secondPause := range []bool{false, true} {
		name := "control: no second pause"
		if secondPause {
			name = "a second pause while the end waits for the voice"
		}
		t.Run(name, func(t *testing.T) {
			db, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			recorder := audio.NewRecorder(t.TempDir())
			events := &lifecycleEvents{}
			manager := session.NewManager(db, recorder, nil, events, session.NewDetector(time.Hour), 0)
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), testWait)
				defer cancel()
				_ = manager.StopBackground(ctx)
			})
			capture := newSessionCaptureGate(t.Context(), manager, recorder, func() deepgramFinalizer { return nil }, time.Hour, testEndRetry, nopLogf)
			capture.background = manager
			mic := capture.Writer(recorder.Writer(io.Discard))

			record := &stuckVoiceRecord{SQLiteStore: db, entered: make(chan struct{}), release: make(chan struct{})}
			free := sync.OnceFunc(func() { close(record.release) })
			loop := voice.NewLoop(&voice.LoopConfig{Recorder: record, Clock: fakeclock.New(t, time.Now().UTC()), Logf: nopLogf})
			t.Cleanup(loop.Close)
			t.Cleanup(free) // before the loop's close, which waits for its queue
			seen := &endWaitSeen{Loop: loop, waiting: make(chan struct{})}
			var link voiceLink
			link.set(seen)
			wireVoiceToCapture(capture, &link)
			wireVoiceSessionHooks(manager, &link)

			loop.SessionEnded("an-earlier-meeting")
			awaitClosed(t, record.entered, "the voice's stuck record write")

			paused, err := manager.ManualStartSession(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			word := make([]byte, 640) // 20 ms of 16 kHz, 16-bit mono audio
			if _, err := mic.Write(word); err != nil {
				t.Fatalf("control: a word before the pause: %v", err)
			}
			if err := manager.Message(speechFinal(t, "before-the-pause")); err != nil {
				t.Fatal(err)
			}

			capture.Pause()
			awaitClosed(t, seen.waiting, "the paused meeting's end to wait for the voice")
			if err := capture.RequestResume(); err != nil {
				t.Fatal(err)
			}
			var said []string
			deadline := time.Now().Add(testWait)
			for len(said) < 3 {
				time.Sleep(20 * time.Millisecond)
				if _, err := mic.Write(word); err != nil {
					if time.Now().After(deadline) {
						t.Fatalf("control: the gate stayed closed after the resume: %v", err)
					}
					continue
				}
				text := fmt.Sprintf("after-the-press-%d", len(said)+1)
				if err := manager.Message(speechFinal(t, text)); err != nil {
					t.Fatal(err)
				}
				said = append(said, text)
			}
			if secondPause {
				capture.Pause()
			}

			free()
			waitUntil(t, "the paused meeting's end", func() bool {
				got, err := db.GetSession(paused)
				return err == nil && got.Status == storage.SessionEnded
			})
			ctx, cancel := context.WithTimeout(context.Background(), testWait)
			defer cancel()
			if err := manager.WaitForLifecyclePublishes(ctx); err != nil {
				t.Fatal(err)
			}
			if text := segmentsText(t, db, paused); text != "before-the-pause" {
				t.Fatalf("the paused meeting %s holds %q, want only the words before the pause", paused, text)
			}
			next, _ := manager.ActiveSession()
			if !secondPause {
				if next == "" || next == paused {
					t.Fatalf("control: after the end of %s the current meeting is %q, want a new one with the words after the press", paused, next)
				}
				want := strings.Join(said, " ")
				waitUntil(t, "control: the words after the press in the next meeting", func() bool {
					return segmentsText(t, db, next) == want
				})
				return
			}
			if next != "" {
				t.Fatalf("after the second pause the current meeting is %q, want none: the known limit changed, so update PR #347's Known limits (the words after the resume: %q)", next, segmentsText(t, db, next))
			}
			if got, want := events.all(), []string{"started " + paused, "ended " + paused}; !slices.Equal(got, want) {
				t.Fatalf("the page's hub was told %q, want %q: no meeting opens for the words after the resume today; if one now does, update PR #347's Known limits", got, want)
			}
		})
	}
}
