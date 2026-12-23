package gptlive

import (
	"encoding/base64"
	"encoding/binary"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

// TestAHoldDuringASpeechLeavesItUnlisted fails if a speech a hold cut, with
// some of its audio still queued, stays on the session's playing list once
// its stream has closed (Sol's review of #285, round 7: three hold cycles
// listed 1, 2, then 3 speeches, and kept all three). HoldAudio(true) cuts a
// speech with the Output's Cancel of the voice input, which drops the
// input's queue; the session prunes a speech only once its playback is no
// longer held (outOfOutput). The owner-scoped cut of the same playback is
// the control.
//
// Each cycle: a 300 ms loud delta opens one speech (more than the input's
// 200 ms queue); the stream holds its first write after the speech's writer
// has queued all of it, so some is still queued; the speech is cut; the
// stream is released and closes idle. After three cycles a quiet delta
// prunes the list.
func TestAHoldDuringASpeechLeavesItUnlisted(t *testing.T) {
	runParallel(t)
	const cycles = 3
	for _, hold := range []bool{true, false} {
		name := "HoldAudio"
		if !hold {
			name = "control: an owner-scoped cut"
		}
		t.Run(name, func(t *testing.T) {
			st := &holdCycleStream{closed: make(chan struct{}, 64)}
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return st, SampleRate, nil }})
			var releases []func()
			t.Cleanup(func() {
				for _, release := range releases {
					release()
				}
				_ = out.Close()
			})
			s, _ := openLifecycleSession(t, out, nil)
			loud := make([]byte, SampleRate*3/10*2)
			for i := 0; i < len(loud); i += 2 {
				binary.LittleEndian.PutUint16(loud[i:], 2000)
			}
			var cut []*speech
			for k := range cycles {
				s.outputAudio(base64.StdEncoding.EncodeToString(loud))
				s.mu.Lock()
				sp := s.current
				s.mu.Unlock()
				if sp == nil || slices.Contains(cut, sp) {
					t.Fatalf("control: cycle %d opened no new speech", k)
				}
				held, release := st.arm(func() bool {
					sp.mu.Lock()
					defer sp.mu.Unlock()
					return sp.writes >= 1
				})
				releases = append(releases, release)
				select {
				case <-held:
				case <-time.After(5 * time.Second):
					t.Fatalf("control: cycle %d: the stream reached no write after the speech's writer queued all of it", k)
				}
				// The writer has queued all 300 ms; what has not played is
				// still queued.
				_, played, ended := sp.playback.SpeechProgress()
				if ended || played >= 300*time.Millisecond {
					t.Fatalf("control: cycle %d: nothing of the speech is queued at the cut (played %v, ended %v)", k, played, ended)
				}
				if hold {
					s.HoldAudio(true)
					s.HoldAudio(false)
				} else {
					out.CancelPlaybacks(sp.playback)
					// Its watcher's Drain returns ErrCancelled and the session
					// cuts the speech: the next loud delta opens a new one.
					deadline := time.Now().Add(5 * time.Second)
					for {
						s.mu.Lock()
						current := s.current
						s.mu.Unlock()
						if current != sp {
							break
						}
						if time.Now().After(deadline) {
							t.Fatalf("control: cycle %d: the session did not cut the speech", k)
						}
						time.Sleep(time.Millisecond)
					}
				}
				if _, _, ended := sp.playback.SpeechProgress(); !ended {
					t.Fatalf("control: cycle %d: the cut did not end the speech's playback", k)
				}
				release()
				select {
				case <-st.closed:
				case <-time.After(5 * time.Second):
					t.Fatalf("control: cycle %d: the stream did not close idle", k)
				}
				cut = append(cut, sp)
			}
			// The stream closed idle after each cut: nothing it held can play
			// or be given back. This delta prunes the list.
			s.outputAudio(base64.StdEncoding.EncodeToString(make([]byte, 480*2)))
			s.mu.Lock()
			listed := slices.Clone(s.playingNow())
			s.mu.Unlock()
			stale := 0
			for _, sp := range cut {
				if slices.Contains(listed, sp) {
					stale++
				}
				if sp.playback.Holds() {
					t.Errorf("speech %d: its playback is held after it ended and the stream closed idle", sp.id)
				}
			}
			if stale != 0 {
				t.Errorf("%d of %d cut speeches stay on the session's playing list after the stream closed idle", stale, cycles)
			}
		})
	}
}

// holdCycleStream takes each write at once. Once armed, it holds the first
// write for which the armed condition is true until that arm's release. Its
// Drop gives nothing back. Each Close sends one value on closed.
type holdCycleStream struct {
	mu       sync.Mutex
	holdWhen func() bool
	held     chan struct{}
	release  chan struct{}
	closed   chan struct{}
}

func (s *holdCycleStream) arm(when func() bool) (held <-chan struct{}, release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, r := make(chan struct{}), make(chan struct{})
	s.holdWhen, s.held, s.release = when, h, r
	return h, sync.OnceFunc(func() { close(r) })
}

func (s *holdCycleStream) Write([]int16) error {
	s.mu.Lock()
	when, held, release := s.holdWhen, s.held, s.release
	s.mu.Unlock()
	if when != nil && when() {
		s.mu.Lock()
		s.holdWhen = nil
		s.mu.Unlock()
		close(held)
		<-release
	}
	return nil
}

func (*holdCycleStream) Drop() (int, error) { return 0, nil }

func (s *holdCycleStream) Close() error {
	select {
	case s.closed <- struct{}{}:
	default:
	}
	return nil
}
