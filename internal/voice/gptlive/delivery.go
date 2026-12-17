package gptlive

import (
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// decideDeliveryLocked applies D18 and D19 (window.go) to what the session
// holds: G-b against every loud frame not yet checked; then each undecided
// word, once its run's anchor is known, the stream has passed its window's
// end, H2's quiet after that end has passed, and every submitted sample in
// its window has settled or never will; then each fragment whose words are
// all decided, which takes the worst of their outcomes. The caller holds mu.
func (s *session) decideDeliveryLocked() {
	n := s.seg.n
	for {
		frame, fired := DeliveryRule.Guard(s.loud, s.arrivals, s.guardAfter)
		if !fired {
			break
		}
		s.guardAfter = frame.End
		s.guardLocked(frame)
	}
	if len(s.loud) != 0 {
		s.guardAfter = max(s.guardAfter, s.loud[len(s.loud)-1].End)
	}
	keep := n - deliveryKept
	if len(s.recent) != 0 {
		keep = min(keep, s.recent[0].start)
	}
	for i := range s.words {
		if s.wordStates[i].outcome == 0 {
			keep = min(keep, s.decideWordLocked(i, n))
		}
	}
	for f := range s.pendingDelivery {
		s.decideFragmentWordsLocked(f)
	}
	// A watch waiting on a new run is decided once that run's anchor is.
	if g := s.gapWatch; g != nil && g.run >= 0 {
		s.placeRunLocked(g, n)
	}
	// The resumed audio of a watched gap went quiet for H2's 2 s with no
	// new run placed: it was the answer's own, its text all come before the
	// gap, or a new run's whose anchor is still undecided.
	if g := s.gapWatch; g != nil && n-s.lastLoudEnd >= DeliveryRule.QuietMS*perMS {
		s.reportGapLocked(g)
	}
	s.trimDeliveryLocked(keep)
}

// midAnswerGap is a quiet of the stream, from the later of the end of one
// loud frame and the latest text to the start of the next loud frame, the
// answer's last text fragment before it and the index of that fragment's
// run; and, once a new run's text came, that run's first fragment (-1
// before) and the end of the stream's last loud frame when it came.
type midAnswerGap struct {
	from, to   int64
	fragment   string
	gapRun     int
	run        int
	resumedEnd int64
}

// watchGapLocked watches the quiet that ends at start, where loud audio
// resumes, when it may have recorded words as heard before they played
// (Sami's answer to the D18 residuals, dispatch://INFRA-7459/ask/4b03cb5c-8786-425e-ae1c-ae95def6b396):
// it lasted H2's 2 s or more with no loud frame and no text, so H2
// released the words whose windows had ended, and the audio after it can
// be text already decided; and a word was confirmed during it. The quiet
// starts at the later of the last loud frame and the latest text, which
// can come in a delta's silent tail (Sol's review of #274 at 998b944b).
// Whether the resumed audio is that answer's own is known only once it has
// played or other text comes (gapTextLocked): a quiet of 2 s after it with
// no text reports it (decideDeliveryLocked), as does the session's end.
// The caller holds mu.
func (s *session) watchGapLocked(start int64) {
	if s.noGapCount || s.lastLoudEnd == 0 || s.gapWatch != nil || len(s.arrivals) == 0 {
		return
	}
	from := max(s.lastLoudEnd, s.arrivals[len(s.arrivals)-1])
	if start-from < DeliveryRule.QuietMS*perMS {
		return
	}
	if !slices.ContainsFunc(s.wordStates, func(st wordState) bool {
		return st.outcome == voice.OutcomeConfirmed && st.at > from && st.at <= start
	}) {
		return
	}
	g := &midAnswerGap{from: from, to: start, gapRun: len(s.runs) - 1, run: -1}
	for j := len(s.frags) - 1; j >= 0; j-- {
		if s.frags[j].Lettered() {
			g.fragment = s.frags[j].EventID
			break
		}
	}
	s.gapWatch = g
}

// gapTextLocked weighs lettered fragment j, just added to the transcript,
// against a watched gap, never by when it arrived (Sol's reviews of #274 at
// 998b944b and 22aeebca). A fragment with no start_ms or no end_ms leaves
// the watch as it is: Runs keeps it in the run before it, whichever answer
// it is of, so it cannot be placed (Sol's review of #274 at 45645ae6). A
// fragment of the gap's transcript run is that answer's own late text: its
// text had not all come before the quiet, so the watch ends. The first
// fragment of a new run, R, makes the watch wait on R's own anchor
// (placeRunLocked); later fragments change nothing. The caller holds mu,
// after the runs were rebuilt.
func (s *session) gapTextLocked(j int) {
	g := s.gapWatch
	if g == nil || g.run >= 0 {
		return
	}
	if f := &s.frags[j]; f.StartMS == nil || f.EndMS == nil {
		return
	}
	r := len(s.runs) - 1
	if r <= g.gapRun {
		s.gapWatch = nil
		return
	}
	g.run, g.resumedEnd = s.runs[r].First, s.lastLoudEnd
	s.placeRunLocked(g, s.seg.n)
}

// placeRunLocked decides a watch that waits on new run R (g.run, its first
// fragment) by R's own anchor, which D18 decides as it does for R's words
// (readAnchorLocked), never by an earlier run's: GPT-Live's transcript times
// jump between answers (720 ms between two answers of run 2), so each run
// is placed by its own anchor. Through it, R's onset (OnStream) inside the
// resumed audio, from the resumption to the end of the last loud frame when
// R's text came and one 20 ms frame more, makes the resumed audio R's, and
// the watch ends; elsewhere, the resumed audio was the earlier answer's, and
// the gap is reported. A run with no anchor (loud audio within 300 ms before
// its text, no audio within 820 ms after it, or its loud frames no longer
// kept) cannot be placed, and is reported: the count's permitted error is
// an over-count. Undecided, the watch waits. The caller holds mu.
func (s *session) placeRunLocked(g *midAnswerGap, n int64) {
	anchor, decided, lost := s.readAnchorLocked(g.run, n)
	if !decided && !lost {
		return
	}
	if !lost && anchor.Reason == "" {
		if at := OnStream(*s.frags[g.run].StartMS, anchor.A); at >= g.to && at <= g.resumedEnd+loudFrame {
			s.gapWatch = nil
			return
		}
	}
	s.reportGapLocked(g)
}

// anchorLocked is the anchor of the run whose first lettered fragment is
// first for its words (readAnchorLocked), kept once decided: a later word of
// the run reads it after the loud frames it was decided from are gone. Only
// decideWordLocked keeps an anchor. The caller holds mu.
func (s *session) anchorLocked(first int, n int64) (anchor Anchored, decided, lost bool) {
	if anchor, known := s.anchors[first]; known {
		return anchor, true, false
	}
	if anchor, decided, lost = s.readAnchorLocked(first, n); decided {
		if s.anchors == nil {
			s.anchors = make(map[int]Anchored)
		}
		s.anchors[first] = anchor
	}
	return anchor, decided, lost
}

// readAnchorLocked is the anchor of the run whose first lettered fragment is
// first (D18's Anchor): the one its words kept, or else the one the loud
// frames through n decide, which it keeps for no one. decided is false while
// it is undecided; lost is true when the loud frames it reads are no longer
// kept. A watched gap places a run by it and leaves the words' anchors as
// their own decisions left them: a word reads its run's kept anchor after
// the loud frames are gone, and with none kept it is unknown, so a gap that
// kept one would change the word (Sol's review of #274 at 45645ae6). The
// caller holds mu.
func (s *session) readAnchorLocked(first int, n int64) (anchor Anchored, decided, lost bool) {
	if anchor, known := s.anchors[first]; known {
		return anchor, true, false
	}
	rule := &DeliveryRule
	if s.keptFrom > 0 && s.frags[first].N-rule.QuietBeforeMS*perMS < s.keptFrom {
		return Anchored{}, false, true
	}
	anchor, decided = rule.Anchor(&s.frags[first], s.loud, n)
	return anchor, decided, false
}

// reportGapLocked emits g as a MidAnswerGap, with the speech its resumed
// audio played in, and ends the watch. The caller holds mu.
func (s *session) reportGapLocked(g *midAnswerGap) {
	s.gapWatch = nil
	var speech uint64
	if k := sort.Search(len(s.loud), func(k int) bool { return s.loud[k].Start >= g.to }); k < len(s.loud) {
		speech = s.loud[k].Speech
	}
	s.emit(&voice.TalkEvent{Kind: voice.MidAnswerGap, Speech: speech, Fragment: g.fragment,
		Gap: time.Duration((g.to - g.from) * int64(time.Second) / SampleRate), At: time.Now()})
}

// arrivalOf is when word i's text arrived: its first lettered fragment's
// arrival, or its first fragment's when none is lettered.
func (s *session) arrivalOf(i int) int64 {
	w := &s.words[i]
	if w.First >= 0 {
		return s.frags[w.First].N
	}
	return s.frags[w.Fragments[0]].N
}

// guardLocked makes every undecided word whose text arrived by frame's end
// unknown: G-b fired at frame. Trace gets every firing; one log line gives the
// gap from the latest text and the count of words, and none when no word was
// made unknown.
func (s *session) guardLocked(frame LoudFrame) {
	count := 0
	for i := range s.words {
		if s.wordStates[i].outcome != 0 || s.arrivalOf(i) > frame.End {
			continue
		}
		s.setWordLocked(i, voice.OutcomeUnknown, 0, false)
		count++
	}
	gap := int64(0)
	if j := sort.Search(len(s.arrivals), func(k int) bool { return s.arrivals[k] > frame.End }); j > 0 {
		gap = (frame.End - s.arrivals[j-1]) / perMS
	}
	if s.trace != nil {
		s.trace(TraceEvent{Kind: TraceGuard, N: s.seg.n, Guard: GuardFiring{FrameEnd: frame.End, GapMS: gap, Words: count}})
	}
	if count == 0 {
		return
	}
	slog.Info("voice delivery guard", "gap_ms", gap, "words", count)
}

// decideWordLocked decides word i if it can be decided at n, and returns how
// far back the session must keep its dispositions and loud frames for it.
func (s *session) decideWordLocked(i int, n int64) (keep int64) {
	rule := &DeliveryRule
	w := &s.words[i]
	keep = s.arrivalOf(i) - deliveryReach
	if Invalid(s.frags, w, s.reset) != "" || w.First < 0 || !w.Timed {
		s.setWordLocked(i, voice.OutcomeUnknown, 0, false)
		return keep
	}
	first := s.runs[s.runOf[i]].First
	keep = min(keep, s.frags[first].N-deliveryReach)
	anchor, decided, lost := s.anchorLocked(first, n)
	if lost {
		// The loud frames its anchor reads are no longer kept.
		s.setWordLocked(i, voice.OutcomeUnknown, 0, false)
		return keep
	}
	if !decided {
		return keep
	}
	if anchor.Reason != "" {
		s.setWordLocked(i, voice.OutcomeUnknown, 0, false)
		return keep
	}
	window, _ := rule.WordWindow(s.frags, s.words, i, anchor.A)
	keep = min(keep, window.Start, window.End-rule.QuietMS*perMS)
	// Its audio is no longer kept, or it has waited longer than any answer.
	if s.keptFrom > 0 && window.Start < s.keptFrom || n-window.Start >= deliveryLongest {
		s.setWordLocked(i, voice.OutcomeUnknown, 0, false)
		return keep
	}
	if n < window.End {
		return keep
	}
	if release, quiet := rule.Quiet(window.End, s.loud, s.arrivals, n); !quiet || release > n {
		return keep
	}
	// A skipped delta may still become a later speech's pre-roll: wait
	// until it is submitted or falls out of that buffer.
	if slices.ContainsFunc(s.recent, func(d recentDelta) bool {
		return d.start < window.End && d.start+int64(len(d.pcm)/2) > window.Start
	}) {
		return keep
	}
	var held, unknown bool
	type need struct {
		pb    *audio.Playback
		count int64
	}
	var local [4]need
	needs := local[:0]
	k := sort.Search(len(s.dispositions), func(k int) bool { return s.dispositions[k].end > window.Start })
	for ; k < len(s.dispositions) && s.dispositions[k].start < window.End; k++ {
		span := &s.dispositions[k]
		switch span.kind {
		case deliveryPlainHeld:
			held = true
		case deliveryActHeld, deliveryDropped:
			unknown = true
		case deliverySubmitted:
			count := span.first + min(span.end, window.End) - span.start
			j := slices.IndexFunc(needs, func(n need) bool { return n.pb == span.playback })
			if j < 0 {
				needs = append(needs, need{pb: span.playback, count: count})
			} else {
				needs[j].count = max(needs[j].count, count)
			}
		}
	}
	waiting := false
	for _, nd := range needs {
		settled, gone := nd.pb.Settled()
		if settled >= nd.count {
			continue
		}
		switch {
		case !gone:
			waiting = true
			s.watchSettlementLocked(nd.pb, nd.count)
		case s.cutCause[nd.pb] == deliveryPlainHeld:
			held = true
		default:
			unknown = true
		}
	}
	if waiting {
		return keep
	}
	owner, ambiguous := Owner(window, s.loud)
	switch {
	case unknown || ambiguous || owner == 0:
		s.setWordLocked(i, voice.OutcomeUnknown, owner, ambiguous)
	case held:
		s.setWordLocked(i, voice.OutcomeHeld, owner, false)
	default:
		s.setWordLocked(i, voice.OutcomeConfirmed, owner, false)
	}
	return keep
}

// setWordLocked records word i's outcome, its speech, and the transcript and
// stream counts as it was decided, once.
func (s *session) setWordLocked(i int, outcome voice.Outcome, owner uint64, ambiguous bool) {
	if st := &s.wordStates[i]; st.outcome == 0 {
		*st = wordState{outcome: outcome, owner: owner, ambiguous: ambiguous, frags: len(s.frags), at: s.seg.n}
	}
}

// decideFragmentWordsLocked decides fragment f once every word that holds
// any of its text is decided: the worst of their outcomes (D19), under their
// one speech. A fragment that holds no word takes the outcome of the word
// before it, once no later fragment can make it part of a word; with no word
// before it, it is unknown. A fragment that came after its word was decided
// is unknown: the decision did not cover its audio.
func (s *session) decideFragmentWordsLocked(f *deliveryFragment) {
	j := f.index
	outcome, owner, ambiguous := voice.Outcome(0), uint64(0), false
	take := func(w int) {
		st := &s.wordStates[w]
		got := st.outcome
		if j >= st.frags {
			got = voice.OutcomeUnknown
		}
		outcome = max(outcome, got)
		switch {
		case st.ambiguous:
			ambiguous = true
		case st.owner == 0:
		case owner == 0:
			owner = st.owner
		case owner != st.owner:
			ambiguous = true
		}
	}
	words := s.fragWords[j]
	if len(words) == 0 {
		prev := sort.Search(len(s.words), func(w int) bool { return s.words[w].Fragments[0] >= j }) - 1
		switch {
		case prev < 0:
			outcome = voice.OutcomeUnknown
		case s.wordStates[prev].outcome == 0 || !s.fragmentClosedLocked(j):
			return
		default:
			take(prev)
		}
	} else {
		for _, w := range words {
			if s.wordStates[w].outcome == 0 {
				return
			}
		}
		for _, w := range words {
			take(w)
		}
	}
	// A settlement waiter can wake before Output dispatches its start
	// callback. Publish the actual owner before its delivery decision.
	if owner != 0 && !ambiguous {
		if speech := s.speeches[owner]; speech != nil {
			s.startIfTakenLocked(speech)
		}
	}
	f.ambiguous = ambiguous
	if !ambiguous {
		f.finalSpeech = owner
	}
	s.decideFragmentLocked(f, outcome)
}

// fragmentClosedLocked says whether fragment j, which holds no word, can no
// longer become part of one: it ends with a space, or a later fragment
// starts with one or holds a word, either of which ends the text j is in
// (TranscriptWords).
func (s *session) fragmentClosedLocked(j int) bool {
	text := s.frags[j].Text
	if last, _ := utf8.DecodeLastRuneInString(text); unicode.IsSpace(last) || strings.TrimSpace(text) == "" {
		return true
	}
	for k := j + 1; k < len(s.frags); k++ {
		if first, _ := utf8.DecodeRuneInString(s.frags[k].Text); unicode.IsSpace(first) || len(s.fragWords[k]) != 0 {
			return true
		}
	}
	return false
}

// trimDeliveryLocked drops the dispositions and loud frames that end at or
// before keep: no undecided word's window, quiet or anchor reads them. A word
// whose window starts before what is kept is unknown (decideWordLocked).
func (s *session) trimDeliveryLocked(keep int64) {
	// Before the stream's start there is nothing to drop: keptFrom stays at
	// 0, which a window starting before the stream does not fall short of.
	if keep <= s.keptFrom || keep <= 0 {
		return
	}
	s.keptFrom = keep
	old := 0
	for old < len(s.dispositions) && s.dispositions[old].end <= keep {
		old++
	}
	if old > 0 {
		k := copy(s.dispositions, s.dispositions[old:])
		clear(s.dispositions[k:])
		s.dispositions = s.dispositions[:k]
	}
	old = 0
	for old < len(s.loud) && s.loud[old].End <= keep {
		old++
	}
	if old > 0 {
		s.loud = s.loud[:copy(s.loud, s.loud[old:])]
	}
}
