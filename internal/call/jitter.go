package call

import "time"

// JitterLimit is the most audio a jitter buffer holds, from its read position
// to the end of its newest frame: beyond it the oldest audio goes. More delay
// would break the call's 400 ms delay bound (spec, "Limits").
const JitterLimit = 300 * time.Millisecond

// DefaultJitterTarget is the jitter target when the setting
// call.jitter_target_ms gives none: 80 ms, the spec's first value, until
// check c-link measures the link.
const DefaultJitterTarget = 80 * time.Millisecond

// JitterStats counts what a jitter buffer did with the frames it was given
// and the samples read from it.
type JitterStats struct {
	Frames   uint64 // frames taken in
	Refused  uint64 // frames of another length than the stream's 20 ms: not taken
	Late     uint64 // frames that came after their time had played: not taken
	Repeated uint64 // frames the buffer held already: not taken
	Restarts uint64 // frames so far from the ones held, ahead or behind, that the buffer started again from them
	// Dropped counts the audio dropped unplayed, oldest first, in whole
	// frames: DroppedSamples over a frame's samples. Audio goes beyond
	// JitterLimit, and beyond the target and a frame when playback starts.
	// At the bound each new frame trims a few samples of the frame being
	// read, so a trim drops part of a frame, and DroppedSamples is the exact
	// amount. The times of frames that never came, dropped with them, are no
	// audio and count in neither.
	Dropped, DroppedSamples uint64
	// Missing counts the frame times played as silence because their frame
	// had not come; Underruns the times the buffer ran empty while playing
	// and went back to waiting to start.
	Missing, Underruns uint64
	// Played counts the samples read while playing, the silence of missing
	// frames included; Waited the samples of silence read while waiting for
	// playback to start.
	Played, Waited uint64
}

// JitterBuffer holds the 20 ms frames of one stream of the link in sequence
// order, so that playback can run on the player's clock while the frames come
// with the network's delays. Its target is how long each frame waits from its
// arrival to its playback: playback starts once the buffer holds its target
// and a frame, and from no more than that, so that the frame that came last
// waits the target, and so does each frame after it while the clocks agree.
// A frame up to the target late then still plays in its time, so a target at
// the 99.9th percentile of the delay's change leaves 0.1 % of frames late. It
// waits so before its first frame, and again each time it runs empty. A burst
// that brings more by then, as the frames a stall of the link held back, has
// its oldest audio dropped down to the target and a frame: started from all
// of it, playback would run that much late until the drift control, at
// 500 ppm, won it back. It holds at most JitterLimit, and drops the oldest
// audio beyond it. A frame that has not come by its time plays as silence; a
// frame that comes after its time, or that it holds already, is not taken;
// each is counted (JitterStats). It reads any number of samples at a time, as
// a resampler takes them. It is not safe for concurrent use: the caller locks
// around it.
type JitterBuffer struct {
	frame         int   // samples in one frame
	rate          int   // samples a second
	target, limit int64 // in samples
	// pcm holds the frames in slots, frame samples each; frameOf is the
	// number of the frame each slot holds, or -1. Frame numbers count from
	// the frame the buffer last started from, at 0, in sequence order.
	pcm     []int16
	frameOf []int64
	started bool // a frame has come since the last start
	playing bool // playback started, and the buffer has not run empty since
	// newestSeq is the sequence number of the newest frame taken, and
	// newestN its frame number: another frame's number is found from its
	// sequence number's distance to it, modulo 2^32.
	newestSeq uint32
	newestN   int64
	// read is the read position and end the end of the newest frame, in
	// samples from frame 0's start; the depth is end - read.
	read, end int64
	stats     JitterStats
}

// NewJitterBuffer returns a buffer for a stream of frame samples a frame at
// rate samples a second, as 480 at 24 kHz for the call mix, whose frames each
// wait target. A target of 0 or less is DefaultJitterTarget; one under a
// frame is a frame, and one over JitterLimit less two frames is that, so that
// the buffer can hold its target and a frame without dropping audio.
func NewJitterBuffer(rate, frame int, target time.Duration) *JitterBuffer {
	if target <= 0 {
		target = DefaultJitterTarget
	}
	b := &JitterBuffer{frame: frame, rate: rate, limit: samplesIn(JitterLimit, rate)}
	b.target = min(max(samplesIn(target, rate), int64(frame)), b.limit-2*int64(frame))
	// Held audio spans at most the limit from a read position inside a frame:
	// the frames it touches, and one more that a frame ahead of them lands in
	// before the oldest are dropped.
	slots := int((b.limit+int64(frame)-1)/int64(frame)) + 2
	b.pcm = make([]int16, slots*frame)
	b.frameOf = make([]int64, slots)
	for i := range b.frameOf {
		b.frameOf[i] = -1
	}
	return b
}

func samplesIn(d time.Duration, rate int) int64 {
	return int64(d) * int64(rate) / int64(time.Second)
}

// Target is how long each frame waits from its arrival to its playback:
// playback starts once the buffer holds the target and a frame.
func (b *JitterBuffer) Target() time.Duration { return b.duration(b.target) }

