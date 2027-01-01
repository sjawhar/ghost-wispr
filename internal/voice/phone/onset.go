package phone

import (
	"context"
	"fmt"
	"math"
	"sync"
	"time"
)

// The page clock (round 9 of sjawhar/ghost-wispr #361, lane AB,
// INFRA-10431): a plain yes commits a proposal only when Sami began it after
// he heard the end of the program's own clip of it. Both sides of that are
// stamped by the page, on its AudioContext clock: each chunk of microphone
// audio with the time of its first sample, and each play report with the
// time its last frame is audible. No network delay, socket queue or reading
// of the server's clock moves either one, so a steady delay in the capture
// cannot make a yes that overlapped the end look late (Sol's eighth review,
// finding 1). The speech runs of the microphone audio (micSpeech) and the
// words of the program's own speech-to-text (Call.listen) are placed by the
// same stamps.

// pageTime is a time on the page's AudioContext clock: how long after the
// call's audio context began.
type pageTime time.Duration

// pageClockMax bounds a stamp the page sends: a day.
const pageClockMax = 24 * time.Hour

// pageAt is a stamp the page sent, in seconds, and whether it is one: a
// stamp that is no number, negative or past pageClockMax is none.
func pageAt(sec float64) (pageTime, bool) {
	if math.IsNaN(sec) || math.IsInf(sec, 0) || sec < 0 || sec > pageClockMax.Seconds() {
		return 0, false
	}
	return pageTime(sec * float64(time.Second)), true
}

// add is p moved by d.
func (p pageTime) add(d time.Duration) pageTime { return p + pageTime(d) }

// sub is how long after q p is.
func (p pageTime) sub(q pageTime) time.Duration { return time.Duration(p - q) }

// sec is p in seconds, to the microsecond, as the audit writes it.
func (p pageTime) sec() float64 { return math.Round(time.Duration(p).Seconds()*1e6) / 1e6 }

// pageEnd is the audible end E of a clip of the program's, on the page
// clock: the end of its last loud window (speakerLoudDB). The page's play
// reports bound it: lo is the last report before the place of that window's
// end, hi the first at or past it, so E is in (lo, hi]. A yes is timed from
// hi, and speech before the end is looked for from lo (judgeYes): each
// bound errs on the side that sends nothing. ok is false when the reports
// cannot place it.
type pageEnd struct {
	lo, hi pageTime
	ok     bool
}

// micFrameTime is one microphone frame's length: micFrame samples at
// MicRate.
const micFrameTime = time.Second * micFrame / MicRate

// micHang is how long a speech run stays open after its last speech frame:
// a new start inside it continues the run. A word's syllables pause less
// than that, and an echo tail within it joins the run after, which then
// starts too early: the safe direction.
const micHang = 300 * time.Millisecond

// micLookback is how long before the audible end a speech frame keeps a
// plain yes from committing (judgeYes): a short yes that ended just before
// the end may answer a proposal Sami did not hear to its end, and a later
// sound (a cough) must not stand in for it.
const micLookback = time.Second

// micKeep is how long the microphone keeps its frames' stamps and its
// speech runs: an answer is timed only against an end within half of it.
const micKeep = 60 * time.Second

// micGap is the longest the frames that cover a yes's lookback and its
// start may pause (the page sends one each 20 ms): a longer pause means
// audio was lost or held up (a muted page, a stalled network), so the
// program cannot say no speech was in it.
const micGap = 250 * time.Millisecond

// micWalk is how many frames, 1.28 s, a run's start may be walked back.
const micWalk = 64

// micFloorDB is the least level a frame is given: that of digital silence.
const micFloorDB = -90.0

// pageLatencyMax bounds a latency the page reports (Call.Latency): no
// device's is near it, and a larger number would overflow a duration.
const pageLatencyMax = 10 * time.Second

// audioWindow is how long after the audible end of what Sami heard the
// first word of his plain yes must start, on top of the allowance for the
// delay the page's stamps may not show (yesThreshold): it covers the
// frames' quantization (20 ms), the worklet's 20 ms block, the
// speech-to-text's word times, and margin.
const audioWindow = 300 * time.Millisecond

// allowanceFloor is the least allowance A the threshold takes for the
// delay the page's stamps may not show (yesThreshold), whatever the page
// reports: a Bluetooth headset's microphone is about 200 ms behind.
const allowanceFloor = 300 * time.Millisecond

// onsetRule is the speech detector's rule. A frame's level is its RMS in
// dBFS. The noise floor starts at floorStart; outside speech it follows a
// quieter frame at once, and a louder one by at most floorRise a frame.
// Speech begins when startFrames frames in a row are above max(floor +
// startDB, minDB), and its start is walked back over the frames before them
// above floor + walkDB. A run is open to its last speech frame and hang
// after.
type onsetRule struct {
	floorStart, floorRise, startDB, walkDB, minDB float64
	startFrames                                   int
	hang                                          time.Duration
}

