package phone

import (
	"slices"
	"strings"
	"time"
)

// The program's own ground truth for what Sami's free words mean (round 11
// of sjawhar/ghost-wispr #361, lane Words, INFRA-10431; invariant I3): a
// yes is judged only on his whole answer: the stream covered the audio
// after it, and the microphone's speech runs after its last word hold no
// speech the stream gave no word for (Call.wholeAnswer; Sol's tenth and
// eleventh reviews, finding 6); the engine's transcript of his speech is tied to the runs it covers,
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

// wholeTail is how far past a yes's last word the microphone's speech may
// go and still be that word's sound: speech that goes on further has no
// word of the stream for it, and may be a short "no" that speech-to-text
// never gave (Call.wholeAnswer; Sol's eleventh review, finding 6).
const wholeTail = 150 * time.Millisecond

// runEnd is the last speech frame of the newest speech run with a speech
// frame in frames [k1, k2], or k2 when no run has one, and whether that run
// is still open: more speech may join it.
func (m *micSpeech) runEnd(k1, k2 int64) (int64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.runs) - 1; i >= 0; i-- {
		if r := m.runs[i]; r.start <= k2 && r.last >= k1 {
			return r.last, m.open && i == len(m.runs)-1
		}
	}
	return k2, false
}

// runThrough is the end of the last speech frame of the newest stamped
// speech run with a speech frame in [from, to], and whether one has.
func (m *micSpeech) runThrough(from, to pageTime) (pageTime, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.runs) - 1; i >= 0; i-- {
		if r := m.runs[i]; r.ok && r.startAt <= to && r.lastAt.add(micFrameTime) > from {
			return r.lastAt.add(micFrameTime), true
		}
	}
	return 0, false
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

// wholeAnswer is why u, an utterance judgeYes took as a plain yes, may not
// be all of Sami's answer, or "". The stream must have covered the audio
// after it (u.uncovered is not set: Call.listenStream), and the microphone
// audio must have come through listenGap past the end of the speech run
// that holds its last word, within wholeWait, with no pause over micGap
// from the word's end. Speech of the microphone more than wholeTail past
// the last word's end, up to then, has no word of the stream: it may be a
// short correction speech-to-text never gave, so the yes is unsure, never
// a yes (Sol's eleventh review, finding 6: "Yes" and a short "no" in the
// same run, with the "no" in a later result or in none).
func (c *Call) wholeAnswer(u utterance) string {
	if u.uncovered {
		return "the speech-to-text stream did not cover the audio after the yes, so more words of the answer may follow it"
	}
	if len(u.words) == 0 {
		return "the answer has no words"
	}
	last := u.words[len(u.words)-1]
	m := c.micRuns
	end := last.end
	if at, ok := m.runThrough(last.start, last.end); ok {
		end = max(end, at)
	}
	through := end.add(listenGap)
	if !m.waitThrough(c.ctx, through, wholeWait) {
		return "the microphone audio through the stream's utterance-end gap after the yes did not come"
	}
	if gap := m.gapIn(last.end, through); gap != "" {
		return gap
	}
	if m.speechIn(last.end.add(wholeTail), through) > 0 {
		return "the microphone heard speech after the yes's last word that no word of the stream holds"
	}
	return ""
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
