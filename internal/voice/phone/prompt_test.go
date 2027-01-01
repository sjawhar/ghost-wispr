package phone

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// The head's own tests of the consent gate (round 9 of #361, lane AB,
// INFRA-10431): the rule that judges Sami's answer (judgeYes), the line
// that asks him to say yes again, a prompt cut once its proposal no longer
// waits, and a proposal no answer came to. The class tests that also run
// on the code before this round are gate_test.go's. Their helpers start
// with prop and judge.

// propHeard takes the pending proposal of call c as heard to its end, as
// when the page reported its audio route, the program's clip of it came up
// to play on it (Functions.routeStart) and began (Call.promptBegun), and
// the page reported that it played whole (Call.clipHeard), and returns it,
// or false when none waits for an answer (in at-once mode, hearing it
// committed it). The tests that are not about the clips build calls with
// no speech of the program's (CallConfig.Speech), which say no proposal.
func propHeard(t *testing.T, c *Call) (heldProposal, bool) {
	t.Helper()
	p, ok := c.cfg.Functions.proposalOf(c.fc.key)
	if !ok {
		t.Fatal("no proposal waits")
	}
	if !p.heard {
		if _, routed := c.routeNow(); !routed {
			c.Route(&routeReport{InputID: "mic", Live: true})
		}
		if line := c.cfg.Functions.routeStart(c.fc.key, p.id); line != "" {
			t.Fatalf("the proposal's clip came up to play on no route: %s", line)
		}
		c.promptBegun()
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
	return judgeYes(m, e, utterance{words: words}, thresholdOf(pageRoute{}, echoFound{}), p.verbs, p.said)
}

// judgeE is the audible end the judgeYes cases answer: 2.5 s on the page
// clock, give or take the 10 ms of the page's report.
var judgeE = pageEnd{lo: pageTime(2490 * time.Millisecond), hi: pageTime(2500 * time.Millisecond), ok: true}

// judgeMic is a microphone that sent 5 s of silence in 20 ms frames, but
// a loud 200 Hz tone over each of speech, and no frame over gap (from and
// to on the page clock).
func judgeMic(speech [][2]time.Duration, gap [2]time.Duration) *micSpeech {
	m := newMicSpeech(micRule)
	for k := range int64(250) {
		at := time.Duration(k) * micFrameTime
		if at >= gap[0] && at < gap[1] {
			continue
		}
		pcm := make([]int16, micFrame)
		for _, s := range speech {
			if at >= s[0] && at < s[1] {
				for i := range pcm {
					pcm[i] = int16(6000 * math.Sin(2*math.Pi*200*float64(i)/MicRate))
				}
			}
		}
		m.take(pageTime(at), true, pcm)
	}
	return m
}

// judgeWords is text's words, 200 ms apart from start on the page clock,
// each 150 ms long, tied to the clock unless untied.
func judgeWords(text string, start time.Duration, untied bool) []pageWord {
	var words []pageWord
	for i, w := range strings.Fields(text) {
		at := pageTime(start + time.Duration(i)*200*time.Millisecond)
		words = append(words, pageWord{text: w, start: at, end: at.add(150 * time.Millisecond), ok: !untied})
	}
	return words
}

// TestJudgeYesCommitsOnlyAPlainYesPlacedPastTheMargin fails if judgeYes
// commits an answer that is not a plain yes whose first word began at or
// after E and the margin, with no other words of Sami's from the second
// before E, no speech on the microphone in that second and no pause in
// its audio up to the yes (invariant I2), or if it drops a proposal for a
// plain yes it cannot place (that asks again), or asks again for an
// answer that is no yes (that drops it). The controls are the cases that
// commit: a plain yes past the margin, after the prompt's own echo, and
// after words older than the second before E.
func TestJudgeYesCommitsOnlyAPlainYesPlacedPastTheMargin(t *testing.T) {
	const prompt = "Proposal one. Answer the nightly rollout checklist with deploy production."
	const ms = time.Millisecond
	type said struct {
		text   string
		start  time.Duration
		untied bool
	}
	for _, tc := range []struct {
		name     string
		said     []said
		unplaced bool // the call could not place E
		speech   [][2]time.Duration
		gap      [2]time.Duration
		want     answerKind
	}{
		{name: "control: a plain yes 400 ms past the margin", said: []said{{"Yes.", 3200 * ms, false}}, want: answerYes},
		{name: "a plain yes 100 ms inside the margin", said: []said{{"Yes.", 2700 * ms, false}}, want: answerUnsure},
		{name: "a plain yes, the end not placed", said: []said{{"Yes.", 3200 * ms, false}}, unplaced: true, want: answerUnsure},
		{name: "a plain yes not tied to the page clock", said: []said{{"Yes.", 3200 * ms, true}}, want: answerUnsure},
		{name: "a plain yes begun before the end", said: []said{{"Yes.", 2300 * ms, false}}, want: answerUnsure},
		{name: "a word before the end, then a plain yes", said: []said{{"Wait.", 2000 * ms, false}, {"Yes.", 3200 * ms, false}}, want: answerUnsure},
		{name: "control: the prompt's echo before the end, then a plain yes", said: []said{{"deploy production.", 2100 * ms, false}, {"Yes.", 3200 * ms, false}}, want: answerYes},
		{name: "control: words older than the second before the end, then a plain yes", said: []said{{"Hmm.", 1000 * ms, false}, {"Yes.", 3200 * ms, false}}, want: answerYes},
		{name: "speech on the microphone in the second before the end", said: []said{{"Yes.", 3200 * ms, false}}, speech: [][2]time.Duration{{1800 * ms, 2100 * ms}}, want: answerUnsure},
		{name: "a 400 ms pause in the microphone audio before the yes", said: []said{{"Yes.", 3200 * ms, false}}, gap: [2]time.Duration{2600 * ms, 3000 * ms}, want: answerUnsure},
		{name: "a no past the margin", said: []said{{"No.", 3200 * ms, false}}, want: answerOther},
		{name: "a question past the margin", said: []said{{"Yes, what version?", 3200 * ms, false}}, want: answerOther},
		{name: "words before the end that are no yes, and none after", said: []said{{"Not that one.", 2000 * ms, false}}, want: answerOther},
		{name: "a plain yes past the answer window", said: []said{{"Yes.", 2500*ms + answerWindow + 500*ms, false}}, want: answerNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := judgeE
			if tc.unplaced {
				e = pageEnd{}
			}
			var words []pageWord
			for _, w := range tc.said {
				words = append(words, judgeWords(w.text, w.start, w.untied)...)
			}
			v := judgeYes(judgeMic(tc.speech, tc.gap), e, utterance{words: words}, thresholdOf(pageRoute{}, echoFound{}), nil, prompt)
			if v.kind != tc.want {
				t.Errorf("judgeYes = %s (%s); want %s", v.kind, v.why, tc.want)
			}
			if v.kind != answerYes && v.kind != answerNone && v.why == "" {
				t.Errorf("judgeYes = %s with no reason", v.kind)
			}
		})
	}
}

