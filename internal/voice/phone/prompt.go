package phone

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

// The prompt (round 9 of sjawhar/ghost-wispr #361, lane AB, INFRA-10431):
// the program says each proposal itself, in a clip it makes from the
// proposal's sentence on a warm Aura socket and plays on the program-line
// path while the engine's audio is held (present). Sami heard it only when
// the page reports that the clip played to its end, which also gives its
// audible end E on the page's clock (Call.lineAudible): no transcript of
// the engine's speech decides it (Sol's eighth review, findings 2 and 3).
// His answer is judged on the program's own speech-to-text of the
// microphone audio, each word placed on the same clock (judgeYes): a plain
// yes commits only when it began the margin after E, with no speech in the
// second before E and no pause in the microphone audio from then to the
// yes (Sol's eighth review, findings 1 and 5).

// answerWindow is how long after the audible end of the prompt Sami's
// answer may begin: with no clear answer begun by then, the proposal is
// dropped, and "Not sent." plays (Call.armAnswer).
const answerWindow = 8 * time.Second

// listenSettle is how long the program waits past answerWindow for the
// transcript of an answer begun inside it: speech-to-text ends an
// utterance 400 ms after its last word (listenURL), and the network adds.
const listenSettle = 2 * time.Second

// The kinds of a clip of the program's that asks Sami about a proposal:
// the proposal's own sentence, and the line that asks him to say yes again
// (againLines).
const (
	clipProposal = "proposal"
	clipAgain    = "again"
)

// answerKind is what an utterance of Sami's is to the prompt it follows
// (judgeYes).
type answerKind int

const (
	// answerNone is no answer: no words of his after the prompt's end, or
	// only its echo.
	answerNone answerKind = iota
	// answerYes is a plain yes that commits the proposal.
	answerYes
	// answerUnsure is a plain yes the program cannot place after the
	// prompt's end: it asks him to say yes again.
	answerUnsure
	// answerOther is any other answer, which drops the proposal.
	answerOther
)

func (k answerKind) String() string {
	switch k {
	case answerYes:
		return "yes"
	case answerUnsure:
		return "unsure"
	case answerOther:
		return "other"
	}
	return "none"
}

// pageWord is one word of the program's own speech-to-text, its start and
// end on the page's clock; ok is false when the frames it came from have no
// stamp (micSpeech.at), or a break of the stream lies between its start
// and its end (micSpeech.joined), so it is tied to no time.
type pageWord struct {
	text       string
	start, end pageTime
	ok         bool
}

// yesVerdict is judgeYes's verdict: the kind, why, the words it judged
// (text), the start of the answer after the prompt's end (start, when it
// has one: late), the threshold it must begin after E (th), the words of
// the answer, or of his early words when there is no answer (words),
// which tie it to the microphone's speech runs (Call.takenLocked), and
// the prompt clip's echo it was judged with (echo): the commit times a
// yes again by it (Functions.answered).
type yesVerdict struct {
	kind  answerKind
	why   string
	text  string
	start pageTime
	late  bool
	th    yesThreshold
	words []pageWord
	echo  echoFound
}

// judgeYes judges u, one utterance of the program's own speech-to-text, as
// Sami's answer to a prompt whose audible end is e, with m the call's
// microphone, th the threshold a yes must begin after E (thresholdOf) and
// prompt the prompt's words. Words that began more than micLookback
// before e (from e.lo) are older than the prompt's end, and count for
// nothing; those from then to e.hi are early. The answer is the first word
// that began in the answerWindow after e.hi and every word after it, those
// past the window too: the window bounds when the answer began, not what
// it holds (Sol's ninth review, finding 5). Early words that are a run of
// the prompt's own words are its echo, and are dropped. A plain yes
// commits (answerYes) only when all of these hold (invariant I2):
//   - e is placed, and every word is tied to the page's clock;
//   - the speech-to-text stream ended the utterance: one it did not end
//     may be only the first words of his answer (Sol's ninth review,
//     finding 6);
//   - no early words remain, and the answer is a plain yes;
//   - its start, the earlier of its first word's and that of the
//     microphone's speech run that holds that word (micSpeech.runAt), is
//     at or after e.hi and th.t; with no run that holds it, the start is
//     the word's alone, and th.t takes wordAlign more;
//   - the microphone has no speech run in [e.lo - micLookback, e.hi);
//   - its frames cover [e.lo - micLookback, the end of the answer's last
//     word] with no pause over micGap.
//
// Each bound errs toward no commit: e.hi is at or after E and e.lo before
// it. A plain yes that fails one of them is unsure, which asks again; an
// answer that is no plain yes is another answer, which drops the
// proposal; an early plain yes with nothing after it is unsure, and other
// early words with nothing after them another answer.
func judgeYes(m *micSpeech, e pageEnd, u utterance, th yesThreshold, verbs [][]string, prompt string) yesVerdict {
	words := u.words
	v := yesVerdict{th: th, text: joinWords(words)}
	tied := e.ok
	for _, w := range words {
		tied = tied && w.ok
	}
	if !tied {
		switch {
		case plainYes(v.text, verbs):
			v.kind = answerUnsure
		case v.text == "" || lineEcho(v.text, []string{prompt}):
			return v
		default:
			v.kind = answerOther
		}
		v.why = "its words or the prompt's end cannot be placed on the page's clock"
		if !e.ok {
			v.why = "the prompt's audible end cannot be placed on the page's clock"
		}
		return v
	}
	from := e.lo.add(-micLookback)
	var early, answer []pageWord
	for i, w := range words {
		if w.start >= e.hi && w.start < e.hi.add(answerWindow) {
			answer = words[i:]
			break
		}
		if w.start >= from && w.start < e.hi {
			early = append(early, w)
		}
	}
	earlyText, answerText := joinWords(early), joinWords(answer)
	if earlyText != "" && lineEcho(earlyText, []string{prompt}) {
		earlyText = ""
	}
	if len(answer) == 0 {
		v.words = early
		switch {
		case earlyText == "":
			v.why = "no words of his after the prompt's end"
		case plainYes(earlyText, verbs):
			v.kind, v.why = answerUnsure, "the yes began before the prompt's end"
		default:
			v.kind, v.why = answerOther, "words of his before the prompt's end, and none after it"
		}
		return v
	}
	v.words = answer
	v.start, v.late = answer[0].start, true
	if on, ok := m.runAt(answer[0].start, answer[0].end); ok {
		v.start = min(v.start, on)
	} else {
		v.th.align = wordAlign
		v.th.t += wordAlign
	}
	if !plainYes(answerText, verbs) {
		v.kind, v.why = answerOther, "the answer was not a plain yes"
		return v
	}
	v.kind = answerUnsure
	switch {
	case u.unended:
		v.why = "the speech-to-text stream ended before his utterance did, so the yes may be only its first words"
	case earlyText != "":
		v.why = fmt.Sprintf("words of his began before the prompt's end: %q", earlyText)
	case v.start < e.hi.add(v.th.t):
		v.why = fmt.Sprintf("the yes began %d ms after the prompt's end, inside the %d ms threshold", v.start.sub(e.hi).Milliseconds(), v.th.t.Milliseconds())
	case m.speechIn(from, e.hi) > 0:
		v.why = "the microphone heard speech in the second before the prompt's end"
	default:
		if gap := m.gapIn(from, answer[len(answer)-1].end); gap != "" {
			v.why = gap
			return v
		}
		v.kind = answerYes
	}
	return v
}

