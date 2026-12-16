package audio

import (
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The tests of Playback.Holds check that it goes false once nothing of the
// playback can play or be given back: its queued samples gone, and its
// history no longer an open stream's. A session prunes its speeches by it,
// so one that stays true keeps a speech listed for the session's life (Sol's
// review of #285, round 7).

// TestHoldsEndsWhenACancelOfItsInputDropsItsQueue fails if a playback whose
// queued audio an input-wide Cancel dropped is still held once an unrelated
// playback has moved the stream past the whole history (Sol's review: its
// pending count stayed at 480, and Holds true). The owner-scoped cut of the
// same queue is the control: it takes the samples off and lets go.
func TestHoldsEndsWhenACancelOfItsInputDropsItsQueue(t *testing.T) {
	for _, selective := range []bool{true, false} {
		name := "an input-wide Cancel"
		if selective {
			name = "control: an owner-scoped cut"
		}
		t.Run(name, func(t *testing.T) {
			o := &Output{inputs: map[string]*outputInput{}, wake: make(chan struct{}, 1), eventWake: make(chan struct{}, 1)}
			p := o.Begin(InputVoice, nil)
			pcm := holdsTone(480, 1000)
			f := AudioFormat{SampleRate: 24000, Channels: 1, Encoding: EncodingPCM16}
			if err := p.WriteAll(context.Background(), pcm, f); err != nil {
				t.Fatal(err)
			}
			if !p.Holds() || p.in.n != 480 {
				t.Fatalf("control: the queued audio is not seen: Holds %v, %d samples queued", p.Holds(), p.in.n)
			}
			if selective {
				o.CancelPlaybacks(p)
			} else {
				o.Cancel(InputVoice)
			}
			if p.in.n != 0 || len(p.in.segments) != 0 || len(p.in.window) != 0 {
				t.Fatal("control: the discard left audio queued or in the filter")
			}
			if _, _, ended := p.SpeechProgress(); !ended {
				t.Fatal("control: the playback did not end")
			}
			// A later playback moves the stream past the 100 ms history.
			o.startStream()
			q := o.Begin(InputVoice, nil)
			frame, sum := make([]int16, 240), make([]float32, 240)
			for range 40 {
				if err := q.Write(context.Background(), pcm[:240*2], f); err != nil {
					t.Fatal(err)
				}
				o.mixFrame(frame, sum, 24000, 2400, time.Time{})
			}
			if p.Holds() {
				o.mu.Lock()
				pending, runs := p.pending, len(p.runs)
				o.mu.Unlock()
				t.Errorf("the playback is held after its queue was dropped and the stream moved past the history (pending %d, %d runs)", pending, runs)
			}
		})
	}
}

// TestHoldsEndsWithTheStream fails if a playback is still held once its
// stream has closed: when the stream's Drop fails and the device does not
// open again, when a write fails, or when the Output closes (Sol's review:
// 240 history positions still named it). Each case checks, before the end,
// that Holds sees the playback, queued or in the history. The stream closing
// idle is the control.
func TestHoldsEndsWithTheStream(t *testing.T) {
	for _, tc := range []struct {
		name    string
		samples int
		end     string
	}{
		{"control: idle, all of it in the history", 240, "idle"},
		{"a Drop fails with audio queued", 2400, "drop"},
		{"a Drop fails, all of it in the history, and the device does not open again", 240, "drop"},
		{"a write fails, all of it in the history", 240, "write"},
		{"the Output closes, all of it in the history", 240, "close"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := &goneStream{held: make(chan struct{}), release: make(chan struct{}), closed: make(chan struct{}, 8)}
			if tc.end != "idle" {
				st.holdAt = 1
			}
			gate := make(chan struct{})
			openGate := sync.OnceFunc(func() { close(gate) })
			release := sync.OnceFunc(func() { close(st.release) })
			var opens atomic.Int32
			out := NewOutput(OutputConfig{IdleClose: 50 * time.Millisecond, Open: func(string) (PlaybackStream, int, error) {
				if opens.Add(1) > 1 {
					return nil, 0, errors.New("the device does not open again")
				}
				<-gate
				return st, 24000, nil
			}})
			t.Cleanup(func() { openGate(); release(); _ = out.Close() })
			waitClosed := func(after string) {
				t.Helper()
				select {
				case <-st.closed:
				case <-time.After(5 * time.Second):
					t.Fatal("control: the stream did not close after " + after)
				}
			}
			ctx := context.Background()
			f := AudioFormat{SampleRate: 24000, Channels: 1, Encoding: EncodingPCM16}
			p := out.Begin(InputVoice, "p")
			if err := p.WriteAll(ctx, holdsTone(tc.samples, 1000), f); err != nil {
				t.Fatal(err)
			}
			if tc.end == "drop" {
				// Another input with audio, whose Cancel has the mixer take
				// back the device's audio (Drop).
				other := out.Begin("other", nil)
				if err := other.WriteAll(ctx, holdsTone(2400, 500), f); err != nil {
					t.Fatal(err)
				}
			}
			openGate()
			if st.holdAt != 0 {
				select {
				case <-st.held:
				case <-time.After(5 * time.Second):
					t.Fatal("control: the stream reached no first write")
				}
				out.mu.Lock()
				pending, runs := p.pending, len(p.runs)
				out.mu.Unlock()
				if holds := p.Holds(); !holds || runs == 0 || (tc.samples > 240) != (pending > 0) {
					t.Fatalf("control: before the end, Holds %v, pending %d, %d runs", holds, pending, runs)
				}
			}
			switch tc.end {
			case "drop":
				st.mu.Lock()
				st.dropErr = errors.New("drop failed")
				st.mu.Unlock()
				out.Cancel("other")
				release()
				waitClosed("the Drop failed")
				// A playback queued now has the mixer open the device again,
				// which fails: no stream starts.
				q := out.Begin(InputVoice, "q")
				if err := q.WriteAll(ctx, holdsTone(240, 700), f); err != nil {
					t.Fatal(err)
				}
				waitFor(t, "the failed open to end the later playback", func() bool {
					_, _, ended := q.SpeechProgress()
					return ended
				})
				if n := opens.Load(); n < 2 {
					t.Fatalf("control: the mixer opened the device %d times, want a second open, failed", n)
				}
			case "write":
				st.mu.Lock()
				st.writeErr = errors.New("write failed")
				st.mu.Unlock()
				release()
				waitClosed("the write failed")
			case "close":
				closed := make(chan error, 1)
				go func() { closed <- out.Close() }()
				waitFor(t, "Close to mark the Output closed", func() bool {
					out.mu.Lock()
					defer out.mu.Unlock()
					return out.closed
				})
				release()
				select {
				case err := <-closed:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("control: Close did not return")
				}
				waitClosed("Close")
			case "idle":
				waitClosed("the idle time")
			}
			out.mu.Lock()
			inHistory := 0
			out.eachHistoryPosition(p.in, p, func(i int) bool {
				if p.in.histOwn[i].has(p) {
					inHistory++
				}
				return true
			})
			pending := p.pending
			out.mu.Unlock()
			if p.Holds() {
				t.Errorf("the playback is held after its stream closed (%s): pending %d, %d history positions name it", tc.end, pending, inHistory)
			}
		})
	}
}

