package phone

import (
	"fmt"
	"math"
	"sync"
	"time"
)

// The microphone onset (round 7 of sjawhar/ghost-wispr #361, lane C,
// INFRA-10431): a plain yes commits a proposal only when Sami began it
// after he heard the proposal's last loud audio. The engine's word that he
// began to speak (UserSpeechStarted) came 178 to 476 ms after the start of
// his voice over 9 recorded barge-in runs of three live sets, with no bound
// when the network or the engine stalls (Sol's seventh review), so it
// decides nothing: the program times his speech from the page's microphone
// audio itself (micOnset), and compares it with the page's own report of
// when it played that audio (Speaker.audibleAt), both on the server's
// clock.

// micFrameTime is one microphone frame's length: micFrame samples at
// MicRate.
const micFrameTime = time.Second * micFrame / MicRate

// micHang is how long a speech run stays open after its last speech frame:
// a new start inside it continues the run. A word's syllables pause less
// than that, and an echo tail within it joins the run after, which then
// starts too early: the safe direction.
const micHang = 300 * time.Millisecond

// micLookback is how long before the audible end a speech run still counts
// against a yes (micOnset.judge): a short yes that ended just before the
// end counts, so a later run (a cough) cannot stand in for it. Deepgram's
// report of a start came at most 476 ms after it over 9 barge-in runs: a
// yes that ended more than 1 s before the end would have cut the proposal,
// which Sami then never heard, unless the report was more than about 1.2 s
// late. An echo run that ends inside it makes the program ask again: the
// safe direction.
const micLookback = time.Second

// micBaseWindow is how long the microphone's clock keeps the arrivals it
// takes its base from (micOnset).
const micBaseWindow = 30 * time.Second

// micKeep is how long the microphone keeps its speech runs and the pauses
// in its arrivals: a yes is timed only against an end within half of it.
const micKeep = 60 * time.Second

// micGap is the longest the page's microphone audio may pause between two
// messages (the page sends one each 20 ms): a longer pause means audio was
// lost or held up (a muted or silent page, a stalled network), so a yes
// timed over it asks again.
const micGap = 250 * time.Millisecond

// micWalk is how many frames, 1.28 s, a run's start may be walked back.
const micWalk = 64

// micFloorDB is the least level a frame is given: that of digital silence.
const micFloorDB = -90.0

// pageLatencyMax bounds a latency the page reports (Call.Latency): no
// device's is near it, and a larger number would overflow a duration.
const pageLatencyMax = 10 * time.Second

// audioWindow is how long after the audible end of a proposal, or of the
// line that asked again, the microphone's speech run must begin for a plain
// yes to commit it, before the input latency the page reports
// (Call.audioWindow): it covers the frames' quantization (20 ms), the
// worklet's 20 ms block, a Bluetooth headset microphone's input latency (up
// to about 200 ms), and margin.
const audioWindow = 300 * time.Millisecond

// inputLatencyCap bounds the input latency the page reports that the audio
// window adds.
const inputLatencyCap = 300 * time.Millisecond

// onsetRule is the speech detector's rule. A frame's level is its RMS in
// dBFS. The noise floor starts at floorStart; outside speech it follows a
// quieter frame at once, and a louder one by at most floorRise a frame.
// Speech begins when startFrames frames in a row are above max(floor +
// startDB, minDB), and its start is walked back over the frames before them
// above floor + walkDB. A run is open to its last speech frame and hang
// after. The clock takes its base over baseWindow (micOnset).
type onsetRule struct {
	floorStart, floorRise, startDB, walkDB, minDB float64
	startFrames                                   int
	hang, baseWindow                              time.Duration
}

// micRule is the rule measured on 9 recorded barge-in runs of three live
// sets: from the start of voicing it fired 215 ms early on the harness's
// clean input, 235 to 15 ms early with -60 dBFS noise and the run's own
// played audio as residual echo 30 dB down, and 715 to 35 ms early with
// that echo 20 dB down; never late in 27 cases.
var micRule = onsetRule{floorStart: -70, floorRise: 0.5, startDB: 12, walkDB: 6, minDB: -50, startFrames: 2,
	hang: micHang, baseWindow: micBaseWindow}

// micRun is one speech run: its first frame, walked back, and its last
// speech frame, by their index in the call's microphone stream.
type micRun struct {
	id          int64
	start, last int64
}

