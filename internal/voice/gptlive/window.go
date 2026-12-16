package gptlive

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The delivery window rule (dispatch://INFRA-4592, plan decisions D18 and D19), as pure
// functions over a session's primary stream: every primary sample since the first audio delta,
// zeros included, 24 a ms (D1's clock). It decides where a word GPT-Live's transcript gives can
// lie in the audio GPT-Live sends, from two anchors that drift apart: the answer's audio onset
// against the transcript's timestamps (start_ms, end_ms), and the text's arrival count. The
// session (#s2-0b-live) applies it as the stream comes; ghost-wispr measure gptlive-timeline
// applies it to a whole run and checks it against independent word times.

// perMS is the primary clock's samples per ms.
const perMS = SampleRate / 1000

// Fragment is one output transcript delta as GPT-Live gave it: its text, its place on the
// session's timeline (nil when the wire gave none), its event_id, and its arrival count n, the
// primary samples received before it arrived. Its JSON is the timeline instrument's
// transcript.jsonl line.
type Fragment struct {
	Text    string `json:"text"`
	StartMS *int64 `json:"start_ms"`
	EndMS   *int64 `json:"end_ms"`
	EventID string `json:"event_id"`
	N       int64  `json:"n"`
}

// Lettered says whether the fragment holds a letter or a digit: D18's lettered fragment.
func (f *Fragment) Lettered() bool { return lettered(f.Text) }

func lettered(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) >= 0
}

// numberWords are the numbers a transcriber may write as digits where a transcript spells them
// out.
var numberWords = map[string]string{
	"1": "one", "2": "two", "3": "three", "4": "four", "5": "five", "6": "six", "7": "seven", "8": "eight", "9": "nine",
	"10": "ten", "11": "eleven", "12": "twelve", "13": "thirteen", "14": "fourteen", "15": "fifteen", "16": "sixteen",
	"17": "seventeen", "18": "eighteen", "19": "nineteen", "20": "twenty",
}

var notWord = regexp.MustCompile(`[^a-z0-9']`)

// NormWord is a word as the matcher compares it: lower case, letters, digits and apostrophes
// only, and a number up to twenty as a word.
func NormWord(word string) string {
	w := notWord.ReplaceAllString(strings.ReplaceAll(strings.ToLower(word), "’", "'"), "")
	if n, ok := numberWords[w]; ok {
		return n
	}
	return w
}

// Word is one word of the transcript, rebuilt from its fragments (TranscriptWords): its text as
// the matcher compares it (NormWord); StartMS, the start_ms of its first lettered fragment, and
// EndMS, the end_ms of its last (Timed false when either gave none); First and Last, the indexes
// of those fragments (-1 when none is lettered); and Fragments, the index of each fragment that
// holds any of its text, in order.
type Word struct {
	Norm           string
	StartMS, EndMS int64
	Timed          bool
	First, Last    int
	Fragments      []int
}

// TranscriptWords rebuilds the transcript's words from its fragments, which split words where
// they will: a fragment that starts with no space goes on with the word the one before it ended
// in, as " raind" and "rops," make "raindrops,"; a fragment that ends with a space, or holds
// nothing but space, ends the word. Punctuation in a fragment of its own, as "." after
// " Paris", is the word's text but moves neither its start_ms nor its end_ms. A word whose text
// normalises to nothing is no word.
func TranscriptWords(fragments []Fragment) []Word {
	var out []Word
	var raw strings.Builder
	cur := Word{First: -1, Last: -1}
	var start, end *int64
	open := false
	flush := func() {
		if n := NormWord(raw.String()); open && n != "" {
			cur.Norm, cur.Timed = n, start != nil && end != nil
			if cur.Timed {
				cur.StartMS, cur.EndMS = *start, *end
			}
			out = append(out, cur)
		}
		raw.Reset()
		cur = Word{First: -1, Last: -1}
		start, end, open = nil, nil, false
	}
	for i := range fragments {
		f := &fragments[i]
		pieces := strings.Fields(f.Text)
		first, _ := utf8.DecodeRuneInString(f.Text)
		last, _ := utf8.DecodeLastRuneInString(f.Text)
		leading := unicode.IsSpace(first)
		for k, piece := range pieces {
			if k > 0 || leading || !open {
				flush()
				open = true
			}
			raw.WriteString(piece)
			if n := len(cur.Fragments); n == 0 || cur.Fragments[n-1] != i {
				cur.Fragments = append(cur.Fragments, i)
			}
			if lettered(piece) {
				if cur.First < 0 {
					start, cur.First = f.StartMS, i
				}
				end, cur.Last = f.EndMS, i
			}
		}
		if len(pieces) == 0 || unicode.IsSpace(last) {
			flush()
		}
	}
	flush()
	return out
}