// micRule is the rule measured on 9 recorded barge-in runs of three live
// sets: from the start of voicing it fired 215 ms early on the harness's
// clean input, 235 to 15 ms early with -60 dBFS noise and the run's own
// played audio as residual echo 30 dB down, and 715 to 35 ms early with
// that echo 20 dB down; never late in 27 cases.
var micRule = onsetRule{floorStart: -70, floorRise: 0.5, startDB: 12, walkDB: 6, minDB: -50, startFrames: 2, hang: micHang}

// micRun is one speech run: its first frame, walked back, and its last
// speech frame, by their index in the call's microphone stream, and their
// stamps, taken as the run is made and grows (ok false if one had none).
// A run keeps its own place once its frames' stamps are pruned (micKeep):
// a run that began more than micKeep ago and ended since still lies where
// it lay, not everywhere (the live set on dd3bf86, act w3).
type micRun struct {
	start, last     int64
	startAt, lastAt pageTime
	ok              bool
}

// micSpan is a run's first and last speech frame, stamped.
type micSpan struct {
	start, last pageTime
}

// micSpeech is the call's microphone on the page clock: the stamp of each
// frame (the page's stamp of its chunk, and the frame's place in it), and
// its speech runs (onsetRule). A frame with no stamp, or one more than
// micGap after the frame before, breaks the stream: a run never spans it,
// nor is walked back over it.
type micSpeech struct {
	rule onsetRule

	mu     sync.Mutex
	floor  float64
	n      int64 // the frames taken: the next frame's index
	loud   int   // the frames in a row above the speech threshold
	levels [micWalk]float64
	runs   []micRun
	open   bool // the newest run is open (rule.hang)
	// stamps is the stamp of each frame kept, from frame first on (ok
	// false for a frame the page did not stamp); k0 is the first frame
	// since the stream last broke.
	stamps []micStamp
	first  int64
	k0     int64
	// newest is the newest stamp taken, if newestOK: the microphone audio
	// has come through its frame (through).
	newest   pageTime
	newestOK bool
}

// micStamp is one frame's stamp, if it has one, and its level: its RMS in
// full scale, from 0 to 1, which the echo measurement reads (findEcho).
type micStamp struct {
	at  pageTime
	ok  bool
	amp float32
}

// newMicSpeech is a call's microphone, with rule.
func newMicSpeech(rule onsetRule) *micSpeech {
	return &micSpeech{rule: rule, floor: rule.floorStart}
}

// take takes the stream's next frame, pcm, stamped at (none when ok is
// false), and returns its index.
func (m *micSpeech) take(at pageTime, ok bool, pcm []int16) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := m.n
	m.n++
	prev, had := m.stampLocked(k - 1)
	m.stamps = append(m.stamps, micStamp{at: at, ok: ok, amp: micAmp(pcm)})
	if ok && (!m.newestOK || at > m.newest) {
		m.newest, m.newestOK = at, true
	}
	if !ok || !had || at.sub(prev.add(micFrameTime)) > micGap || at < prev {
		m.breakLocked(k)
	}
	if ok {
		m.frameLocked(k, micLevel(pcm))
	}
	m.pruneLocked(at)
	return k
}

// breakLocked starts the stream again at frame k: no run spans the break.
// m.mu is held.
func (m *micSpeech) breakLocked(k int64) {
	m.k0, m.open, m.loud = k, false, 0
}

// frameLocked takes frame k, at level db. m.mu is held.
func (m *micSpeech) frameLocked(k int64, db float64) {
	r := &m.rule
	m.levels[k%micWalk] = db
	above := db > max(m.floor+r.startDB, r.minDB)
	if above {
		m.loud++
	} else {
		m.loud = 0
		m.floor = min(db, m.floor+r.floorRise)
	}
	hang := int64(r.hang / micFrameTime)
	if m.open {
		run := &m.runs[len(m.runs)-1]
		if k-run.last <= hang {
			if above {
				m.extendLocked(run, k)
			}
			return
		}
		m.open = false
	}
	if m.loud < r.startFrames {
		return
	}
	on := k - int64(r.startFrames) + 1
	low := max(m.k0, k-micWalk+1)
	if n := len(m.runs); n > 0 {
		low = max(low, m.runs[n-1].last+1)
	}
	for on > low && m.levels[(on-1)%micWalk] > m.floor+r.walkDB {
		on--
	}
	if n := len(m.runs); n > 0 && on >= m.k0 && on <= m.runs[n-1].last+hang && m.runs[n-1].last >= m.k0 {
		// It began while the run before was still open: it continues it.
		m.extendLocked(&m.runs[n-1], k)
	} else {
		run := micRun{start: on, last: k}
		at, ok1 := m.stampLocked(on)
		last, ok2 := m.stampLocked(k)
		run.startAt, run.lastAt, run.ok = at, last, ok1 && ok2
		m.runs = append(m.runs, run)
	}
	m.open = true
}

