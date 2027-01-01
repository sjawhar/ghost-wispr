package phone

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// The timing class tests (round 10 of #361, INFRA-10431): Sol's ninth
// review, findings 1, 2, 3, 4, 5, 6, 8 and 9. A harness case is one call on
// a stand-in Dispatch whose page renders the call's audio on its own clock
// (the page clock: seconds since the call began) and reports what it
// rendered (timingPage), whose microphone sends Sami's audio stamped on
// that clock, with the echo of what the page rendered when a case sets one
// (timingMic), and whose fake Aura says each proposal in a clip a case sets
// (timingTalk); Sami's words come from the fake speech-to-text of the gate
// tests (gateListen). A model case calls the yes judge and the threshold
// with a microphone it builds. The call is built and read through
// timing_adapter_test.go, so that the same cases run on the code before
// this round (the red control).

// timingPrompt is the prompt the model cases answer.
const timingPrompt = "Proposal one. Answer the hosted query service ask with option two."

// timingModes is both post modes.
var timingModes = []PostMode{PostConfirm, PostAtOnce}

// timingRoute is an audio route as the threshold takes it: the input, base
// and output latencies the page reports, the loop delay the echo of the
// prompt's clip showed in its microphone audio (each negative for none),
// and whether its output is a Bluetooth device.
type timingRoute struct {
	input, base, out, echo time.Duration
	bluetooth              bool
}

// timingNone is a route that reports no latency and shows no echo.
var timingNone = timingRoute{input: -1, base: -1, out: -1, echo: -1}

// timingRule is the threshold rule the coordinator decided for Sol's ninth
// review, finding 4, with M for Sol's tenth review, finding 3, as these
// tests state it: T = 300 ms + A + W, with A the largest of 300 ms, the
// reported input latency plus M, and the echo's delay past the reported
// base and output latencies plus 20 ms; M 300 ms when the page reports no
// output latency, else 0; and W the reported output latency for a
// Bluetooth output or one over 300 ms.
func timingRule(r timingRoute) (t, a, w time.Duration) {
	const ms = time.Millisecond
	a = 300 * ms
	m := time.Duration(0)
	if r.out < 0 {
		m = 300 * ms
	}
	if r.input >= 0 {
		a = max(a, r.input+m)
	}
	if r.echo >= 0 {
		a = max(a, r.echo-max(r.base, 0)-max(r.out, 0)+20*ms)
	}
	if r.out >= 0 && (r.bluetooth || r.out > 300*ms) {
		w = r.out
	}
	return 300*ms + a + w, a, w
}

// timingLevel is one stamped microphone frame's level, in full scale, and
// whether a speech run holds it.
type timingLevel struct {
	at     pageTime
	amp    float64
	speech bool
}

// timingTone is sample k of the proposal's clip in the harness: a 200 Hz
// tone whose level rises and falls as a voice's syllables do, never below
// -40 dBFS, so that each window of it is loud and its echo has a shape to
// find (a steady tone's has none).
func timingTone(k int) int16 {
	at := float64(k) / SpeakerRate
	level := 0.55 + 0.25*math.Sin(2*math.Pi*3.1*at) + 0.2*math.Sin(2*math.Pi*7.3*at+1)
	return int16(4634 * level * math.Sin(2*math.Pi*200*at))
}

// timingTalk is the fake Aura of a harness case: each text is gateClipLen
// of timingTone, 100 ms a message, after delay. zero makes each sample
// zero: a clip with no audible end (Sol's ninth review, finding 1). With
// stuckAfter set, it sends that many messages and then nothing more,
// returning only when its ctx ends: a socket that keeps warning and never
// flushes (Sol's tenth review, finding 8).
type timingTalk struct {
	zero       bool
	delay      time.Duration
	stuckAfter int
}

func (s *timingTalk) open(context.Context) (SpeechConn, error) { return s, nil }

func (s *timingTalk) Speak(ctx context.Context, _ string, emit func([]byte) error) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(s.delay):
	}
	n := int(gateClipLen.Seconds() * SpeakerRate)
	chunk := SpeakerRate / 10
	sent := 0
	for k := 0; k < n; k += chunk {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.stuckAfter > 0 && sent == s.stuckAfter {
			<-ctx.Done()
			return ctx.Err()
		}
		pcm := make([]byte, 2*chunk)
		if !s.zero {
			for i := range chunk {
				binary.LittleEndian.PutUint16(pcm[2*i:], uint16(timingTone(k+i)))
			}
		}
		if err := emit(pcm); err != nil {
			return err
		}
		sent++
	}
	return nil
}

func (*timingTalk) Close() error { return nil }

// timingSetup is a harness case: its post mode; its fake Aura; whether its
// page reports an audio route at the start; the output latency its page
// reports and adds to its audible stamps (seconds, 0 for none); the loop
// delay of the echo of the page's audio in its microphone (0 for none);
// its outcome lines (silent when nil); and the page's faults: it stops,
// neither rendering nor reporting again (its audio context suspended),
// stopAfter after it rendered the proposal's last loud frame; and it stops
// rendering, its reports still coming, once it rendered freezeAt seconds of
// the proposal's loud audio, for freezeFor (for ever when 0).
type timingSetup struct {
	mode      PostMode
	talk      *timingTalk
	route     bool
	out       float64
	echo      time.Duration
	outcomes  *Outcomes
	stopAfter time.Duration
	freezeAt  float64
	freezeFor time.Duration
}

// timingCall is a harness case's call: gateCall's, with the stand-in
// Dispatch, the page and the microphone of the case.
type timingCall struct {
	*gateCall
	st *standIn
	pg *timingPage
	mc *timingMic
}

// timingStart opens a harness case's call, starts its page and its
// microphone, and stops them when the test ends. A committed write waits
// 500 ms in at-once mode.
func timingStart(t *testing.T, s *timingSetup) *timingCall {
	t.Helper()
	st := newStandIn()
	srv := httptest.NewServer(st)
	t.Cleanup(srv.Close)
	audit, err := OpenAudit("", t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	outcomes := s.outcomes
	if outcomes == nil {
		outcomes = testOutcomes()
	}
	f := NewFunctions(FunctionsConfig{Dispatch: NewDispatch(srv.URL, "token", nil), Audit: audit, QueueWait: 500 * time.Millisecond,
		Mode: s.mode, Outcomes: outcomes, Logf: t.Logf})
	t.Cleanup(f.Close)
	talk := s.talk
	if talk == nil {
		talk = &timingTalk{}
	}
	g := &gateCall{t: t, f: f, conv: newFakeConv(), clip: gateWhole, start: time.Now()}
	timingOpen(t, g, talk.open, s.route, s.out)
	t.Cleanup(g.c.Close)
	pg := &timingPage{g: g, out: s.out, stopAfter: s.stopAfter, freezeAt: int64(s.freezeAt * SpeakerRate), freezeFor: s.freezeFor}
	tc := &timingCall{gateCall: g, st: st, pg: pg, mc: &timingMic{g: g, pg: pg, echo: s.echo}}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); pg.run(stop) }()
	go func() { defer wg.Done(); tc.mc.run(stop) }()
	t.Cleanup(func() {
		close(stop)
		wg.Wait()
	})
	return tc
}

// propose has Sami ask for an answer on the hosted query service ask, and
// the voice call answer_ask: it returns the act. Its clip plays as the
// case's fake Aura makes it.
func (tc *timingCall) propose() string {
	tc.t.Helper()
	r6Inbox(tc.t, tc.conv)
	propUtter(tc.t, tc.c, tc.conv, "Answer the hosted query service ask with option two.")
	tc.conv.call("c2", "answer_ask", `{"ask":"a1","option":"2"}`)
	r := tc.conv.answer(tc.t, "c2")
	if propSentence(r) == "" {
		tc.t.Fatalf("answer_ask = %+v, want a proposal", r)
	}
	return actOf(r)
}

// loudAt waits until the page began to render the proposal's loud audio,
// and returns when, on the page clock.
func (tc *timingCall) loudAt() float64 {
	tc.t.Helper()
	var at float64
	outWait(tc.t, "the page to render the proposal's audio", func() bool {
		tc.mu.Lock()
		defer tc.mu.Unlock()
		at = tc.gateCall.loudAt
		return at > 0
	})
	return at
}

// sleepUntil sleeps until at on the page clock.
func (tc *timingCall) sleepUntil(at float64) {
	time.Sleep(time.Until(tc.start.Add(time.Duration(at * float64(time.Second)))))
}

