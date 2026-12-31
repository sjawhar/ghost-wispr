package voice

import (
	"cmp"
	"encoding/binary"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

// TapRate is the rate of every frame the tap delivers: the Pi's capture rate.
const TapRate = 16000

// tapRing is how much audio the tap keeps for the start of an exchange: the
// wake phrase is spoken before its transcript arrives.
const tapRing = 2 * time.Second

// TapFrame is the frame an open exchange gets the room's live audio in: 20 ms,
// one sent each TapFrameEvery (Tap). The microphone reads 250 ms buffers, for
// the recorder and Deepgram; GPT-Live sent 250 ms appends text ahead of their
// audio, and 20 ms frames, as ghost-wispr measure gptlive-timeline sends
// without -input-buffer, it did not (INFRA-4592: run-d23buf-20261218-0035, G-b
// in 118 of 125 answers on 250 ms buffers, 1 of 95 on 20 ms frames, in one
// session).
const (
	TapFrame      = TapRate / 50
	TapFrameEvery = time.Second * TapFrame / TapRate
)

// tapQueue is how many frames an exchange may leave unread before the tap
// drops: 10 s of 20 ms frames, and the replay's (at most 8).
const tapQueue = int(10*time.Second/TapFrameEvery) + 8

// Tap is one more writer behind the capture gate: room audio for the voice of
// an open exchange, 16 kHz mono PCM16. At Open it gives the exchange the
// replay at once, in the microphone's 250 ms buffers; then each buffer
// written, in 20 ms frames, one each 20 ms from the buffer's write, as a
// microphone that read 20 ms at a time would give them, 250 ms late. It
// never blocks and never fails the gate's write: when the exchange reads too
// slowly it drops and counts, as transcribe.AsyncSender does. Behind the gate
// it passes nothing while the gate is closed; Reset empties its ring, and the
// frames not yet sent, on every closing, so no audio from before a closing
// reaches an exchange after it.
type Tap struct {
	mu    sync.Mutex
	clock LoopTime // times the frames: the wall clock, a test's
	rate  int      // the microphone's rate
	// ring holds the last tapRing of audio at TapRate; n samples of it are
	// valid, the newest ending at pos, captured at end: when the microphone
	// read its buffer (MarkRead), or when it was written. readAt is that mark
	// for the next Write, zero when it has none.
	ring   []int16
	pos    int
	n      int
	end    time.Time
	readAt time.Time
	// from is when the open stream begins while the ring's audio still ends
	// before it (OpenFrom): the next buffer written drops its part from
	// before from. Zero otherwise.
	from time.Time
	// phase carries a resampler's position across writes at another rate.
	phase float64
	last  int16
	out   chan audio.Frame // nil while no exchange has the tap open
	// pending is the open exchange's audio written and not yet sent, its
	// first sample due at start: a frame goes once TapFrameEvery has passed
	// from its first sample's time. pacer is the timer of the next frame; gen
	// counts the streams, so a pacer of a stream since closed sends nothing.
	pending []int16
	start   time.Time
	pacer   interface{ Stop() bool }
	gen     uint64

	dropped atomic.Uint64
}

// NewTap returns a tap for a microphone at TapRate until SetRate says
// otherwise, on the wall clock.
func NewTap() *Tap { return NewTapOn(WallClock{}) }

// NewTapOn is NewTap on clock: it paces its frames on the clock's timers, as
// a test's tap does on its fake clock.
func NewTapOn(clock LoopTime) *Tap {
	return &Tap{clock: clock, rate: TapRate, ring: make([]int16, int(tapRing/time.Millisecond)*TapRate/1000)}
}

// SetRate sets the rate the microphone writes at; the tap resamples it to
// TapRate.
func (t *Tap) SetRate(rate int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if rate > 0 && rate != t.rate {
		t.rate, t.phase = rate, 0
		t.clearLocked()
	}
}

// MarkRead marks at as when the microphone read the buffer the next Write
// takes, which the light's read and the recording's write can hold back
// (transcribe.AsyncSender.MarkRead marks the same for the live transcription).
func (t *Tap) MarkRead(at time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.readAt = at
}

// Write takes one microphone buffer of PCM16 LE mono. It always reports the
// whole buffer written.
func (t *Tap) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	samples := len(p) / 2
	if samples == 0 {
		return len(p), nil
	}
	t.end, t.readAt = cmp.Or(t.readAt, t.clock.Now()), time.Time{}
	open := t.out != nil
	queued := len(t.pending)
	if t.rate == TapRate {
		for i := range samples {
			s := int16(binary.LittleEndian.Uint16(p[2*i:]))
			t.pushLocked(s)
			if open {
				t.pending = append(t.pending, s)
			}
		}
	} else {
		// Linear interpolation from the microphone's rate to TapRate.
		step := float64(t.rate) / TapRate
		for i := range samples {
			cur := int16(binary.LittleEndian.Uint16(p[2*i:]))
			for t.phase < 1 {
				s := int16(float64(t.last) + (float64(cur)-float64(t.last))*t.phase)
				t.pushLocked(s)
				if open {
					t.pending = append(t.pending, s)
				}
				t.phase += step
			}
			t.phase--
			t.last = cur
		}
	}
	if open {
		if !t.from.IsZero() {
			// Nothing went yet (OpenFrom), so pending is this buffer alone:
			// drop its samples from before from, rounding up.
			early := t.from.Sub(t.end.Add(-samplesDuration(len(t.pending))))
			n := min(max(int((early*TapRate+time.Second-1)/time.Second), 0), len(t.pending))
			t.pending = t.pending[n:]
			if len(t.pending) > 0 {
				t.from = time.Time{}
			}
		}
		t.paceLocked(queued)
	}
	return len(p), nil
}