// WindowRule is D18's constants, in ms on the primary clock. A word with lettered fragments
// f..l in a run with anchor A, and g the next word whose first lettered fragment has arrived,
// has the window
//
//	start = min(start_ms(f) + A + OnsetStartMS, n(f)/24 + ArrivalStartMS)
//	end   = max(end_ms(l) + A + OnsetEndMS, min(n(l)/24 + ArrivalEndMS, n(g)/24 + NextEndMS))
//
// (with no g, the min is its n(l) term). A run's anchor needs QuietBeforeMS with no loud frame
// before its first lettered fragment arrives and a loud frame within LeadMS after; a run starts
// at a lettered fragment RunGapMS or more after the one before it; G-b makes every undecided word
// unknown at a loud frame ending more than GuardMS after the latest lettered text; and H2 decides
// no word until the stream has had QuietMS with no loud frame and no lettered text.
type WindowRule struct {
	OnsetStartMS, OnsetEndMS                int64
	ArrivalStartMS, ArrivalEndMS, NextEndMS int64
	LeadMS, QuietBeforeMS                   int64
	RunGapMS                                int64
	GuardMS                                 int64
	QuietMS                                 int64
}

// DeliveryRule is D18's rule, with the constants of the drift analysis of run 2
// (voice-debug/s2-0m/drift-analysis/recommended.json): each the most extreme residual over its
// four word-time branches, widened by 300 ms and rounded outward to 20 ms. They change only
// through a new analysis and the plan owner's decision.
var DeliveryRule = WindowRule{
	OnsetStartMS: -540, OnsetEndMS: 1340,
	ArrivalStartMS: -320, ArrivalEndMS: 1860, NextEndMS: 1140,
	LeadMS: 820, QuietBeforeMS: 300,
	RunGapMS: 2000, GuardMS: 1860, QuietMS: 2000,
}

// Span is [Start, End) on the primary stream, in samples.
type Span struct{ Start, End int64 }

// LoudFrame is one loud 20 ms frame of the primary stream (D1: a sample at loudPeak or more),
// and its speech: the id of the D1 speech that holds it, never 0. A stream's loud frames are
// given in order, none overlapping another.
type LoudFrame struct {
	Span
	Speech uint64
}

// Run is one run of the transcript: the index of its first lettered fragment, and its words, by
// index, in order.
type Run struct {
	First int
	Words []int
}

// Runs splits words into runs. A run starts at a lettered fragment whose start_ms is RunGapMS or
// more after the previous lettered fragment's end_ms, or below that fragment's start_ms (the
// session's timeline reset). A lettered fragment with no start_ms or end_ms stays in the run
// before it. A word is in the run of its first lettered fragment; a word with none is in no run.
func (r *WindowRule) Runs(fragments []Fragment, words []Word) []Run {
	var runs []Run
	runOf := make([]int, len(fragments))
	var lastStart, lastEnd int64
	timed := false
	for i := range fragments {
		f := &fragments[i]
		runOf[i] = len(runs) - 1
		if !f.Lettered() {
			continue
		}
		times := f.StartMS != nil && f.EndMS != nil
		if len(runs) == 0 || times && timed && (*f.StartMS-lastEnd >= r.RunGapMS || *f.StartMS < lastStart) {
			runs = append(runs, Run{First: i})
			runOf[i] = len(runs) - 1
		}
		if times {
			lastStart, lastEnd, timed = *f.StartMS, *f.EndMS, true
		}
	}
	for w := range words {
		if words[w].First >= 0 {
			run := &runs[runOf[words[w].First]]
			run.Words = append(run.Words, w)
		}
	}
	return runs
}

