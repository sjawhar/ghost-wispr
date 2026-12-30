package main

import (
	"context"
	"errors"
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
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// stuckVoiceRecord is the voice's record whose first ClearHeld does not
// return until release closes, and then first clears the held results whose
// rows are clears, as the voice's clear of a message it said does
// (ClearHeldResult): the voice's queue of record writes waits behind it, so a
// meeting's end that waits for that queue (voice.Loop.BeforeSessionEnd)
// waits until release, the loop's clock being still.
type stuckVoiceRecord struct {
	*storage.SQLiteStore
	clears           []int64 // set before release closes
	once             sync.Once
	entered, release chan struct{}
}

func (s *stuckVoiceRecord) ClearHeld(sessionID string) error {
	stuck := false
	s.once.Do(func() { stuck = true })
	if stuck {
		close(s.entered)
		<-s.release
		if err := s.ClearHeldResult(s.clears); err != nil {
			return err
		}
	}
	return s.SQLiteStore.ClearHeld(sessionID)
}

// endWaitSeen is the voice, with a note of the first end that waits for it.
type endWaitSeen struct {
	*voice.Loop
	once    sync.Once
	waiting chan struct{}
}

func (v *endWaitSeen) BeforeSessionEnd(sessionID string) {
	v.once.Do(func() { close(v.waiting) })
	v.Loop.BeforeSessionEnd(sessionID)
}

// lifecycleEvents is the page's hub as the session manager tells it of
// meetings starting and ending, in order.
type lifecycleEvents struct {
	mu     sync.Mutex
	events []string
}

func (e *lifecycleEvents) note(event string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, event)
}

func (e *lifecycleEvents) all() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.events)
}

func (e *lifecycleEvents) BroadcastSessionStarted(id string)                { e.note("started " + id) }
func (e *lifecycleEvents) BroadcastSessionEnded(id string, _ time.Duration) { e.note("ended " + id) }
func (*lifecycleEvents) BroadcastLiveTranscript(string, transcribe.Segment) {}
func (*lifecycleEvents) BroadcastSummaryReady(_, _, _, _, _ string)         {}
func (*lifecycleEvents) BroadcastSummaryFailed(_, _, _, _, _ string)        {}
func (*lifecycleEvents) BroadcastLiveTranscriptInterim(string, int, string, float64) {
}
func (*lifecycleEvents) BroadcastSessionComponentStatus(_, _, _, _ string) {}

// sessionsSeen samples the current meeting, as GET /api/status reads it
// (active_session_id), every millisecond until stop is called, and returns
// each change it saw. stop reads the current meeting once more as it stops,
// so the meeting current then is always the last one seen, and saw waits
// until the sampler has read meeting id: a busy host can run the sampler
// late, and a test that holds a meeting current until it was read cannot
// miss it. It stops at the test's end at the latest.
func sessionsSeen(t *testing.T, manager *session.Manager) (saw func(id string), stop func() []string) {
	var mu sync.Mutex
	var seen []string
	read := func() {
		id, _ := manager.ActiveSession()
		mu.Lock()
		defer mu.Unlock()
		if len(seen) == 0 || seen[len(seen)-1] != id {
			seen = append(seen, id)
		}
	}
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for {
			read()
			select {
			case <-done:
				read()
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	saw = func(id string) {
		t.Helper()
		waitUntil(t, "GET /api/status to read meeting "+id, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return slices.Contains(seen, id)
		})
	}
	stop = sync.OnceValue(func() []string {
		close(done)
		<-finished
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seen)
	})
	t.Cleanup(func() { stop() })
	return saw, stop
}

