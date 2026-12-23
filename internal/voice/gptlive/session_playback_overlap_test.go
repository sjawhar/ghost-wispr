package gptlive

import (
	"bytes"
	"errors"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// Unlike TestRenewedPlaybackEndsAfterDelayedCallback, this keeps the original
// watcher alive. Removing its completed-write recheck must lose the watch on the
// queued continuation, so Cancel/failure cannot retire the retained writer.
// A delayed natural end retires nothing (D1); the speech ends at the cut, or,
// live, by D1 once 2 s with no loud frame follow it.
func TestPlaybackWatcherKeepsWriteBeforeItReturns(t *testing.T) {
	for _, how := range []string{"control: live continuation", "cancel", "stream failure"} {
		t.Run(how, func(t *testing.T) {
			stream := &ownerOverlapStream{
				startupStream: startupStream{frames: make(chan struct{}, 32)},
				gates:         make(chan *ownerWriteGate, 1),
			}
			out := audio.NewOutput(audio.OutputConfig{
				// The stream stays open on silence while the test holds its
				// continuation write after the first audio drained
				// (gatedIdleClose).
				IdleClose: gatedIdleClose,
				Open: func(string) (audio.PlaybackStream, int, error) {
					return stream, SampleRate, nil
				},
			})
			t.Cleanup(func() { _ = out.Close() })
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
			queue := func(id string, sample int16) {
				t.Helper()
				conn.DelegationCreated(id, id+"-response")
				conn.ResponseCreated(id, id+"-response")
				conn.ResponseCompleted(id)
				conn.InputTranscript(id + " response barrier")
				lifecycleEvent(t, s, voice.Heard)
				s.outputAudio(encodePCM([]int16{sample, sample}))
			}
			write := func(active *speech, frame []byte) {
				t.Helper()
				if err := active.playback.WriteAll(s.ctx, frame, audio.AudioFormat{SampleRate: SampleRate, Channels: 1, Encoding: audio.EncodingPCM16}); err != nil {
					t.Fatal(err)
				}
			}
			firstWrite := stream.hold(t, nil)
			queue("first", 1000)
			s.mu.Lock()
			active := s.current
			s.mu.Unlock()
			if active == nil {
				t.Fatal("first audio has no writer")
			}
			frame, ok := active.next(s.ctx)
			if !ok {
				t.Fatal("first audio was not queued")
			}
			write(active, frame)
			active.mu.Lock()
			active.writes, active.watching = 1, true
			active.mu.Unlock()
			returned := make(chan struct{})
			go watchOwnerOverlap(s, active, returned)
			t.Cleanup(func() {
				select {
				case <-returned:
				case <-time.After(time.Second):
					t.Error("original watcher did not return")
				}
			})
			waitOwnerWatcher(t, true)
			firstWrite.wait(t)
			// Queue the continuation while the old Drain is still waiting. Keep
			// the normal player behind startup so only this watcher can retire it.
			queue("second", 2000)
			frame, ok = active.next(s.ctx)
			if !ok || s.Pending() != 2 {
				t.Fatalf("continuation queued=%t Pending=%d, want true/2", ok, s.Pending())
			}
			waitOwnerWatcher(t, true)
			active.mu.Lock()
			unlock := sync.OnceFunc(active.mu.Unlock)
			t.Cleanup(unlock)
			firstWrite.release()
			firstStart := next(true)
			firstEnd := next(false)
			if firstEnd.Speech != firstStart.Speech {
				t.Fatal("Output ended a different physical speech")
			}
			// Drain has succeeded, but the watcher cannot inspect writes or
			// return until this mutex is released. Stack inspection is only a
			// scheduling barrier; retirement and recovery are asserted below.
			waitOwnerWatcher(t, false)
			var deviceErr error
			if how == "stream failure" {
				deviceErr = errors.New("test speaker disconnected during watcher overlap")
			}
			continuationWrite := stream.hold(t, deviceErr)
			continuationWrite.wait(t)
			write(active, frame)
			active.writes++
			unlock()
			s.onSpeech(firstStart)
			lifecycleEvent(t, s, voice.SpeechStarted)
			s.onSpeech(firstEnd)
			events := untilHeard(t, s, conn, "stale end barrier")
			s.mu.Lock()
			retained := s.current == active
			s.mu.Unlock()
			if n := count(events, voice.SpeechEnded, 0); n != 0 || !retained || s.Pending() != 2 {
				t.Fatalf("delayed callback: %d SpeechEnded, retained writer=%t, Pending=%d; want none, true and 2", n, retained, s.Pending())
			}
			// A restarted watcher cannot satisfy this: the player is still
			// gated and only the original watcher can observe this invalidation.
			if how == "control: live continuation" {
				continuationWrite.release()
			} else {
				if how == "cancel" {
					out.Cancel(audio.InputVoice)
				}
				continuationWrite.release()
				select {
				case <-returned:
				case <-time.After(time.Second):
					t.Fatal("original watcher did not observe continuation invalidation")
				}
				select {
				case <-active.done:
				default:
					t.Fatal("ended queued continuation was not retired")
				}
				events = untilHeard(t, s, conn, "retire barrier")
				s.mu.Lock()
				current := s.current
				s.mu.Unlock()
				if n := count(events, voice.SpeechEnded, active.id); n != 1 || current != nil || s.Pending() != 0 {
					t.Fatalf("ended continuation: %d SpeechEnded, writer=%t, Pending=%d; want 1, none and 0", n, current != nil, s.Pending())
				}
				if deviceErr != nil {
					i := slices.IndexFunc(events, func(e voice.TalkEvent) bool { return e.Kind == voice.Err })
					if i < 0 || events[i].Err == nil || events[i].Err.Error() != "gptlive: backend audio_output_failed" {
						t.Fatalf("device failure events = %+v", events)
					}
				}
				queue("later", 3000)
			}
			s.HoldAudio(false)
			start := next(true)
			if (start.Owner == active.id) != (how == "control: live continuation") {
				t.Fatalf("next speech owner = %v, old owner = %d, case = %s", start.Owner, active.id, how)
			}
			s.onSpeech(start)
			if how != "control: live continuation" {
				lifecycleEvent(t, s, voice.SpeechStarted)
			}
			s.onSpeech(next(false))
			sendQuiet(conn, speechQuiet*time.Second/SampleRate)
			lifecycleEvent(t, s, voice.SpeechEnded)
			if got := s.Pending(); got != 0 {
				t.Fatalf("Pending after the speech's close = %d, want 0", got)
			}
		})
	}
}

// This named frame identifies this test's watcher, not another session's.
func watchOwnerOverlap(s *session, active *speech, returned chan<- struct{}) {
	defer close(returned)
	s.watchPlayback(active)
}

func waitOwnerWatcher(t *testing.T, draining bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	stacks := make([]byte, 64*1024)
	for {
		n := runtime.Stack(stacks, true)
		if n == len(stacks) {
			stacks = make([]byte, 2*len(stacks))
			continue
		}
		var watcher []byte
		for _, stack := range bytes.Split(stacks[:n], []byte("\n\n")) {
			if !bytes.Contains(stack, []byte("gptlive.watchOwnerOverlap(")) || !bytes.Contains(stack, []byte("gptlive.(*session).watchPlayback(")) {
				continue
			}
			watcher = stack
			if bytes.Contains(stack, []byte("audio.(*Playback).Drain(")) == draining {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("original watcher did not reach Drain=%t (watcher stack may be absent)\n%s", draining, watcher)
		}
		time.Sleep(time.Millisecond)
	}
}

type ownerWriteGate struct {
	entered chan struct{}
	release func()
	resume  chan struct{}
	err     error
}

func (g *ownerWriteGate) wait(t *testing.T) {
	t.Helper()
	select {
	case <-g.entered:
	case <-time.After(time.Second):
		t.Fatal("Output did not enter the gated stream write")
	}
}

type ownerOverlapStream struct {
	startupStream
	gates chan *ownerWriteGate
}

func (s *ownerOverlapStream) hold(t *testing.T, err error) *ownerWriteGate {
	t.Helper()
	gate := &ownerWriteGate{entered: make(chan struct{}), resume: make(chan struct{}), err: err}
	gate.release = sync.OnceFunc(func() { close(gate.resume) })
	t.Cleanup(gate.release)
	s.gates <- gate
	return gate
}

func (s *ownerOverlapStream) Write(pcm []int16) error {
	select {
	case gate := <-s.gates:
		close(gate.entered)
		<-gate.resume
		if gate.err != nil {
			return gate.err
		}
	default:
	}
	return s.startupStream.Write(pcm)
}
