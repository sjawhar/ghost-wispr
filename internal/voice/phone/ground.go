package phone

import (
	"slices"
	"strings"
	"time"
)

// The program's own ground truth for what Sami's free words mean (round 11
// of sjawhar/ghost-wispr #361, lane Words, INFRA-10431; invariant I3): a
// yes is judged only on his whole answer, as the microphone's speech runs
// after its last word show (Call.wholeAnswer; Sol's tenth review, finding
// 6); the engine's transcript of his speech is tied to the runs it covers,
// not to its words or when it came (Call.coverRuns; finding 13); only the
// outcome of a write of his turn stands in for the watch's line (Call.onWay;
// finding 11); each verdict a claim names is a claim of its own
// (claimTuples; finding 12); a state claim is checked against each write it
// can speak of (Call.stateTargets), and in at-once mode the engine's audio
// stays held until the write settled and its outcome line played
// (Call.holdingFor; finding 15).

// wholeWait bounds the wait for the microphone audio through the stream's
// utterance-end gap after a yes's last word (wholeAnswer).
const wholeWait = 3 * time.Second

// restWait bounds how long a yes held for the words that follow it waits
// for them (holdPrefix): the stream ends an utterance at most listenGap
// after its last word, and the network adds.
const restWait = 4 * time.Second

// speechAfter reports whether the microphone holds speech of Sami's after
// at, up to to: a run that begins in (at, to], a run that began before at
// whose last speech frame is micHang or more past it (his speech went on
// past the word that ended at at), or a run with no stamp after the last
// stamped run that ended before at, which cannot be placed.
func (m *micSpeech) speechAfter(at, to pageTime) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.runs) - 1; i >= 0; i-- {
		switch r := m.runs[i]; {
		case !r.ok:
			return true
		case r.lastAt < at:
			return false // it, and each run before it, ended before at
		case r.startAt > at && r.startAt <= to:
			return true
		case r.startAt <= at && r.lastAt >= at.add(micHang):
			return true
		}
	}
	return false
}

// newestAt is the stamp of the newest frame the microphone took, and
// whether it took one: how far its audio came.
func (m *micSpeech) newestAt() (pageTime, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.newest, m.newestOK
}

// runRef is a speech run as the copy check takes it (Call.coverRuns): the
// index of its first frame, which names it, and that frame's stamp, if it
// has one (ok).
type runRef struct {
	start   int64
	startAt pageTime
	ok      bool
}

// endedRuns is each run that begins at frame from or later and has ended:
// it is not the open run (the microphone took frames past its hang, or its
// stream broke), so no more speech joins it.
func (m *micSpeech) endedRuns(from int64) []runRef {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []runRef
	for i, r := range m.runs {
		if r.start < from || m.open && i == len(m.runs)-1 {
			continue
		}
		out = append(out, runRef{start: r.start, startAt: r.startAt, ok: r.ok})
	}
	return out
}

// runOf is the first frame of the earliest stamped run with a speech frame
// in [from, to], and whether one has: the run that holds a word said over
// that span (runAt gives its stamp).
func (m *micSpeech) runOf(from, to pageTime) (int64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.runs {
		if r.ok && r.startAt <= to && r.lastAt.add(micFrameTime) > from {
			return r.start, true
		}
	}
	return 0, false
}

// wholeAnswer judges whether u, an utterance judgeYes took as a plain yes,
// is all of Sami's answer, by the microphone (Sol's tenth review, finding
// 6: the stream can end an utterance, or give a final result, before his
// answer ends, as when "Yes" is followed by "but wait"). Its frames must
// come through listenGap past the end of u's last word, within wholeWait,
// and cover that span, to the newest frame when it is later, with no pause
// over micGap; else the yes is unsure, and why says so. Speech after that
// end (speechAfter) means u may be only the first words of the answer:
// more is set, and u is held for the words that follow (holdPrefix).
func (c *Call) wholeAnswer(u utterance) (why string, more bool) {
	if len(u.words) == 0 {
		return "the answer has no words", false
	}
	last := u.words[len(u.words)-1].end
	m := c.micRuns
	if !m.waitThrough(c.ctx, last.add(listenGap), wholeWait) {
		return "the microphone audio through the stream's utterance-end gap after the yes did not come", false
	}
	to, _ := m.newestAt()
	to = max(to, last.add(listenGap))
	if gap := m.gapIn(last, to); gap != "" {
		return gap, false
	}
	return "", m.speechAfter(last, to)
}

// answerPrefix is a plain yes held because speech came after it
// (wholeAnswer): the next utterance judged for the same prompt joins it
// (joinPrefix), and if none comes within restWait it is unsure
// (prefixLapsed). What it was judged with is kept for that.
type answerPrefix struct {
	p     heldProposal
	u     utterance
	v     yesVerdict
	echo  echoFound
	route pageRoute
	timer *time.Timer
}