// Anchored is a run's anchor A, in samples: its onset's first loud frame's start less its first
// lettered fragment's start_ms. Reason says why the run has none; it is "" when A holds.
type Anchored struct {
	A      int64
	Reason string
}

// OnStream is where a transcript time of ms falls on the primary stream, in samples, in a run
// whose anchor is a: D18's mapping of the transcript's times onto the stream, which WordWindow
// places each word's onset and end with.
func OnStream(ms, a int64) int64 {
	return ms*perMS + a
}

// Why a run has no anchor.
const (
	NoAnchorLoudBefore = "loud before the text"
	NoAnchorTooLate    = "audio too late"
	NoAnchorNoTimes    = "no start_ms"
)

// Anchor is the anchor of the run whose first lettered fragment is first, from the loud frames
// from QuietBeforeMS before its arrival to LeadMS after it. A loud frame in the QuietBeforeMS
// before the arrival, or none starting within LeadMS of it, leaves the run with no anchor; else
// A is the first loud frame starting at or after the arrival, less first's start_ms. loud is the
// stream's loud frames, and through the count read so far: decided is false while no loud frame
// has started after the arrival and the stream has not yet passed LeadMS after it.
func (r *WindowRule) Anchor(first *Fragment, loud []LoudFrame, through int64) (anchor Anchored, decided bool) {
	if first.StartMS == nil {
		return Anchored{Reason: NoAnchorNoTimes}, true
	}
	n0 := first.N
	from := n0 - r.QuietBeforeMS*perMS
	// The first loud frame that ends after the quiet span begins: it intersects that span when
	// it starts before the arrival, and is the first starting at or after it otherwise.
	k := sort.Search(len(loud), func(i int) bool { return loud[i].End > from })
	switch {
	case k < len(loud) && loud[k].Start < n0:
		return Anchored{Reason: NoAnchorLoudBefore}, true
	case k == len(loud) && through < n0+r.LeadMS*perMS+loudFrame:
		return Anchored{}, false
	case k == len(loud) || loud[k].Start-n0 > r.LeadMS*perMS:
		return Anchored{Reason: NoAnchorTooLate}, true
	}
	return Anchored{A: loud[k].Start - *first.StartMS*perMS}, true
}

// WordWindow is word i's window, in samples, with a its run's anchor A (WindowRule). ok is false
// for a word with no lettered fragment or no times, which has no window.
func (r *WindowRule) WordWindow(fragments []Fragment, words []Word, i int, a int64) (window Span, ok bool) {
	w := &words[i]
	if !w.Timed || w.First < 0 {
		return Span{}, false
	}
	start := min(OnStream(w.StartMS, a)+r.OnsetStartMS*perMS, fragments[w.First].N+r.ArrivalStartMS*perMS)
	byArrival := fragments[w.Last].N + r.ArrivalEndMS*perMS
	for g := i + 1; g < len(words); g++ {
		if words[g].First >= 0 {
			byArrival = min(byArrival, fragments[words[g].First].N+r.NextEndMS*perMS)
			break
		}
	}
	return Span{Start: start, End: max(OnStream(w.EndMS, a)+r.OnsetEndMS*perMS, byArrival)}, true
}

