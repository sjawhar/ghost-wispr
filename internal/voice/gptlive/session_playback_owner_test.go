package gptlive

import (
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
)

// count is how many of events are of kind and, when speech is nonzero, name
// that speech.
func count(events []voice.TalkEvent, kind voice.TalkEventKind, speech uint64) int {
	n := 0
	for i := range events {
		if e := &events[i]; e.Kind == kind && (speech == 0 || e.Speech == speech) {
			n++
		}
	}
	return n
}

// An Output's natural end at a gap in delivery ends nothing (D1): audio that
// comes after it with no 2 s with no loud frame between renews the same
// Playback and joins the same speech, and the speech, and every delegation
// its audio answered, end only at D1's close. The control: 2 s with no loud
// frame between the answers end the first speech at its own close, and the
// second answer is a speech of its own. Output callbacks are delivered by the
// test, so that the natural end comes exactly where it puts it.
func TestNaturalEndDoesNotRetireRenewedPlayback(t *testing.T) {
	for _, quietBetween := range []bool{true, false} {
		name := "control: 2 s with no loud frame between the answers"
		if !quietBetween {
			name = "a gap in delivery between the answers"
		}
		t.Run(name, func(t *testing.T) {
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
				return &startupStream{frames: make(chan struct{}, 32)}, SampleRate, nil
			}})
			t.Cleanup(func() { _ = out.Close() })
			s, conn := openLifecycleSession(t, out, nil)
			s.removeSpeech()
			physical := make(chan audio.SpeechEvent, 16)
			remove := out.OnSpeech(func(event audio.SpeechEvent) { physical <- event })
			t.Cleanup(remove)
			nextPhysical := func(started bool) audio.SpeechEvent {
				t.Helper()
				select {
				case event := <-physical:
					if event.Started != started || event.Cancelled {
						t.Fatalf("Output callback = %+v, want Started=%t, not cancelled", event, started)
					}
					return event
				case <-time.After(5 * time.Second):
					t.Fatalf("Output did not report Started=%t", started)
					return audio.SpeechEvent{}
				}
			}
			conn.DelegationCreated("first", "first-response")
			conn.ResponseCreated("first", "first-response")
			conn.ResponseCompleted("first")
			conn.OutputTranscript("First answer.")
			conn.OutputAudio([]int16{1000, 1000})
			firstStart := nextPhysical(true)
			s.onSpeech(firstStart)
			firstEnd := nextPhysical(false)
			if firstEnd.Speech != firstStart.Speech {
				t.Fatal("Output ended a different physical speech")
			}
			s.onSpeech(firstEnd)
			events := untilHeard(t, s, conn, "natural end barrier")
			if n := count(events, voice.SpeechEnded, 0); n != 0 || s.Pending() != 1 {
				t.Fatalf("the Output's natural end: %d SpeechEnded, Pending %d; want none and 1", n, s.Pending())
			}
			if quietBetween {
				sendQuiet(conn, speechQuiet*time.Second/SampleRate)
				events = append(events, untilHeard(t, s, conn, "first close barrier")...)
				if n := count(events, voice.SpeechEnded, firstStart.Owner.(uint64)); n != 1 || s.Pending() != 0 {
					t.Fatalf("control: 2 s with no loud frame gave %d SpeechEnded, Pending %d; want 1 and 0", n, s.Pending())
				}
				// The speech's quiet, inside it, plays out (D2): the second
				// answer comes once it has, as on the wire.
				s.onSpeech(nextPhysical(true))
				s.onSpeech(nextPhysical(false))
			}

			conn.DelegationCreated("second", "second-response")
			conn.ResponseCreated("second", "second-response")
			conn.ResponseCompleted("second")
			conn.OutputTranscript("Second answer.")
			conn.OutputAudio([]int16{2000, 2000})
			secondStart := nextPhysical(true)
			if secondStart.Speech == firstStart.Speech {
				t.Fatal("control: Output did not start a second physical speech")
			}
			s.onSpeech(secondStart)
			s.onSpeech(nextPhysical(false))
			events = append(events, untilHeard(t, s, conn, "second audio barrier")...)
			wantPending := 1
			if !quietBetween {
				// Both responses' answers are the one renewed speech, which has
				// not ended.
				wantPending = 2
			}
			if got := s.Pending(); got != wantPending {
				t.Errorf("Pending after the second answer's audio = %d, want %d until its speech ends", got, wantPending)
			}
			sendQuiet(conn, speechQuiet*time.Second/SampleRate)
			events = append(events, untilHeard(t, s, conn, "close barrier")...)
			var starts, ends, said []voice.TalkEvent
			for i := range events {
				switch events[i].Kind {
				case voice.SpeechStarted:
					starts = append(starts, events[i])
				case voice.SpeechEnded:
					ends = append(ends, events[i])
				case voice.Said:
					said = append(said, events[i])
				}
			}
			first, second := firstStart.Owner.(uint64), secondStart.Owner.(uint64)
			if quietBetween {
				if len(starts) != 2 || len(ends) != 2 || starts[0].Speech != first || starts[1].Speech != second || ends[0].Speech != first || ends[1].Speech != second {
					t.Fatalf("control: starts=%+v ends=%+v, owners %d and %d; want two speeches each started and ended once", starts, ends, first, second)
				}
				if len(said) != 2 || said[0].Speech != starts[0].Speech || said[1].Speech != starts[1].Speech {
					t.Fatalf("control: transcripts %+v, want each on its own speech", said)
				}
			} else {
				if second != first || len(starts) != 1 || len(ends) != 1 || starts[0].Speech != first || ends[0].Speech != first {
					t.Fatalf("after a gap in delivery: second Output speech owned by %d, starts=%+v ends=%+v; want the renewed speech %d started and ended once", second, starts, ends, first)
				}
				if len(said) != 2 || said[0].Speech != first || said[1].Speech != first {
					t.Fatalf("after a gap in delivery: transcripts %+v, want both on speech %d", said, first)
				}
			}
			if said[0].Text != "First answer." || said[1].Text != "Second answer." {
				t.Fatalf("transcripts %+v", said)
			}
			if got := s.Pending(); got != 0 {
				t.Fatalf("Pending after the last speech ended = %d, want 0", got)
			}
			// The barriers are the room's words: the voice's turns are its own.
			var answers []string
			for _, turn := range s.Saved() {
				if turn.Role == "assistant" {
					answers = append(answers, turn.Text)
				}
			}
			if !slices.Equal(answers, []string{"First answer.", "Second answer."}) {
				t.Fatalf("saved answers = %q, want two separate assistant turns", answers)
			}
		})
	}
}