// joinWords is words' text, joined with spaces.
func joinWords(words []pageWord) string {
	parts := make([]string, len(words))
	for i, w := range words {
		parts[i] = w.text
	}
	return strings.Join(parts, " ")
}

// utterance is one utterance of the program's own speech-to-text: its
// words, placed on the page's clock where they can be; unended is set when
// the stream ended with no end of the utterance, and uncovered when the
// stream did not cover the audio after its last word within wholeWait
// (listenStream). An utterance built with neither set is a covered one.
type utterance struct {
	words     []pageWord
	unended   bool
	uncovered bool
}

// present has the program say proposal id itself, once its call made it:
// the engine's audio is held (holdEngine) until no proposal waits, so no
// speech of the engine's comes between the proposal and Sami's answer, and
// the clip is queued on the program-line path (outcomeSay, streamed). The
// clip that is cut, fails, or ends unheard drops the proposal (clipLost).
// So does a page that reported no audio route by the time the clip comes
// up to play: no yes on it can be timed (Functions.routeStart).
//
// A call with no speech of the program's (CallConfig.Speech: only a test's
// that is not about the clips; the program runs with writes off when it
// has none) says nothing: the proposal stays unheard.
func (c *Call) present(id string) {
	p, ok := c.cfg.Functions.proposalOf(c.fc.key)
	if !ok || p.id != id || c.cfg.Speech == nil {
		return
	}
	c.holdEngine(true)
	// In at-once mode no yes is asked for, and the write goes out on its
	// own: the engine's audio stays held until it settled and its outcome
	// line played, so the engine cannot say it waits for Sami meanwhile
	// (holdFor; Sol's tenth review, finding 15).
	if c.cfg.Functions.Mode() == PostAtOnce {
		c.holdFor(id)
	}
	fns, conv := c.cfg.Functions, c.fc.key
	c.queueLine(&outcomeSay{act: id, kind: clipProposal, line: p.sentence, stream: true,
		skip: func() string {
			if !fns.promptWaits(conv, id, clipProposal) {
				return "the proposal it says no longer waits for it"
			}
			if line := fns.routeStart(conv, id); line != "" {
				c.sendQueue()
				go c.tell(line)
				return "the page reported no audio route, so no yes after it can be timed"
			}
			return ""
		},
		begun:  func() { c.promptBegun(); fns.clipBegun(conv, id) },
		heard:  func(h *clipHeardAt) string { return c.heardClip(id, clipProposal, h) },
		failed: func(why string) { c.clipLost(id, clipProposal, why) }})
}

// sayAgain has the program ask Sami to say yes again to proposal id, in
// line (againLines), after the lines queued before it, on the program-line
// path: its end is the next prompt's end. A line with no audio (only a
// test's silent lines) can give no end: the proposal is dropped.
func (c *Call) sayAgain(id, line string) {
	pcm := c.cfg.Functions.cfg.Outcomes.clip(line)
	if len(pcm) == 0 {
		c.clipLost(id, clipAgain, "the line has no audio")
		return
	}
	fns, conv := c.cfg.Functions, c.fc.key
	c.queueLine(&outcomeSay{act: id, kind: clipAgain, line: line, pcm: pcm,
		skip: func() string {
			// A line that asks Sami about a proposal replaced, dropped or
			// answered while it waited asks about no proposal (Sol's
			// seventh review).
			if fns.promptWaits(conv, id, clipAgain) {
				return ""
			}
			return "the proposal it asks about no longer waits for it"
		},
		begun:  c.promptBegun,
		heard:  func(h *clipHeardAt) string { return c.heardClip(id, clipAgain, h) },
		failed: func(why string) { c.clipLost(id, clipAgain, why) }})
}

// promptBegun takes a prompt clip of the program's as begun: the program
// speaks in the voice's turn, so Sami's words after it begin a new turn of
// his (onHeard), as after the voice's speech. The engine says nothing after
// a proposal (workRules), so without this his answer, or his next request,
// would join the words he said before it.
func (c *Call) promptBegun() {
	c.mu.Lock()
	c.voiceSince = true
	c.mu.Unlock()
}

// holdEngine holds the engine's audio (on), or releases it, once each way:
// while a proposal waits, no reply of the engine's plays.
func (c *Call) holdEngine(on bool) {
	c.mu.Lock()
	if c.held == on || c.closed {
		c.mu.Unlock()
		return
	}
	c.held = on
	c.mu.Unlock()
	c.conv.HoldAudio(on)
	c.cfg.Audit.Write("", "engine_audio_held", map[string]any{"on": on})
}

// clipHeardAt is a prompt clip its check found heard to its end
// (promptCheck): its audible end, its stream record, and the line's own
// context, which its deadline and a cut end. The mark checks the record
// and the context again under the proposals' lock (heardNow).
type clipHeardAt struct {
	e   pageEnd
	rec streamRecord
	ctx context.Context
}

