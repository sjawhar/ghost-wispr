package phone

import (
	"strings"
	"testing"
	"time"
)

// propHeard takes the pending proposal of call c as heard to its end, as
// when the page reported that the program's clip of it played whole
// (Call.clipHeard), and returns it, or false when none waits for an
// answer (in at-once mode, hearing it committed it). The tests that are
// not about the clips build calls with no speech of the program's
// (CallConfig.Speech), which say no proposal.
func propHeard(t *testing.T, c *Call) (heldProposal, bool) {
	t.Helper()
	p, ok := c.cfg.Functions.proposalOf(c.fc.key)
	if !ok {
		t.Fatal("no proposal waits")
	}
	if !p.heard {
		c.clipHeard(p.id, clipProposal, pageEnd{lo: pageTime(time.Second - 10*time.Millisecond), hi: pageTime(time.Second), ok: true})
	}
	return c.cfg.Functions.proposalOf(c.fc.key)
}

// propAnswer has Sami answer the pending proposal of call c with text: the
// engine hears it, and the program's judge (judgeYes, then Call.decide)
// takes it as its speech-to-text would give it, begun 1 s after the end of
// the proposal's clip, heard to its end first (propHeard), on a microphone
// with no other speech.
func propAnswer(t *testing.T, c *Call, conv *fakeConv, text string) {
	t.Helper()
	p, ok := propHeard(t, c)
	if !ok {
		t.Fatal("no proposal waits for an answer")
	}
	propUtter(t, c, conv, text)
	v := propVerdict(&p, text, 2*time.Second)
	c.decide(&p, &v)
}

// propVerdict is judgeYes's verdict on text as Sami's answer to proposal p,
// whose clip ended at 1 s on the page clock, its first word at start, on a
// microphone that sent silence from 0 to 4 s.
func propVerdict(p *heldProposal, text string, start time.Duration) yesVerdict {
	m := newMicSpeech(micRule)
	for k := range int64(200) {
		m.take(pageTime(time.Duration(k)*micFrameTime), true, make([]int16, micFrame))
	}
	e := pageEnd{lo: pageTime(time.Second - 10*time.Millisecond), hi: pageTime(time.Second), ok: true}
	var words []pageWord
	for i, w := range strings.Fields(text) {
		at := pageTime(start + time.Duration(i)*200*time.Millisecond)
		words = append(words, pageWord{text: w, start: at, end: at.add(150 * time.Millisecond), ok: true})
	}
	return judgeYes(m, e, words, 0, true, p.verbs, p.said)
}