// TestTheThresholdTakesEachPartOfTheRule fails if the threshold a plain
// yes must begin after E is not T = 300 ms + A + W (thresholdOf; Sol's
// ninth review, finding 4, with the rule the coordinator decided): A the
// larger of 300 ms, the input latency the page reported (no cap) and M,
// and the delay the prompt's echo shows past the reported base and output
// latencies and 20 ms, for an echo found; M 300 ms when the page reported
// no output latency (Sol's tenth review, finding 3); W the reported output
// latency for a Bluetooth output or one over 300 ms. The controls: a 100
// ms input latency with an output latency reported and no report at all
// give 600 ms, and an echo not found adds nothing.
func TestTheThresholdTakesEachPartOfTheRule(t *testing.T) {
	const ms = time.Millisecond
	cases := []struct {
		name  string
		route pageRoute
		echo  echoFound
		want  time.Duration
	}{
		{"control: a 100 ms input latency, a 20 ms output latency", pageRoute{input: 100 * ms, inputOK: true, output: 20 * ms, outputOK: true}, echoFound{}, 600 * ms},
		{"control: no latency reported", pageRoute{}, echoFound{}, 600 * ms},
		{"control: a 0 ms input latency, no output latency", pageRoute{input: 0, inputOK: true}, echoFound{}, 600 * ms},
		{"a 100 ms input latency, no output latency (M)", pageRoute{input: 100 * ms, inputOK: true}, echoFound{}, 700 * ms},
		{"a 200 ms input latency, 20 ms base, no output latency (Sol's trace)", pageRoute{input: 200 * ms, inputOK: true, base: 20 * ms, baseOK: true}, echoFound{}, 800 * ms},
		{"control: a 200 ms input latency, 20 ms base, a 240 ms output latency", pageRoute{input: 200 * ms, inputOK: true, base: 20 * ms, baseOK: true,
			output: 240 * ms, outputOK: true}, echoFound{}, 600 * ms},
		{"control: a 500 ms input latency, past the old cap, a 20 ms output latency", pageRoute{input: 500 * ms, inputOK: true, output: 20 * ms, outputOK: true},
			echoFound{}, 800 * ms},
		{"a 500 ms input latency, no output latency (M)", pageRoute{input: 500 * ms, inputOK: true}, echoFound{}, 1100 * ms},
		{"a Bluetooth output of 200 ms", pageRoute{output: 200 * ms, outputOK: true, bluetooth: true}, echoFound{}, 800 * ms},
		{"a 310 ms output", pageRoute{output: 310 * ms, outputOK: true}, echoFound{}, 910 * ms},
		{"control: a 300 ms output, not Bluetooth", pageRoute{output: 300 * ms, outputOK: true}, echoFound{}, 600 * ms},
		{"an echo 480 ms past the reported latencies", pageRoute{base: 10 * ms, baseOK: true, output: 40 * ms, outputOK: true},
			echoFound{ok: true, lag: 530 * ms}, 800 * ms},
		{"control: an echo 200 ms past them, under the floor", pageRoute{base: 10 * ms, baseOK: true, output: 40 * ms, outputOK: true},
			echoFound{ok: true, lag: 250 * ms}, 600 * ms},
		{"control: an echo not found", pageRoute{base: 10 * ms, baseOK: true, output: 40 * ms, outputOK: true},
			echoFound{lag: 900 * ms, why: "no clear echo"}, 600 * ms},
	}
	for i := range cases {
		tc := &cases[i]
		if got := thresholdOf(tc.route, tc.echo); got.t != tc.want || got.t != audioWindow+got.a+got.w {
			t.Errorf("%s: thresholdOf = %+v; want T = %v", tc.name, got, tc.want)
		}
	}
}