// A stale natural end retires nothing (D1). A Cancel or device failure of the
// queued continuation, before its Output speech, retires the writer once the
// player meets it: the speech ends once, every response settles, a failure is
// reported once, and the next answer plays on a fresh Playback. The control:
// the live continuation plays on in the same speech, which D1 ends.
func TestNaturalEndDoesNotRetireQueuedContinuation(t *testing.T) {
	for _, how := range []string{"control: live continuation", "cancel", "stream failure"} {
		t.Run(how, func(t *testing.T) {
			deviceErr := errors.New("test speaker disconnected before continuation")
			stream := &ownerGatedStream{
				startupStream: startupStream{frames: make(chan struct{}, 32)},
				entered:       make(chan struct{}),
				release:       make(chan struct{}),
			}
			if how == "stream failure" {
				stream.err = deviceErr
			}
			unblock := sync.OnceFunc(func() { close(stream.release) })
			t.Cleanup(unblock)
			closed := make(chan struct{})
			markClosed := sync.OnceFunc(func() { close(closed) })
			out := audio.NewOutput(audio.OutputConfig{
				// The stream stays open on silence while the test holds its
				// next write (gatedIdleClose).
				IdleClose: gatedIdleClose,
				Open: func(string) (audio.PlaybackStream, int, error) {
					return stream, SampleRate, nil
				},
				Closing: func(closeStream func() error) {
					_ = closeStream()
					markClosed()
				},
			})
			t.Cleanup(func() { unblock(); _ = out.Close() })
			s, conn := openGatedReviewSession(t, out)
			s.removeSpeech()
			physical := make(chan audio.SpeechEvent, 16)
			remove := out.OnSpeech(func(event audio.SpeechEvent) { physical <- event })
			t.Cleanup(remove)
			next := func(started bool) audio.SpeechEvent {
				t.Helper()
				select {
				case event := <-physical:
					if event.Started != started || event.Cancelled {
						t.Fatalf("Output callback = %+v, want Started=%t, not cancelled", event, started)
					}
					return event
				case <-time.After(5 * time.Second):
					t.Fatal("Output did not deliver its callback")
					return audio.SpeechEvent{}
				}
			}
			conn.DelegationCreated("first", "first-response")
			conn.ResponseCreated("first", "first-response")
			conn.ResponseCompleted("first")
			conn.OutputAudio([]int16{1000, 1000})
			conn.InputTranscript("first audio barrier")
			lifecycleEvent(t, s, voice.Heard)
			s.mu.Lock()
			active := s.current
			s.mu.Unlock()
			if active == nil {
				t.Fatal("control: first audio has no writer")
			}
			// Keep the normal player behind its startup gate so no concurrent
			// WriteAll/Drain can retire the writer before the stale callback.
			frame, ok := active.next(s.ctx)
			if !ok {
				t.Fatal("control: first audio was not queued")
			}
			if err := active.playback.WriteAll(s.ctx, frame, audio.AudioFormat{SampleRate: SampleRate, Channels: 1, Encoding: audio.EncodingPCM16}); err != nil {
				t.Fatal(err)
			}
			s.onSpeech(next(true))
			lifecycleEvent(t, s, voice.SpeechStarted)
			firstEnd := next(false)
			if err := active.playback.Drain(s.ctx); err != nil {
				t.Fatal(err)
			}
			stream.hold.Store(true)
			select {
			case <-stream.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("Output did not enter the gated stream write")
			}
			conn.DelegationCreated("second", "second-response")
			conn.ResponseCreated("second", "second-response")
			conn.ResponseCompleted("second")
			conn.InputTranscript("continuation response barrier")
			lifecycleEvent(t, s, voice.Heard)
			// This delta is accepted synchronously, but the stream gate keeps
			// every sample out of a second Output speech.
			s.outputAudio(encodePCM([]int16{2000, 2000}))
			if active == nil || s.Pending() != 2 {
				t.Fatalf("control: queued writer=%t Pending=%d, want a writer and two responses", active != nil, s.Pending())
			}
			switch how {
			case "cancel":
				out.Cancel(audio.InputVoice)
			case "stream failure":
				unblock()
				select {
				case <-closed:
				case <-time.After(5 * time.Second):
					t.Fatal("failed stream did not close")
				}
				if err := active.playback.Drain(s.ctx); !errors.Is(err, deviceErr) {
					t.Fatalf("failed playback Drain = %v, want device failure", err)
				}
			}
			s.onSpeech(firstEnd)
			events := untilHeard(t, s, conn, "stale end barrier")
			s.mu.Lock()
			current := s.current
			s.mu.Unlock()
			if n := count(events, voice.SpeechEnded, 0); n != 0 || current != active || s.Pending() != 2 {
				t.Fatalf("the stale natural end: %d SpeechEnded, writer retained %t, Pending %d; want none, true and 2", n, current == active, s.Pending())
			}
			unblock()
			s.HoldAudio(false)
			if how == "control: live continuation" {
				start := next(true)
				if start.Owner != active.id {
					t.Fatalf("the continuation played as owner %v, want the renewed speech %d", start.Owner, active.id)
				}
				s.onSpeech(start)
				s.onSpeech(next(false))
				sendQuiet(conn, speechQuiet*time.Second/SampleRate)
				lifecycleEvent(t, s, voice.SpeechEnded)
				events = untilHeard(t, s, conn, "close barrier")
				if n := count(events, voice.SpeechStarted, 0); n != 0 {
					t.Fatalf("the continuation's Output start emitted %d SpeechStarted, want none: it is the same speech", n)
				}
			} else {
				select {
				case <-active.done:
				case <-time.After(5 * time.Second):
					t.Fatal("ended writer was not stopped")
				}
				wantErrors := 0
				if how == "stream failure" {
					wantErrors = 1
				}
				events = retiredEvents(t, s, conn, active.id, wantErrors)
				s.mu.Lock()
				current = s.current
				s.mu.Unlock()
				if n, errs := count(events, voice.SpeechEnded, active.id), count(events, voice.Err, 0); n != 1 || errs != wantErrors || current != nil || s.Pending() != 0 {
					t.Fatalf("retired continuation: %d SpeechEnded, %d errors, writer %t, Pending %d; want 1, %d, none and 0", n, errs, current != nil, s.Pending(), wantErrors)
				}
				// A later answer must use a fresh playback, not discover the
				// old failure only after losing this answer's first frame.
				conn.DelegationCreated("later", "later-response")
				conn.ResponseCreated("later", "later-response")
				conn.ResponseCompleted("later")
				conn.OutputAudio([]int16{3000, 3000})
				start := next(true)
				if start.Owner == active.id {
					t.Fatal("later answer reused the ended writer")
				}
				s.onSpeech(start)
				lifecycleEvent(t, s, voice.SpeechStarted)
				s.onSpeech(next(false))
				sendQuiet(conn, speechQuiet*time.Second/SampleRate)
				lifecycleEvent(t, s, voice.SpeechEnded)
			}
			s.mu.Lock()
			current = s.current
			s.mu.Unlock()
			if current != nil || s.Pending() != 0 {
				t.Fatalf("the last speech's close left current=%t Pending=%d", current != nil, s.Pending())
			}
		})
	}
}

