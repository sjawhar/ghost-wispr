package phone

import (
	"context"
	"testing"
	"time"
)

// The timing tests' adapter (timing_test.go) for this round's call: the
// page reports its audio route (Call.Route), and its play reports carry
// when it made them (Speaker.Report); a yes is timed by the threshold of
// the decided rule (thresholdOf); an utterance the stream did not end is
// marked so (utterance.unended); a prompt clip is heard only once the
// page's clock passed its last frame (Speaker.heardThrough); and the echo
// of a clip is found in the microphone's levels (findEcho).

// timingOpen builds a timing case's call, its program's speech from speech
// and its speech-to-text gateListen's, as gateOpen does. When route is
// set, its page reports a live audio route at the start, with the output
// latency out (seconds; none when 0); else it reports none.
func timingOpen(t *testing.T, g *gateCall, speech func(context.Context) (SpeechConn, error), route bool, out float64) {
	t.Helper()
	g.listen = &gateListen{g: g}
	c, err := StartCall(context.Background(), &CallConfig{Voice: &fakeVoice{conv: g.conv}, Functions: g.f, Audit: g.f.cfg.Audit,
		Send: g.send, SessionID: "test", Logf: t.Logf, Speech: speech, Listen: g.listen.open})
	if err != nil {
		t.Fatal(err)
	}
	c.StampMic(true)
	if route {
		r := &routeReport{InputID: "mic", InputLabel: "Test microphone", OutputLabel: "Test speaker", Live: true}
		if out > 0 {
			r.Output = &out
		}
		c.Route(r)
	}
	g.c = c
}

// timingPlayed is the page's play report: it rendered frames of generation
// gen, made at now on its clock, the last of them audible at at.
func timingPlayed(s *Speaker, gen, frames int64, at, now float64) { s.Report(gen, frames, &at, &now) }

// timingMove has the page report that its audio route changed: its output
// is now a Bluetooth headset.
func timingMove(c *Call) {
	c.Route(&routeReport{InputID: "mic", InputLabel: "Test microphone", OutputLabel: "Test headset (Bluetooth)", Live: true})
}

// timingRouted has the page of call c report a live audio route, and the
// clip of proposal id come up to play on it (Functions.routeStart), as
// present has it: a call with no speech of the program's says no proposal.
func timingRouted(t *testing.T, c *Call, id string) {
	t.Helper()
	c.Route(&routeReport{InputID: "mic", Live: true})
	if line := c.cfg.Functions.routeStart(c.fc.key, id); line != "" {
		t.Fatalf("the proposal's clip came up to play on no route: %s", line)
	}
}

// timingRouteOf is route r as the call holds it, and the echo it shows.
func timingRouteOf(r timingRoute) (pageRoute, echoFound) {
	p := pageRoute{bluetooth: r.bluetooth, live: true}
	p.input, p.inputOK = max(r.input, 0), r.input >= 0
	p.base, p.baseOK = max(r.base, 0), r.base >= 0
	p.output, p.outputOK = max(r.out, 0), r.out >= 0
	e := echoFound{why: "no echo"}
	if r.echo >= 0 {
		e = echoFound{ok: true, lag: r.echo, peak: 1, margin: 1}
	}
	return p, e
}

// timingThreshold is how long after the prompt's audible end a plain yes
// must begin on route r (thresholdOf).
func timingThreshold(r timingRoute) time.Duration {
	p, e := timingRouteOf(r)
	return thresholdOf(p, e).t
}

// timingJudge judges words, an utterance of the program's speech-to-text
// (one the stream did not end when unended), as the answer to
// timingPrompt, whose audible end is e, on route r, with m the microphone
// (judgeYes).
func timingJudge(m *micSpeech, e pageEnd, words []pageWord, unended bool, r timingRoute) (answerKind, string) {
	p, echo := timingRouteOf(r)
	v := judgeYes(m, e, utterance{words: words, unended: unended}, thresholdOf(p, echo), nil, timingPrompt)
	return v.kind, v.why
}

// timingRace has call c take the utterance words (Call.onUtterance), with
// during run between its look at whether the prompt was heard and its
// hold of the utterance (Call.holdHook): the race of Sol's ninth review,
// finding 9.
func timingRace(c *Call, words []pageWord, during func()) {
	c.holdHook = during
	c.onUtterance(utterance{words: words})
	c.holdHook = nil
}

// timingReceipt waits until the page's reports show that the audio at pos
// in speaker s's play order could be heard, at most bound past its audible
// time (Speaker.heardThrough), and returns why not. The clip's stream is
// the one that plays when it is called.
func timingReceipt(ctx context.Context, s *Speaker, pos int64, bound time.Duration) error {
	s.mu.Lock()
	rec := streamRecord{gen: s.gen, drops: s.drops, ok: true}
	s.mu.Unlock()
	_, err := s.heardThrough(ctx, pos, 0, bound, &rec)
	return err
}

// timingFindEcho finds the echo of a signal whose level each echoHop is
// env, its first hop rendered at at, in mic, the microphone's stamped
// levels: the loop delay, and whether it is found (findEcho).
func timingFindEcho(env []float64, at pageTime, mic []timingLevel) (time.Duration, bool) {
	levels := make([]micLevelAt, len(mic))
	for i, l := range mic {
		levels[i] = micLevelAt(l)
	}
	f := findEcho(echoRef{at: at, env: env}, levels)
	return f.lag, f.ok
}