// extendLocked has run r end at frame k, and takes k's stamp. m.mu is
// held.
func (m *micSpeech) extendLocked(r *micRun, k int64) {
	last, ok := m.stampLocked(k)
	r.last, r.lastAt, r.ok = k, last, r.ok && ok
}

// stampLocked is frame k's stamp, the start of its 20 ms; false for a
// frame not kept or not stamped. m.mu is held.
func (m *micSpeech) stampLocked(k int64) (pageTime, bool) {
	if k < m.first || k >= m.first+int64(len(m.stamps)) {
		return 0, false
	}
	s := m.stamps[k-m.first]
	return s.at, s.ok
}

// pruneLocked forgets the frames' stamps and the runs older than micKeep
// before at. m.mu is held.
func (m *micSpeech) pruneLocked(at pageTime) {
	old := at.add(-micKeep)
	n := 0
	for n < len(m.stamps)-1 && (!m.stamps[n].ok || m.stamps[n].at < old) {
		n++
	}
	if n > 0 {
		// Slicing leaves the dropped stamps to the next growth of the
		// slice, which copies only those kept.
		m.stamps = m.stamps[n:]
		m.first += int64(n)
	}
	for len(m.runs) > 0 && (!m.open || len(m.runs) > 1) {
		r := m.runs[0]
		if r.ok && r.lastAt.add(micFrameTime) > old || !r.ok && r.last >= m.first {
			break
		}
		m.runs = m.runs[1:]
	}
}

// at is the page time of sample off of frame k: its stamp, and off samples
// at MicRate; false when the frame is not kept or has no stamp.
func (m *micSpeech) at(k int64, off float64) (pageTime, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.stampLocked(k)
	if !ok {
		return 0, false
	}
	return s.add(time.Duration(off * float64(time.Second) / MicRate)), true
}

// spans is the runs kept, stamped, oldest first.
func (m *micSpeech) spans() []micSpan {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]micSpan, 0, len(m.runs))
	for _, r := range m.runs {
		if r.ok {
			out = append(out, micSpan{start: r.startAt, last: r.lastAt})
		}
	}
	return out
}

// speechIn is how many runs have a speech frame in [from, to): a frame is
// its 20 ms from its stamp. A run with no stamp counts, as the program
// cannot tell where it was.
func (m *micSpeech) speechIn(from, to pageTime) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, r := range m.runs {
		if !r.ok || r.startAt < to && r.lastAt.add(micFrameTime) > from {
			n++
		}
	}
	return n
}

// gapIn is why the frames do not cover [from, to] with no pause longer
// than micGap, or "": from from, to each stamped frame's 20 ms in turn,
// to to. A frame with no stamp covers nothing.
func (m *micSpeech) gapIn(from, to pageTime) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	at := from
	for i := range m.stamps {
		s := m.stamps[i]
		if !s.ok {
			continue
		}
		end := s.at.add(micFrameTime)
		if end <= at {
			continue
		}
		if d := s.at.sub(at); d > micGap {
			return fmt.Sprintf("the microphone audio paused for %d ms after %.3f s", d.Milliseconds(), at.sec())
		}
		at = max(at, end)
		if at >= to {
			return ""
		}
	}
	return fmt.Sprintf("the microphone audio has no frame from %.3f s to %.3f s", at.sec(), to.sec())
}

// holeMost is the shortest hole in the microphone frames that fails a
// prompt clip whatever the frames beside it hold: more than a frame and a
// half, so it can hold two whole frames, give or take the stamps' jitter.
// holeFrame is the shortest hole that can hold one frame: a shorter one is
// the stamps' jitter.
const (
	holeMost  = 30 * time.Millisecond
	holeFrame = 10 * time.Millisecond
)