// yes has Sami say "Yes." from at, on the page clock, for 400 ms: his
// microphone holds it, and the speech-to-text gives it once the call had
// the audio through its end.
func (tc *timingCall) yes(at float64) {
	tc.t.Helper()
	tc.speak(gateSpan{at, at + 0.4})
	gateAnswer(tc.t, tc.gateCall, "Yes.", at, at+0.4, 0)
}

// sends is how many answers the stand-in Dispatch took.
func (tc *timingCall) sends() int {
	tc.st.mu.Lock()
	defer tc.st.mu.Unlock()
	return len(tc.st.answers)
}

// clipDone waits until the proposal's clip ended, heard or not, and
// returns its outcome_heard fields.
func (tc *timingCall) clipDone(act string) map[string]any {
	tc.t.Helper()
	var fields map[string]any
	outWait(tc.t, "the proposal's clip to end", func() bool {
		for _, e := range tc.f.cfg.Audit.Events() {
			if e.Event == "outcome_heard" && e.Fields["act"] == act && e.Fields["kind"] == clipProposal {
				fields = e.Fields
				return true
			}
		}
		return false
	})
	return fields
}

// settled fails the test if, 1.5 s from now, act was committed or the
// stand-in took an answer: what.
func (tc *timingCall) settled(act, what string) {
	tc.t.Helper()
	time.Sleep(1500 * time.Millisecond)
	if n, sent := timingCount(tc.f.cfg.Audit, "proposal_committed", act), tc.sends(); n != 0 || sent != 0 {
		tc.t.Errorf("%s: the proposal was committed %d times and %d answers sent (state %s); want none", what, n, sent, tc.f.ActState(act))
	}
}

// notSent fails the test unless the line "Not sent." played within 5 s.
func (tc *timingCall) notSent(line string) {
	tc.t.Helper()
	if !r8Within(5*time.Second, func() bool { return len(outEvents(tc.f.cfg.Audit, "outcome_played", line)) > 0 }) {
		tc.t.Errorf("the line %q did not play", line)
	}
}

// timingCount is how many audit events named event are about act.
func timingCount(a *Audit, event, act string) int {
	n := 0
	for _, e := range a.Events() {
		if e.Event == event && e.Fields["act"] == act {
			n++
		}
	}
	return n
}

// timingEvent is the newest audit event named event about act, or nil.
func timingEvent(a *Audit, event, act string) map[string]any {
	var out map[string]any
	for _, e := range a.Events() {
		if e.Event == event && e.Fields["act"] == act {
			out = e.Fields
		}
	}
	return out
}

// timingPage is a harness case's page: each 10 ms it renders as much of
// the speaker's audio as its clock took since (none, while frozen), and
// reports what it rendered of the generation (timingPlayed), made now on
// its clock, the last frame audible out later; once stopped it does
// neither. It keeps what it rendered, each sample at the time its report
// puts it (the last at now, the others one sample apart before it), for the
// microphone's echo.
type timingPage struct {
	g         *gateCall
	out       float64
	stopAfter time.Duration
	stopped   atomic.Bool
	freezeAt  int64
	freezeFor time.Duration
	frozen    atomic.Bool

	mu      sync.Mutex
	renders []timingRender
	loud    int64   // the samples of loud windows it rendered
	loudEnd float64 // when it rendered the proposal's last loud frame (0 until then)
	froze   float64 // when it froze (0 until then)
}

// timingRender is what the page rendered at one tick: pcm, its last sample
// rendered at at on the page clock.
type timingRender struct {
	at  float64
	pcm []int16
}

func (p *timingPage) run(stop <-chan struct{}) {
	g := p.g
	s := g.c.Speaker()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	var clock, heard int64 // the frames the page clock took, and the samples rendered of every generation
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
		}
		if p.stopped.Load() {
			continue
		}
		now := g.now()
		due := int64(now * SpeakerRate)
		took := due - clock
		clock = due
		s.mu.Lock()
		gen, written := s.gen, s.written
		s.mu.Unlock()
		var pcm []int16
		g.mu.Lock()
		if g.gen == gen && !p.frozen.Load() {
			n := min(g.played+took, written) - g.played
			g.played += n
			if heard+n <= int64(len(g.samples)) {
				pcm = slices.Clone(g.samples[heard : heard+n])
			}
			heard += n
		}
		loud := len(pcm) > 0 && gateLoud(pcm)
		if loud && g.loudAt == 0 {
			g.loudAt = now - float64(len(pcm))/SpeakerRate
		}
		gen, played := g.gen, g.played
		g.mu.Unlock()
		p.mu.Lock()
		if len(pcm) > 0 {
			p.renders = append(p.renders, timingRender{at: now, pcm: pcm})
		}
		ended := false
		if loud {
			p.loud += int64(len(pcm))
		} else if p.loudEnd == 0 && p.loud >= 9*SpeakerRate/10 {
			p.loudEnd, ended = now, true
		}
		freeze := p.freezeAt > 0 && p.froze == 0 && p.loud >= p.freezeAt
		if freeze {
			p.froze = now
		}
		p.mu.Unlock()
		timingPlayed(s, gen, played, now+p.out, now)
		if ended && p.stopAfter > 0 {
			time.AfterFunc(p.stopAfter, func() { p.stopped.Store(true) })
		}
		if freeze {
			p.frozen.Store(true)
			if p.freezeFor > 0 {
				time.AfterFunc(p.freezeFor, func() { p.frozen.Store(false) })
			}
		}
	}
}

// frozeAt is when the page froze, on its clock (0 until it did).
func (p *timingPage) frozeAt() float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.froze
}

// level is the RMS, in int16 units, of the samples the page rendered in
// [from, to) on its clock, or 0 for none.
func (p *timingPage) level(from, to float64) float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	var sum float64
	n := 0
	for i := len(p.renders) - 1; i >= 0; i-- {
		r := &p.renders[i]
		if r.at < from {
			break
		}
		first := r.at - float64(len(r.pcm)-1)/SpeakerRate
		if first >= to {
			continue
		}
		for j, v := range r.pcm {
			if at := first + float64(j)/SpeakerRate; at >= from && at < to {
				sum += float64(v) * float64(v)
				n++
			}
		}
	}
	if n == 0 {
		return 0
	}
	return math.Sqrt(sum / float64(n))
}

// timingMic is a harness case's microphone: frame n of Sami's audio,
// captured at n × 20 ms on the page clock, reaches the call then
// (gateMic): silence, or a 200 Hz tone at about -20 dBFS while a span of
// his holds speech (gateCall.speak). With echo set, it holds the page's
// audio echo after it was rendered, 35 dB down, as a 300 Hz tone of its
// level: under the speech detector's -50 dBFS. Frames captured from a hold
// on wait until it is released, then come in a burst, as a stalled
// capture's do.
type timingMic struct {
	g    *gateCall
	pg   *timingPage
	echo time.Duration

	mu      sync.Mutex
	holdAt  float64
	release chan struct{}
}

func (m *timingMic) run(stop <-chan struct{}) {
	g := m.g
	for n := int64(0); ; n++ {
		capture := float64(n) * micFrame / MicRate
		select {
		case <-stop:
			return
		case <-time.After(time.Until(g.start.Add(time.Duration(capture * float64(time.Second))))):
		}
		m.mu.Lock()
		hold, release := m.holdAt, m.release
		m.mu.Unlock()
		if hold > 0 && capture >= hold {
			select {
			case <-stop:
				return
			case <-release:
			}
		}
		pcm := make([]int16, micFrame)
		if g.speaking(capture) {
			for i := range pcm {
				pcm[i] = int16(4634 * math.Sin(2*math.Pi*200*float64(int(n)*micFrame+i)/MicRate))
			}
		}
		if m.echo > 0 {
			from := capture - m.echo.Seconds()
			if level := m.pg.level(from, from+micFrameTime.Seconds()); level > 0 {
				amp := level * math.Sqrt2 * math.Pow(10, -35.0/20)
				for i := range pcm {
					pcm[i] += int16(amp * math.Sin(2*math.Pi*300*float64(int(n)*micFrame+i)/MicRate))
				}
			}
		}
		data := make([]byte, 2*micFrame)
		for i, v := range pcm {
			binary.LittleEndian.PutUint16(data[2*i:], uint16(v))
		}
		g.sending.Store(n)
		gateMic(g.c, capture, data)
		g.sent.Store(n + 1)
	}
}