// heardClip takes the prompt clip of kind for proposal id as heard to its
// end, once its check found it so (heard), and returns why it was not marked
// heard after all, or "". The mark checks every condition again in the
// hold of the proposals' lock that makes it (Functions.clipHeard): the
// call is up, the line's context is not done (Sol's eleventh review,
// finding 8: the deadline fired after the check and before the mark), its
// stream is unbroken since its first loud frame (findings 2 and 3), and
// its route is the one it came up to play on. From then Sami's answers
// are judged against its audible end e, in the order his speech-to-text
// ended them, those that came before it too, by one drain
// (drainAnswers), and no clear answer within answerWindow drops the
// proposal (armAnswer). In at-once mode the proposal's undo time starts
// instead. A clip not marked is lost, and its proposal drops
// (clipLost). A clip whose audible end cannot be placed (no loud window,
// silence, no stamp) was not heard, in either mode, and no later line can
// stand in for it (Sol's ninth review, finding 1).
func (c *Call) heardClip(id, kind string, heard *clipHeardAt) string {
	if !heard.e.ok {
		why := "its audible end cannot be placed on the page's clock"
		c.clipLost(id, kind, why)
		return why
	}
	prompt, mark := c.cfg.Functions.clipHeard(c.fc.key, id, kind, heard.e, c.heardNow(heard.ctx, &heard.rec))
	c.sendQueue()
	if mark.why != "" {
		// The call's end drops the proposal (Conversation.End).
		if c.ctx.Err() == nil {
			c.clipLost(id, kind, mark.why)
		}
		return mark.why
	}
	if prompt > 0 {
		c.armAnswer(id, prompt)
	}
	if mark.drain {
		if h := modelHook; h != nil {
			h("timing.drain.spawn")
		}
		go c.drainAnswers(id)
	}
	return ""
}

// heardNow is the check of a line's heard mark that the proposals' lock
// runs in the hold that makes it (Functions.clipHeard, lineHeard): why
// the line is not heard now, or "". The call must be up, the line's own
// context ctx not done (its deadline, a cut), and the stream the one of
// rec since the line's first loud frame (Speaker.unbroken). It takes the
// speaker's lock under the proposals' one; the speaker never takes the
// proposals'.
func (c *Call) heardNow(ctx context.Context, rec *streamRecord) func() string {
	return func() string {
		switch {
		case !c.live():
			return "the call ended"
		case ctx.Err() != nil:
			return "the call cut it: " + context.Cause(ctx).Error()
		case !c.speaker.unbroken(rec):
			return errStreamBroken.Error()
		}
		return ""
	}
}

// live reports whether the call is still up.
func (c *Call) live() bool { return c.ctx.Err() == nil }

// clipLost takes the prompt clip of kind for proposal id as ended before it
// was heard to its end, for why: the proposal is dropped, and the voice
// told.
func (c *Call) clipLost(id, kind, why string) {
	if line := c.cfg.Functions.clipLost(c.fc.key, id, kind, why); line != "" {
		c.sendQueue()
		go c.tell(line)
	}
}

// armAnswer waits answerWindow and listenSettle for Sami's answer to the
// prompt of proposal id: one with no clear answer by then is dropped
// (Functions.unanswered), "Not sent." plays (its undone note), and the
// voice is told.
func (c *Call) armAnswer(id string, prompt int) {
	time.AfterFunc(answerWindow+listenSettle, func() {
		if c.ctx.Err() != nil {
			return
		}
		if line := c.cfg.Functions.unanswered(c.fc.key, id, prompt); line != "" {
			c.sendQueue()
			go c.tell(line)
		}
	})
}

// cutStalePrompt cuts the prompt clip playing when the proposal it asks
// about no longer waits for it: replaced by another act, dropped or
// answered. A yes needs a prompt of the act it answers (Sol's eighth
// review, finding 6).
func (c *Call) cutStalePrompt() {
	c.lineMu.Lock()
	play := c.playing
	c.lineMu.Unlock()
	if play == nil || play.say.kind != clipProposal && play.say.kind != clipAgain {
		return
	}
	if !c.cfg.Functions.promptWaits(c.fc.key, play.say.act, play.say.kind) {
		play.cut("the proposal it asks about no longer waits for it")
	}
}

// onUtterance takes an utterance of the program's own speech-to-text.
// With a proposal waiting, it goes at the end of the proposal's one queue
// of answers (Functions.queueAnswer), whether a prompt of it is ready for
// an answer or not: one drain judges them in the order his speech-to-text
// ended them, each decided before the next is taken (drainAnswers), so a
// later answer never overtakes an earlier one (Sol's eleventh review,
// finding 9). A yes said over the prompt is early, never lost.
func (c *Call) onUtterance(u utterance) {
	p, ok := c.cfg.Functions.proposalOf(c.fc.key)
	fields := map[string]any{"text": joinWords(u.words), "words": auditWords(u.words), "proposal": "none", "unended": u.unended}
	if ok {
		fields["proposal"] = p.id
	}
	c.cfg.Audit.Write("", "listened", fields)
	if !ok {
		return
	}
	if c.holdHook != nil {
		c.holdHook()
	}
	if queued, drain := c.cfg.Functions.queueAnswer(c.fc.key, u); queued && drain {
		if h := modelHook; h != nil {
			h("timing.drain.spawn")
		}
		go c.drainAnswers(p.id)
	}
}

// drainAnswers judges the answers queued for proposal id
// (Functions.queueAnswer), the oldest first, one at a time, each against
// the proposal's last prompt as it is when it is taken, and decided
// (judge) before the next is taken (Functions.nextAnswer). It ends once
// the proposal is no longer pending, no prompt of it is ready for an
// answer (a line that asks again waits), or no answer is left: the next
// prompt heard, or the next answer, starts it again. Answers queued while
// a line asked again are judged against that line's end: early words.
func (c *Call) drainAnswers(id string) {
	for {
		p, u, ok := c.cfg.Functions.nextAnswer(c.fc.key, id)
		if !ok {
			if h := modelHook; h != nil {
				h("timing.drain.idle")
			}
			return
		}
		if h := modelHook; h != nil {
			h("timing.drain")
		}
		c.judge(&p, u)
	}
}