// holdPrefix holds u, judged a plain yes (v) to the prompt of p with speech
// after it, until the words that follow it come (joinPrefix), at most
// restWait. It decides nothing yet.
func (c *Call) holdPrefix(p *heldProposal, u utterance, v *yesVerdict, echo echoFound, route pageRoute) {
	h := &answerPrefix{p: *p, u: u, v: *v, echo: echo, route: route}
	c.mu.Lock()
	if old := c.prefix; old != nil {
		old.timer.Stop()
	}
	c.prefix = h
	h.timer = time.AfterFunc(restWait, func() { c.prefixLapsed(h) })
	c.mu.Unlock()
	c.cfg.Audit.Write("", "answer_held", map[string]any{"act": p.id, "prompt": p.prompt, "text": v.text, "words": auditWords(u.words),
		"why": "the microphone heard speech after the yes, so it may be only the first words of the answer"})
}

// joinPrefix is u with the words of the yes held for the same prompt of p
// before it (holdPrefix), which is then no longer held: the words that came
// after a yes are judged with it, as one answer.
func (c *Call) joinPrefix(p *heldProposal, u utterance) utterance {
	c.mu.Lock()
	defer c.mu.Unlock()
	h := c.prefix
	if h == nil || h.p.id != p.id || h.p.prompt != p.prompt {
		return u
	}
	h.timer.Stop()
	c.prefix = nil
	return utterance{words: slices.Concat(h.u.words, u.words), unended: u.unended}
}

// prefixLapsed takes the yes h held as unsure once no words came after it
// within restWait: speech came after it, and what that speech said is not
// known, so it is never a yes.
func (c *Call) prefixLapsed(h *answerPrefix) {
	c.mu.Lock()
	if c.prefix != h || c.ctx.Err() != nil {
		c.mu.Unlock()
		return
	}
	c.prefix = nil
	c.mu.Unlock()
	v := h.v
	v.kind, v.why = answerUnsure, "speech came after the yes, and the words of that speech did not come"
	c.auditAnswer(&h.p, h.u, &v, h.echo, h.route)
	c.decide(&h.p, &v)
}

// coverRunsLocked is the speech runs the engine's transcript that comes now
// covers: each run that ended and that no transcript before it covered.
// They are covered from now on. c.mu is held.
func (c *Call) coverRunsLocked() []runRef {
	covered := c.micRuns.endedRuns(c.coverFrom)
	if n := len(covered); n > 0 {
		c.coverFrom = covered[n-1].start + 1
	}
	return covered
}

// takenLocked is verdict v, one the program acted on, as the answer it
// took (decide): the speech run that holds its first word, and the end of
// its last. A run that a transcript of the engine's covered already
// (coverRunsLocked) had its copy before the decision. c.mu is held.
func (c *Call) takenLocked(v *yesVerdict) takenAnswer {
	var a takenAnswer
	if len(v.words) == 0 || !v.words[0].ok {
		return a
	}
	first, last := v.words[0], v.words[len(v.words)-1]
	a.run, a.runOK = c.micRuns.runOf(first.start, first.end)
	a.lastEnd = last.end
	a.copied = a.runOK && a.run < c.coverFrom
	return a
}

// onWay is the first of acts, the writes of Sami's turn, that is still on
// its way (Functions.settling), or whose outcome line waits to play or is
// playing: that line answers the turn. A write of an earlier turn answers
// nothing of this one (Sol's tenth review, finding 11: any write in its
// undo time kept a question from ever getting its line).
func (c *Call) onWay(acts []turnAct) string {
	fns := c.cfg.Functions
	for _, a := range acts {
		if a.act == "" {
			continue
		}
		if fns.settling(a.act) || c.lineWaits(a.act) {
			return a.act
		}
	}
	return ""
}

// lineWaits reports whether a line of act waits to play, or plays now.
func (c *Call) lineWaits(act string) bool {
	c.lineMu.Lock()
	defer c.lineMu.Unlock()
	if c.playing != nil && c.playing.say.act == act {
		return true
	}
	return slices.ContainsFunc(c.lines, func(l outcomeSay) bool { return l.act == act })
}

// settling reports whether write id is still on its way: its proposal not
// answered yet, or in the queue, queued, being sent, or its outcome not yet
// published (Queue.settling).
func (f *Functions) settling(id string) bool {
	if f.ActState(id) == StateProposed {
		return true
	}
	return f.queue.settling(id)
}

// liveActsOf is each write of conversation conv that has not settled: its
// proposal, and each write queued or being sent, as writes of a turn.
func (f *Functions) liveActsOf(conv string) []turnAct {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []turnAct
	for _, w := range f.acts {
		if w.Conv != conv {
			continue
		}
		switch f.stateLocked(w) {
		case StateProposed, StateQueued, StateSending:
			out = append(out, w.turn())
		}
	}
	return out
}

// holdFor has the engine's audio held for write id, proposed in at-once
// mode, until it settled and its outcome line played (holdingFor): what
// the engine says of it in its undo time does not reach the page (Sol's
// tenth review, finding 15).
func (c *Call) holdFor(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.heldFor == nil {
		c.heldFor = map[string]bool{}
	}
	c.heldFor[id] = false
}