// TestAResumeDuringThePausedMeetingsEndLosesNoWord fails if a resume pressed
// while the paused meeting's end waits for the voice's queued record writes
// (voice.Loop.BeforeSessionEnd) keeps the gate closed for that wait, which
// drops every word spoken meanwhile; or if a word spoken after the press
// lands in the paused meeting, or misses the next one, or reaches it out of
// order; or if the paused meeting's end and the next meeting's start come out
// of order in the store, on the page's hub or as GET /api/status reads the
// current meeting; or if the end stops waiting for the voice, which gives
// "nobody heard it" to a message the voice said whose clear waits on the
// voice's queue (round 10 item 4).
//
// It runs the real session.Manager, capture gate and voice loop, wired as
// main wires them (wireVoiceToCapture, wireVoiceSessionHooks), with the
// voice's queue stuck behind a write that clears an agent's held reply in the
// paused meeting, and the loop's clock still, so the end's wait lasts until
// the test frees the queue. Each word is 20 ms of audio, written once spoken,
// with its transcript given to the manager as Deepgram's final when it
// passes the gate. The test logs how long after the press the gate opened,
// how many words it dropped meanwhile, and how long GET /api/status read
// capture resuming.
//
// "while the end waits for the voice": the resume is pressed once the end
// waits; no word may be dropped. "at the pause": the resume is pressed as
// the pause closes the gate, so the gate also waits for capture's own steps
// (closing the recording and encoding it; no Deepgram here), whose drop the
// test logs. The control is a reply the voice never said, whose clear is not
// in the queue: the end gives it its notice.
func TestAResumeDuringThePausedMeetingsEndLosesNoWord(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name            string
		waitFirst, said bool
	}{
		{name: "resume pressed while the end waits for the voice", waitFirst: true, said: true},
		{name: "resume pressed at the pause", said: true},
		{name: "control: the voice never said the reply", waitFirst: true},
	} {
		waitFirst := tc.waitFirst
		t.Run(tc.name, func(t *testing.T) {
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

			// The voice's queue of record writes waits behind a write that does
			// not return until free.
			loop.SessionEnded("an-earlier-meeting")
			awaitClosed(t, record.entered, "the voice's stuck record write")

			sawMeeting, sampled := sessionsSeen(t, manager)
			paused, err := manager.ManualStartSession(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			// The paused meeting stays current until the pause below ends it.
			sawMeeting(paused)
			// An agent's reply, held in the paused meeting, which the voice
			// said: its clear is the stuck write's.
			reply, _, err := db.AddVoiceItem(storage.VoiceItem{SessionID: paused, Kind: "reply", Held: true, Target: "agent-1", EventID: "reply-1", Text: "The bridge is ready.", At: time.Now().UTC()})
			if err != nil {
				t.Fatal(err)
			}
			if tc.said {
				record.clears = []int64{reply}
			}
			word := make([]byte, 640) // 20 ms of 16 kHz, 16-bit mono audio
			if _, err := mic.Write(word); err != nil {
				t.Fatalf("control: a word before the pause: %v", err)
			}
			if err := manager.Message(speechFinal(t, "before-the-pause")); err != nil {
				t.Fatal(err)
			}

			capture.Pause()
			if waitFirst {
				awaitClosed(t, seen.waiting, "the paused meeting's end to wait for the voice")
			}
			pressed := time.Now()
			if err := capture.RequestResume(); err != nil {
				t.Fatal(err)
			}
			if capture.IsPaused() {
				t.Error("at the press GET /api/status reads paused, want the switch on")
			}

			// Words spoken from the press on, each written once spoken, 20 ms
			// after it began, until ten have passed the gate.
			dropped := 0
			var said []string
			var opened, resuming time.Duration
			deadline := pressed.Add(testWait)
			for len(said) < 10 {
				time.Sleep(20 * time.Millisecond)
				if resuming == 0 && capture.captureState(fakeMicState(true)) == captureCapturing {
					resuming = time.Since(pressed)
				}
				_, err := mic.Write(word)
				switch {
				case err == nil:
					if len(said) == 0 {
						opened = time.Since(pressed)
					}
					text := fmt.Sprintf("after-the-press-%d", len(said)+1)
					if err := manager.Message(speechFinal(t, text)); err != nil {
						t.Fatal(err)
					}
					said = append(said, text)
				case errors.Is(err, errGateClosed) && len(said) == 0:
					dropped++
				default:
					t.Fatalf("word %d after the press, %d of them past the gate: %v", dropped+len(said)+1, len(said), err)
				}
				if len(said) == 0 && time.Now().After(deadline) {
					t.Fatalf("the gate stayed closed %v after the press, dropping all %d words spoken since: the resume waits for the end's wait for the voice", time.Since(pressed), dropped)
				}
			}
			t.Logf("the gate opened %v after the press; it dropped %d of the 20 ms words spoken meanwhile; GET /api/status read capture %q until %v after the press", opened, dropped, captureResuming, resuming)
			if waitFirst && dropped != 0 {
				t.Errorf("the gate dropped %d words spoken after the press, want none", dropped)
			}

			// The end still waits for the voice's stuck write: the paused
			// meeting is recording in the store, its reply still held, and
			// no word after the press is in it.
			got, err := db.GetSession(paused)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != storage.SessionActive {
				t.Fatalf("control: the paused meeting %s is %q while the voice's queue is stuck, want %q: its end must wait for that queue", paused, got.Status, storage.SessionActive)
			}
			if text := segmentsText(t, db, paused); text != "before-the-pause" {
				t.Fatalf("the paused meeting %s holds %q, want only the words before the pause", paused, text)
			}

			free()
			var next string
			waitUntil(t, "the next meeting to open with the words after the press", func() bool {
				next, _ = manager.ActiveSession()
				return next != "" && next != paused
			})
			want := strings.Join(said, " ")
			waitUntil(t, "the words after the press in the next meeting", func() bool {
				return segmentsText(t, db, next) == want
			})
			if text := segmentsText(t, db, paused); text != "before-the-pause" {
				t.Errorf("the paused meeting %s holds %q once ended, want only the words before the pause", paused, text)
			}
			owed, err := db.PendingUnheardNotices()
			if err != nil {
				t.Fatal(err)
			}
			if tc.said && len(owed) != 0 {
				t.Errorf("the store owes %v for the reply the voice said, want no notice", owed)
			}
			if !tc.said && len(owed) != 1 {
				t.Errorf("control: the store owes %v, want the notice of the reply the voice never said", owed)
			}

			ended, err := db.GetSession(paused)
			if err != nil {
				t.Fatal(err)
			}
			started, err := db.GetSession(next)
			if err != nil {
				t.Fatal(err)
			}
			if ended.Status != storage.SessionEnded || ended.EndedAt == nil {
				t.Fatalf("the paused meeting %s is %q with end %v, want ended", paused, ended.Status, ended.EndedAt)
			}
			if started.StartedAt.Before(*ended.EndedAt) {
				t.Errorf("the next meeting %s starts at %v, before the paused %s ended at %v", next, started.StartedAt, paused, *ended.EndedAt)
			}
			// A gap with no current meeting can be shorter than the sampling.
			reads := sampled()
			if got, want := slices.DeleteFunc(slices.Clone(reads), func(id string) bool { return id == "" }), []string{paused, next}; !slices.Equal(got, want) {
				t.Errorf("GET /api/status read the current meeting as %q in turn, want %s, then %s", reads, paused, next)
			}
			if got, want := events.all(), []string{"started " + paused, "ended " + paused, "started " + next}; !slices.Equal(got, want) {
				t.Errorf("the page's hub was told %q, want %q", got, want)
			}
		})
	}
}

// segmentsText is the text of session sessionID's stored segments, in order.
func segmentsText(t *testing.T, db *storage.SQLiteStore, sessionID string) string {
	t.Helper()
	segments, err := db.GetSegments(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	var parts []string
	for _, segment := range segments {
		parts = append(parts, segment.Text)
	}
	return strings.Join(parts, " ")
}