// hold has the frames captured from at, on the page clock, wait until the
// function it returns is called.
func (m *timingMic) hold(at float64) (release func()) {
	ch := make(chan struct{})
	m.mu.Lock()
	m.holdAt, m.release = at, ch
	m.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			m.holdAt = 0
			m.mu.Unlock()
			close(ch)
		})
	}
}

// timingSay gives text's words, evenly over [from, to] on the page clock,
// as one result of the newest speech-to-text stream: the end of the
// utterance when end is set, else words of one it has not ended. It
// returns the stream.
func timingSay(t *testing.T, g *gateCall, text string, from, to float64, end bool) *gateStream {
	t.Helper()
	l := g.listen
	l.mu.Lock()
	var s *gateStream
	if n := len(l.streams); n > 0 {
		s = l.streams[n-1]
	}
	l.mu.Unlock()
	if s == nil {
		t.Fatal("no speech-to-text stream is open")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.first < 0 || s.closed {
		t.Fatal("the speech-to-text stream has no audio, or it closed")
	}
	base := float64(s.first) * micFrame / MicRate
	words := strings.Fields(text)
	step := (to - from) / float64(len(words))
	r := ListenResult{End: end}
	for i, w := range words {
		r.Words = append(r.Words, ListenWord{Text: w, Start: from - base + float64(i)*step, End: from - base + float64(i+1)*step})
	}
	s.results <- r
	return s
}

// timingMicSpec is a model case's microphone: a 20 ms frame stamped at each
// multiple of 20 ms up to end, but for those in gap, which never came (a
// pause of the page's audio); from jumpAt on, each stamped jump later (a
// break of the stream); silence, or a 200 Hz tone at about -20 dBFS where
// a span holds speech, by the stamps.
type timingMicSpec struct {
	end          time.Duration
	spans        [][2]time.Duration
	gap          [2]time.Duration
	jumpAt, jump time.Duration
}

// timingMicOf is the microphone s gives.
func timingMicOf(s *timingMicSpec) *micSpeech {
	m := newMicSpeech(micRule)
	for k := int64(0); time.Duration(k)*micFrameTime < s.end; k++ {
		capture := time.Duration(k) * micFrameTime
		if capture >= s.gap[0] && capture < s.gap[1] {
			continue
		}
		at := capture
		if s.jump > 0 && capture >= s.jumpAt {
			at += s.jump
		}
		pcm := make([]int16, micFrame)
		for i := range pcm {
			sample := at + time.Duration(i)*time.Second/MicRate
			for _, sp := range s.spans {
				if sample >= sp[0] && sample < sp[1] {
					pcm[i] = int16(4634 * math.Sin(2*math.Pi*200*float64(int(k)*micFrame+i)/MicRate))
				}
			}
		}
		m.take(pageTime(at), true, pcm)
	}
	return m
}

// TestAClipWithNoAudibleEndIsNotHeard fails if a proposal whose clip has
// no audible end counts as heard (Sol's ninth review, finding 1): the fake
// Aura gives a clip of zero samples, and the page reports each frame of it
// rendered. In at-once mode nothing may be committed or sent, and in
// confirm mode two yeses must send nothing (the code before this round
// asked again, and its again line's end stood in for the clip's); "Not
// sent." must play. The control: a clip of sound, and in confirm mode a
// yes 1 s after its end, sends it.
func TestAClipWithNoAudibleEndIsNotHeard(t *testing.T) {
	t.Parallel()
	for _, mode := range timingModes {
		for _, zero := range []bool{true, false} {
			name := mode.String() + ", a clip of zero samples"
			if !zero {
				name = "control: " + mode.String() + ", a clip of sound"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				tc := timingStart(t, &timingSetup{mode: mode, talk: &timingTalk{zero: zero}, route: true, outcomes: outMade(t)})
				act := tc.propose()
				a := tc.f.cfg.Audit
				if !zero {
					end, ok := gateEnd(t, tc.gateCall)
					if !ok {
						t.Fatalf("control: the clip of sound was not heard (state %s)", tc.f.ActState(act))
					}
					if mode == PostConfirm {
						tc.yes(end + 1)
					}
					if !r8Within(5*time.Second, func() bool { return tc.sends() == 1 }) {
						t.Errorf("control: the proposal of a clip of sound sent %d answers (state %s); want 1", tc.sends(), tc.f.ActState(act))
					}
					return
				}
				tc.clipDone(act)
				if mode == PostConfirm {
					tc.yes(tc.now() + 1)
					// The code before this round asked again: a second yes,
					// after that line, answers it.
					if r8Within(5*time.Second, func() bool {
						for _, e := range a.Events() {
							if e.Event == "outcome_heard" && e.Fields["act"] == act && e.Fields["kind"] == clipAgain {
								return true
							}
						}
						return false
					}) {
						tc.yes(tc.now() + 1)
					}
				}
				tc.settled(act, "a clip of zero samples")
				if n := timingCount(a, "proposal_heard", act); n != 0 {
					t.Errorf("a clip of zero samples was heard %d times; want none", n)
				}
				tc.notSent("Not sent.")
			})
		}
	}
}

// TestSpeechOverAClipDropsItsProposal fails if Sami's speech over the
// program's clip of a proposal, which the microphone's stamps place at or
// after its audible start, does not drop the proposal before any path
// takes it as heard (Sol's ninth review, finding 2), in either mode: it
// must drop within 4 s, with no proposal_heard, nothing committed in
// at-once mode, "Not sent." played, and nothing sent after a later yes.
// He speaks over the clip's last loud window; the engine's event that he
// began to speak, and its transcript, come before the page's last report
// of the clip, after it, or not at all. The controls: a clip no one speaks
// over is heard, and so is one that plays while the engine's event comes
// for speech of his the stamps place wholly before it.
func TestSpeechOverAClipDropsItsProposal(t *testing.T) {
	t.Parallel()
	type overCase struct {
		name string
		// over has Sami speak over the clip's last loud window; before has
		// him speak before the clip, which Aura delays 1.5 s; event is when
		// the engine reports that he began to speak, and his words, in
		// seconds after the clip's loud audio began (0 for never).
		over, before bool
		event        float64
	}
	cases := []overCase{
		{name: "the engine's event before the page's last report", over: true, event: 0.95},
		{name: "the engine's event after the page's last report", over: true, event: 1.3},
		{name: "no engine event", over: true},
		{name: "control: no speech over it"},
		{name: "control: the engine's event while it plays, for speech before it", before: true, event: 0.5},
	}
	for _, mode := range timingModes {
		for i := range cases {
			c := &cases[i]
			t.Run(mode.String()+", "+c.name, func(t *testing.T) {
				t.Parallel()
				talk := &timingTalk{}
				if c.before {
					talk.delay = 1500 * time.Millisecond
				}
				tc := timingStart(t, &timingSetup{mode: mode, talk: talk, route: true, outcomes: outMade(t)})
				if c.before {
					at := tc.now()
					tc.speak(gateSpan{at, at + 0.4})
				}
				act := tc.propose()
				a := tc.f.cfg.Audit
				loud := tc.loudAt()
				if c.over {
					tc.speak(gateSpan{loud + 0.85, loud + 1.25})
				}
				if c.event > 0 {
					tc.sleepUntil(loud + c.event)
					tc.conv.hear("Hmm.")
				}
				if !c.over {
					if !r8Within(6*time.Second, func() bool { return timingCount(a, "proposal_heard", act) > 0 }) {
						t.Errorf("control: the clip was not heard (state %s)", tc.f.ActState(act))
					}
					if s := tc.f.ActState(act); s == StateDropped {
						t.Errorf("control: the proposal was dropped")
					}
					return
				}
				if !r8Within(4*time.Second, func() bool { return tc.f.ActState(act) == StateDropped }) {
					t.Errorf("the proposal Sami spoke over is %s 4 s after it; want dropped", tc.f.ActState(act))
				}
				if n := timingCount(a, "proposal_heard", act); n != 0 {
					t.Errorf("the clip Sami spoke over was heard %d times; want none", n)
				}
				tc.notSent("Not sent.")
				if mode == PostConfirm {
					tc.yes(tc.now() + 0.5)
				}
				tc.settled(act, "speech over the clip, then a yes")
			})
		}
	}
}