// judge judges utterance u as Sami's answer to the prompt of proposal p
// (judgeAnswer: judgeYes with the threshold of its route's snapshot and
// its prompt clip's echo), audits it (auditAnswer), and acts on it
// (decide): a yes commits p, an unsure yes has the program ask again,
// another answer drops it. It waits until the microphone audio through
// echoAfter past the prompt's end came, which holds the clip's echo
// (measureEcho), at most echoWait: a yes judged without it is unsure. A
// yes is judged on his whole answer only (wholeAnswer): the stream covered
// the audio after it, and the microphone heard no speech after it that has
// no word.
func (c *Call) judge(p *heldProposal, u utterance) {
	echo, heard := c.echoOf(p.id, p.end)
	route := p.route
	v := judgeAnswer(c.micRuns, p, u, echo, heard)
	if v.kind == answerYes {
		if why := c.wholeAnswer(u); why != "" {
			v.kind, v.why = answerUnsure, why
		}
	}
	c.auditAnswer(p, u, &v, echo, route)
	c.decide(p, &v)
}

// auditAnswer audits verdict v on utterance u, as Sami's answer to the
// prompt of proposal p, judged on route with echo the prompt clip's echo
// (answer).
func (c *Call) auditAnswer(p *heldProposal, u utterance, v *yesVerdict, echo echoFound, route pageRoute) {
	fields := map[string]any{"act": p.id, "prompt": p.prompt, "end_ok": p.end.ok, "end_lo": p.end.lo.sec(), "end_hi": p.end.hi.sec(),
		"text": v.text, "words": auditWords(u.words), "verdict": v.kind.String(), "why": v.why, "margin_ms": v.th.t.Milliseconds(),
		"unended": u.unended, "echo": echo.ok, "answer_start": "none", "routed": p.routed}
	v.th.put(fields)
	putRoute(fields, &route)
	if v.late {
		fields["answer_start"] = v.start.sec()
		if p.end.ok {
			fields["after_end_ms"] = v.start.sub(p.end.hi).Milliseconds()
		}
	}
	c.cfg.Audit.Write("", "answer", fields)
}

// judgeAnswer is the verdict on utterance u as Sami's answer to the prompt
// of proposal p, with m the call's microphone and echo the prompt clip's
// echo, heard when the microphone audio through echoAfter past the
// prompt's end came: judgeYes's, with the highest threshold any reading of
// the audio route the clip came up to play on gives (maxThreshold: p's
// readings, from the route's snapshot on; Sol's tenth review, finding 14,
// and eleventh, finding 14). A yes judged without that audio is unsure. A
// yes is unsure, too, when a speech run of the microphone began within
// the capture allowance A after the prompt's end: speech the capture delay
// moved past the end may have been said over the prompt, and T > A, so
// such a run never comes before a yes that commits (Sol's tenth review,
// finding 2).
func judgeAnswer(m *micSpeech, p *heldProposal, u utterance, echo echoFound, heard bool) yesVerdict {
	readings := readingsOf(p.route, p.readings)
	th := maxThreshold(readings, echo)
	v := judgeYes(m, p.end, u, th, p.verbs, p.said)
	v.echo = echo
	if !heard && v.kind == answerYes {
		v.kind, v.why = answerUnsure, "the microphone audio through a second past the prompt's end did not come"
	}
	if a := maxAllowance(readings, echo); v.kind == answerYes && m.speechIn(p.end.hi, p.end.hi.add(a+1)) > 0 {
		v.kind, v.why = answerUnsure, fmt.Sprintf("the microphone heard speech begin within %d ms after the prompt's end, where speech over it may lie", a.Milliseconds())
	}
	return v
}

// readingsOf is the readings a proposal's yes is timed by: readings, or
// its route's snapshot alone when it kept none (a test's proposal).
func readingsOf(snapshot pageRoute, readings []pageRoute) []pageRoute {
	if len(readings) == 0 {
		return []pageRoute{snapshot}
	}
	return readings
}

// maxThreshold is the highest threshold any of readings gives with echo
// (thresholdOf), with its parts: no reading of a route lowers T for a
// proposal timed by it (Sol's eleventh review, finding 14).
func maxThreshold(readings []pageRoute, echo echoFound) yesThreshold {
	var th yesThreshold
	for i := range readings {
		if t := thresholdOf(readings[i], echo); i == 0 || t.t > th.t {
			th = t
		}
	}
	return th
}

// maxAllowance is the highest capture allowance A any of readings gives
// with echo, and maxMore the highest M: the checks of a prompt clip take
// them, as its yes takes maxThreshold.
func maxAllowance(readings []pageRoute, echo echoFound) time.Duration {
	var a time.Duration
	for i := range readings {
		a = max(a, thresholdOf(readings[i], echo).a)
	}
	return a
}

// maxMore is the highest M any of readings gives (maxAllowance).
func maxMore(readings []pageRoute) time.Duration {
	var m time.Duration
	for i := range readings {
		m = max(m, thresholdOf(readings[i], echoFound{}).m)
	}
	return m
}

// heardOver is why the microphone m shows that Sami may have spoken over a
// prompt clip whose audible start is from and audible end e, with a the
// capture allowance (thresholdOf), or "": a hole in its frames over
// [from, E.hi + a] that could hide speech (holeIn), a speech run in
// [from, E.hi), and, in at-once mode (atOnce), one that begins in
// [E.hi, E.hi + a], where a capture delay of up to a can have moved speech
// said over the clip's last sound (Sol's tenth review, finding 2). In
// confirm mode a run that begins after E.hi is judged as his answer
// (judgeAnswer), which then cannot commit.
func heardOver(m *micSpeech, from pageTime, e pageEnd, a time.Duration, atOnce bool) string {
	until := e.hi.add(a)
	if hole := m.holeIn(from, until); hole != "" {
		return "the program cannot tell that Sami did not speak over it: " + hole
	}
	if m.speechIn(from, e.hi) > 0 {
		return "Sami spoke over it"
	}
	if atOnce && m.speechIn(e.hi, until.add(1)) > 0 {
		return fmt.Sprintf("Sami's speech began within %d ms after its end, where speech over it may lie", a.Milliseconds())
	}
	return ""
}

// echoAfter is how long past a prompt's audible end the microphone audio
// must have come before an answer to it is judged: the clip's echo comes
// back within echoMaxLag of its render (measureEcho).
const echoAfter = time.Second

// echoWait bounds the wait for the microphone audio through echoAfter
// past a prompt's end.
const echoWait = 3 * time.Second

