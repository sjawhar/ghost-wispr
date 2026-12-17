package audio

import (
	"context"
	"encoding/binary"
	"errors"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"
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
			o.startStream(2400, 240)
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
				pending, runs := p.pending, p.nruns
				o.mu.Unlock()
				t.Errorf("the playback is held after its queue was dropped and the stream moved past the history (pending %d, %d runs)", pending, runs)
			}
		})
	}
}

// TestHoldsEndsWithTheStream fails if a playback is still held once its
// stream has closed: when the stream's Drop fails and the device does not
// open again, when a write fails, or when the Output closes (Sol's review:
// 240 history positions still named it). The test reads Holds once the
// Closing hook's closeStream has returned. Each case checks, before the
// end, that Holds sees the playback, queued or in the history. The stream
// closing idle is the control.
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
			st := &goneStream{held: make(chan struct{}), release: make(chan struct{})}
			closed := make(chan struct{}, 8)
			if tc.end != "idle" {
				st.holdAt = 1
			}
			gate := make(chan struct{})
			openGate := sync.OnceFunc(func() { close(gate) })
			release := sync.OnceFunc(func() { close(st.release) })
			var opens atomic.Int32
			out := NewOutput(OutputConfig{
				IdleClose: 50 * time.Millisecond,
				Open: func(string) (PlaybackStream, int, error) {
					if opens.Add(1) > 1 {
						return nil, 0, errors.New("the device does not open again")
					}
					<-gate
					return st, 24000, nil
				},
				Closing: func(closeStream func() error) { _ = closeStream(); signal(closed) },
			})
			t.Cleanup(func() { openGate(); release(); _ = out.Close() })
			waitClosed := func(after string) {
				t.Helper()
				select {
				case <-closed:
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
				pending, runs := p.pending, p.nruns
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
				closeErr := make(chan error, 1)
				go func() { closeErr <- out.Close() }()
				waitFor(t, "Close to mark the Output closed", func() bool {
					out.mu.Lock()
					defer out.mu.Unlock()
					return out.closed
				})
				release()
				select {
				case err := <-closeErr:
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

// TestHoldsUntilTheStreamsCloseDropsItsBuffer fails if a playback whose
// audio the device still buffers is not held while its stream closes after a
// failed write, before the close has dropped that audio (Sol's review of
// #285, round 8: Holds was false with 240 of its samples in the device's
// buffer); or if it is still held once the close is done. The stream takes
// the first 10 ms of p's 20 ms and fails the second write; its Close waits
// for the test before it drops its buffer.
func TestHoldsUntilTheStreamsCloseDropsItsBuffer(t *testing.T) {
	st := &closeGateStream{failAt: 2, closeEntered: make(chan struct{}), closeRelease: make(chan struct{}), closed: make(chan struct{})}
	gate := make(chan struct{})
	open := sync.OnceFunc(func() { close(gate) })
	release := sync.OnceFunc(func() { close(st.closeRelease) })
	out := NewOutput(OutputConfig{Open: func(string) (PlaybackStream, int, error) { <-gate; return st, 24000, nil }})
	t.Cleanup(func() { open(); release(); _ = out.Close() })
	p := out.Begin(InputVoice, "p")
	if err := p.WriteAll(context.Background(), holdsTone(480, 1700), AudioFormat{SampleRate: 24000, Channels: 1, Encoding: EncodingPCM16}); err != nil {
		t.Fatal(err)
	}
	if !p.Holds() {
		t.Fatal("control: the queued playback is not held")
	}
	open()
	st.reach(t, st.closeEntered, "its Close, before it drops its buffer")
	st.mu.Lock()
	buffered := count(st.buffered, 1700)
	st.mu.Unlock()
	if buffered != 240 {
		t.Fatalf("control: the device buffers %d of the playback's samples, want 240", buffered)
	}
	if !p.Holds() {
		t.Error("the playback is not held while the device buffers its audio and the stream's Close has not dropped it")
	}
	release()
	st.reach(t, st.closed, "the end of its Close")
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	if p.Holds() {
		t.Error("the playback is held after its stream's Close dropped the device's buffer")
	}
}

// TestHoldsEndsWhenCloseGivesUpAStalledStream fails if a playback whose
// audio the device buffers is not held while its stream's Close is slow, or
// is still held once the Output's Close has given that stream up (Sol's
// review of #285, round 9: a Close that never returns kept 480 history
// positions and 240 of the last frame naming the playback, and Holds true,
// for good). The stream takes the first 10 ms of p's 20 ms and fails the
// second write; its Close waits for the test, past the Output's Close's
// 100 ms wait (CloseWait).
func TestHoldsEndsWhenCloseGivesUpAStalledStream(t *testing.T) {
	st := &closeGateStream{failAt: 2, closeEntered: make(chan struct{}), closeRelease: make(chan struct{}), closed: make(chan struct{})}
	gate := make(chan struct{})
	open := sync.OnceFunc(func() { close(gate) })
	release := sync.OnceFunc(func() { close(st.closeRelease) })
	out := NewOutput(OutputConfig{CloseWait: 100 * time.Millisecond, Open: func(string) (PlaybackStream, int, error) { <-gate; return st, 24000, nil }})
	t.Cleanup(func() { open(); release(); _ = out.Close() })
	p := out.Begin(InputVoice, "p")
	if err := p.WriteAll(context.Background(), holdsTone(480, 1700), AudioFormat{SampleRate: 24000, Channels: 1, Encoding: EncodingPCM16}); err != nil {
		t.Fatal(err)
	}
	open()
	st.reach(t, st.closeEntered, "its Close")
	if !p.Holds() {
		t.Error("the playback is not held while the stream's Close is slow and the device buffers its audio")
	}
	if err := out.Close(); err == nil {
		t.Fatal("control: the Output's Close did not report the stream it gave up")
	}
	select {
	case <-out.done:
		t.Fatal("control: the mixer finished: the stream's Close did not stall")
	default:
	}
	out.mu.Lock()
	history, frame := 0, 0
	for i := range p.in.histOwn {
		if p.in.histOwn[i].has(p) {
			history++
		}
	}
	for i := range p.in.frameOwn {
		if p.in.frameOwn[i].has(p) {
			frame++
		}
	}
	out.mu.Unlock()
	if p.Holds() || history != 0 || frame != 0 {
		t.Errorf("once the Output gave the stalled stream up, Holds is %v, and %d history and %d last-frame positions name the playback", p.Holds(), history, frame)
	}
	release()
	st.reach(t, out.done, "the end of the mixer, once the stream's Close returned")
	if p.Holds() {
		t.Error("the playback is held after the stream's Close returned")
	}
}

// TestAnAbandonedStreamGetsNoMoreWrites fails if the mixer writes anything to
// a stream after the Output's Close has given it up, once the write it was
// stalled in returns: the stream then reports that it discarded the samples
// it held, as an ALSA prepare after a failed suspend recovery does, which
// asks for a replay. Sol's review of #285, round 10: with ownership already
// released, the mixer wrote 480 nonzero samples in two replay writes, which
// a cut of the playback after the timeout could not silence. The stream
// stalls in an ordinary write, or in a replay already under way; p is cut
// after the timeout, or, the control, before it.
func TestAnAbandonedStreamGetsNoMoreWrites(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		samples, recoverAt, blockAt int
	}{
		{"an ordinary write", 480, 2, 2},
		{"a replay write", 720, 3, 4},
	} {
		for _, cutBefore := range []bool{false, true} {
			name := tc.name + ", p cut after the timeout"
			if cutBefore {
				name = tc.name + ", control: p cut before the timeout"
			}
			t.Run(name, func(t *testing.T) {
				st := &lateRecoveryStream{recoverAt: tc.recoverAt, blockAt: tc.blockAt, discarded: tc.samples, blocked: make(chan struct{}), release: make(chan struct{})}
				gate := make(chan struct{})
				open := sync.OnceFunc(func() { close(gate) })
				release := sync.OnceFunc(func() { close(st.release) })
				out := NewOutput(OutputConfig{CloseWait: 20 * time.Millisecond, Open: func(string) (PlaybackStream, int, error) { <-gate; return st, 24000, nil }})
				t.Cleanup(func() { open(); release(); _ = out.Close() })
				p := out.Begin(InputVoice, "p")
				if err := p.WriteAll(context.Background(), holdsTone(tc.samples, 1700), AudioFormat{SampleRate: 24000, Channels: 1, Encoding: EncodingPCM16}); err != nil {
					t.Fatal(err)
				}
				open()
				st.reach(t, st.blocked, "the stalled write")
				if !p.Holds() {
					t.Fatal("control: the playback is not held before the Output closes")
				}
				if cutBefore {
					out.CancelPlaybacks(p)
				}
				if err := out.Close(); err == nil {
					t.Fatal("control: the Output's Close did not report the stream it gave up")
				}
				out.CancelPlaybacks(p)
				release()
				st.reach(t, out.done, "the end of the mixer, once the stalled write returned")
				st.mu.Lock()
				after, nonzero := 0, 0
				for _, f := range st.frames[min(tc.blockAt, len(st.frames)):] {
					for _, v := range f {
						after++
						if v != 0 {
							nonzero++
						}
					}
				}
				st.mu.Unlock()
				if after != 0 {
					t.Errorf("the mixer wrote %d samples (%d of them not silence) to the stream after the Output's Close gave it up", after, nonzero)
				}
			})
		}
	}
}

// lateRecoveryStream is a speaker stream that keeps every frame it is
// written. It holds its blockAt-th write, from 1, until release, and at its
// recoverAt-th reports that it discarded the last discarded samples
// (takeAgain), which the mixer writes again.
type lateRecoveryStream struct {
	mu                            sync.Mutex
	writes, again                 int
	recoverAt, blockAt, discarded int
	frames                        [][]int16
	blocked, release              chan struct{}
}

func (s *lateRecoveryStream) Write(frame []int16) error {
	s.mu.Lock()
	s.writes++
	k := s.writes
	s.frames = append(s.frames, append([]int16(nil), frame...))
	s.mu.Unlock()
	if k == s.blockAt {
		close(s.blocked)
		<-s.release
	}
	if k == s.recoverAt {
		s.mu.Lock()
		s.again = s.discarded
		s.mu.Unlock()
	}
	return nil
}

func (s *lateRecoveryStream) takeAgain() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.again
	s.again = 0
	return n
}

func (*lateRecoveryStream) Drop() (int, error) { return 0, nil }
func (*lateRecoveryStream) Close() error       { return nil }

// reach fails the test unless ch closes within five seconds.
func (*lateRecoveryStream) reach(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("control: the stream did not reach " + what)
	}
}