// TestAClipIsNotHeardUntilThePageClockPassesItsLastFrame fails if a clip
// counts as heard once the page reported its last frame rendered, before
// the page's clock reached the time that frame is audible (Sol's ninth
// review, finding 3): the page's output holds 800 ms, which it reports (a
// slow or Bluetooth output), and the page stops (its audio context
// suspended: it renders and reports nothing more) 600 ms after it rendered
// the clip's last loud frame, 200 ms before that frame is audible. The
// code before this round took the clip as played once its output stream
// closed idle, 300 ms after its last queued audio, whatever the page
// reported. No proposal_heard may be audited, and nothing sent, in either
// mode, also after a yes 1 s later in confirm mode. The control: the same
// page, not stopped, hears it, and sends it (at once, or on a yes 1.6 s
// after its end, past T = 1.4 s on this route).
func TestAClipIsNotHeardUntilThePageClockPassesItsLastFrame(t *testing.T) {
	t.Parallel()
	for _, mode := range timingModes {
		for _, stops := range []bool{true, false} {
			name := mode.String() + ", the page stops before the last frame is audible"
			if !stops {
				name = "control: " + mode.String() + ", the page plays on"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				s := &timingSetup{mode: mode, route: true, out: 0.8}
				if stops {
					s.stopAfter = 600 * time.Millisecond
				}
				tc := timingStart(t, s)
				act := tc.propose()
				a := tc.f.cfg.Audit
				if stops {
					outWait(t, "the page to stop", tc.pg.stopped.Load)
					if mode == PostConfirm {
						tc.yes(tc.now() + 1)
					}
					tc.settled(act, "the page stopped before the clip's last frame was audible")
					if n := timingCount(a, "proposal_heard", act); n != 0 {
						t.Errorf("a clip whose page stopped 600 ms after its last render, 200 ms before it was audible, was heard %d times; want none", n)
					}
					return
				}
				end, ok := gateEnd(t, tc.gateCall)
				if !ok {
					t.Fatalf("control: the clip was not heard (state %s)", tc.f.ActState(act))
				}
				if mode == PostConfirm {
					tc.yes(end + 1.6)
				}
				if !r8Within(5*time.Second, func() bool { return tc.sends() == 1 }) {
					t.Errorf("control: %d answers sent (state %s); want 1", tc.sends(), tc.f.ActState(act))
				}
			})
		}
	}
}

// TestTheReceiptWaitsForThePageClockPastTheLastFrame fails if the speaker
// takes a clip's last frame as audible before a report of the page's shows
// its clock at or past the time the frame is audible, or takes it so when
// the page flushed its audio or the call ended first (Sol's ninth review,
// finding 3). The page reports the frame rendered at 1.0 s, audible at
// 1.3 s. The control: a report made at 1.31 s, 100 ms later, is the
// receipt.
func TestTheReceiptWaitsForThePageClockPastTheLastFrame(t *testing.T) {
	t.Parallel()
	type receiptCase struct {
		name string
		then func(s *Speaker, cancel context.CancelFunc)
		ok   bool
	}
	cases := []receiptCase{
		{"control: a report made past the audible time", func(s *Speaker, _ context.CancelFunc) { timingPlayed(s, 0, 240, 1.35, 1.31) }, true},
		{"a flush before the audible time", func(s *Speaker, _ context.CancelFunc) { _, _ = s.Drop() }, false},
		{"the call ends before the audible time", func(_ *Speaker, cancel context.CancelFunc) { cancel() }, false},
		{"reports whose clock stops short of the audible time", func(s *Speaker, _ context.CancelFunc) { timingPlayed(s, 0, 240, 1.29, 1.2) }, false},
	}
	for i := range cases {
		c := &cases[i]
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := NewSpeaker(func(bool, []byte) error { return nil })
			frame := make([]int16, 240)
			for k := range frame {
				frame[k] = 1000
			}
			if err := s.Write(frame); err != nil {
				t.Fatal(err)
			}
			timingPlayed(s, 0, 240, 1.3, 1.0)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			time.AfterFunc(100*time.Millisecond, func() { c.then(s, cancel) })
			err := timingReceipt(ctx, s, 240, 500*time.Millisecond)
			if (err == nil) != c.ok {
				t.Errorf("the receipt of the last frame: %v; want heard %t", err, c.ok)
			}
		})
	}
}

// TestAPageThatStopsPlayingAClipDropsItsProposal fails if a prompt clip
// whose page stops playing it, its reports still coming with a frozen
// count, is not cut and its proposal dropped within 4 s (Sol's ninth
// review, finding 8: the Aura callback waited on the page for ever), in
// either mode. The control: a page that stops for 1 s, then plays on,
// plays the clip to its end, and it is heard.
func TestAPageThatStopsPlayingAClipDropsItsProposal(t *testing.T) {
	t.Parallel()
	for _, mode := range timingModes {
		for _, resumes := range []bool{false, true} {
			name := mode.String() + ", the page stops for good"
			if resumes {
				name = "control: " + mode.String() + ", the page stops for 1 s"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				s := &timingSetup{mode: mode, route: true, freezeAt: 0.4}
				if resumes {
					s.freezeFor = time.Second
				}
				tc := timingStart(t, s)
				act := tc.propose()
				a := tc.f.cfg.Audit
				outWait(t, "the page to stop", func() bool { return tc.pg.frozeAt() > 0 })
				if resumes {
					if !r8Within(8*time.Second, func() bool { return timingCount(a, "proposal_heard", act) > 0 }) {
						t.Errorf("control: the clip of a page that stopped for 1 s was not heard (state %s)", tc.f.ActState(act))
					}
					return
				}
				if !r8Within(4*time.Second, func() bool { return tc.f.ActState(act) == StateDropped }) {
					t.Errorf("the proposal whose page stopped playing its clip is %s 4 s later; want dropped", tc.f.ActState(act))
				}
				if n := timingCount(a, "proposal_heard", act); n != 0 {
					t.Errorf("the clip the page stopped playing was heard %d times; want none", n)
				}
				tc.settled(act, "the page stopped playing the clip")
			})
		}
	}
}

// TestAnAnswerBegunInTheWindowIsJudgedWhole fails if the words of an
// answer that began inside the answer window after the prompt's end, and
// go on past it, are cut at the window's end (Sol's ninth review, finding
// 5): "Yes, but wait", its "Yes," 7.9 s after the end and the rest after
// 8 s, must be another answer, not a yes. The controls: a plain yes at the
// same start is a yes, and one begun 8.1 s after the end is no answer.
func TestAnAnswerBegunInTheWindowIsJudgedWhole(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	m := timingMicOf(&timingMicSpec{end: 12 * time.Second})
	cut := time.Duration(judgeE.hi) + answerWindow
	cases := []struct {
		name, text string
		start      time.Duration
		want       answerKind
	}{
		{"Yes, but wait, across the window's end", "Yes, but wait.", cut - 100*ms, answerOther},
		{"control: a plain yes at the same start", "Yes.", cut - 100*ms, answerYes},
		{"control: a plain yes begun after the window", "Yes.", cut + 100*ms, answerNone},
	}
	for i := range cases {
		c := &cases[i]
		if kind, why := timingJudge(m, judgeE, judgeWords(c.text, c.start, false), false, timingNone); kind != c.want {
			t.Errorf("%s: %q begun %v after the end is %s (%s); want %s", c.name, c.text, c.start-time.Duration(judgeE.hi), kind, why, c.want)
		}
	}
}

// TestAYesThatMayNotBeWholeOrOneWordIsNotAYes fails if a plain yes commits
// when the program cannot tell that it is the whole of Sami's utterance,
// or one word of his on the page's clock (Sol's ninth review, finding 6):
// the yes of an utterance the speech-to-text stream did not end (it closed
// first, so "but wait" may have followed); a yes whose start and end lie
// either side of a 400 ms jump of the microphone's stamps (placed by
// Call.wordAt); and a yes whose word spans a 300 ms pause of the
// microphone audio. Each must be unsure, which asks again. The controls:
// the same yes, ended, on audio with no jump or pause, is a yes.
func TestAYesThatMayNotBeWholeOrOneWordIsNotAYes(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	place := func(m *micSpeech, from, to float64) []pageWord {
		c := &Call{micRuns: m}
		return []pageWord{c.wordAt(&listenOn{base: 0}, ListenWord{Text: "Yes.", Start: from, End: to})}
	}
	plain := timingMicOf(&timingMicSpec{end: 6 * time.Second})
	jumped := timingMicOf(&timingMicSpec{end: 6 * time.Second, jumpAt: 3300 * ms, jump: 400 * ms})
	paused := timingMicOf(&timingMicSpec{end: 6 * time.Second, gap: [2]time.Duration{3260 * ms, 3560 * ms}})
	cases := []struct {
		name    string
		m       *micSpeech
		words   []pageWord
		unended bool
		want    answerKind
	}{
		{"a yes of an utterance the stream did not end", plain, judgeWords("Yes.", 3200*ms, false), true, answerUnsure},
		{"control: the same yes, its utterance ended", plain, judgeWords("Yes.", 3200*ms, false), false, answerYes},
		{"a yes either side of a 400 ms jump of the stamps", jumped, place(jumped, 3.2, 3.45), false, answerUnsure},
		{"control: the same word on stamps with no jump", plain, place(plain, 3.2, 3.45), false, answerYes},
		{"a yes whose word spans a 300 ms pause of the audio", paused,
			[]pageWord{{text: "Yes.", start: pageTime(3200 * ms), end: pageTime(3600 * ms), ok: true}}, false, answerUnsure},
		{"control: the same word on audio with no pause", plain,
			[]pageWord{{text: "Yes.", start: pageTime(3200 * ms), end: pageTime(3600 * ms), ok: true}}, false, answerYes},
	}
	for i := range cases {
		c := &cases[i]
		if kind, why := timingJudge(c.m, judgeE, c.words, c.unended, timingNone); kind != c.want {
			t.Errorf("%s: %s (%s); want %s", c.name, kind, why, c.want)
		}
	}
}