// clipEcho is the echo measurement of the prompt clip of an act whose
// audible end E has end as its upper bound: done is closed once the
// microphone audio through echoAfter past E came, or echoWait passed
// (heard false), and found is the echo then found.
type clipEcho struct {
	end   pageTime
	done  chan struct{}
	heard bool
	found echoFound
}

// measureEcho measures the echo of prompt clip say, ref as placed by the
// page's render stamps (echoRefOf; why when it could not be), heard with
// audible end e, on the readings of the audio route the clip came up to
// play on (its snapshot first): once the microphone audio through
// echoAfter past e came, it finds the clip in it (findEcho), and audits
// clip_echo with the loop delay, the part the page's reported latencies
// do not show, and the highest threshold it gives (maxThreshold). The
// check that Sami heard the clip (promptCheck) and the judge of an answer
// to it (echoOf) wait for it.
func (c *Call) measureEcho(say *outcomeSay, ref echoRef, why string, e pageEnd, readings []pageRoute) *clipEcho {
	route := readings[0]
	ce := &clipEcho{end: e.hi, done: make(chan struct{})}
	c.mu.Lock()
	if c.echoes == nil {
		c.echoes = map[string]*clipEcho{}
	}
	c.echoes[say.act] = ce
	c.mu.Unlock()
	go func() {
		defer close(ce.done)
		ce.heard = c.micRuns.waitThrough(c.ctx, e.hi.add(echoAfter), echoWait)
		switch {
		case why != "":
			ce.found.why = why
		case !ce.heard:
			ce.found.why = "the microphone audio through a second past the clip's end did not come"
		default:
			ce.found = findEcho(ref, c.micRuns.envelope(ref.at, ref.end().add(echoMaxLag+echoHop)))
		}
		th := maxThreshold(readings, ce.found)
		fields := map[string]any{"act": say.act, "kind": say.kind, "end_hi": e.hi.sec(), "echo": ce.found.ok, "lag_ms": "none",
			"mic_db": "none", "mic_before_db": "none"}
		if ce.found.ok {
			fields["lag_ms"], fields["peak"], fields["peak_margin"] = ce.found.lag.Milliseconds(), ce.found.peak, ce.found.margin
			fields["level_db"] = math.Round(ce.found.levelDB*10) / 10
		} else {
			fields["why"] = ce.found.why
		}
		if why == "" {
			fields["mic_db"] = math.Round(medianDB(c.micRuns.envelope(ref.at, ref.end()))*10) / 10
			fields["mic_before_db"] = math.Round(medianDB(c.micRuns.envelope(ref.at.add(-time.Second), ref.at))*10) / 10
		}
		th.put(fields)
		putRoute(fields, &route)
		c.cfg.Audit.Write("", "clip_echo", fields)
	}()
	return ce
}

// echoOf is the echo of the prompt clip of act id whose audible end is e
// (measureEcho), once measured, and whether the microphone audio through
// echoAfter past e came. With no measurement of that clip (only a test's
// prompt, heard with no clip), no echo is found.
func (c *Call) echoOf(id string, e pageEnd) (echoFound, bool) {
	c.mu.Lock()
	ce := c.echoes[id]
	c.mu.Unlock()
	if ce == nil || ce.end != e.hi {
		return echoFound{why: "no clip of the prompt was measured"}, c.micRuns.waitThrough(c.ctx, e.hi.add(echoAfter), echoWait)
	}
	select {
	case <-ce.done:
	case <-c.ctx.Done():
		return echoFound{why: "the call ended"}, false
	}
	return ce.found, ce.heard
}

// micArbitrate bounds promptCheck's wait for the microphone audio through
// a prompt clip's end and micGap: the page sends a frame each 20 ms.
const micArbitrate = 2 * time.Second

// receiptWait bounds how long past the audible time of a clip's last frame
// the page may take to report a time past it (Speaker.heardThrough): it
// reports about every 43 ms.
const receiptWait = 2 * time.Second

// receiptMore is how long past its reported audible time the last frame of
// a clip is taken to be audible when the page reported no output latency:
// the output's delay is then in no stamp.
const receiptMore = 300 * time.Millisecond

// clipPlace is where a line of the program's played (placeLine): its
// audible end E on the page's clock (a prompt clip's), its stream record
// (Speaker.recordAt: the generation, the flushes and the underruns as the
// stream took its first loud frame, and a lower bound of its audible
// start), and the place of its last frame in the speaker's play order.
type clipPlace struct {
	e   pageEnd
	rec streamRecord
	pos int64
}

// promptCheck decides whether Sami heard prompt clip play, pcm its audio,
// once the page reported every frame of it rendered, and returns where it
// played, or why it was not heard:
//   - E must be placed (lineAudible; Sol's ninth review, finding 1), and
//     so must its stream record (lineStartOf).
//   - The page's report that it rendered the last frame is no receipt: the
//     frame can still wait in the output's buffer, where a hang-up loses
//     it. The page must report a time on its clock at or past the time
//     that frame is audible, with M more when it reported no output
//     latency, in the generation of the clip's first loud frame, with no
//     flush, close or underrun since that frame, while the call is up
//     (Speaker.heardThrough; Sol's tenth review, finding 3, and eleventh,
//     findings 2 and 3).
//   - Sami must not have spoken over it, on the capture clock, from a
//     lower bound of its audible start (the page's last report before it
//     rendered its first loud frame: no estimate an underrun can move;
//     Sol's eleventh review, finding 2): the microphone's stamps can be
//     late of his voice by up to the capture allowance A (thresholdOf, the
//     highest of the readings of the route the clip came up to play on,
//     with the clip's echo, so the check waits for the echo's
//     measurement), so the clip could have been audible to him until
//     E.hi + A on that clock. The check waits until the microphone audio
//     through E.hi + A and micGap came, at most micArbitrate, and the clip
//     fails when it did not, when a hole in that audio could hide speech
//     (holeIn), when a speech run lies in [its audible start, E.hi), and,
//     in at-once mode, when one begins in [E.hi, E.hi + A] (Sol's tenth
//     review, finding 2). In confirm mode a run that begins after E.hi is
//     judged as his answer, which cannot commit: it began inside T
//     (judge).
//
// The engine's event that he began to speak, and its transcript, can come
// after the page's last report, and an event for speech before the clip
// can come while it plays: the stamps alone decide. A cut on such an event
// (overPrompt) may come first; either way the proposal drops, before any
// path can take it as heard. The heard mark checks the stream and the
// line again, under the lock that makes it (Call.heardClip).
func (c *Call) promptCheck(ctx context.Context, play *linePlay, pcm []byte) (clipPlace, string) {
	play.sawAudio(pcm, true)
	pl, why := c.placeLine(play, pcm)
	if why != "" {
		return pl, why
	}
	play.mu.Lock()
	play.end = pl.e
	play.mu.Unlock()
	readings, ok := c.cfg.Functions.promptRoute(c.fc.key, play.say.act)
	if !ok {
		return pl, "the proposal it asks about no longer waits, or its clip came up to play on no audio route"
	}
	ref, refWhy := c.echoRefOf(play.pb, pcm, play.lead)
	ce := c.measureEcho(play.say, ref, refWhy, pl.e, readings)
	why = c.checkClip(ctx, &pl, readings, ce)
	return pl, why
}