// TestAFailedStreamLetsGoOfItsPlaybacks fails if the Output keeps a playback
// reachable once its stream failed and closed: four playbacks of one 192 kHz
// sample each meet in one 48 kHz position, and the stream fails its first
// write. Sol's review of #285, round 8, found the last frame's owners kept
// all four (frameOwn); main kept the first and the last, through the record
// of whose queued samples each position held (heldBy).
func TestAFailedStreamLetsGoOfItsPlaybacks(t *testing.T) {
	out, refs := failedStreamPlaybacks(t)
	for range 5 {
		runtime.GC()
	}
	var kept []int
	for i, r := range refs {
		if r.Value() != nil {
			kept = append(kept, i)
		}
	}
	if len(kept) != 0 {
		t.Errorf("after the failed stream closed, the Output keeps playbacks %v of 0 to 3 reachable", kept)
	}
	runtime.KeepAlive(out)
}

// failedStreamPlaybacks plays TestAFailedStreamLetsGoOfItsPlaybacks' audio
// until the failed stream has closed and the Output with it, checks each
// playback ended and is not held, and returns weak references only, from a
// stack frame of its own.
func failedStreamPlaybacks(t *testing.T) (*Output, []weak.Pointer[Playback]) {
	t.Helper()
	gate := make(chan struct{})
	open := sync.OnceFunc(func() { close(gate) })
	st := &closeGateStream{failAt: 1, closeEntered: make(chan struct{}), closeRelease: make(chan struct{}), closed: make(chan struct{})}
	close(st.closeRelease)
	closed := make(chan struct{})
	out := NewOutput(OutputConfig{
		Open:    func(string) (PlaybackStream, int, error) { <-gate; return st, 48000, nil },
		Closing: func(closeStream func() error) { _ = closeStream(); close(closed) },
	})
	t.Cleanup(func() { open(); _ = out.Close() })
	ps := make([]*Playback, 4)
	refs := make([]weak.Pointer[Playback], 4)
	f := AudioFormat{SampleRate: 192000, Channels: 1, Encoding: EncodingPCM16}
	for i := range ps {
		ps[i] = out.Begin(InputVoice, i)
		if err := ps[i].WriteAll(context.Background(), holdsTone(1, int16(1000+i*1000)), f); err != nil {
			t.Fatal(err)
		}
		refs[i] = weak.Make(ps[i])
	}
	open()
	st.reach(t, closed, "the failed write and the stream's close")
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	for i, p := range ps {
		if _, _, ended := p.SpeechProgress(); !ended {
			t.Fatalf("control: playback %d did not end", i)
		}
		if p.Holds() {
			t.Fatalf("control: playback %d is held", i)
		}
	}
	runtime.KeepAlive(ps)
	return out, refs
}