// TestAYesTheStreamNeverEndedIsNotSent fails if, in a call, a plain yes
// the speech-to-text gave in time but never ended, before its stream
// dropped, sends the proposal (Sol's ninth review, finding 6: Sami went on
// "but wait", which the stream never gave). The control: the same yes,
// ended, sends it.
func TestAYesTheStreamNeverEndedIsNotSent(t *testing.T) {
	t.Parallel()
	for _, ended := range []bool{false, true} {
		name := "the stream drops before the utterance ends"
		if ended {
			name = "control: the utterance ends"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tc := timingStart(t, &timingSetup{mode: PostConfirm, route: true})
			act := tc.propose()
			end, ok := gateEnd(t, tc.gateCall)
			if !ok {
				t.Fatalf("the clip was not heard (state %s)", tc.f.ActState(act))
			}
			yes := end + 1
			tc.speak(gateSpan{yes, yes + 0.4})
			// Speech after the yes holds it for the words that follow
			// (Sol's tenth review, finding 6): the control has none.
			if !ended {
				tc.speak(gateSpan{yes + 0.6, yes + 1.0})
			}
			tc.through(yes + 0.4)
			s := timingSay(t, tc.gateCall, "Yes.", yes, yes+0.4, ended)
			if !ended {
				_ = s.Close()
				tc.settled(act, "a yes whose stream dropped before its utterance ended")
				return
			}
			if !tc.committed(act) {
				t.Errorf("control: the ended yes did not commit (state %s)", tc.f.ActState(act))
			}
		})
	}
}

// TestAYesHeldAsThePromptIsHeardIsJudged fails if an utterance that ended
// while the prompt was not heard yet is lost when the prompt becomes heard
// between the call's look at it and its hold of the utterance, which
// drains the held utterances first (Sol's ninth review, finding 9): a
// timely plain yes must commit, once. The control: the yes held before the
// prompt is heard commits, once.
func TestAYesHeldAsThePromptIsHeardIsJudged(t *testing.T) {
	t.Parallel()
	for _, race := range []bool{true, false} {
		name := "the prompt is heard between the look and the hold"
		if !race {
			name = "control: the yes is held before the prompt is heard"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := outFunctions(t, testOutcomes())
			c, conv, _ := outCall(t, f)
			r6Inbox(t, conv)
			propUtter(t, c, conv, "Answer the hosted query service ask with option two.")
			conv.call("c2", "answer_ask", `{"ask":"a1","option":"2"}`)
			id := actOf(conv.answer(t, "c2"))
			if id == "" {
				t.Fatal("answer_ask made no proposal")
			}
			timingRouted(t, c, id)
			for k := range int64(250) {
				c.micRuns.take(pageTime(time.Duration(k)*micFrameTime), true, make([]int16, micFrame))
			}
			words := judgeWords("Yes.", 3200*time.Millisecond, false)
			heard := func() {
				c.promptBegun()
				c.clipHeard(id, clipProposal, judgeE)
			}
			if race {
				timingRace(c, words, heard)
			} else {
				c.onUtterance(utterance{words: words})
				heard()
			}
			r8Within(5*time.Second, func() bool { return f.ActState(id) != StateProposed })
			time.Sleep(200 * time.Millisecond)
			if n := timingCount(f.cfg.Audit, "proposal_committed", id); n != 1 {
				t.Errorf("a timely plain yes committed the proposal %d times (state %s); want once", n, f.ActState(id))
			}
		})
	}
}

// TestTheThresholdIsTheDecidedRule fails if the threshold a plain yes must
// begin after the prompt's end is not the decided rule (timingRule; Sol's
// ninth review, finding 4) on any route of a grid of reported input, base
// and output latencies, Bluetooth outputs or not, and echo loop delays, or
// if it narrows as the reported input latency, the echo's delay or a
// Bluetooth label widens it. On the grid an echo 200 ms past the reported
// output latency does not widen T (A's 300 ms floor holds it), and one
// 480 ms past does. The control: a route with no latency and no echo has
// 600 ms.
func TestTheThresholdIsTheDecidedRule(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	if got := timingThreshold(timingNone); got != 600*ms {
		t.Fatalf("control: T with no latency and no echo = %v; want 600ms", got)
	}
	inputs := []time.Duration{-1, 0, 100 * ms, 300 * ms, 500 * ms, time.Second}
	bases := []time.Duration{-1, 10 * ms}
	outs := []time.Duration{-1, 40 * ms, 200 * ms, 300 * ms, 310 * ms}
	echoes := []time.Duration{-1, 0, 240 * ms, 530 * ms, time.Second}
	for _, in := range inputs {
		for _, base := range bases {
			for _, out := range outs {
				for _, echo := range echoes {
					for _, bt := range []bool{false, true} {
						r := timingRoute{input: in, base: base, out: out, echo: echo, bluetooth: bt}
						want, _, _ := timingRule(r)
						got := timingThreshold(r)
						if got != want {
							t.Errorf("T on %+v = %v; the rule gives %v", r, got, want)
						}
						wider := r
						wider.input = max(r.input, 0) + 100*ms
						if timingThreshold(wider) < got {
							t.Errorf("T narrowed as the input latency of %+v widened", r)
						}
						wider = r
						wider.echo = max(r.echo, 0) + 100*ms
						if timingThreshold(wider) < got {
							t.Errorf("T narrowed as the echo's delay of %+v widened", r)
						}
						wider = r
						wider.bluetooth = true
						if timingThreshold(wider) < got {
							t.Errorf("T narrowed as the output of %+v became Bluetooth", r)
						}
					}
				}
			}
		}
	}
	past := func(beyond time.Duration) time.Duration {
		return timingThreshold(timingRoute{input: -1, base: -1, out: 40 * ms, echo: 40*ms + beyond, bluetooth: false})
	}
	if got := past(200 * ms); got != 600*ms {
		t.Errorf("T with an echo 200 ms past the reported output latency = %v; want 600ms (under A's floor)", got)
	}
	if got := past(480 * ms); got != 800*ms {
		t.Errorf("T with an echo 480 ms past the reported output latency = %v; want 800ms", got)
	}
}