// holdingFor reports whether a write the engine's audio is held for
// (holdFor) still holds it: one still on its way (Functions.settling), or
// one whose outcome line has not played (holdNote). The others no longer
// hold it, and are let go.
func (c *Call) holdingFor() bool {
	c.mu.Lock()
	ids := make([]string, 0, len(c.heldFor))
	for id, line := range c.heldFor {
		if line {
			c.mu.Unlock()
			return true
		}
		ids = append(ids, id)
	}
	c.mu.Unlock()
	held := false
	for _, id := range ids {
		if c.cfg.Functions.settling(id) {
			held = true
			continue
		}
		// Its note marks its line before its outcome is published, so a
		// write that left the queue since the look above has it marked.
		c.mu.Lock()
		if c.heldFor[id] {
			held = true
		} else {
			delete(c.heldFor, id)
		}
		c.mu.Unlock()
	}
	return held
}

// holdNote marks the outcome line of note n as waiting to play, when n is
// the outcome of a write the engine's audio is held for (holdFor), and
// reports whether it is: its line then plays before the engine is told of
// it and its audio comes back (releaseFor).
func (c *Call) holdNote(n *Note) bool {
	if n.Replayed || n.Act == "" {
		return false
	}
	switch n.Kind {
	case "sent", "failed", "unknown", "undone":
	default:
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.heldFor[n.Act]; !ok {
		return false
	}
	c.heldFor[n.Act] = true
	return true
}

// releaseFor ends the hold of write act, whose outcome line played (or has
// no audio): the engine is told of the outcome first (tell, if any), then
// its audio comes back once nothing else holds it (sendQueue).
func (c *Call) releaseFor(act, tell string) {
	if tell != "" {
		c.context(tell)
	}
	c.mu.Lock()
	delete(c.heldFor, act)
	c.mu.Unlock()
	c.sendQueue()
}

// claimTuples are the claims in text's words, one for each word that names
// a review's verdict: that verdict alone, with the kinds of write the same
// word names ("rejected" names a review's request for changes, or a
// decline). Words that name no verdict make one claim of the kinds they
// name, and no verdict; words that name neither make none. So no claim
// holds two verdicts as alternatives, whatever joins them (Sol's tenth
// review, finding 12: "as well as", "plus", or no word at all pooled two
// verdicts in one clause, and one sent verdict held both).
func claimTuples(text string) []askClaim {
	t := norm(text)
	type found struct {
		at int
		cl askClaim
	}
	var all []found
	for _, v := range claimVerdictWords {
		for _, m := range v.re.FindAllStringIndex(t, -1) {
			var kinds []string
			for _, k := range claimKindWords {
				if loc := k.re.FindStringIndex(t[m[0]:]); len(loc) > 0 && loc[0] == 0 {
					kinds = append(kinds, k.kinds...)
				}
			}
			all = append(all, found{at: m[0], cl: askClaim{kinds: kinds, verdicts: []string{v.verdict}}})
		}
	}
	if len(all) == 0 {
		if kinds := claimKinds(text); len(kinds) > 0 {
			return []askClaim{{kinds: kinds}}
		}
		return nil
	}
	slices.SortStableFunc(all, func(a, b found) int { return a.at - b.at })
	out := make([]askClaim, len(all))
	for i := range all {
		out[i] = all[i].cl
	}
	return out
}

// statePronouns are the words by which a state clause speaks of the write
// an earlier clause named: "On the nightly rollout checklist, it hasn't
// been sent yet."
var statePronouns = map[string]bool{"it": true, "its": true, "that": true, "thats": true, "this": true, "they": true, "them": true,
	"theyre": true, "those": true}

// stateTargets are the writes of pool a state clause, part, speaks of: the
// writes on the asks it names; with none named, those on the asks the
// nearest clause before it named, when it speaks of them by a pronoun
// (prev); else every write of pool. Those of the kinds it names are kept,
// when any is (Sol's tenth review, finding 15: the newest write of the
// turn was checked, whatever write the clause named).
func (c *Call) stateTargets(part string, asks, prev []string, pool []turnAct) []turnAct {
	on := asks
	if len(on) == 0 && slices.ContainsFunc(strings.Fields(norm(part)), func(w string) bool { return statePronouns[w] }) {
		on = prev
	}
	targets := pool
	if len(on) > 0 {
		targets = nil
		for _, a := range pool {
			if slices.ContainsFunc(on, a.on) {
				targets = append(targets, a)
			}
		}
	}
	if kinds := claimKinds(part); len(kinds) > 0 {
		var kept []turnAct
		for _, a := range targets {
			if slices.Contains(kinds, a.kind) {
				kept = append(kept, a)
			}
		}
		// Words such as "waiting for your answer" name no write's kind:
		// with no write of the kinds named, the clause is checked against
		// every write it speaks of.
		if len(kept) > 0 {
			targets = kept
		}
	}
	return targets
}