// Once a delayed natural end has come, which retires nothing (D1),
// cancellation or failure of the renewed writer before its first physical
// frame must still end its speech once and settle every queued response, and
// a later answer must play on a fresh Playback. A device failure reports one
// output error in the whole subtest, counted over every event it reads, the
// later answer's included (main's nextEvent did the same).
func TestRenewedPlaybackEndsAfterDelayedCallback(t *testing.T) {
	for _, how := range []string{"control: live continuation", "cancel", "stream failure"} {
		t.Run(how, func(t *testing.T) {
			stream := &ownerGatedStream{
				startupStream: startupStream{frames: make(chan struct{}, 32)},
				entered:       make(chan struct{}),
				release:       make(chan struct{}),
			}
			if how == "stream failure" {
				stream.err = errors.New("test speaker disconnected after stale callback")
			}
			unblock := sync.OnceFunc(func() { close(stream.release) })
			out := audio.NewOutput(audio.OutputConfig{IdleClose: gatedIdleClose, Open: func(string) (audio.PlaybackStream, int, error) {
				return stream, SampleRate, nil
			}})
			t.Cleanup(func() { unblock(); _ = out.Close() })
			s, conn := openLifecycleSession(t, out, nil)
			s.removeSpeech()
			wantErrors := 0
			if how == "stream failure" {
				wantErrors = 1
			}
			// seen is every event the subtest reads, so that the output errors
			// are counted over all of them, those a wait for another kind
			// passed over included.
			var seen []voice.TalkEvent
			nextEvent := func(kind voice.TalkEventKind) voice.TalkEvent {
				t.Helper()
				deadline := time.After(5 * time.Second)
				for {
					select {
					case event, ok := <-s.Events():
						if !ok {
							t.Fatalf("events ended before one of kind %d", kind)
						}
						seen = append(seen, event)
						if event.Kind == kind {
							return event
						}
					case <-deadline:
						t.Fatalf("no event of kind %d", kind)
						return voice.TalkEvent{}
					}
				}
			}
			heard := func(barrier string) []voice.TalkEvent {
				t.Helper()
				events := untilHeard(t, s, conn, barrier)
				seen = append(seen, events...)
				return events
			}
			physical := make(chan audio.SpeechEvent, 16)
			remove := out.OnSpeech(func(event audio.SpeechEvent) { physical <- event })
			t.Cleanup(remove)
			next := func(started bool) audio.SpeechEvent {
				t.Helper()
				select {
				case event := <-physical:
					if event.Started != started || event.Cancelled {
						t.Fatalf("Output callback = %+v, want Started=%t, not cancelled", event, started)
					}
					return event
				case <-time.After(5 * time.Second):
					t.Fatal("Output did not deliver its callback")
					return audio.SpeechEvent{}
				}
			}
			conn.DelegationCreated("first", "first-response")
			conn.ResponseCreated("first", "first-response")
			conn.ResponseCompleted("first")
			conn.OutputAudio([]int16{1000, 1000})
			s.onSpeech(next(true))
			nextEvent(voice.SpeechStarted)
			firstEnd := next(false)
			s.mu.Lock()
			active := s.current
			s.mu.Unlock()
			if active == nil {
				t.Fatal("control: first audio has no writer")
			}
			if err := active.playback.Drain(s.ctx); err != nil {
				t.Fatal(err)
			}
			waitOwnerPlayback(t, active, func() bool { return active.writes == 1 && !active.watching })
			stream.hold.Store(true)
			select {
			case <-stream.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("Output did not enter the gated stream write")
			}
			conn.DelegationCreated("second", "second-response")
			conn.ResponseCreated("second", "second-response")
			conn.ResponseCompleted("second")
			conn.InputTranscript("continuation response barrier")
			nextEvent(voice.Heard)
			s.outputAudio(encodePCM([]int16{2000, 2000}))
			waitOwnerPlayback(t, active, func() bool { return active.writes == 2 && active.watching })
			// The stale callback runs while the queued continuation is still
			// valid, before the Cancel or device failure.
			s.onSpeech(firstEnd)
			events := heard("stale end barrier")
			s.mu.Lock()
			current := s.current
			s.mu.Unlock()
			if n := count(events, voice.SpeechEnded, 0); n != 0 || current != active || s.Pending() != 2 {
				t.Fatalf("the stale natural end: %d SpeechEnded, writer retained %t, Pending %d; want none, true and 2", n, current == active, s.Pending())
			}
			if how == "control: live continuation" {
				unblock()
				start := next(true)
				if start.Owner != active.id {
					t.Fatalf("the continuation played as owner %v, want the renewed speech %d", start.Owner, active.id)
				}
				s.onSpeech(start)
				s.onSpeech(next(false))
				sendQuiet(conn, speechQuiet*time.Second/SampleRate)
				nextEvent(voice.SpeechEnded)
			} else {
				if how == "cancel" {
					out.Cancel(audio.InputVoice)
				}
				unblock()
				select {
				case <-active.done:
				case <-time.After(5 * time.Second):
					t.Fatal("ended queued continuation was not retired after stale callback")
				}
				events = retiredEvents(t, s, conn, active.id, wantErrors)
				seen = append(seen, events...)
				s.mu.Lock()
				current = s.current
				s.mu.Unlock()
				if n := count(events, voice.SpeechEnded, active.id); n != 1 || current != nil || s.Pending() != 0 {
					t.Fatalf("ended continuation: %d SpeechEnded, writer %t, Pending %d; want 1, none and 0", n, current != nil, s.Pending())
				}
				if errs := count(events, voice.Err, 0); errs != wantErrors {
					t.Fatalf("%s reported %d errors", how, errs)
				}
				if how == "stream failure" {
					i := slices.IndexFunc(events, func(e voice.TalkEvent) bool { return e.Kind == voice.Err })
					if events[i].Err == nil || events[i].Err.Error() != "gptlive: backend audio_output_failed" {
						t.Fatalf("device failure event = %+v", events[i])
					}
				}
				// A fresh answer must keep its first frame and must not
				// attach its response to the old, ended writer.
				conn.DelegationCreated("later", "later-response")
				conn.ResponseCreated("later", "later-response")
				conn.ResponseCompleted("later")
				conn.OutputAudio([]int16{3000, 3000})
				start := next(true)
				if start.Owner == active.id {
					t.Fatal("later answer reused the ended writer")
				}
				s.onSpeech(start)
				nextEvent(voice.SpeechStarted)
				s.onSpeech(next(false))
				sendQuiet(conn, speechQuiet*time.Second/SampleRate)
				nextEvent(voice.SpeechEnded)
			}
			if got := s.Pending(); got != 0 {
				t.Fatalf("Pending after the last speech ended = %d, want 0", got)
			}
			heard("error delivery barrier")
			if errs := count(seen, voice.Err, 0); errs != wantErrors {
				t.Fatalf("output errors = %d, want %d", errs, wantErrors)
			}
		})
	}
}

