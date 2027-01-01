package phone

import (
	"context"
	"testing"
	"time"
)

// The timing tests' adapter (timing_test.go) for the code before round 10,
// the red control: its page reports no audio route, and its play reports
// only when their last frame is audible (Speaker.PlayedAt); a yes is timed
// by yesMargin; an utterance is judged as it is, ended or not; a clip the
// page reported rendered to its end is heard; and no echo is measured.

// timingOpen builds a timing case's call, its program's speech from speech
// and its speech-to-text gateListen's, as gateOpen does. The code before
// this round takes no route report.
func timingOpen(t *testing.T, g *gateCall, speech func(context.Context) (SpeechConn, error), _ bool, _ float64) {
	t.Helper()
	g.listen = &gateListen{g: g}
	c, err := StartCall(context.Background(), &CallConfig{Voice: &fakeVoice{conv: g.conv}, Functions: g.f, Audit: g.f.cfg.Audit,
		Send: g.send, SessionID: "test", Logf: t.Logf, Speech: speech, Listen: g.listen.open})
	if err != nil {
		t.Fatal(err)
	}
	c.StampMic(true)
	g.c = c
}

// timingPlayed is the page's play report: it played frames of generation
// gen, the last of them audible at at.
func timingPlayed(s *Speaker, gen, frames int64, at, _ float64) { s.PlayedAt(gen, frames, &at) }

// timingMove has the page report another audio route: the code before
// this round takes none.
func timingMove(*Call) {}

// timingRouted routes a proposal's clip: the code before this round has
// no routes.
func timingRouted(*testing.T, *Call, string) {}

// timingThreshold is how long after the prompt's audible end a plain yes
// must begin with the input latency of route r (yesMargin).
func timingThreshold(r timingRoute) time.Duration { return yesMargin(r.input, r.input >= 0) }

// timingJudge judges words as the answer to timingPrompt, whose audible
// end is e, with the input latency of route r and m the microphone
// (judgeYes): the code before this round cannot tell an utterance the
// stream did not end.
func timingJudge(m *micSpeech, e pageEnd, words []pageWord, _ bool, r timingRoute) (answerKind, string) {
	v := judgeYes(m, e, words, r.input, r.input >= 0, nil, timingPrompt)
	return v.kind, v.why
}

// timingRace has call c take the utterance words with during run between
// its look at whether the prompt was heard and its hold of the utterance.
// The code before this round has no hook there: this takes the utterance
// in its onUtterance's own steps, that look and that hold, with during
// between them.
func timingRace(c *Call, words []pageWord, during func()) {
	u := utterance{words: words}
	p, ok := c.cfg.Functions.proposalOf(c.fc.key)
	if ok && (!p.heard || p.asking) {
		during()
		c.mu.Lock()
		c.utters = append(c.utters, heldUtterance{act: p.id, u: u})
		c.mu.Unlock()
		return
	}
	during()
	c.onUtterance(u)
}

// timingReceipt is the receipt of the audio at a place in a speaker's
// play order: the code before this round took the report that the page
// rendered it as the receipt.
func timingReceipt(context.Context, *Speaker, int64, time.Duration) error { return nil }

// timingFindEcho finds no echo: the code before this round measures none.
func timingFindEcho([]float64, pageTime, []timingLevel) (time.Duration, bool) { return 0, false }