// placeLine places line play, pcm its audio (clipPlace): its audible end
// (lineAudible), its stream record (lineStartOf) and the place of its
// last frame in the play order (linePos), or why one cannot be placed.
func (c *Call) placeLine(play *linePlay, pcm []byte) (clipPlace, string) {
	e := c.lineAudible(play.pb, pcm, play.lead)
	if !e.ok {
		return clipPlace{e: e}, "its audible end cannot be placed on the page's clock"
	}
	rec := c.lineStartOf(play)
	if !rec.ok {
		return clipPlace{e: e}, "its audible start cannot be placed on the page's clock"
	}
	pos, ok := c.linePos(play.pb, int64(play.lead+len(pcm)/2-1))
	if !ok {
		return clipPlace{e: e, rec: rec}, "the place of its last frame in the play order is not known"
	}
	return clipPlace{e: e, rec: rec, pos: pos}, ""
}

// checkClip is the heard check of prompt clip pl once placed (promptCheck):
// the page's receipt of its last frame in its own unbroken stream
// (Speaker.heardThrough), its echo ce, and the microphone through E.hi + A
// with no speech of Sami's over it (heardOver), with A and M the highest
// of readings, the readings of the route it came up to play on. It
// returns why it was not heard, or "".
func (c *Call) checkClip(ctx context.Context, pl *clipPlace, readings []pageRoute, ce *clipEcho) string {
	if _, err := c.speaker.heardThrough(ctx, pl.pos, maxMore(readings), receiptWait, &pl.rec); err != nil {
		return "the page did not report it audible to its end: " + err.Error()
	}
	select {
	case <-ce.done:
	case <-ctx.Done():
		return "the call ended before its echo was measured"
	}
	a := maxAllowance(readings, ce.found)
	if !c.micRuns.waitThrough(ctx, pl.e.hi.add(a+micGap), micArbitrate) {
		return "the microphone audio through its end and the capture allowance did not come"
	}
	return heardOver(c.micRuns, pl.rec.from, pl.e, a, c.cfg.Functions.Mode() == PostAtOnce)
}

// overPrompt cuts the prompt clip playing now when the microphone shows
// Sami speaking over it: a speech run, on the page's clock, at or after
// the clip's audible start (Sol's ninth review, finding 2), and before its
// audible end once the heard check placed that end. The check waits for
// the clip's echo, until about a second past the end, while the clip is
// still the one playing: a run after the end is for the check (in at-once
// mode) and the judge of his answer (in confirm mode) to decide, as a
// timely yes is one. The engine's event that he began to speak, or its
// transcript of words of his (echo or not), only asks for the check, by:
// either can come late, or for speech before the clip. The cut flushes the
// page, and the proposal drops ("Not sent."); when no run shows yet,
// promptCheck decides once the clip ends.
func (c *Call) overPrompt(by string) {
	c.lineMu.Lock()
	play := c.playing
	c.lineMu.Unlock()
	if play == nil || play.say.heard == nil {
		return
	}
	rec := c.lineStartOf(play)
	play.mu.Lock()
	end := play.end
	play.mu.Unlock()
	to := pageTime(pageClockMax)
	if end.ok {
		to = end.hi
	}
	if !rec.ok || c.micRuns.speechIn(rec.from, to) == 0 {
		return
	}
	c.cfg.Audit.Write("", "prompt_barge_in", map[string]any{"act": play.say.act, "kind": play.say.kind, "by": by})
	play.cut("Sami spoke over it")
}

// watchStall watches line play while it plays, if it is a prompt clip: it
// places the clip's audible start as soon as the page's reports can
// (lineStartOf), and cuts the clip when the page plays nothing of the
// audio it holds for speakerStall (Speaker.stalled), its reports still
// coming or not (Sol's ninth review, finding 8). The cut flushes the page,
// and the proposal drops (clipLost) within the bound. Another line waits
// out a hold, up to Write's own bound (speakerStuck). It returns the
// function that ends the watch.
func (c *Call) watchStall(play *linePlay) func() {
	if play.say.heard == nil {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-c.ctx.Done():
				return
			case <-tick.C:
			}
			c.lineStartOf(play)
			if d, over := c.speaker.stalled(); over {
				c.cfg.Audit.Write("", "line_stalled", map[string]any{"act": play.say.act, "line": play.say.line, "kind": play.say.kind, "stalled_ms": d.Milliseconds()})
				play.cut("the page stopped playing it")
				return
			}
		}
	}()
	return func() { close(done) }
}

// linePos is where, in the speaker's play order, the stream frame that
// holds sample k of pb ends (Playback.SampleTaken, Speaker.queuedAt), and
// whether it can tell.
func (c *Call) linePos(pb *audio.Playback, k int64) (int64, bool) {
	at, _, ok := pb.SampleTaken(k)
	if !ok {
		return 0, false
	}
	return c.speaker.queuedAt(at)
}