// closeGateStream is a speaker stream that buffers what it is written, as a
// device does, and fails its failAt-th write, from 1. Its Drop gives back
// all it buffers. Its Close closes closeEntered, waits for closeRelease,
// drops its buffer, and closes closed.
type closeGateStream struct {
	mu                                 sync.Mutex
	writes, failAt                     int
	buffered                           []int16
	closeEntered, closeRelease, closed chan struct{}
}

func (s *closeGateStream) Write(frame []int16) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writes++; s.writes == s.failAt {
		return errors.New("write failed")
	}
	s.buffered = append(s.buffered, frame...)
	return nil
}

func (s *closeGateStream) Drop() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.buffered)
	s.buffered = nil
	return n, nil
}

func (s *closeGateStream) Close() error {
	close(s.closeEntered)
	<-s.closeRelease
	s.mu.Lock()
	s.buffered = nil
	s.mu.Unlock()
	close(s.closed)
	return nil
}

// reach fails the test unless ch closes within five seconds.
func (*closeGateStream) reach(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("control: the stream did not reach " + what)
	}
}

// goneStream is a speaker stream that takes each write at once but the
// holdAt-th, from 1, which it holds until release and then fails with
// writeErr. Its Drop gives nothing back and fails with dropErr.
type goneStream struct {
	mu       sync.Mutex
	writes   int
	holdAt   int
	held     chan struct{}
	release  chan struct{}
	writeErr error
	dropErr  error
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

func (*goneStream) Close() error { return nil }

// holdsTone is n samples of v, PCM16 LE.
func holdsTone(n int, v int16) []byte {
	pcm := make([]byte, 2*n)
	for i := range n {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(v))
	}
	return pcm
}