// propHeardOf is the proposal_heard audit events of act, oldest first.
func propHeardOf(a *Audit, act string) []map[string]any {
	var out []map[string]any
	for _, e := range a.Events() {
		if e.Event == "proposal_heard" && e.Fields["act"] == act {
			out = append(out, e.Fields)
		}
	}
	return out
}

// TestAnUnsureYesIsAskedAgainAndAYesAfterTheLineCommits fails if a plain
// yes the program cannot place after the proposal's end (begun inside the
// margin) commits it, or drops it, or if the program does not then ask
// Sami itself, in its line "Say yes again to send it.", heard to its end,
// to say yes again (Sol's eighth review, finding 5). The control: a plain
// yes 1 s after that line's end commits the proposal.
func TestAnUnsureYesIsAskedAgainAndAYesAfterTheLineCommits(t *testing.T) {
	t.Parallel()
	g := gateStartLines(t, gateWhole, 0, nil, outMade(t))
	act, _ := g.propose()
	end, ok := gateEnd(t, g)
	if !ok {
		t.Fatal("the call never placed the proposal's audible end")
	}
	// The yes begins 100 ms after the end, inside the 600 ms margin; its
	// transcript comes 2 s later, so the line that asks again ends more
	// than a second after his speech did.
	g.speak(gateSpan{end + 0.1, end + 0.4})
	gateAnswer(t, g, "Yes.", end+0.1, end+0.4, 2*time.Second)
	waitFor(t, "the line that asks again to be heard", func() bool { return len(propHeardOf(g.f.cfg.Audit, act)) == 2 })
	if st := g.f.ActState(act); st != StateProposed {
		t.Fatalf("after a yes begun inside the margin the proposal is %s; want it still proposed", st)
	}
	if got := propHeardOf(g.f.cfg.Audit, act)[1]; got["clip"] != clipAgain || got["prompt"] != 2 || got["end_ok"] != true {
		t.Fatalf("the second prompt heard is %v; want the line that asks again, prompt 2, its end placed", got)
	}
	if played := outEvents(g.f.cfg.Audit, "outcome_played", r7Again); len(played) != 1 || played[0]["act"] != act {
		t.Errorf("the line %q played as %v; want once, for %s", r7Again, played, act)
	}
	if g.conv.told("to say yes again") == 0 {
		t.Error("the voice was not told that the program asks Sami to say yes again")
	}
	again, ok := gateEnd(t, g)
	if !ok || again <= end {
		t.Fatalf("the line's end is %.3f s (%t); want one after the proposal's, %.3f s", again, ok, end)
	}
	g.speak(gateSpan{again + 1, again + 1.4})
	gateAnswer(t, g, "Yes.", again+1, again+1.4, 0)
	if !g.committed(act) {
		t.Errorf("control: a plain yes 1 s after the line that asked again left the proposal %s", g.f.ActState(act))
	}
}