// lineStartOf is the stream record of line play (Speaker.recordAt), kept
// once placed: the playback keeps the places of its last 10 s only. It is
// taken at the stream's write of the line's first loud window, not of its
// first sample: the speaker's play order counts only frames with sound, so
// a silent frame's place is that of the sound before it, which may be the
// voice's. Its from, a lower bound of when that window was audible, is
// where speech of Sami's over the line begins (promptCheck, overPrompt).
func (c *Call) lineStartOf(play *linePlay) streamRecord {
	play.mu.Lock()
	defer play.mu.Unlock()
	if !play.rec.ok && play.loud >= 0 {
		if at, _, ok := play.pb.SampleTaken(int64(play.lead + play.loud)); ok {
			play.rec = c.speaker.recordAt(at)
		}
	}
	return play.rec
}

// renderedAt is when, on the page's clock, the page rendered sample k of
// pb (linePos, Speaker.renderedAt).
func (c *Call) renderedAt(pb *audio.Playback, k int64) (pageTime, bool) {
	pos, ok := c.linePos(pb, k)
	if !ok {
		return 0, false
	}
	return c.speaker.renderedAt(pos)
}

// echoRefOf is clip pcm, which pb played after lead frames of silence, as
// findEcho takes it: its level each echoHop (clipEnvelope), from the first
// loud hop whose render the page's reports place (a playback keeps the
// places of its last 10 s). It is placed by the render stamps, never by
// the audible time the page adds its latencies to: the loop it measures
// runs from the render. Only loud hops are placed, as the speaker's play
// order counts only frames with sound (lineStartOf). A clip that did not
// render at a steady rate (an underrun, a pause) is not placed, as its
// hops would be out of step; why says why it is not placed, or is "".
func (c *Call) echoRefOf(pb *audio.Playback, pcm []byte, lead int) (echoRef, string) {
	env := clipEnvelope(pcm)
	hop := int(echoHop * SpeakerRate / time.Second)
	var loud []int
	for j := range env {
		if windowLoud(pcm, j*hop, (j+1)*hop) {
			loud = append(loud, j)
		}
	}
	if len(loud) == 0 {
		return echoRef{}, "the clip has no loud hop to place"
	}
	last := loud[len(loud)-1]
	end, ok := c.renderedAt(pb, int64(lead+last*hop))
	if !ok {
		return echoRef{}, "the page's reports do not place the render of the clip's end"
	}
	next := 0
	for _, j := range loud {
		if j < next {
			continue
		}
		at, ok := c.renderedAt(pb, int64(lead+j*hop))
		if !ok {
			next = j + 25
			continue
		}
		if d := end.sub(at) - time.Duration(last-j)*echoHop; d.Abs() > echoHop {
			return echoRef{}, fmt.Sprintf("the clip did not render at a steady rate: its render took %d ms more than its length", d.Milliseconds())
		}
		return echoRef{at: at, env: env[j:]}, ""
	}
	return echoRef{}, "the page's reports do not place the render of the clip"
}

// decide acts on v, the verdict on Sami's answer to the prompt of proposal
// p (Functions.answered), and tells the voice what came of it. An answer
// acted on (it committed, dropped, or asked again) is kept with the speech
// run that holds it (takenLocked), so the voice's transcript of that run is
// known as its copy, not taken for a new turn of his (answerCopyLocked); a
// verdict that changed nothing, such as one on a stale prompt, keeps
// nothing (Sol's ninth review, finding 13). It is kept in the same hold of
// c.mu as the write the answer committed joins his turn: a copy that came
// before then was a new turn, whose watch the write's own line ends, or
// the write on its way holds (watchFired).
func (c *Call) decide(p *heldProposal, v *yesVerdict) {
	if h := modelHook; h != nil {
		h("timing.commit")
	}
	out := c.cfg.Functions.answered(c.fc.key, p.id, p.prompt, v)
	committed, made := turnAct{}, false
	if out.committed != "" {
		committed, made = c.cfg.Functions.turnActOf(out.committed)
	}
	c.mu.Lock()
	if out.tell != "" {
		c.tookAnswer = c.takenLocked(v)
	}
	if made {
		c.turnActs = append(c.turnActs, committed)
	}
	c.mu.Unlock()
	if out.tell != "" {
		c.sendQueue()
		go c.tell(out.tell)
	}
	if out.again != "" {
		c.sayAgain(p.id, out.again)
	}
}

// auditWords is words as the audit writes them: each word's text and
// start on the page's clock, in seconds, or "untied".
func auditWords(words []pageWord) []map[string]any {
	out := make([]map[string]any, len(words))
	for i, w := range words {
		at := any("untied")
		if w.ok {
			at = w.start.sec()
		}
		out[i] = map[string]any{"text": w.text, "start": at}
	}
	return out
}

// listenOn is the speech-to-text stream open now, and the index of the
// first microphone frame sent on it (-1 until one is): its word times
// count from that frame.
type listenOn struct {
	s    ListenStream
	base int64
}

// listen runs the program's own speech-to-text of the microphone audio for
// the call's life (CallConfig.Listen), a stream at a time: when one ends or
// falls behind (Mic), it opens another, and listenStream takes its
// results.
func (c *Call) listen() {
	wait := time.Duration(0)
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-time.After(wait):
		}
		s, err := c.cfg.Listen(c.ctx)
		if err != nil {
			if c.ctx.Err() != nil {
				return
			}
			wait = min(max(2*wait, 500*time.Millisecond), 10*time.Second)
			c.logf("phone: the program's speech-to-text: %v", err)
			c.cfg.Audit.Write("", "listen_failed", map[string]any{"error": err.Error()})
			continue
		}
		wait = 0
		on := &listenOn{s: s, base: -1}
		c.listenMu.Lock()
		c.listening = on
		c.listenMu.Unlock()
		c.listenStream(on)
		c.listenMu.Lock()
		if c.listening == on {
			c.listening = nil
		}
		c.listenMu.Unlock()
		_ = s.Close()
	}
}

