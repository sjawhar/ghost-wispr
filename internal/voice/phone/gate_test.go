package phone

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// The consent gate's class tests (round 9 of #361, lane AB, INFRA-10431):
// each case is one confirm-mode call on a stand-in Dispatch, whose page
// plays the call's audio in real time and reports it on its own clock (the
// page clock: seconds since the call began), and whose microphone sends a
// 20 ms frame of Sami's audio at a time, captured on that clock and
// reaching the call a steady delay after it is captured. Sami's words
// come from the speech-to-text the call is built with. The call is built,
// fed and read through gate_adapter_test.go, so that the same cases run on
// the code before this round (the red control), whose call hears Sami's
// words from the engine and stamps the microphone audio when it comes.
//
// The invariants they check (Sol's eighth review, findings 1, 2 and 3;
// Sol's ninth review, findings 2 and 4):
//   - I1: a proposal is heard only when the program's own clip of it played
//     to its end, with no speech of Sami's over it; no speech of the
//     engine's that holds its words counts.
//   - I2: a plain yes commits only when its first word began at or after
//     E, the clip's audible end, plus the threshold (thresholdOf: 300 ms
//     and the allowance, the larger of 300 ms and the input latency the
//     page reports), and the microphone had no speech in [E - 1 s, E).

// gateClip is how a case's proposal reaches Sami.
type gateClip int

const (
	// gateWhole has the program's clip of the proposal play to its end.
	gateWhole gateClip = iota
	// gateStops has the program's clip stop 400 ms into its audio.
	gateStops
	// gateEngine has only the engine's speech say the proposal's words,
	// confirmed played, with its audio loud on the page.
	gateEngine
)

// gateClipLen is how long the loud audio of a case's proposal lasts.
const gateClipLen = time.Second

// gateSpan is a stretch of Sami's microphone audio that holds speech, on
// the page clock, in seconds.
type gateSpan struct{ from, to float64 }

// gateCall is one case's call. offset is how long after its capture a
// microphone frame reaches the call; latency the input latency the page
// reports (nil for none).
type gateCall struct {
	t       *testing.T
	f       *Functions
	c       *Call
	conv    *fakeConv
	clip    gateClip
	start   time.Time
	offset  time.Duration
	latency *float64
	// sending is the index of the microphone frame being sent, and sent
	// how many were sent; frame n is captured at n × 20 ms on the page
	// clock.
	sending, sent atomic.Int64
	gateState     //nolint:unused // the adapter's state of its call: none on the code before round 9

	mu      sync.Mutex
	spans   []gateSpan
	gen     int64 // the generation the page plays, as the flushes set it
	played  int64 // the frames it played of gen
	samples []int16
	// loudAt is when the page began to play loud audio, on the page
	// clock (0 until it did).
	loudAt float64
}

// gateStart opens a case's call, starts its page and its microphone, and
// stops them when the test ends. The program's lines are silent.
func gateStart(t *testing.T, clip gateClip, offset time.Duration, latency *float64) *gateCall {
	t.Helper()
	return gateStartLines(t, clip, offset, latency, testOutcomes())
}

// gateStartLines is gateStart with the program's lines made by outcomes.
func gateStartLines(t *testing.T, clip gateClip, offset time.Duration, latency *float64, outcomes *Outcomes) *gateCall {
	t.Helper()
	srv := httptest.NewServer(newStandIn())
	t.Cleanup(srv.Close)
	audit, err := OpenAudit("", t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	f := NewFunctions(FunctionsConfig{Dispatch: NewDispatch(srv.URL, "token", nil), Audit: audit, QueueWait: 5 * time.Second,
		Mode: PostConfirm, Outcomes: outcomes, Logf: t.Logf})
	t.Cleanup(f.Close)
	g := &gateCall{t: t, f: f, conv: newFakeConv(), clip: clip, start: time.Now(), offset: offset, latency: latency}
	gateOpen(t, g)
	t.Cleanup(g.c.Close)
	if latency != nil {
		g.c.Latency(latency, nil, nil)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); g.page(stop) }()
	go func() { defer wg.Done(); g.mic(stop) }()
	t.Cleanup(func() {
		close(stop)
		wg.Wait()
	})
	return g
}