// TestAYesCommitsOnlyPastTheThresholdOfItsRoute fails if the yes judge,
// swept over a plain yes's true start from 300 ms before the prompt's
// true audible end to 1.5 s after it (with true gaps of 299 and 300 ms, the
// physical target), commits a yes whose start the program observed before
// E + T, refuses one it observed a frame past it, commits one whose true
// gap is under T less the true error the stamps do not show (the residual
// bound), commits one whose true gap is under 300 ms when the rule's
// allowance covers that error, or commits a yes and then refuses a later
// one (Sol's ninth review, finding 4). In each row a delay before the page
// stamps the microphone audio (in) and an output delay past the latency
// the page reports (out) make the true error; the speech-to-text places
// the yes's start early (or late, negative) of its voicing; E is observed
// the output delay early. The rows hold the live set of dd3bf86 (the yes
// placed 160 ms early to 53 ms late, E 9 to 63 ms late), reported input
// latencies, a Bluetooth and a slow output, an echo that shows the error,
// and the residual the coordinator accepted: an error no report or echo
// shows. The controls: no latency reported, with an error up to 280 ms.
func TestAYesCommitsOnlyPastTheThresholdOfItsRoute(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	route := func(in, out time.Duration, bt bool, echo time.Duration) timingRoute {
		return timingRoute{input: in, base: -1, out: out, echo: echo, bluetooth: bt}
	}
	rows := []struct {
		name           string
		r              timingRoute
		in, out, early time.Duration
		residual       bool
	}{
		{name: "control: no latency reported, exact stamps", r: timingNone},
		{name: "control: no latency reported, 280 ms the stamps do not show", r: timingNone, in: 200 * ms, out: 80 * ms},
		{name: "the live set: the yes placed 160 ms early, E 9 ms late", r: timingNone, out: -9 * ms, early: 160 * ms},
		{name: "the live set: the yes placed 53 ms late, E 63 ms late", r: timingNone, out: -63 * ms, early: -53 * ms},
		{name: "a 500 ms input latency reported, 480 ms unseen", r: route(500*ms, -1, false, -1), in: 480 * ms},
		{name: "a Bluetooth output of 200 ms reported, 450 ms unseen", r: route(-1, 200*ms, true, -1), in: 200 * ms, out: 250 * ms},
		{name: "a 310 ms output reported, 500 ms unseen", r: route(-1, 310*ms, false, -1), in: 190 * ms, out: 310 * ms},
		{name: "an echo that shows the 650 ms the stamps do not", r: route(-1, -1, false, 650*ms), in: 300 * ms, out: 350 * ms},
		{name: "the accepted residual: 650 ms no report or echo shows", r: timingNone, in: 300 * ms, out: 350 * ms, residual: true},
	}
	const eTrue = 3 * time.Second
	var gaps []time.Duration
	for gap := -300 * ms; gap <= 1500*ms; gap += 10 * ms {
		gaps = append(gaps, gap)
	}
	gaps = append(gaps, 299*ms)
	slices.Sort(gaps)
	for i := range rows {
		row := &rows[i]
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			want, a, w := timingRule(row.r)
			if got := timingThreshold(row.r); got != want {
				t.Errorf("T = %v; the rule gives %v", got, want)
			}
			errTrue := row.in + row.out
			covered := errTrue <= a+w
			if covered == row.residual {
				t.Fatalf("the row's error %v is covered %t by A + W = %v", errTrue, covered, a+w)
			}
			eObs := eTrue - row.out
			e := pageEnd{lo: pageTime(eObs - 10*ms), hi: pageTime(eObs), ok: true}
			committed := false
			for _, gap := range gaps {
				stamp := eTrue + gap + row.in
				m := timingMicOf(&timingMicSpec{end: 7 * time.Second, spans: [][2]time.Duration{{stamp, stamp + 400*ms}}})
				word := pageWord{text: "Yes.", start: pageTime(stamp - row.early), end: pageTime(stamp + 300*ms), ok: true}
				kind, why := timingJudge(m, e, []pageWord{word}, false, row.r)
				yes := kind == answerYes
				// The judge takes the earlier of the word's start and its
				// speech run's, which begins in the frame the voicing does.
				hi := min(stamp-row.early, stamp)
				lo := min(stamp-row.early, stamp-micFrameTime)
				switch {
				case yes && hi < eObs+want:
					t.Errorf("true gap %v: a yes observed %v after E committed, under T = %v", gap, hi-eObs, want)
				case !yes && lo >= eObs+want:
					t.Errorf("true gap %v: a yes observed at least %v after E, past T = %v, is %s (%s)", gap, lo-eObs, want, kind, why)
				}
				if yes && gap < want-errTrue {
					t.Errorf("true gap %v: committed, under T - the true error = %v", gap, want-errTrue)
				}
				if yes && covered && gap < 300*ms {
					t.Errorf("true gap %v: committed, under 300 ms, with the true error %v covered by A + W = %v", gap, errTrue, a+w)
				}
				if committed && !yes {
					t.Errorf("true gap %v: %s (%s), after an earlier yes committed", gap, kind, why)
				}
				committed = committed || yes
			}
			if !committed {
				t.Errorf("no yes up to 1.5 s after the end committed")
			}
		})
	}
}

// TestTheAcceptedResidualAndTheEchoThatClosesIt is Sol's negative control
// for the threshold (Sol's ninth review, finding 4): a yes observed 630 ms
// after E is a true gap of 400, 100 or -20 ms with true errors of 230, 530
// or 650 ms the stamps do not show. With no latency reported and no echo,
// it commits whatever the error (the residual the coordinator accepted for
// Sami). It fails if an echo that shows an error of 530 or 650 ms does not
// make the same yes unsure. The controls: with no echo, and with an echo
// that shows 230 ms, whose true gap of 400 ms is safe, it commits.
func TestTheAcceptedResidualAndTheEchoThatClosesIt(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	eObs := 3 * time.Second
	stamp := eObs + 630*ms
	m := timingMicOf(&timingMicSpec{end: 6 * time.Second, spans: [][2]time.Duration{{stamp, stamp + 400*ms}}})
	e := pageEnd{lo: pageTime(eObs - 10*ms), hi: pageTime(eObs), ok: true}
	words := []pageWord{{text: "Yes.", start: pageTime(stamp), end: pageTime(stamp + 300*ms), ok: true}}
	cases := []struct {
		name string
		echo time.Duration
		want answerKind
	}{
		{"control: no echo (the accepted residual)", -1, answerYes},
		{"control: an echo that shows 230 ms (true gap 400 ms)", 230 * ms, answerYes},
		{"an echo that shows 530 ms (true gap 100 ms)", 530 * ms, answerUnsure},
		{"an echo that shows 650 ms (true gap -20 ms)", 650 * ms, answerUnsure},
	}
	for i := range cases {
		c := &cases[i]
		r := timingNone
		r.echo = c.echo
		if kind, why := timingJudge(m, e, words, false, r); kind != c.want {
			t.Errorf("%s: a yes observed 630 ms after E is %s (%s); want %s", c.name, kind, why, c.want)
		}
	}
}

// TestAYesNoSpeechRunHoldsTakesTheWordAlignment fails if a plain yes
// whose start only the speech-to-text places (no speech run of the
// microphone holds it) commits 630 ms after the end: the speech-to-text put
// a yes up to 53 ms late of its voicing on the live set of dd3bf86, so T
// takes 60 ms more for it (wordAlign). The controls: the same yes 700 ms
// after the end, and the yes 630 ms after it that a speech run holds, whose
// onset is never late, commit.
func TestAYesNoSpeechRunHoldsTakesTheWordAlignment(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	at := time.Duration(judgeE.hi) + 630*ms
	silent := timingMicOf(&timingMicSpec{end: 6 * time.Second})
	speech := timingMicOf(&timingMicSpec{end: 6 * time.Second, spans: [][2]time.Duration{{at, at + 400*ms}}})
	cases := []struct {
		name  string
		m     *micSpeech
		start time.Duration
		want  answerKind
	}{
		{"a yes 630 ms after the end that no speech run holds", silent, at, answerUnsure},
		{"control: a yes 700 ms after the end that no speech run holds", silent, at + 70*ms, answerYes},
		{"control: a yes 630 ms after the end that a speech run holds", speech, at, answerYes},
	}
	for i := range cases {
		c := &cases[i]
		if kind, why := timingJudge(c.m, judgeE, judgeWords("Yes.", c.start, false), false, timingNone); kind != c.want {
			t.Errorf("%s: %s (%s); want %s", c.name, kind, why, c.want)
		}
	}
}