// listenStream takes the results of stream on. Each word is placed on the
// page's clock by the stamp of the frame it began in (wordAt). An
// utterance ends with a final result the stream marks as the end of
// speech, or with a gap notice after the last final word the program
// holds, when no interim result has words past it; a gap notice about
// another word, or one while an interim result holds words that are not
// final, ends nothing (Sol's tenth review, finding 6). An utterance that
// ended goes to onUtterance only once the stream covered the audio after
// it (coveredFor): through the end of the microphone's speech run that
// holds its last word, and the stream's utterance-end gap after that.
// Until then it waits, and every word the stream gives joins it, so a
// short "no" after a "Yes" in the same speech run is part of the answer,
// whichever result it comes in (Sol's eleventh review, finding 6). One the
// stream does not cover within wholeWait of its end goes as uncovered, and
// no yes in it commits.
func (c *Call) listenStream(on *listenOn) {
	var words []pageWord
	var last ListenWord // the utterance's last final word, in seconds of the stream's audio
	lastEnd := -1.0     // the end of the last final word
	covered := 0.0      // how far the stream's results reached
	pending, ending := false, false
	var bound *time.Timer
	var due <-chan time.Time
	stop := func() {
		if bound != nil {
			bound.Stop()
		}
		bound, due = nil, nil
	}
	defer stop()
	hand := func(uncovered, unended bool) {
		stop()
		if len(words) > 0 {
			c.onUtterance(utterance{words: words, unended: unended, uncovered: uncovered || unended})
		}
		words, ending = nil, false
	}
	results := on.s.Results()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-due:
			hand(true, false)
			continue
		case r, ok := <-results:
			if !ok {
				// The words of an utterance the stream ended in, with no
				// end of it (the socket closed, a read failed, or the stream
				// fell behind and was dropped: sendListen), may be only its
				// first words: they are judged as unended, and no yes among
				// them commits (Sol's ninth review, finding 6). The next
				// stream counts its words from its own first frame
				// (listenOn.base).
				hand(true, true)
				return
			}
			if h := modelHook; h != nil {
				h("words.listen.result")
			}
			covered = max(covered, r.Covered)
			switch {
			case r.Interim:
				if len(r.Words) > 0 {
					pending = true
				}
			case r.Gap:
				if len(words) > 0 && !pending && math.Abs(r.LastEnd-lastEnd) <= listenSlack.Seconds() {
					ending = true
					// No word came for the gap after the last word: the
					// stream covered it.
					covered = max(covered, r.LastEnd+listenGap.Seconds())
				}
			default:
				pending = false
				for _, w := range r.Words {
					words = append(words, c.wordAt(on, w))
					last, lastEnd = w, w.End
				}
				switch {
				case len(r.Words) > 0:
					ending = r.End
				case r.End && len(words) > 0:
					ending = true
				}
			}
		}
		if !ending || len(words) == 0 {
			stop()
			continue
		}
		if !pending && c.coveredFor(on, covered, last) {
			hand(false, false)
			continue
		}
		if bound == nil {
			bound = time.NewTimer(wholeWait)
			due = bound.C
		}
	}
}

// streamFrame is the microphone frame that second sec of a stream whose
// first frame is base lies in, and whether it can be placed.
func streamFrame(base int64, sec float64) (int64, bool) {
	if base < 0 || math.IsNaN(sec) || sec < 0 || sec > pageClockMax.Seconds() {
		return 0, false
	}
	return base + int64(math.Floor(sec*MicRate/micFrame)), true
}

// coveredFor reports whether the results of stream on, which reached
// covered seconds of its audio, covered the audio after last, an
// utterance's last word: through the last speech frame of the
// microphone's speech run that holds the word (the word's own end when
// none does), and the stream's utterance-end gap after it. While that run
// is still open, more speech may join it: the audio after it is not
// covered yet.
func (c *Call) coveredFor(on *listenOn, covered float64, last ListenWord) bool {
	c.listenMu.Lock()
	base := on.base
	c.listenMu.Unlock()
	k1, ok1 := streamFrame(base, last.Start)
	k2, ok2 := streamFrame(base, last.End)
	reach, ok3 := streamFrame(base, covered)
	if !ok1 || !ok2 || !ok3 || k2 < k1 {
		return false
	}
	end, open := c.micRuns.runEnd(k1, k2)
	if open {
		return false
	}
	return reach >= max(k2, end)+1+int64(listenGap/micFrameTime)
}

// wordAt is w, a word of stream on, on the page's clock: its start and
// end are seconds of the stream's audio, which began with frame on.base,
// so the frame it began in is on.base + start × 50, placed by that frame's
// stamp and the samples into it. It is tied to the clock only when each
// frame from its start to its end is stamped, with no break of the stream
// between (micSpeech.joined): the two ends of a word over a pause are no
// one word's (Sol's ninth review, finding 6).
func (c *Call) wordAt(on *listenOn, w ListenWord) pageWord {
	c.listenMu.Lock()
	base := on.base
	c.listenMu.Unlock()
	pw := pageWord{text: w.Text}
	if base < 0 || math.IsNaN(w.Start) || math.IsNaN(w.End) || w.Start < 0 || w.End < w.Start || w.End > pageClockMax.Seconds() {
		return pw
	}
	frame := func(sec float64) int64 { return base + int64(math.Floor(sec*MicRate/micFrame)) }
	place := func(sec float64) (pageTime, bool) {
		k := math.Floor(sec * MicRate / micFrame)
		return c.micRuns.at(base+int64(k), sec*MicRate-k*micFrame)
	}
	start, ok1 := place(w.Start)
	last := w.End
	end, ok2 := place(last)
	if !ok2 {
		// A word that ends at the end of the audio sent so far ends on the
		// frame before.
		last = max(w.Start, w.End-1.0/MicRate)
		end, ok2 = place(last)
	}
	pw.start, pw.end, pw.ok = start, end, ok1 && ok2 && c.micRuns.joined(frame(w.Start), frame(last))
	return pw
}

// sendListen sends frame k, pcm, to the speech-to-text stream open now,
// if any: one that cannot take it at once is closed, and its words with
// it, as they would be timed against audio it never had (listen opens
// another).
func (c *Call) sendListen(k int64, pcm []int16) {
	c.listenMu.Lock()
	defer c.listenMu.Unlock()
	on := c.listening
	if on == nil {
		return
	}
	data := make([]byte, 2*len(pcm))
	for i, v := range pcm {
		data[2*i] = byte(uint16(v))
		data[2*i+1] = byte(uint16(v) >> 8)
	}
	if on.base < 0 {
		on.base = k
	}
	if err := on.s.Send(data); err != nil {
		c.listening = nil
		go func() { _ = on.s.Close() }()
		c.cfg.Audit.Write("", "listen_dropped", map[string]any{"error": err.Error()})
	}
}