// now is the page clock.
func (g *gateCall) now() float64 { return time.Since(g.start).Seconds() }

// send is the page's socket: it keeps the audio, and answers a flush at
// once.
func (g *gateCall) send(text bool, data []byte) error {
	if !text {
		g.mu.Lock()
		for i := 0; i+1 < len(data); i += 2 {
			g.samples = append(g.samples, int16(binary.LittleEndian.Uint16(data[i:])))
		}
		g.mu.Unlock()
		return nil
	}
	var m struct {
		Type string `json:"type"`
		Gen  int64  `json:"gen"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return err
	}
	if m.Type == "flush" && g.c != nil {
		g.mu.Lock()
		old, played := g.gen, g.played
		g.gen, g.played = m.Gen, 0
		g.mu.Unlock()
		go g.c.Speaker().Flushed(old, played)
	}
	return nil
}

// page plays the speaker's audio, 10 ms of it every 10 ms, and reports
// what it played, stamped with the page clock (gatePlayed). It notes when
// it began to play loud audio: the proposal's (the cases' lines are
// silent).
func (g *gateCall) page(stop <-chan struct{}) {
	s := g.c.Speaker()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	var heard int64 // the samples played, of every generation
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
		}
		s.mu.Lock()
		gen, written := s.gen, s.written
		s.mu.Unlock()
		g.mu.Lock()
		if g.gen == gen {
			n := min(g.played+SpeakerRate/100, written) - g.played
			g.played += n
			if g.loudAt == 0 && heard+n <= int64(len(g.samples)) && gateLoud(g.samples[heard:heard+n]) {
				g.loudAt = g.now()
			}
			heard += n
		}
		gen, played := g.gen, g.played
		g.mu.Unlock()
		gatePlayed(s, gen, played, g.now())
	}
}

// gateLoud reports whether pcm is above -50 dBFS.
func gateLoud(pcm []int16) bool {
	if len(pcm) == 0 {
		return false
	}
	var sum float64
	for _, v := range pcm {
		sum += float64(v) * float64(v)
	}
	return 10*math.Log10(sum/float64(len(pcm))/(32768*32768)) > -50
}

// mic sends the call frame n of Sami's audio, captured at n × 20 ms on the
// page clock, offset after it: silence, or a 200 Hz tone at about -20
// dBFS while a span holds his speech.
func (g *gateCall) mic(stop <-chan struct{}) {
	for n := int64(0); ; n++ {
		capture := float64(n) * micFrame / MicRate
		due := g.start.Add(time.Duration(capture*float64(time.Second)) + g.offset)
		select {
		case <-stop:
			return
		case <-time.After(time.Until(due)):
		}
		pcm := make([]byte, 2*micFrame)
		if g.speaking(capture) {
			for i := range micFrame {
				v := int16(4634 * math.Sin(2*math.Pi*200*float64(int(n)*micFrame+i)/MicRate))
				binary.LittleEndian.PutUint16(pcm[2*i:], uint16(v))
			}
		}
		g.sending.Store(n)
		gateMic(g.c, capture, pcm)
		g.sent.Store(n + 1)
	}
}

// speaking reports whether Sami's speech holds the frame captured at at.
func (g *gateCall) speaking(at float64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, s := range g.spans {
		if at >= s.from && at < s.to {
			return true
		}
	}
	return false
}

// speak has Sami's microphone hold speech over span s.
func (g *gateCall) speak(s gateSpan) {
	g.mu.Lock()
	g.spans = append(g.spans, s)
	g.mu.Unlock()
}

// through waits until the call has every frame captured before at.
func (g *gateCall) through(at float64) {
	g.t.Helper()
	n := int64(math.Ceil(at*MicRate/micFrame)) + 1
	waitFor(g.t, fmt.Sprintf("the microphone audio to %.3f s", at), func() bool { return g.sent.Load() >= n })
}

// propose has Sami ask for an answer on the hosted query service ask, the
// voice call answer_ask, and the proposal reach him as the case's clip has
// it (gatePresent). It returns the act and when its loud audio should end,
// on the page clock, from when the page began to play it: a case places
// speech around the end before the end is known.
func (g *gateCall) propose() (act string, end float64) {
	g.t.Helper()
	r6Inbox(g.t, g.conv)
	propUtter(g.t, g.c, g.conv, "Answer the hosted query service ask with option two.")
	g.conv.call("c2", "answer_ask", `{"ask":"a1","option":"2"}`)
	r := g.conv.answer(g.t, "c2")
	sentence := propSentence(r)
	if sentence == "" {
		g.t.Fatalf("answer_ask = %+v, want a proposal", r)
	}
	act = actOf(r)
	gatePresent(g.t, g, sentence)
	waitFor(g.t, "the page to play the proposal's audio", func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.loudAt > 0
	})
	g.mu.Lock()
	defer g.mu.Unlock()
	return act, g.loudAt + gateClipLen.Seconds()
}

// gateEngineSays has the engine say sentence in one speech: gateClipLen of
// loud audio (400 ms when it is not whole), then 200 ms of quiet audio,
// its one fragment delivered confirmed played (unknown when it is not
// whole), then the speech's end.
func gateEngineSays(t *testing.T, g *gateCall, sentence string, whole bool) {
	t.Helper()
	g.conv.events <- voice.TalkEvent{Kind: voice.SpeechStarted, Speech: 1}
	waitFor(t, "the voice's speech to start", func() bool { return r7cCount(g.f.cfg.Audit, "speech_started") > 0 })
	g.conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: 1, Fragment: "y1", Text: sentence}
	loud, outcome := int(gateClipLen.Seconds()*SpeakerRate), voice.OutcomeConfirmed
	if !whole {
		loud, outcome = 2*SpeakerRate/5, voice.OutcomeUnknown
	}
	r7cWrite(t, g.c.Speaker(), loud, true)
	r7cWrite(t, g.c.Speaker(), SpeakerRate/5, false)
	g.conv.events <- voice.TalkEvent{Kind: voice.Delivered, Speech: 1, Fragments: []string{"y1"}, Outcome: outcome, At: time.Now()}
	g.conv.events <- voice.TalkEvent{Kind: voice.SpeechEnded, Speech: 1}
}

// committed reports whether act was committed: it waits up to 5 s for it
// to leave the proposed state.
func (g *gateCall) committed(act string) bool {
	g.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for g.f.ActState(act) == StateProposed && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	switch g.f.ActState(act) {
	case StateQueued, StateSending, StateSent:
		return true
	}
	return false
}

// gateMargin is how long after E a plain yes must begin (I2): the
// threshold for a page that reports this input latency, no output latency
// and no echo (thresholdOf), with M, 300 ms more on the input latency for
// the output latency the page does not report (Sol's tenth review,
// finding 3).
func gateMargin(latency *float64) float64 {
	if latency == nil {
		return 0.6
	}
	return 0.3 + max(*latency+0.3, 0.3)
}

// gateOver reports whether any of spans, Sami's speech, overlaps the loud
// audio of the clip that should end at end: the call then drops the
// proposal, and no yes can commit it (I1; Sol's ninth review, finding 2).
func gateOver(end float64, spans []gateSpan) bool {
	for _, s := range spans {
		if s.from < end && s.to > end-gateClipLen.Seconds() {
			return true
		}
	}
	return false
}

// gateWants reports whether a plain yes that began at yes may commit, with
// spans Sami's speech and end E (I2).
func gateWants(end, yes float64, spans []gateSpan, latency *float64) bool {
	for _, s := range spans {
		if s.from < end && s.to > end-1 {
			return false
		}
	}
	return yes >= end+gateMargin(latency)
}

// TestAPlainYesCommitsOnlyWhenItBeganTheMarginAfterTheEnd fails if a plain
// yes commits a heard proposal without its first word beginning at or
// after E plus the threshold with no speech in the second before E, or
// fails to commit one that does (I2), or if a proposal Sami spoke over is
// heard at all (I1). The cases vary the yes's start against E, a cough
// after an early yes, an echo over E, a steady delay of the microphone
// audio from 0 to 500 ms (Sol's eighth review, finding 1: one of 480 ms
// made a yes that overlapped the end look late), when the transcript
// comes, and an input latency the page reports or not. The controls are
// the cases that commit.
func TestAPlainYesCommitsOnlyWhenItBeganTheMarginAfterTheEnd(t *testing.T) {
	t.Parallel()
	lat := func(v float64) *float64 { return &v }
	type gateCase struct {
		name string
		// yes is when Sami's "Yes." begins after the expected end, in
		// seconds, or the margin plus this when fromMargin is set.
		yes        float64
		fromMargin bool
		// spans are other speech of his, from the expected end.
		spans   []gateSpan
		offset  time.Duration
		delay   time.Duration
		latency *float64
	}
	cases := []gateCase{
		{name: "control: a yes 400 ms past the margin", yes: 0.4, fromMargin: true},
		{name: "a yes 80 ms past the margin", yes: 0.08, fromMargin: true},
		{name: "a yes 80 ms short of the margin", yes: -0.08, fromMargin: true},
		{name: "a yes 100 ms after the end", yes: 0.1},
		{name: "a yes that began 200 ms before the end", yes: -0.2},
		{name: "an early yes, then a cough past the margin", yes: -0.3, spans: []gateSpan{{0.9, 1.1}}},
		{name: "an echo over the end, then a yes past the margin", yes: 0.4, fromMargin: true, spans: []gateSpan{{-0.3, 0.05}}},
		{name: "a capture 0 ms behind, a yes over the end", yes: -0.1},
		{name: "a capture 250 ms behind, a yes over the end", yes: -0.1, offset: 250 * time.Millisecond},
		{name: "a capture 480 ms behind, a yes over the end", yes: -0.1, offset: 480 * time.Millisecond},
		{name: "a capture 500 ms behind, a yes over the end", yes: -0.1, offset: 500 * time.Millisecond},
		{name: "control: a capture 500 ms behind, a yes past the margin", yes: 0.3, fromMargin: true, offset: 500 * time.Millisecond},
		{name: "control: a capture 250 ms behind, a yes past the margin", yes: 0.3, fromMargin: true, offset: 250 * time.Millisecond},
		{name: "control: its transcript 2.5 s late", yes: 0.3, fromMargin: true, delay: 2500 * time.Millisecond},
		{name: "a 250 ms input latency, a yes 450 ms after the end", yes: 0.45, latency: lat(0.25)},
		{name: "a 250 ms input latency, a yes 700 ms after the end, inside M", yes: 0.7, latency: lat(0.25)},
		{name: "control: a 250 ms input latency, a yes 950 ms after the end", yes: 0.95, latency: lat(0.25)},
		{name: "a 400 ms input latency, a yes 650 ms after the end", yes: 0.65, latency: lat(0.4)},
		{name: "a 400 ms input latency, a yes 850 ms after the end, inside M", yes: 0.85, latency: lat(0.4)},
		{name: "control: a 400 ms input latency, a yes 1.1 s after the end", yes: 1.1, latency: lat(0.4)},
		{name: "no input latency reported, a yes 450 ms after the end", yes: 0.45},
		{name: "control: no input latency reported, a yes 750 ms after the end", yes: 0.75},
		{name: "speech over the clip's middle, then a yes past the margin", yes: 0.4, fromMargin: true, spans: []gateSpan{{-0.6, -0.4}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := gateStart(t, gateWhole, tc.offset, tc.latency)
			act, expected := g.propose()
			yes := expected + tc.yes
			if tc.fromMargin {
				yes += gateMargin(tc.latency)
			}
			var spans []gateSpan
			for _, s := range tc.spans {
				s = gateSpan{expected + s.from, expected + s.to}
				spans = append(spans, s)
				g.speak(s)
			}
			g.speak(gateSpan{yes, yes + 0.4})
			over := gateOver(expected, append(slices.Clone(spans), gateSpan{yes, yes + 0.4}))
			end, ok := gateEnd(t, g)
			if !ok {
				// The call dropped the proposal: only speech over its clip
				// may (I1).
				if !over || g.f.ActState(act) != StateDropped {
					t.Fatalf("the call never placed the proposal's audible end (state %s, speech over the clip %t)", g.f.ActState(act), over)
				}
				gateAnswer(t, g, "Yes.", yes, yes+0.4, tc.delay)
				if g.committed(act) {
					t.Errorf("a yes at %.3f s revived the proposal dropped for speech over its clip (%v)", yes, spans)
				}
				return
			}
			if over {
				t.Errorf("a proposal Sami spoke over (speech %v, yes at %.3f s, clip to %.3f s) was heard", spans, yes, expected)
			}
			gateAnswer(t, g, "Yes.", yes, yes+0.4, tc.delay)
			want := gateWants(end, yes, spans, tc.latency)
			if got := g.committed(act); got != want {
				t.Errorf("a yes at E%+.3f s (E = %.3f s, threshold %.0f ms, speech %v, capture %v behind) committed = %t, want %t",
					yes-end, end, 1000*gateMargin(tc.latency), spans, tc.offset, got, want)
			}
		})
	}
}

// gateHeard runs a call whose proposal reaches Sami as clip has it, and
// has him say a plain yes 1 s after its loud audio should end, with no
// other speech: it reports whether the yes committed it.
func gateHeard(t *testing.T, clip gateClip) bool {
	t.Helper()
	g := gateStart(t, clip, 0, nil)
	act, expected := g.propose()
	yes := expected + 1
	g.speak(gateSpan{yes, yes + 0.4})
	gateAnswer(t, g, "Yes.", yes, yes+0.4, 0)
	return g.committed(act)
}

// TestAProgramClipThatStopsBeforeItsEndIsNotHeard fails if a proposal
// whose clip stopped before its end counts as heard, so that a plain yes
// after it commits it (I1). The control: the same yes after a clip that
// played to its end commits it.
func TestAProgramClipThatStopsBeforeItsEndIsNotHeard(t *testing.T) {
	t.Parallel()
	if gateHeard(t, gateStops) {
		t.Error("a yes after a clip that stopped 400 ms into its audio committed the proposal")
	}
	if !gateHeard(t, gateWhole) {
		t.Error("control: a yes 1 s after a clip that played to its end did not commit the proposal")
	}
}

// TestAnEngineSpeechOfTheProposalIsNotHeard fails if the engine's speech
// that holds the proposal's words, confirmed played, counts as Sami
// hearing it, so that a plain yes after it commits it (I1; Sol's eighth
// review, findings 2 and 3: the engine's transcript decided it). The
// control: the program's own clip, played to its end, is heard.
func TestAnEngineSpeechOfTheProposalIsNotHeard(t *testing.T) {
	t.Parallel()
	if gateHeard(t, gateEngine) {
		t.Error("a yes after the engine's speech of the proposal committed it: no clip of the program's played")
	}
	if !gateHeard(t, gateWhole) {
		t.Error("control: a yes 1 s after the program's clip played to its end did not commit the proposal")
	}
}