// micSpan is a run's first and last speech frame, stamped.
type micSpan struct {
	start, last time.Time
}

// micOffset is one message's arrival, and that arrival less the length of
// the stream up to its end: when the stream would have begun, had each
// frame come as soon as it was whole.
type micOffset struct {
	at, off time.Time
}

// micVerdict is what the microphone says of a yes timed against an audible
// end (micOnset.judge): ok when it may commit, else why not; the runs it
// counted, and the first one's start. early is set when it may not commit
// only because its one run began inside the window, at or after the end:
// a yes begun too early, not the echo of what ended there.
type micVerdict struct {
	ok, early bool
	why       string
	runs      int
	start     time.Time
}

// micOnset is the call's microphone: its speech runs (onsetRule), and the
// clock that stamps them. Frame k of the stream is stamped base + k × 20 ms,
// the start of its 20 ms, where base is the least of each message's
// arrival less the length of the stream up to its end, over the messages of
// the last baseWindow: a frame comes once it is whole, so a stamp is its
// frame's start plus the least delay of those messages (the audio window
// holds that, Call.windowLocked). A network stall that
// brings frames late, in a burst, leaves their stamps at their place in the
// stream, so it never makes an onset look later, and samples the page
// dropped make the stamps after them earlier, the safe direction. Runs keep
// their frames' indexes, and are stamped when read. Its clock is the
// server's (time.Now), as are the page's play reports (Speaker.audibleAt)
// and the engine's events. When the page stopped sending for a while
// (restart), the stream starts again, on a clock of its own.
type micOnset struct {
	rule onsetRule

	mu     sync.Mutex
	floor  float64
	n      int64 // the frames taken: the next frame's index
	loud   int   // the frames in a row above the speech threshold
	levels [micWalk]float64
	runs   []micRun
	open   bool  // the newest run is open (rule.hang)
	ids    int64 // the newest run's id
	spent  int64 // the newest run a transcript spent (spend)
	// offsets is the arrivals the base is taken from, their offsets
	// rising; arrived is the newest message's arrival, and gaps each
	// arrival more than micGap after the one before. k0 is the first frame
	// of the stream since it last started, and fresh is set once it is to
	// start again (restart).
	offsets []micOffset
	arrived time.Time
	gaps    []time.Time
	k0      int64
	fresh   bool
}

// newMicOnset is a call's microphone, with rule.
func newMicOnset(rule onsetRule) *micOnset {
	return &micOnset{rule: rule, floor: rule.floorStart}
}

// take takes the frames of one message of the page's microphone audio,
// which came at at: a message too short for a frame has none.
func (m *micOnset) take(at time.Time, frames [][]int16) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.arrived.IsZero() && at.Sub(m.arrived) > micGap {
		m.gaps = append(m.gaps, at)
	}
	m.arrived = at
	if m.fresh && len(frames) > 0 {
		m.fresh = false
		m.k0, m.offsets, m.runs, m.open, m.loud = m.n, nil, nil, false, 0
		m.floor, m.spent = m.rule.floorStart, m.ids
	}
	for _, pcm := range frames {
		m.frameLocked(micLevel(pcm))
	}
	if len(frames) > 0 {
		off := at.Add(-time.Duration(m.n) * micFrameTime)
		for len(m.offsets) > 0 && !m.offsets[len(m.offsets)-1].off.Before(off) {
			m.offsets = m.offsets[:len(m.offsets)-1]
		}
		m.offsets = append(m.offsets, micOffset{at: at, off: off})
	}
	for len(m.offsets) > 1 && at.Sub(m.offsets[0].at) > m.rule.baseWindow {
		m.offsets = m.offsets[1:]
	}
	m.pruneLocked(at)
}

// frameLocked takes the stream's next frame, at level db. m.mu is held.
func (m *micOnset) frameLocked(db float64) {
	r := &m.rule
	k := m.n
	m.n++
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
				run.last = k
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
	if n := len(m.runs); n > 0 && on <= m.runs[n-1].last+hang {
		// It began while the run before was still open: it continues it.
		m.runs[n-1].last = k
	} else {
		m.ids++
		m.runs = append(m.runs, micRun{id: m.ids, start: on, last: k})
	}
	m.open = true
}