// holeIn is why the microphone frames do not cover [from, to] so closely
// that no speech run can hide in a hole, or "" (Sol's tenth review,
// finding 2: a 200 ms hole wholly inside a clip hid a whole short
// interruption, which gapIn, with its micGap, accepts). The detector
// (onsetRule) finds speech only in rule.startFrames frames in a row above
// its threshold, which is never under rule.minDB: 2 frames, 40 ms. So:
//   - a hole of holeMost or more fails, as it can hold a whole run of 2
//     frames whose frames beside it are quiet;
//   - a hole of one frame (holeFrame or more) fails when a frame beside it
//     is above rule.minDB, as it can hold one frame of a run of 2 whose
//     other frame is then that loud one, alone; a run of 3 frames or more
//     it splits still has 2 loud frames in a row in the stream (take does
//     not break the stream on a hole under micGap), which the detector
//     finds;
//   - a hole of one frame between frames under rule.minDB cannot hold any
//     part of a run, and passes, as a shorter one does.
//
// A run the detector finds elsewhere cannot hide in the largest hole
// accepted, one frame between quiet frames: a run needs 2 frames over
// rule.minDB, and only one fits. A frame with no stamp covers nothing.
func (m *micSpeech) holeIn(from, to pageTime) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	floor := float32(math.Pow(10, m.rule.minDB/20))
	at := from
	var before *micStamp
	for i := range m.stamps {
		s := &m.stamps[i]
		if !s.ok {
			continue
		}
		end := s.at.add(micFrameTime)
		if end <= at {
			before = s
			continue
		}
		d := s.at.sub(at)
		loud := s.amp > floor || before != nil && before.amp > floor
		if d >= holeMost || d >= holeFrame && loud {
			return fmt.Sprintf("the microphone audio has a hole of %d ms after %.3f s", d.Milliseconds(), at.sec())
		}
		at = max(at, end)
		before = s
		if at >= to {
			return ""
		}
	}
	return fmt.Sprintf("the microphone audio has no frame from %.3f s to %.3f s", at.sec(), to.sec())
}

// joined reports whether frames k1 to k2 are each kept and stamped, with
// no break of the stream between them: each stamp at or after the one
// before it, and at most micGap past its 20 ms (take). A word whose start
// and end lie on either side of a break is tied to no time: the program
// cannot tell that its sound was one word (Sol's ninth review, finding 6).
func (m *micSpeech) joined(k1, k2 int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	prev, ok := m.stampLocked(k1)
	if !ok || k2 < k1 {
		return false
	}
	for k := k1 + 1; k <= k2; k++ {
		s, ok := m.stampLocked(k)
		if !ok || s < prev || s.sub(prev.add(micFrameTime)) > micGap {
			return false
		}
		prev = s
	}
	return true
}

// runAt is the start of the earliest stamped speech run with a speech
// frame in [from, to], and whether one has: the program's own onset of
// the speech that holds a word said over that span.
func (m *micSpeech) runAt(from, to pageTime) (pageTime, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.runs {
		if r.ok && r.startAt <= to && r.lastAt.add(micFrameTime) > from {
			return r.startAt, true
		}
	}
	return 0, false
}

// through reports whether the microphone audio came through t: a frame
// stamped at or past t's 20 ms before it was taken.
func (m *micSpeech) through(t pageTime) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.newestOK && m.newest.add(micFrameTime) >= t
}

// waitThrough waits, at most bound, for the microphone audio to come
// through t (through), and reports whether it did.
func (m *micSpeech) waitThrough(ctx context.Context, t pageTime, bound time.Duration) bool {
	deadline := time.Now().Add(bound)
	for !m.through(t) {
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(micFrameTime):
		}
	}
	return true
}

// micLevelAt is one stamped microphone frame's stamp and level (micStamp),
// and whether a speech run holds it.
type micLevelAt struct {
	at     pageTime
	amp    float64
	speech bool
}

// envelope is the level of each stamped frame kept that begins in [from,
// to), oldest first, each marked when a stamped speech run holds it: the
// echo measurement leaves those out, as Sami's speech is no echo (findEcho).
func (m *micSpeech) envelope(from, to pageTime) []micLevelAt {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []micLevelAt
	for _, s := range m.stamps {
		if !s.ok || s.at < from || s.at >= to {
			continue
		}
		l := micLevelAt{at: s.at, amp: float64(s.amp)}
		for _, r := range m.runs {
			if r.ok && s.at >= r.startAt && s.at < r.lastAt.add(micFrameTime) {
				l.speech = true
				break
			}
		}
		out = append(out, l)
	}
	return out
}

// micAmp is pcm's RMS in full scale, from 0 to 1.
func micAmp(pcm []int16) float32 {
	if len(pcm) == 0 {
		return 0
	}
	var sum float64
	for _, v := range pcm {
		sum += float64(v) * float64(v)
	}
	return float32(math.Sqrt(sum/float64(len(pcm))) / 32768)
}

// micLevel is pcm's RMS in dBFS, at least micFloorDB.
func micLevel(pcm []int16) float64 {
	var sum float64
	for _, v := range pcm {
		sum += float64(v) * float64(v)
	}
	return levelDB(sum, len(pcm))
}

// levelDB is the RMS in dBFS of n samples whose squares sum to sum, at
// least micFloorDB.
func levelDB(sum float64, n int) float64 {
	if n == 0 || sum == 0 {
		return micFloorDB
	}
	return max(micFloorDB, 10*math.Log10(sum/float64(n)/(32768*32768)))
}