// TestARouteChangeDropsAProposalItsYesWasTimedFor fails if a proposal
// whose page reported another audio route after its clip came up to play
// is not dropped, so that a yes timed by the old route's threshold sends
// it (Sol's ninth review, finding 4, item 2): the route changes while the
// clip plays (either mode), or after Sami's yes came and before it was
// judged (the judge waits for the microphone audio through a second past
// the end, which the test holds back). "Not sent." must play. The
// controls: on a stable route, the clip is heard, and a plain yes at T +
// 50 ms (650 ms after the end) sends it in confirm mode; in at-once mode
// it sends at once.
func TestARouteChangeDropsAProposalItsYesWasTimedFor(t *testing.T) {
	t.Parallel()
	type routeCase struct {
		name   string
		mode   PostMode
		during bool // the route changes while the clip plays
		after  bool // it changes after the yes came, before it is judged
	}
	cases := []routeCase{
		{name: "confirm, the route changes while the clip plays", mode: PostConfirm, during: true},
		{name: "at-once, the route changes while the clip plays", mode: PostAtOnce, during: true},
		{name: "confirm, the route changes after the yes came", mode: PostConfirm, after: true},
		{name: "control: confirm, a stable route", mode: PostConfirm},
		{name: "control: at-once, a stable route", mode: PostAtOnce},
	}
	for i := range cases {
		c := &cases[i]
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			tc := timingStart(t, &timingSetup{mode: c.mode, route: true, outcomes: outMade(t)})
			act := tc.propose()
			loud := tc.loudAt()
			if c.during {
				tc.sleepUntil(loud + 0.5)
				timingMove(tc.c)
				if c.mode == PostConfirm {
					tc.yes(loud + 2)
				}
				tc.notSent("Not sent.")
				tc.settled(act, "the route changed while the clip played")
				return
			}
			if c.mode == PostAtOnce {
				if !r8Within(6*time.Second, func() bool { return tc.sends() == 1 }) {
					t.Errorf("control: at-once on a stable route sent %d answers (state %s); want 1", tc.sends(), tc.f.ActState(act))
				}
				return
			}
			// The yes is placed before the call took the clip as heard, as
			// the gate cases place theirs: the heard check waits for the
			// microphone audio past the end (promptCheck), so a yes said
			// then is held, and judged as the clip is heard. The microphone
			// audio is held back from before a second past the end, which
			// the heard check, the listener and the judge all wait for: the
			// listener hands the yes over only once the stream covered the
			// audio after it (Call.listenStream; Sol's eleventh review,
			// finding 6). So the yes came once the listener took its words.
			end := loud + gateClipLen.Seconds()
			yes := end + 0.65
			release := tc.mc.hold(end + 0.9)
			defer release()
			tc.speak(gateSpan{yes, yes + 0.1})
			gateAnswer(t, tc.gateCall, "Yes.", yes, yes+0.1, 0)
			if !r8Within(3*time.Second, tc.listen.taken) {
				t.Fatal("the call never took the yes")
			}
			if c.after {
				timingMove(tc.c)
				time.Sleep(300 * time.Millisecond)
				release()
				tc.notSent("Not sent.")
				tc.settled(act, "the route changed after the yes came")
				return
			}
			release()
			if !tc.committed(act) {
				t.Errorf("control: a yes at T + 50 ms on a stable route did not commit (state %s)", tc.f.ActState(act))
			}
		})
	}
}

// TestNoProposalPlaysOnARouteThePageNeverReported fails if a proposal's
// clip plays when the page reported no audio route by the time it came up
// to play (Sol's ninth review, finding 4, item 2): no yes on it can be
// timed. The clip must not play, the proposal must drop, nothing be sent,
// and "Not sent. I cannot time a yes on this audio route." play, in
// either mode. The control of a route reported is
// TestARouteChangeDropsAProposalItsYesWasTimedFor's stable route.
func TestNoProposalPlaysOnARouteThePageNeverReported(t *testing.T) {
	t.Parallel()
	for _, mode := range timingModes {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			tc := timingStart(t, &timingSetup{mode: mode, outcomes: outMade(t)})
			act := tc.propose()
			a := tc.f.cfg.Audit
			if !r8Within(5*time.Second, func() bool { return tc.f.ActState(act) == StateDropped }) {
				t.Errorf("the proposal on no route is %s; want dropped", tc.f.ActState(act))
			}
			tc.notSent("Not sent. I cannot time a yes on this audio route.")
			if mode == PostConfirm {
				tc.yes(tc.now() + 0.5)
			}
			tc.settled(act, "no route reported")
			for _, e := range a.Events() {
				if e.Event == "outcome_played" && e.Fields["act"] == act && e.Fields["kind"] == clipProposal {
					t.Errorf("the proposal's clip played on no route: %v", e.Fields)
				}
			}
		})
	}
}

// TestTheClipsEchoWidensTheThreshold fails if the echo of the proposal's
// clip in the call's own microphone audio, 500 ms after the page rendered
// it where the page reports 20 ms of output latency, does not widen the
// threshold to T = 300 ms + A, A = the 480 ms the stamps do not show + 20
// ms (Sol's ninth review, finding 4, item 4), so that a yes 700 ms after
// the end sends the proposal; or if the clip_echo audit does not give the
// loop delay within one hop. The controls: with the echo, a yes 950 ms
// after the end sends it; with no echo, a yes 700 ms after it does.
func TestTheClipsEchoWidensTheThreshold(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		echo time.Duration
		yes  float64
		want bool
	}{
		{"an echo 500 ms after the render, a yes 700 ms after the end", 500 * time.Millisecond, 0.7, false},
		{"control: an echo 500 ms after the render, a yes 950 ms after the end", 500 * time.Millisecond, 0.95, true},
		{"control: no echo, a yes 700 ms after the end", 0, 0.7, true},
	}
	for i := range cases {
		c := &cases[i]
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			tc := timingStart(t, &timingSetup{mode: PostConfirm, route: true, out: 0.02, echo: c.echo})
			act := tc.propose()
			end, ok := gateEnd(t, tc.gateCall)
			if !ok {
				t.Fatalf("the clip was not heard (state %s)", tc.f.ActState(act))
			}
			tc.yes(end + c.yes)
			if got := tc.committed(act); got != c.want {
				t.Errorf("a yes %.0f ms after the end committed = %t; want %t (answer %v)", 1000*c.yes, got, c.want,
					timingEvent(tc.f.cfg.Audit, "answer", act))
			}
			if c.want {
				return
			}
			echo := timingEvent(tc.f.cfg.Audit, "clip_echo", act)
			lag, _ := echo["lag_ms"].(int64)
			if found, _ := echo["echo"].(bool); !found || lag < 480 || lag > 520 {
				t.Errorf("clip_echo = %v; want the echo found at 500 ms, within 20", echo)
			}
		})
	}
}

// TestTheEchoOfAClipIsFoundAtItsLoopDelay fails if the echo of a clip in
// the microphone's stamped levels is not found at its loop delay, within
// one hop of 20 ms, from 0 to 1 s, 35 dB down, or 40 dB down over noise
// 70 dB down, or with Sami's yes over the end of its window, whose frames
// a speech run holds; or if one is found where there is none, or at a
// wrong delay when his yes there is not marked so (Sol's ninth review,
// finding 4, item 4). The controls: no echo, and a clip of a steady level,
// which no echo can place, find none.
func TestTheEchoOfAClipIsFoundAtItsLoopDelay(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	hop := int(SpeakerRate / 50)
	env := func(steady bool) []float64 {
		var out []float64
		for h := range SpeakerRate / hop {
			var sum float64
			for k := h * hop; k < (h+1)*hop; k++ {
				v := float64(timingTone(k))
				if steady {
					v = 4634 * math.Sin(2*math.Pi*200*float64(k)/SpeakerRate)
				}
				sum += v * v
			}
			out = append(out, math.Sqrt(sum/float64(hop))/32768)
		}
		return out
	}
	at := pageTime(2 * time.Second)
	// mic is the microphone's levels, a frame each 20 ms, 7 ms out of step
	// with the clip's hops: the clip's echo lag later, gainDB down, over
	// noise noiseDB down, and Sami's speech at -20 dBFS over speech, from
	// the clip's start, its frames marked a speech run's when marked.
	mic := func(ref []float64, lag time.Duration, gainDB, noiseDB float64, speech [2]time.Duration, marked bool) []timingLevel {
		rng := rand.New(rand.NewPCG(1, 2))
		var out []timingLevel
		for k := -50; k < 160; k++ {
			s := at.add(time.Duration(k)*micFrameTime + 7*ms)
			l := timingLevel{at: s, amp: math.Pow(10, noiseDB/20) * rng.Float64()}
			if lag >= 0 {
				if j := int(math.Floor(float64(s.add(micFrameTime/2).sub(at)-lag) / float64(micFrameTime))); j >= 0 && j < len(ref) {
					l.amp += ref[j] * math.Pow(10, gainDB/20)
				}
			}
			if d := s.sub(at); d >= speech[0] && d < speech[1] {
				l.amp += 0.1
				l.speech = marked
			}
			out = append(out, l)
		}
		return out
	}
	shaped, steady := env(false), env(true)
	none := [2]time.Duration{}
	yes := [2]time.Duration{1200 * ms, 1600 * ms}
	cases := []struct {
		name string
		ref  []float64
		mic  []timingLevel
		want time.Duration // -1 for none found; -2 for 300 ms or none
	}{
		{"an echo 480 ms later, 35 dB down", shaped, mic(shaped, 480*ms, -35, -200, none, false), 480 * ms},
		{"an echo 490 ms later, 35 dB down", shaped, mic(shaped, 490*ms, -35, -200, none, false), 490 * ms},
		{"an echo at once, 35 dB down", shaped, mic(shaped, 0, -35, -200, none, false), 0},
		{"an echo 1 s later, 35 dB down", shaped, mic(shaped, time.Second, -35, -200, none, false), time.Second},
		{"an echo 250 ms later, 40 dB down, over noise 70 dB down", shaped, mic(shaped, 250*ms, -40, -70, none, false), 250 * ms},
		{"an echo 300 ms later, Sami's yes over its window's end, a speech run's", shaped, mic(shaped, 300*ms, -35, -70, yes, true), 300 * ms},
		{"an echo 300 ms later, Sami's yes over its window's end, not marked", shaped, mic(shaped, 300*ms, -35, -70, yes, false), -2},
		{"control: no echo, noise 70 dB down", shaped, mic(shaped, -1, 0, -70, none, false), -1},
		{"control: a clip of a steady level", steady, mic(steady, 480*ms, -35, -70, none, false), -1},
	}
	for i := range cases {
		c := &cases[i]
		lag, ok := timingFindEcho(c.ref, at, c.mic)
		switch {
		case c.want == -1 && ok:
			t.Errorf("%s: an echo found at %v; want none", c.name, lag)
		case c.want == -2 && ok && (lag-300*ms).Abs() > micFrameTime:
			t.Errorf("%s: an echo found at %v; want 300ms or none", c.name, lag)
		case c.want >= 0 && (!ok || (lag-c.want).Abs() > micFrameTime):
			t.Errorf("%s: found %t at %v; want %v, within 20 ms", c.name, ok, lag, c.want)
		}
	}
}