// stampLocked is frame k's stamp, the start of its 20 ms, k0 or later.
// m.mu is held, and a frame was taken (offsets).
func (m *micOnset) stampLocked(k int64) time.Time {
	return m.offsets[0].off.Add(time.Duration(k) * micFrameTime)
}

// pruneLocked forgets the runs and the pauses older than micKeep. m.mu is
// held.
func (m *micOnset) pruneLocked(at time.Time) {
	old := at.Add(-micKeep)
	for len(m.gaps) > 0 && m.gaps[0].Before(old) {
		m.gaps = m.gaps[1:]
	}
	if len(m.offsets) == 0 {
		return
	}
	for len(m.runs) > 0 && (!m.open || len(m.runs) > 1) && m.stampLocked(m.runs[0].last).Before(old) {
		m.runs = m.runs[1:]
	}
}

// restart has the stream start again with its next frames, on a clock of
// its own: the page sent no audio while Sami muted it, so the frames after
// came later than their place in the stream says (Call.Mute). The runs so
// far are forgotten.
func (m *micOnset) restart() {
	m.mu.Lock()
	m.fresh = true
	m.mu.Unlock()
}

// spend spends every run so far, open or not: one transcript uses them,
// and the next looks only at later runs.
func (m *micOnset) spend() {
	m.mu.Lock()
	m.spent = m.ids
	m.mu.Unlock()
}

// spans is the runs kept, stamped, oldest first.
func (m *micOnset) spans() []micSpan {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]micSpan, 0, len(m.runs))
	if len(m.offsets) == 0 {
		return out
	}
	for _, r := range m.runs {
		out = append(out, micSpan{start: m.stampLocked(r.start), last: m.stampLocked(r.last)})
	}
	return out
}

// judge times a transcript that came at now against end, the audible end
// of what it answers, with window, the audio window. Of the runs no
// transcript spent, it counts those with a speech frame at or after
// micLookback before end. A plain yes may commit only when there is exactly
// one, it begins window after end, and the stream has frames over all of
// [end, now]: it began by end, its messages kept coming with no pause
// longer than micGap after end, and the last came within micGap before now.
// A zero end counts every run not spent, and decides nothing.
func (m *micOnset) judge(end, now time.Time, window time.Duration) micVerdict {
	m.mu.Lock()
	defer m.mu.Unlock()
	var v micVerdict
	if len(m.offsets) > 0 {
		from := end.Add(-micLookback)
		for _, r := range m.runs {
			if r.id <= m.spent || (!end.IsZero() && !m.stampLocked(r.last).Add(micFrameTime).After(from)) {
				continue
			}
			if v.runs == 0 {
				v.start = m.stampLocked(r.start)
			}
			v.runs++
		}
	}
	switch {
	case end.IsZero():
	case len(m.offsets) == 0:
		v.why = "no microphone audio came"
	case m.fresh:
		v.why = "no microphone audio came since Sami unmuted"
	case m.stampLocked(m.k0).After(end):
		v.why = "the microphone audio began after the end"
	case end.Before(now.Add(-micKeep / 2)):
		v.why = "the end is older than the microphone's history"
	case now.Sub(m.arrived) > micGap:
		v.why = fmt.Sprintf("no microphone audio came in the %d ms before the words", now.Sub(m.arrived).Milliseconds())
	case m.gapAfterLocked(end):
		v.why = fmt.Sprintf("the microphone audio paused for more than %d ms after the end", micGap.Milliseconds())
	case v.runs == 0:
		v.why = "no speech in the microphone audio near the end"
	case v.runs > 1:
		v.why = fmt.Sprintf("%d speech runs in the microphone audio near the end", v.runs)
	case v.start.Before(end):
		v.why = fmt.Sprintf("the speech began %d ms before the end", end.Sub(v.start).Milliseconds())
	case v.start.Before(end.Add(window)):
		v.early = true
		v.why = fmt.Sprintf("the speech began %d ms after the end, inside the %d ms window", v.start.Sub(end).Milliseconds(), window.Milliseconds())
	default:
		v.ok = true
	}
	return v
}

// gapAfterLocked reports whether the messages paused for more than micGap
// in a pause that ended after end. m.mu is held.
func (m *micOnset) gapAfterLocked(end time.Time) bool {
	for _, g := range m.gaps {
		if g.After(end) {
			return true
		}
	}
	return false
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