// TestHoldsWhileOnlyTheFilterHasIt fails if a playback whose one sample the
// resampler's filter holds, with none queued and no history position yet
// naming it, is not held; or is held after its cut. p's one 96 kHz sample is
// the last a 48 kHz stream's first frame takes in.
func TestHoldsWhileOnlyTheFilterHasIt(t *testing.T) {
	st, out := newCutOutput(t, map[int]*hold{1: newHold()}, nil, nil)
	q, p := out.Begin("filter", "q"), out.Begin("filter", "p")
	f := AudioFormat{SampleRate: 96000, Channels: 1, Encoding: EncodingPCM16}
	prefix := make([]int16, 959)
	for i := range prefix {
		prefix[i] = 1000
	}
	writeAll(t, q, pcm16Bytes(prefix), f)
	writeAll(t, p, pcm16Bytes([]int16{30000}), f)
	st.open()
	st.reach(t, st.holds[1].reached, "its first write")
	out.mu.Lock()
	pending := p.pending
	inFilter := slices.ContainsFunc(p.in.window, func(r windowRun) bool { return r.pb == p })
	history := 0
	for i := range p.in.histOwn {
		if p.in.histOwn[i].has(p) {
			history++
		}
	}
	out.mu.Unlock()
	if pending != 0 || !inFilter || history != 0 {
		t.Fatalf("control: want p in the filter alone, got %d samples queued, in the filter %v, %d history positions", pending, inFilter, history)
	}
	if !p.Holds() {
		t.Error("the playback is not held while the filter alone has its sample")
	}
	out.CancelPlaybacks(p)
	if p.Holds() {
		t.Error("the playback is held after its cut took its sample from the filter")
	}
	st.holds[1].release()
}

// goneStream is a speaker stream that takes each write at once but the
// holdAt-th, from 1, which it holds until release and then fails with
// writeErr. Its Drop gives nothing back and fails with dropErr. Each Close
// sends on closed.
type goneStream struct {
	mu       sync.Mutex
	writes   int
	holdAt   int
	held     chan struct{}
	release  chan struct{}
	writeErr error
	dropErr  error
	closed   chan struct{}
}

func (s *goneStream) Write([]int16) error {
	s.mu.Lock()
	s.writes++
	n := s.writes
	s.mu.Unlock()
	if n != s.holdAt {
		return nil
	}
	close(s.held)
	<-s.release
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeErr
}

func (s *goneStream) Drop() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return 0, s.dropErr
}

func (s *goneStream) Close() error {
	select {
	case s.closed <- struct{}{}:
	default:
	}
	return nil
}

// holdsTone is n samples of v, PCM16 LE.
func holdsTone(n int, v int16) []byte {
	pcm := make([]byte, 2*n)
	for i := range n {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(v))
	}
	return pcm
}