// paceLocked times the frames of the audio a write just added to pending,
// which held queued samples before it: from now, if nothing was waiting, or
// if only part of a frame was and its time has passed (a gap between writes:
// that part goes first, with the start of this write, and this write's frames
// one each 20 ms from now, as Sol's review of PR #303 asked: kept on the old
// schedule, all of them were overdue and went at once); else after what was,
// but never so far behind that the buffer's last frame goes more than a frame
// after the buffer's own length from now (a backlog: a microphone clock a
// little fast, a pacer held up). It arms the pacer for the next frame.
func (t *Tap) paceLocked(queued int) {
	now := t.clock.Now()
	switch {
	case queued == 0:
		t.start = now
	case queued < TapFrame && t.start.Add(samplesDuration(queued)).Before(now):
		t.start = now.Add(-samplesDuration(queued))
	}
	added := samplesDuration(len(t.pending) - queued)
	if latest := now.Add(added + TapFrameEvery - samplesDuration(len(t.pending))); t.start.After(latest) {
		t.start = latest
	}
	t.armLocked(now)
}

// samplesDuration is how long n samples at TapRate last.
func samplesDuration(n int) time.Duration { return time.Duration(n) * time.Second / TapRate }

// armLocked arms the pacer for the next whole frame, unless it is armed or
// no whole frame waits.
func (t *Tap) armLocked(now time.Time) {
	if t.pacer != nil || len(t.pending) < TapFrame {
		return
	}
	gen := t.gen
	t.pacer = t.clock.AfterFunc(max(t.start.Add(TapFrameEvery).Sub(now), 0), func() { t.pace(gen) })
}

// pace sends every frame of stream gen that is due, and arms the pacer for
// the next.
func (t *Tap) pace(gen uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if gen != t.gen || t.out == nil {
		return
	}
	t.pacer = nil
	now := t.clock.Now()
	for len(t.pending) >= TapFrame && !now.Before(t.start.Add(TapFrameEvery)) {
		frame := make([]int16, TapFrame)
		copy(frame, t.pending)
		t.pending = t.pending[TapFrame:]
		t.start = t.start.Add(TapFrameEvery)
		t.sendLocked(audio.Frame{PCM: frame, Rate: TapRate, Channels: 1})
	}
	if len(t.pending) == 0 {
		t.pending = t.pending[:0:0] // let the written buffers go
	}
	t.armLocked(now)
}

func (t *Tap) pushLocked(s int16) {
	t.ring[t.pos] = s
	t.pos = (t.pos + 1) % len(t.ring)
	if t.n < len(t.ring) {
		t.n++
	}
}

func (t *Tap) sendLocked(f audio.Frame) {
	select {
	case t.out <- f:
	default:
		t.dropped.Add(1)
	}
}

// Open starts delivering room audio to a new exchange: first the last replay
// of the ring (at most tapRing) at once, then the audio written after, paced
// in 20 ms frames (Tap). A frame stream already open is closed first. ghost-wispr
// measure gptlive-timeline -burst and -input-buffer send their questions
// through a Tap opened so.
func (t *Tap) Open(replay time.Duration) <-chan audio.Frame {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.openLocked(replay)
}

// OpenFrom is Open with the audio captured since from: no sample of the stream
// is older. The ring's newest audio is older than now, by the part of a buffer
// that the microphone still fills, or by more when something held the
// microphone loop up, so a replay counted back from now began that much before
// from. When the ring has nothing since from, the stream starts at from in a
// buffer written later.
func (t *Tap) OpenFrom(from time.Time) <-chan audio.Frame {
	t.mu.Lock()
	defer t.mu.Unlock()
	since := t.end.Sub(from)
	out := t.openLocked(since)
	if since < 0 {
		t.from = from
	}
	return out
}

func (t *Tap) openLocked(replay time.Duration) <-chan audio.Frame {
	t.closeOutLocked()
	out := make(chan audio.Frame, tapQueue)
	t.out = out
	want := min(t.n, int(min(replay, tapRing)/time.Millisecond)*TapRate/1000)
	if want > 0 {
		pcm := make([]int16, want)
		start := (t.pos - want + len(t.ring)) % len(t.ring)
		for i := range want {
			pcm[i] = t.ring[(start+i)%len(t.ring)]
		}
		// In buffers of at most 250 ms, as the microphone delivers.
		const chunk = TapRate / 4
		for off := 0; off < len(pcm); off += chunk {
			t.sendLocked(audio.Frame{PCM: pcm[off:min(off+chunk, len(pcm))], Rate: TapRate, Channels: 1})
		}
	}
	return out
}

// CloseOut ends the open exchange's stream, dropping what it has not read and
// what it has not been sent.
func (t *Tap) CloseOut() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closeOutLocked()
}

func (t *Tap) closeOutLocked() {
	t.stopPacingLocked()
	t.from = time.Time{}
	if t.out == nil {
		return
	}
	for {
		select {
		case <-t.out:
			// Drop a frame the exchange did not take.
		default:
			close(t.out)
			t.out = nil
			return
		}
	}
}

// stopPacingLocked drops the frames not yet sent, and ends their pacer.
func (t *Tap) stopPacingLocked() {
	t.gen++
	if t.pacer != nil {
		t.pacer.Stop()
		t.pacer = nil
	}
	t.pending = nil
}

// Reset empties the ring, and drops the frames not yet sent, at every gate
// closing: audio from before it is never replayed, nor sent after it.
func (t *Tap) Reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.clearLocked()
}

func (t *Tap) clearLocked() {
	clear(t.ring)
	t.pos, t.n, t.last = 0, 0, 0
	t.stopPacingLocked()
}

// Dropped counts the frames dropped because an exchange read too slowly.
func (t *Tap) Dropped() uint64 { return t.dropped.Load() }