// retiredEvents is the session's events once a writer a Cancel or a device
// failure ended has retired: up to its SpeechEnded and the failure's errors,
// wantErrors of them, then up to a barrier, which shows any more. The writer
// stops under the session's lock, and the failure's error is emitted after
// that lock is released, on the writer's goroutine, as a cut speech's end can
// be once its Playback settles (settleCut): a barrier sent once the writer
// stopped can overtake them, so it is sent only after they came.
func retiredEvents(t *testing.T, s *session, conn *gptlivetest.Conn, speech uint64, wantErrors int) []voice.TalkEvent {
	t.Helper()
	var events []voice.TalkEvent
	deadline := time.After(5 * time.Second)
	for count(events, voice.SpeechEnded, speech) < 1 || count(events, voice.Err, 0) < wantErrors {
		select {
		case e, ok := <-s.Events():
			if !ok {
				t.Fatalf("events ended before the retired writer's end and %d errors: %+v", wantErrors, events)
			}
			events = append(events, e)
		case <-deadline:
			t.Fatalf("timed out waiting for the retired writer's end and %d errors: %+v", wantErrors, events)
		}
	}
	return append(events, untilHeard(t, s, conn, "retire barrier")...)
}

func waitOwnerPlayback(t *testing.T, active *speech, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		active.mu.Lock()
		ok := ready()
		active.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("playback player did not reach the required state")
		}
		time.Sleep(time.Millisecond)
	}
}

// gatedIdleClose is the Output's idle close in the tests that hold the
// stream's next write (ownerGatedStream): after the first answer drains, the
// Output writes silence until it has been idle this long, and the test sets
// the hold between. With the default 300 ms, a test descheduled that long on
// a loaded runner found the stream closed and its hold never entered.
const gatedIdleClose = time.Minute

type ownerGatedStream struct {
	startupStream
	hold    atomic.Bool
	entered chan struct{}
	release chan struct{}
	err     error
}

func (s *ownerGatedStream) Write(pcm []int16) error {
	if s.hold.Swap(false) {
		close(s.entered)
		<-s.release
		if s.err != nil {
			return s.err
		}
	}
	return s.startupStream.Write(pcm)
}