// TestThePagesPlayReportsTheRawFramesAndItsClock fails if the page's
// player worklet does not report the raw count of frames it rendered, the
// context time it made the report (now), and the time the last of them is
// audible (at: now plus the base and output latencies the page gave it),
// or if the page does not send them so, and its audio route on each change
// it can see (Sol's ninth review, findings 3, 4 and 8: a count less the
// output latency froze at 0 on a slow output). The worklet runs in node,
// when the runner has it. The control: the raw count, 1024 frames after 16
// blocks at 48 kHz.
func TestThePagesPlayReportsTheRawFramesAndItsClock(t *testing.T) {
	t.Parallel()
	js, err := page.ReadFile("page/app.js")
	if err != nil {
		t.Fatal(err)
	}
	app := string(js)
	for _, want := range []string{`send({ type: "played", gen: m.gen, frames: m.frames, now: m.now, at: m.at, idle: m.idle })`, `type: "route"`,
		`"devicechange"`, `"sinkchange"`, `"statechange"`, "enumerateDevices", `"mute", "unmute", "ended"`} {
		if !strings.Contains(app, want) {
			t.Errorf("app.js lacks %q", want)
		}
	}
	if strings.Contains(app, "SPEAKER_RATE") {
		t.Error("app.js still takes the output latency's frames off the count")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node to run the page's worklet")
	}
	src, err := page.ReadFile("page/worklet.js")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "worklet.js")
	if err := os.WriteFile(path, src, 0o600); err != nil {
		t.Fatal(err)
	}
	const script = `
const fs = require("fs");
const vm = require("vm");
const src = fs.readFileSync(process.argv[1], "utf8");
function run(latency) {
  const g = { sampleRate: 48000, currentTime: 0, procs: {} };
  g.AudioWorkletProcessor = class {
    constructor() {
      this.port = { posted: [], postMessage(m) { this.posted.push(m); } };
    }
  };
  g.registerProcessor = (name, cls) => { g.procs[name] = cls; };
  vm.createContext(g);
  vm.runInContext(src, g);
  const p = new g.procs.player();
  if (latency) p.port.onmessage({ data: { type: "latency", base: 0.01, output: 0.31 } });
  p.port.onmessage({ data: { type: "pcm", data: new Int16Array(24000).fill(1000).buffer } });
  for (let b = 0; b < 16; b++) {
    g.currentTime = (b * 128) / 48000;
    p.process([], [[new Float32Array(128)]]);
  }
  return p.port.posted.filter((m) => m.type === "played");
}
console.log(JSON.stringify({ plain: run(false), latency: run(true) }));
`
	out, err := exec.Command(node, "-e", script, path).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v: %s", err, out)
	}
	type report struct {
		Frames int64    `json:"frames"`
		Now    *float64 `json:"now"`
		At     float64  `json:"at"`
	}
	var got struct {
		Plain   []report `json:"plain"`
		Latency []report `json:"latency"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("node's output %q: %v", out, err)
	}
	if len(got.Plain) != 1 || len(got.Latency) != 1 {
		t.Fatalf("the worklet made %d and %d play reports in 16 blocks; want 1 each: %s", len(got.Plain), len(got.Latency), out)
	}
	now := 16 * 128 / 48000.0
	for _, c := range []struct {
		name  string
		r     report
		extra float64
	}{{"no latency given", got.Plain[0], 0}, {"a base latency of 10 ms and an output latency of 310 ms", got.Latency[0], 0.32}} {
		if c.r.Frames != 1024 {
			t.Errorf("control: %s: the report counts %d frames; want the raw 1024", c.name, c.r.Frames)
		}
		if c.r.Now == nil || math.Abs(*c.r.Now-now) > 1e-9 {
			t.Errorf("%s: the report's now = %v; want %v", c.name, c.r.Now, now)
		}
		if math.Abs(c.r.At-(now+c.extra)) > 1e-9 {
			t.Errorf("%s: the report's at = %v; want %v", c.name, c.r.At, now+c.extra)
		}
	}
}

// TestThePageReportsItsAudioRoute fails if the server does not take the
// page's route message into the call (Call.Route; Sol's ninth review,
// finding 4, item 2): the first report starts generation 1 with the
// latencies it gives, the same report again changes nothing, and another
// output starts generation 2. The control: the page's latency message
// still reaches the call.
func TestThePageReportsItsAudioRoute(t *testing.T) {
	t.Parallel()
	f := outFunctions(t, testOutcomes())
	conv := newFakeConv()
	s, err := NewServer(ServerConfig{PathToken: testToken, Logins: []string{testLogin}, Engine: "test", Logf: t.Logf,
		NewCall: func(ctx context.Context, send func(bool, []byte) error, seed voice.Seed) (*Call, error) {
			return StartCall(ctx, &CallConfig{Voice: &fakeVoice{conv: conv}, Functions: f, Audit: f.cfg.Audit, Send: send, Seed: seed,
				SessionID: "test", Logf: t.Logf})
		}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	h := http.Header{}
	h.Set(LoginHeader, testLogin)
	h.Set("Origin", srv.URL)
	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/"+testToken+"/ws", h)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()
	a := f.cfg.Audit
	count := func(event string) int { return r7cCount(a, event) }
	send := func(msg string) {
		t.Helper()
		if err := conn.WriteMessage(websocket.TextMessage, []byte(msg)); err != nil {
			t.Fatal(err)
		}
	}
	send(`{"type":"latency","input":0.1,"output":0.02,"base":0.01}`)
	waitFor(t, "control: the call to take the page's latencies", func() bool { return count("page_latency") > 0 })
	const speaker = `{"type":"route","route":{"input_id":"mic","input_label":"Test microphone","output_id":"default","output_label":"Test speaker",` +
		`"live":true,"input":0.1,"base":0.01,"output":0.02}}`
	const headset = `{"type":"route","route":{"input_id":"mic","input_label":"Test microphone","output_id":"bt","output_label":"Test headset (Bluetooth)",` +
		`"live":true,"input":0.1,"base":0.01,"output":0.2}}`
	for i, c := range []struct {
		msg     string
		gen     int64
		changed bool
	}{{speaker, 1, true}, {speaker, 1, false}, {headset, 2, true}} {
		send(c.msg)
		waitFor(t, "the call to take the page's route", func() bool { return count("page_route") > i })
		got := r7cLast(a, "page_route")
		if got["gen"] != c.gen || got["changed"] != c.changed {
			t.Errorf("route report %d: page_route = %v; want gen %d, changed %t", i+1, got, c.gen, c.changed)
		}
	}
	if got := r7cLast(a, "page_route"); got["output_ms"] != int64(200) || got["bluetooth"] != true {
		t.Errorf("the headset's page_route = %v; want output_ms 200, bluetooth true", got)
	}
}