// Quiet is H2's release for a word whose window ends at at: the first 20 ms frame boundary (a
// multiple of loudFrame) at or after at at which the stream has had QuietMS with no loud frame
// and no lettered text arrival. arrivals are the lettered fragments' arrival counts, in order.
// ok is false when no such boundary lies at or before through, the count read so far.
func (r *WindowRule) Quiet(at int64, loud []LoudFrame, arrivals []int64, through int64) (release int64, ok bool) {
	quiet := r.QuietMS * perMS
	for t := frameBoundary(at); t <= through; {
		// The latest loud frame that starts before t, and the latest arrival at or before it.
		latest, seen := int64(0), false
		if k := sort.Search(len(loud), func(i int) bool { return loud[i].Start >= t }); k > 0 {
			latest, seen = loud[k-1].End, true
		}
		if j := sort.Search(len(arrivals), func(i int) bool { return arrivals[i] > t }); j > 0 {
			latest, seen = max(latest, arrivals[j-1]), true
		}
		if !seen || t-latest >= quiet {
			return t, true
		}
		t = frameBoundary(latest + quiet)
	}
	return 0, false
}

// frameBoundary is the first 20 ms frame boundary after the stream's start at or after at.
func frameBoundary(at int64) int64 {
	if at <= loudFrame {
		return loudFrame
	}
	return (at + loudFrame - 1) / loudFrame * loudFrame
}

// Guard is G-b: the first loud frame ending after after that ends more than GuardMS after the
// latest lettered text arrival at or before its end. A loud frame before any arrival never
// fires. fired is false when no frame does.
func (r *WindowRule) Guard(loud []LoudFrame, arrivals []int64, after int64) (frame LoudFrame, fired bool) {
	guard := r.GuardMS * perMS
	k := sort.Search(len(loud), func(i int) bool { return loud[i].End > after })
	if k == len(loud) {
		return LoudFrame{}, false
	}
	j := sort.Search(len(arrivals), func(i int) bool { return arrivals[i] > loud[k].End })
	for ; k < len(loud); k++ {
		f := loud[k]
		for j < len(arrivals) && arrivals[j] <= f.End {
			j++
		}
		if j > 0 && f.End-arrivals[j-1] > guard {
			return f, true
		}
	}
	return LoudFrame{}, false
}

// Owner is the speech of the loud frames that intersect window: the one speech they all belong
// to, as #274 sets a fragment's speech; 0 when no frame in it is loud. ambiguous is true, and
// speech 0, when they belong to two speeches.
func Owner(window Span, loud []LoudFrame) (speech uint64, ambiguous bool) {
	k := sort.Search(len(loud), func(i int) bool { return loud[i].End > window.Start })
	for ; k < len(loud) && loud[k].Start < window.End; k++ {
		switch s := loud[k].Speech; {
		case speech == 0:
			speech = s
		case s != speech:
			return 0, true
		}
	}
	return speech, false
}

// Why a word is unknown whatever its window: it holds a fragment at or after the session's
// timeline reset (D15), or a fragment with no start_ms, end_ms or event_id (D15, D19).
const (
	UnknownReset      = "timeline reset"
	UnknownIncomplete = "fragment with no start_ms, end_ms or event_id"
)

// Reset is the index of the session's timeline reset (D15): the first fragment whose start_ms is
// below the start_ms of the last fragment before it that has one, punctuation included. -1 when
// the timeline never goes back. A prefix of the transcript gives the same answer once it holds
// the reset, so a session can ask it as fragments come.
func Reset(fragments []Fragment) int {
	var last int64
	seen := false
	for i := range fragments {
		f := &fragments[i]
		if f.StartMS == nil {
			continue
		}
		if seen && *f.StartMS < last {
			return i
		}
		last, seen = *f.StartMS, true
	}
	return -1
}

// Invalid says why word w is unknown whatever its window: it holds a fragment at or after reset,
// the session's timeline reset (Reset; -1 for none), which makes that and every later fragment
// of the session unknown (D15); or a fragment, its punctuation included, with no start_ms, no
// end_ms or no event_id (D19). "" when neither: the word is decided by its window. No anchor a
// later run finds restores a word after a reset.
func Invalid(fragments []Fragment, w *Word, reset int) string {
	if reset >= 0 && len(w.Fragments) > 0 && w.Fragments[len(w.Fragments)-1] >= reset {
		return UnknownReset
	}
	for _, i := range w.Fragments {
		if f := &fragments[i]; f.StartMS == nil || f.EndMS == nil || f.EventID == "" {
			return UnknownIncomplete
		}
	}
	return ""
}