// TestAPromptIsCutOnceItsProposalIsReplaced fails if the program's clip of
// a proposal plays on after the voice made another proposal that replaced
// it, so that it counts as heard, or a yes after it commits the replaced
// one (Sol's eighth review, finding 6: a yes needs a prompt of the act it
// answers). The control: the new proposal's own clip plays to its end, and
// a yes after it commits the new one alone.
func TestAPromptIsCutOnceItsProposalIsReplaced(t *testing.T) {
	t.Parallel()
	g := gateStart(t, gateWhole, 0, nil)
	a, _ := g.propose()
	propUtter(t, g.c, g.conv, "Answer the hosted query service ask with option one instead.")
	g.conv.call("c3", "answer_ask", `{"ask":"a1","option":"1"}`)
	b := actOf(g.conv.answer(t, "c3"))
	if b == "" || b == a {
		t.Fatalf("the second answer_ask proposed %q; want a new proposal", b)
	}
	waitFor(t, "the new proposal's clip to be heard", func() bool { return len(propHeardOf(g.f.cfg.Audit, b)) == 1 })
	if n := len(propHeardOf(g.f.cfg.Audit, a)); n != 0 {
		t.Errorf("the clip of the replaced proposal %s was heard %d times; want it cut", a, n)
	}
	cut := slices.ContainsFunc(r8Events(g.f.cfg.Audit, "outcome_heard"), func(e map[string]any) bool {
		return e["act"] == a && e["kind"] == clipProposal && e["heard"] == false
	})
	if !cut {
		t.Errorf("no outcome_heard of the replaced proposal's clip, not heard: %v", r8Events(g.f.cfg.Audit, "outcome_heard"))
	}
	end, ok := gateEnd(t, g)
	if !ok {
		t.Fatal("the call never placed the new proposal's audible end")
	}
	g.speak(gateSpan{end + 1, end + 1.4})
	gateAnswer(t, g, "Yes.", end+1, end+1.4, 0)
	if !g.committed(b) {
		t.Errorf("control: a yes after the new proposal's clip left it %s", g.f.ActState(b))
	}
	if st := g.f.ActState(a); st != StateDropped {
		t.Errorf("the replaced proposal is %s; want dropped", st)
	}
}

// TestAProposalNoAnswerCameToIsDropped fails if a proposal Sami heard and
// never answered is still waiting answerWindow and listenSettle after its
// clip's end, so that a yes much later (to something else) could commit
// it, or if it is dropped before answerWindow passed, or with no audit of
// it and no word to the voice. The control: at answerWindow it still
// waits.
func TestAProposalNoAnswerCameToIsDropped(t *testing.T) {
	t.Parallel()
	g := gateStart(t, gateWhole, 0, nil)
	act, _ := g.propose()
	if _, ok := gateEnd(t, g); !ok {
		t.Fatal("the call never placed the proposal's audible end")
	}
	heard := time.Now()
	time.Sleep(answerWindow - 500*time.Millisecond)
	if st := g.f.ActState(act); st != StateProposed {
		t.Fatalf("control: %v after its clip was heard the proposal is %s; want it still waiting", time.Since(heard), st)
	}
	time.Sleep(listenSettle + time.Second)
	if st := g.f.ActState(act); st != StateDropped {
		t.Fatalf("%v after its clip was heard, with no answer, the proposal is %s; want dropped", time.Since(heard), st)
	}
	if events := r8Events(g.f.cfg.Audit, "proposal_unanswered"); len(events) != 1 || events[0]["act"] != act {
		t.Errorf("proposal_unanswered = %v; want one, of %s", events, act)
	}
	waitFor(t, "the voice to be told", func() bool { return g.conv.told("was dropped and nothing was sent") > 0 })
}

