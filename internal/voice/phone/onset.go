package phone

import "time"

// The microphone onset (round 7 of sjawhar/ghost-wispr #361, lane C,
// INFRA-10431), as its tests' red run has it: the types its tests use, with
// no detector. The fix times Sami's speech from the page's microphone audio.

// micFrameTime is one microphone frame's length: micFrame samples at
// MicRate.
const micFrameTime = time.Second * micFrame / MicRate

// micHang is how long a speech run stays open after its last speech frame.
const micHang = 300 * time.Millisecond

// micBaseWindow is how long the microphone's clock keeps the arrivals it
// takes its base from.
const micBaseWindow = 30 * time.Second

// onsetRule is the speech detector's rule.
type onsetRule struct {
	floorStart, floorRise, startDB, walkDB, minDB float64
	startFrames                                   int
	hang, baseWindow                              time.Duration
}

// micRule is the detector's rule.
var micRule = onsetRule{floorStart: -70, floorRise: 0.5, startDB: 12, walkDB: 6, minDB: -50, startFrames: 2,
	hang: micHang, baseWindow: micBaseWindow}

// micSpan is a speech run's first speech frame, stamped.
type micSpan struct {
	start time.Time
}

// micVerdict is what the microphone says of a yes: ok when it may commit.
type micVerdict struct {
	ok, early bool
	why       string
}

// micOnset is the call's microphone.
type micOnset struct{}

// newMicOnset is a call's microphone, with rule.
func newMicOnset(onsetRule) *micOnset { return &micOnset{} }

// take takes the frames of one message, which came at at.
func (m *micOnset) take(time.Time, [][]int16) {}

// restart has the stream start again with its next frames.
func (m *micOnset) restart() {}

// spend spends every run so far.
func (m *micOnset) spend() {}

// spans is the runs kept, stamped.
func (m *micOnset) spans() []micSpan { return nil }

// judge times a transcript that came at now against end, with window.
func (m *micOnset) judge(_, _ time.Time, _ time.Duration) micVerdict { return micVerdict{} }
