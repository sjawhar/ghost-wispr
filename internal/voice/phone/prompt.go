package phone

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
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
// stamp (micSpeech.at), so it is tied to no time.
type pageWord struct {
	text       string
	start, end pageTime
	ok         bool
}

// yesVerdict is judgeYes's verdict: the kind, why, the words it judged
// (text), the start of the answer's first word after the prompt's end
// (start, when it has one), and the margin it must begin after E.
type yesVerdict struct {
	kind   answerKind
	why    string
	text   string
	start  pageTime
	late   bool
	margin time.Duration
}

// yesMargin is how long after the prompt's audible end a plain yes must
// begin (invariant I2.2): audioWindow and the microphone's input latency
// the page reported, up to inputLatencyCap, or the cap when it reported
// none.
func yesMargin(latency time.Duration, reported bool) time.Duration {
	if !reported {
		return audioWindow + inputLatencyCap
	}
	return audioWindow + min(max(latency, 0), inputLatencyCap)
}

// judgeYes judges words, one utterance of the program's own speech-to-text,
// as Sami's answer to a prompt whose audible end is e, with m the call's
// microphone and prompt the prompt's words. Words that began more than
// micLookback before e (from e.lo) are older than the prompt's end, and
// count for nothing; those from then to e.hi are early, and those in the
// answerWindow after e.hi late; later ones count for nothing. Early words
// that are a run of the prompt's own words are its echo, and are dropped.
// A plain yes commits (answerYes) only when all of these hold (invariant
// I2):
//   - e is placed, and every word is tied to the page's clock;
//   - no early words remain, and the late ones are a plain yes;
//   - its first word begins at or after e.hi and the margin (yesMargin);
//   - the microphone has no speech run in [e.lo - micLookback, e.hi);
//   - its frames cover [e.lo - micLookback, the yes's start] with no pause
//     over micGap.
//
// Each bound errs toward no commit: e.hi is at or after E and e.lo before
// it. A plain yes that fails one of them is unsure, which asks again; late
// words that are no plain yes are another answer, which drops the
// proposal; an early plain yes with nothing after it is unsure, and other
// early words with nothing after them another answer.
func judgeYes(m *micSpeech, e pageEnd, words []pageWord, latency time.Duration, reported bool, verbs [][]string, prompt string) yesVerdict {
	v := yesVerdict{margin: yesMargin(latency, reported), text: joinWords(words)}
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
	var early, late []pageWord
	for _, w := range words {
		switch {
		case w.start < from:
		case w.start < e.hi:
			early = append(early, w)
		case w.start < e.hi.add(answerWindow):
			late = append(late, w)
		}
	}
	earlyText, lateText := joinWords(early), joinWords(late)
	if earlyText != "" && lineEcho(earlyText, []string{prompt}) {
		earlyText = ""
	}
	if len(late) == 0 {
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
	v.start, v.late = late[0].start, true
	if !plainYes(lateText, verbs) {
		v.kind, v.why = answerOther, "the answer was not a plain yes"
		return v
	}
	v.kind = answerUnsure
	switch {
	case earlyText != "":
		v.why = fmt.Sprintf("words of his began before the prompt's end: %q", earlyText)
	case v.start < e.hi.add(v.margin):
		v.why = fmt.Sprintf("the yes began %d ms after the prompt's end, inside the %d ms margin", v.start.sub(e.hi).Milliseconds(), v.margin.Milliseconds())
	case m.speechIn(from, e.hi) > 0:
		v.why = "the microphone heard speech in the second before the prompt's end"
	default:
		if gap := m.gapIn(from, v.start); gap != "" {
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
// words, placed on the page's clock where they can be.
type utterance struct {
	words []pageWord
}

// heldUtterance is an utterance that ended while the prompt of proposal
// act was not heard yet: it is judged once it is (Call.judgeHeld).
type heldUtterance struct {
	act string
	u   utterance
}

// present has the program say proposal id itself, once its call made it:
// the engine's audio is held (holdEngine) until no proposal waits, so no
// speech of the engine's comes between the proposal and Sami's answer, and
// the clip is queued on the program-line path (outcomeSay, streamed). The
// clip that is cut, fails, or ends unheard drops the proposal (clipLost).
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
	fns, conv := c.cfg.Functions, c.fc.key
	c.queueLine(&outcomeSay{act: id, kind: clipProposal, line: p.sentence, stream: true,
		skip: func() string {
			if fns.promptWaits(conv, id, clipProposal) {
				return ""
			}
			return "the proposal it says no longer waits for it"
		},
		begun:  func() { c.promptBegun(); fns.clipBegun(conv, id) },
		heard:  func(e pageEnd) { c.clipHeard(id, clipProposal, e) },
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
		heard:  func(e pageEnd) { c.clipHeard(id, clipAgain, e) },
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

// clipHeard takes the prompt clip of kind for proposal id as heard to its
// end, with audible end e: from then Sami's answer is judged against e,
// with the utterances that ended while it played, and one that does not
// come within answerWindow drops the proposal (armAnswer). In at-once mode
// the proposal's undo time starts instead (Functions.clipHeard).
func (c *Call) clipHeard(id, kind string, e pageEnd) {
	prompt := c.cfg.Functions.clipHeard(c.fc.key, id, kind, e)
	c.sendQueue()
	if prompt == 0 {
		return
	}
	c.armAnswer(id, prompt)
	c.judgeHeld(id)
}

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

// onUtterance takes an utterance of the program's own speech-to-text. With
// a proposal waiting whose prompt was heard, it is judged as Sami's answer
// (judge); one that ended before the prompt was heard is held until it is
// (judgeHeld): a yes said over the prompt is early, never lost.
func (c *Call) onUtterance(u utterance) {
	p, ok := c.cfg.Functions.proposalOf(c.fc.key)
	fields := map[string]any{"text": joinWords(u.words), "words": auditWords(u.words), "proposal": "none"}
	if ok {
		fields["proposal"] = p.id
	}
	c.cfg.Audit.Write("", "listened", fields)
	if !ok {
		return
	}
	if !p.heard || p.asking {
		c.mu.Lock()
		c.utters = append(c.utters, heldUtterance{act: p.id, u: u})
		c.mu.Unlock()
		return
	}
	c.judge(&p, u)
}

// judgeHeld judges the utterances held for proposal id, now that a prompt
// of it was heard, in order; those of other proposals are dropped. Once one
// has the program ask again, the rest wait for that line.
func (c *Call) judgeHeld(id string) {
	c.mu.Lock()
	held := c.utters
	c.utters = nil
	c.mu.Unlock()
	for i, h := range held {
		if h.act != id {
			continue
		}
		p, ok := c.cfg.Functions.proposalOf(c.fc.key)
		if !ok || p.id != id {
			return
		}
		if p.asking {
			c.mu.Lock()
			c.utters = slices.Concat(held[i:], c.utters)
			c.mu.Unlock()
			return
		}
		c.judge(&p, h.u)
	}
}

// judge judges utterance u as Sami's answer to the prompt of proposal p
// (judgeYes), audits it (answer), and acts on it (decide): a yes commits
// p, an unsure yes has the program ask again, another answer drops it.
func (c *Call) judge(p *heldProposal, u utterance) {
	c.mu.Lock()
	latency, reported := c.inputLatency, c.latencyReported
	c.mu.Unlock()
	v := judgeYes(c.micRuns, p.end, u.words, latency, reported, p.verbs, p.said)
	fields := map[string]any{"act": p.id, "prompt": p.prompt, "end_ok": p.end.ok, "end_lo": p.end.lo.sec(), "end_hi": p.end.hi.sec(),
		"text": v.text, "words": auditWords(u.words), "verdict": v.kind.String(), "why": v.why, "margin_ms": v.margin.Milliseconds(),
		"input_latency_ms": "none", "answer_start": "none"}
	if reported {
		fields["input_latency_ms"] = latency.Milliseconds()
	}
	if v.late {
		fields["answer_start"] = v.start.sec()
		if p.end.ok {
			fields["after_end_ms"] = v.start.sub(p.end.hi).Milliseconds()
		}
	}
	c.cfg.Audit.Write("", "answer", fields)
	c.decide(p, &v)
}

// decide acts on v, the verdict on Sami's answer to the prompt of proposal
// p (Functions.answered), and tells the voice what came of it. A plain yes
// or no that answered acted on (it committed, dropped, or asked again) is
// kept with its words (takenAnswer), so the voice's transcript of the same
// words is known as its copy, not taken for a new turn of his
// (answerCopyLocked); a verdict that changed nothing, such as one on a
// stale prompt, keeps nothing (Sol's ninth review, finding 13). It is kept
// in the same hold of c.mu as the write the answer committed joins his
// turn: a copy that comes before then is a new turn, whose watch the
// write's own line ends, or the write on its way holds (watchFired).
func (c *Call) decide(p *heldProposal, v *yesVerdict) {
	out := c.cfg.Functions.answered(c.fc.key, p.id, p.prompt, v)
	committed, made := turnAct{}, false
	if out.committed != "" {
		committed, made = c.cfg.Functions.turnActOf(out.committed)
	}
	yes := plainYes(v.text, anyVerbs)
	c.mu.Lock()
	if out.tell != "" && (yes || plainNo(v.text)) {
		c.tookAnswer = takenAnswer{words: norm(v.text), yes: yes, at: time.Now()}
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
// falls behind (Mic), it opens another. Each word is placed on the page's
// clock by the stamp of the frame it began in (wordAt); the words of each
// utterance go to onUtterance once it ends.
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
		var words []pageWord
		for r := range s.Results() {
			for _, w := range r.Words {
				words = append(words, c.wordAt(on, w))
			}
			if r.End && len(words) > 0 {
				c.onUtterance(utterance{words: words})
				words = nil
			}
		}
		// The words of an utterance the stream ended in are judged as
		// they are: each was final.
		if len(words) > 0 {
			c.onUtterance(utterance{words: words})
		}
		c.listenMu.Lock()
		if c.listening == on {
			c.listening = nil
		}
		c.listenMu.Unlock()
		_ = s.Close()
	}
}

// wordAt is w, a word of stream on, on the page's clock: its start and
// end are seconds of the stream's audio, which began with frame on.base,
// so the frame it began in is on.base + start × 50, placed by that frame's
// stamp and the samples into it.
func (c *Call) wordAt(on *listenOn, w ListenWord) pageWord {
	c.listenMu.Lock()
	base := on.base
	c.listenMu.Unlock()
	pw := pageWord{text: w.Text}
	if base < 0 || math.IsNaN(w.Start) || math.IsNaN(w.End) || w.Start < 0 || w.End < w.Start || w.End > pageClockMax.Seconds() {
		return pw
	}
	place := func(sec float64) (pageTime, bool) {
		k := math.Floor(sec * MicRate / micFrame)
		return c.micRuns.at(base+int64(k), sec*MicRate-k*micFrame)
	}
	start, ok1 := place(w.Start)
	end, ok2 := place(w.End)
	if !ok2 {
		// A word that ends at the end of the audio sent so far ends on the
		// frame before.
		end, ok2 = place(max(w.Start, w.End-1.0/MicRate))
	}
	pw.start, pw.end, pw.ok = start, end, ok1 && ok2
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