// MeanTarget is the mean depth a drift control holds for the buffer
// (DriftControl): the target and half a frame. Between one frame's arrival
// and the next, playback takes the depth down by a frame, from the target and
// a frame to the target, so each frame waits the target, as at the start.
func (b *JitterBuffer) MeanTarget() time.Duration {
	return b.duration(b.target + int64(b.frame)/2)
}

// Depth is how much audio the buffer holds from its read position to the end
// of its newest frame, the times of frames that have not come included.
func (b *JitterBuffer) Depth() time.Duration { return b.duration(b.end - b.read) }

func (b *JitterBuffer) duration(samples int64) time.Duration {
	return time.Duration(samples * int64(time.Second) / int64(b.rate))
}

// Playing reports whether the buffer plays its frames: it reached its target
// depth and has not run empty since.
func (b *JitterBuffer) Playing() bool { return b.playing }

// Stats returns the counts so far.
func (b *JitterBuffer) Stats() JitterStats { return b.stats }

// Push takes the frame seq, its samples copied, so the caller may reuse pcm.
// It refuses a frame of another length, a frame whose time has played, and a
// frame it holds already. A frame further from the frames held than the
// buffer can hold, ahead or behind, as from a sender that started again,
// starts the buffer again from it.
func (b *JitterBuffer) Push(seq uint32, pcm []int16) {
	if len(pcm) != b.frame {
		b.stats.Refused++
		return
	}
	if !b.started {
		b.restart(seq)
	}
	frame := int64(b.frame)
	n := b.newestN + int64(int32(seq-b.newestSeq))
	start := n * frame
	if start+frame <= b.read-b.limit || start >= b.end+b.limit {
		b.stats.Restarts++
		b.restart(seq)
		n, start = 0, 0
	}
	if !b.playing && b.read == b.end && start > b.read {
		// Waiting with nothing held: playback starts at this frame, not at
		// the times of frames lost before it.
		b.read, b.end = start, start
	}
	switch {
	case start < b.read:
		b.stats.Late++
		return
	case b.frameOf[b.slot(n)] == n:
		b.stats.Repeated++
		return
	}
	if end := max(b.end, start+frame); end-b.read > b.limit {
		b.drop(end - b.limit)
	}
	s := b.slot(n)
	copy(b.pcm[s*b.frame:(s+1)*b.frame], pcm)
	b.frameOf[s] = n
	b.stats.Frames++
	if n > b.newestN {
		b.newestN, b.newestSeq = n, seq
	}
	b.end = max(b.end, start+frame)
}

// restart empties the buffer and numbers seq as frame 0, waiting for
// playback to start.
func (b *JitterBuffer) restart(seq uint32) {
	for i := range b.frameOf {
		b.frameOf[i] = -1
	}
	b.started, b.playing = true, false
	b.newestSeq, b.newestN = seq, 0
	b.read, b.end = 0, 0
}

// drop moves the read position to to, counting the samples of audio it
// passes unplayed: the part of each frame held that lies before to, and not
// the times of frames that never came.
func (b *JitterBuffer) drop(to int64) {
	frame := int64(b.frame)
	for n := b.read / frame; n*frame < to; n++ {
		if b.held(n) {
			b.stats.DroppedSamples += uint64(min(to, (n+1)*frame) - max(b.read, n*frame))
		}
	}
	b.read = to
	b.stats.Dropped = b.stats.DroppedSamples / uint64(frame)
}

func (b *JitterBuffer) slot(n int64) int { return int(n % int64(len(b.frameOf))) }

func (b *JitterBuffer) held(n int64) bool { return n >= 0 && b.frameOf[b.slot(n)] == n }

// Read fills dst with the next len(dst) samples: the frames' audio in
// sequence order, silence for a frame that has not come by its time, and
// silence until the buffer holds its target and a frame, which moves nothing.
// Playback starts with that much held: the oldest audio beyond it goes. A
// buffer that runs empty while playing waits so again.
func (b *JitterBuffer) Read(dst []int16) {
	frame := int64(b.frame)
	for i := 0; i < len(dst); {
		if !b.playing {
			start := b.target + frame
			if !b.started || b.end-b.read < start {
				clear(dst[i:])
				b.stats.Waited += uint64(len(dst) - i)
				return
			}
			if over := b.end - b.read - start; over > 0 {
				b.drop(b.read + over)
			}
			b.playing = true
		}
		if b.read >= b.end {
			b.playing = false
			b.stats.Underruns++
			continue
		}
		n, off := b.read/frame, b.read%frame
		k := int(min(int64(len(dst)-i), frame-off, b.end-b.read))
		if b.held(n) {
			s := b.slot(n)*b.frame + int(off)
			copy(dst[i:i+k], b.pcm[s:s+k])
		} else {
			clear(dst[i : i+k])
			if off == 0 {
				b.stats.Missing++
			}
		}
		i += k
		b.read += int64(k)
		b.stats.Played += uint64(k)
	}
}