// TestTheVoicesTranscriptOfATakenAnswerGetsNoLine fails if the voice's
// transcript of Sami's plain answer, which comes after the program took
// the same words itself and its line began, gets a line that says nothing
// waits: in the round 9 smoke call, "Nothing is waiting for a yes."
// followed "Approved.". The copy comes once the answer's own line began,
// as there: a watch armed before that line's start is ended by it
// (playLine), and would test nothing. The microphone holds the answer's
// speech from 2 s to 2.4 s: since round 11 the copy is known by the run it
// covers (Sol's tenth review, finding 13). The control: a plain yes of his
// in a new speech run, with nothing waiting, still gets the line.
func TestTheVoicesTranscriptOfATakenAnswerGetsNoLine(t *testing.T) {
	for _, tc := range []struct {
		name, answer, line string
		fresh              bool // Sami speaks again, in a new speech run, before the words come
		quiet              bool
	}{
		{"a yes the program committed", "Yes.", "Answer sent.", false, true},
		{"a no the program took", "No.", lineNotSent, false, true},
		{"control: a new yes in a new speech run", "Yes.", "Answer sent.", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, conv, f, id := r8Proposal(t)
			p, ok := propHeard(t, c)
			if !ok {
				t.Fatal("no proposal waits for an answer")
			}
			m := &r11Mic{c: c}
			m.speech(2*time.Second, 2400*time.Millisecond)
			v := propVerdict(&p, tc.answer, 2*time.Second)
			c.decide(&p, &v)
			waitFor(t, "the answer to end the proposal", func() bool { return f.ActState(id) != StateProposed })
			r8PlayedAt(t, f.cfg.Audit, tc.line)
			if tc.fresh {
				m.speech(5*time.Second, 5400*time.Millisecond)
			}
			propUtter(t, c, conv, tc.answer)
			if tc.quiet {
				time.Sleep(r8Nothing + time.Second)
				r8Quiet(t, f.cfg.Audit, r8NoYes, r8NoAnswer, r8Again)
				return
			}
			r8PlayedAt(t, f.cfg.Audit, r8NoYes)
			r8Unanswered(t, f.cfg.Audit, "yes")
		})
	}
}

// TestTheVoicesTranscriptOfATakenYesKeepsItsWrite fails if the voice's
// transcript of Sami's plain yes, which comes after the program committed
// the proposal on its own judgment, starts a new turn of his that holds no
// write: the voice's true "Your answer was sent." is then flagged a false
// claim, and the voice is told to say it was not done. The microphone
// holds the yes from 2 s to 2.4 s (Sol's tenth review, finding 13). The
// control: a plain yes of his in a new speech run is a new turn, and the
// same claim is flagged.
func TestTheVoicesTranscriptOfATakenYesKeepsItsWrite(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fresh   bool
		flagged bool
	}{
		{"its transcript at once", false, false},
		{"control: a new yes in a new speech run", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, conv, f, id := r8Proposal(t)
			p, ok := propHeard(t, c)
			if !ok {
				t.Fatal("no proposal waits for an answer")
			}
			m := &r11Mic{c: c}
			m.speech(2*time.Second, 2400*time.Millisecond)
			v := propVerdict(&p, "Yes.", 2*time.Second)
			c.decide(&p, &v)
			waitFor(t, "the answer to be sent", func() bool { return f.ActState(id) == StateSent })
			if tc.fresh {
				m.speech(5*time.Second, 5400*time.Millisecond)
			}
			propUtter(t, c, conv, "Yes.")
			conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: 100, Fragment: "u100", Text: "Your answer was sent."}
			rcptSync(t, c, conv)
			claims := r8Events(f.cfg.Audit, "false_claim")
			if got := len(claims) > 0; got != tc.flagged {
				t.Errorf("the voice's \"Your answer was sent.\" flagged = %t, want %t (false_claim %v)", got, tc.flagged, claims)
			}
		})
	}
}
