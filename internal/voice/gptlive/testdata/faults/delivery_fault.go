package gptlive

import (
	"log/slog"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// This overlay replaces delivery.go with a copy that applies one faulty rule,
// which GPTLIVE_DELIVERY_FAULT names (D16); with none set it is delivery.go.
//
//	before_quiet     decides a word without H2's quiet
//	no_guard         ignores G-b
//	no_owner         gives a window of two speeches its first speech
//	speech_end       confirms once the Output speech ended, with no delta after it
//	arrival_hold     decides held from the hold in force when the text arrived
//	skipped_dropped  counts skipped silence as dropped
//	partial_confirm  confirms a window that a plain hold covered in part
//	all_unknown      makes every word unknown
//	best_of_words    gives a fragment the best outcome of its words, not the worst (D19)
//	fixed_window     #274's rule before D18: [start_ms + 600, end_ms + 2000], no anchor, G-b or H2
//	gap_keeps_anchor places a watched gap's new run by anchorLocked, which keeps the anchor for the run's words (#274 at 45645ae6)
var deliveryFault = os.Getenv("GPTLIVE_DELIVERY_FAULT")

// arrivalHolds is the hold in force when each word's text arrived
// (arrival_hold), by session and word.
var arrivalHolds sync.Map

type arrivalKey struct {
	s *session
	i int
}

// decideDeliveryLocked applies D18 and D19 (window.go) to what the session
// holds: G-b against every loud frame not yet checked; then each undecided
// word, once its run's anchor is known, the stream has passed its window's
// end, H2's quiet after that end has passed, and every submitted sample in
// its window has settled or never will; then each fragment whose words are
// all decided, which takes the worst of their outcomes. The caller holds mu.
func (s *session) decideDeliveryLocked() {
	n := s.seg.n
	for deliveryFault != "no_guard" && deliveryFault != "fixed_window" {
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
	if g := s.gapWatch; g != nil && g.run >= 0 {
		s.placeRunLocked(g, n)
	}
	if g := s.gapWatch; g != nil && n-s.lastLoudEnd >= DeliveryRule.QuietMS*perMS {
		s.reportGapLocked(g)
	}
	s.trimDeliveryLocked(keep)
}

// midAnswerGap, watchGapLocked, gapTextLocked, placeRunLocked, anchorLocked,
// readAnchorLocked and reportGapLocked are delivery.go's, unchanged but for
// gap_keeps_anchor.
type midAnswerGap struct {
	from, to   int64
	fragment   string
	gapRun     int
	run        int
	resumedEnd int64
}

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

func (s *session) placeRunLocked(g *midAnswerGap, n int64) {
	read := s.readAnchorLocked
	if deliveryFault == "gap_keeps_anchor" {
		read = s.anchorLocked
	}
	anchor, decided, lost := read(g.run, n)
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
	arrivedHeld, _ := arrivalHolds.LoadOrStore(arrivalKey{s, i}, s.holdAudio)
	if deliveryFault == "all_unknown" {
		s.setWordLocked(i, voice.OutcomeUnknown, 0, false)
		return s.arrivalOf(i) - deliveryReach
	}
	keep = s.arrivalOf(i) - deliveryReach
	if Invalid(s.frags, w, s.reset) != "" || w.First < 0 || !w.Timed {
		s.setWordLocked(i, voice.OutcomeUnknown, 0, false)
		return keep
	}
	var window Span
	if deliveryFault == "fixed_window" {
		// #274's rule before D18, ported: [start_ms + 600, end_ms + 2000] on
		// the primary clock, with no anchor, no G-b and no H2.
		window = Span{Start: (w.StartMS + 600) * perMS, End: (w.EndMS + 2000) * perMS}
		keep = min(keep, window.Start)
		if n < window.End {
			return keep
		}
	} else {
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
		window, _ = rule.WordWindow(s.frags, s.words, i, anchor.A)
		keep = min(keep, window.Start, window.End-rule.QuietMS*perMS)
		// Its audio is no longer kept, or it has waited longer than any answer.
		if s.keptFrom > 0 && window.Start < s.keptFrom || n-window.Start >= deliveryLongest {
			s.setWordLocked(i, voice.OutcomeUnknown, 0, false)
			return keep
		}
		if deliveryFault == "speech_end" && s.lastSpeech != nil && s.lastSpeech.ended {
			s.setWordLocked(i, voice.OutcomeConfirmed, s.lastSpeech.id, false)
			return keep
		}
		if n < window.End {
			return keep
		}
		if release, quiet := rule.Quiet(window.End, s.loud, s.arrivals, n); deliveryFault != "before_quiet" && (!quiet || release > n) {
			return keep
		}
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
		case deliverySkipped:
			if deliveryFault == "skipped_dropped" {
				unknown = true
			}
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
	if deliveryFault == "no_owner" && ambiguous {
		k := sort.Search(len(s.loud), func(k int) bool { return s.loud[k].End > window.Start })
		owner, ambiguous = s.loud[k].Speech, false
	}
	switch {
	case deliveryFault == "arrival_hold" && arrivedHeld.(bool):
		s.setWordLocked(i, voice.OutcomeHeld, owner, false)
	case deliveryFault == "arrival_hold":
		s.setWordLocked(i, voice.OutcomeConfirmed, owner, false)
	case unknown || ambiguous || owner == 0:
		s.setWordLocked(i, voice.OutcomeUnknown, owner, ambiguous)
	case held && deliveryFault == "partial_confirm" && len(needs) != 0:
		s.setWordLocked(i, voice.OutcomeConfirmed, owner, false)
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
		if deliveryFault == "best_of_words" && outcome != 0 {
			outcome = min(outcome, got)
		} else {
			outcome = max(outcome, got)
		}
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
