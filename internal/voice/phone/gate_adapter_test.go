package phone

import (
	"context"
	"testing"
	"time"
)

// The class tests' adapter (gate_test.go) for the call before round 9's
// change A+B: the engine says each proposal, and its confirmed delivery is
// Sami hearing it; his yes is the engine's transcript, timed by the speech
// runs of the microphone audio as it came to the server, against the
// page's report of the last loud audio of that speech.

// gateState is nothing on this call.
type gateState struct{} //nolint:unused // the class tests' call embeds it; this call keeps no state in it

// gateOpen builds a case's call.
func gateOpen(t *testing.T, g *gateCall) {
	t.Helper()
	c, err := StartCall(context.Background(), &CallConfig{Voice: &fakeVoice{conv: g.conv}, Functions: g.f, Audit: g.f.cfg.Audit,
		Send: g.send, SessionID: "test", Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	g.c = c
}

// gatePlayed is the page's play report: this call takes no stamp.
func gatePlayed(s *Speaker, gen, frames int64, _ float64) { s.Played(gen, frames) }

// gateMic sends the call a microphone frame: this call stamps it when it
// comes.
func gateMic(c *Call, _ float64, pcm []byte) { c.Mic(pcm) }

// gatePresent has the engine say the proposal: whole and confirmed, or,
// for a clip that stops, 400 ms of it, its delivery unknown.
func gatePresent(t *testing.T, g *gateCall, sentence string) {
	t.Helper()
	gateEngineSays(t, g, sentence, g.clip != gateStops)
}

// gateEnd is the proposal's audible end as this call takes it (audibleEnd),
// on the page clock.
func gateEnd(t *testing.T, g *gateCall) (float64, bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if p, ok := g.f.proposalOf(g.c.fc.key); ok {
			if at, _ := g.c.audibleEnd(&p); !at.IsZero() {
				return at.Sub(g.start).Seconds(), true
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	return 0, false
}

// gateAnswer has Sami say text over [from, to] on the page clock: the
// engine's transcript of it comes delay after the call had the audio
// through to.
func gateAnswer(t *testing.T, g *gateCall, text string, _, to float64, delay time.Duration) {
	t.Helper()
	g.through(to)
	time.Sleep(delay)
	g.conv.hear(text)
}
