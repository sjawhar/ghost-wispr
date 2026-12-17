package gptlive

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// propertyStream takes each write after a short varying delay, so that a
// Playback's samples settle some time after the session submits them. It
// holds nothing once a write returns: its account (Delay) says it has played
// all it took, so its samples settle once the stream has moved past the
// history a Drop can return.
type propertyStream struct{ writes int }

func (s *propertyStream) Write([]int16) error {
	s.writes++
	time.Sleep(time.Duration([]int{0, 1, 3}[s.writes%3]) * time.Millisecond)
	return nil
}
func (*propertyStream) Drop() (int, error)            { return 0, nil }
func (*propertyStream) Close() error                  { return nil }
func (*propertyStream) Delay() (time.Duration, error) { return 0, nil }

// fastOutput is an Output on stream whose clock runs an hour ahead of real
// time: its pacer, which compares that clock with real time, never holds a
// write back, so a stream's audio settles as fast as stream takes it.
func fastOutput(t *testing.T, stream audio.PlaybackStream) *audio.Output {
	t.Helper()
	output := audio.NewOutput(audio.OutputConfig{
		Open: func(string) (audio.PlaybackStream, int, error) { return stream, SampleRate, nil },
		Stamp: func() monoclock.Stamp {
			now := monoclock.Now()
			return monoclock.Stamp{Wall: now.Wall.Add(time.Hour), Mono: now.Mono + int64(time.Hour)}
		},
	})
	t.Cleanup(func() { _ = output.Close() })
	return output
}

const genDelta = 2400 // samples in one 100 ms delta

// genFragment is one transcript fragment of a generated stream: its text,
// times and key, the delta before which it arrives, and the model words that
// hold its text.
type genFragment struct {
	text           string
	startMS, endMS int64
	key            string
	at             int
	words          []int
}

// genWord is one model word: its fragments, the first and last lettered.
type genWord struct{ frags []int }

// genStream is a generated primary stream: its deltas' loudness, sample by
// sample, the fragments, the holds to set before each delta (-1 none), and
// the delta before which the session closes (-1: it never does).
type genStream struct {
	loud    []bool
	frags   []genFragment
	words   []genWord
	holds   map[int]int
	closeAt int
}

type genOptions struct {
	holds, stalls, splits, untranscribed, jumps, skew, closeEarly bool
}

// generateStream builds answers of words whose audio follows their transcript
// times, with the options' faults: text early or late against its audio,
// stalls and speech splits inside an answer, loud audio with no text,
// timestamp jumps and moves, holds and releases at random deltas, and a
// close at a random delta.
func generateStream(rng *rand.Rand, o genOptions) *genStream {
	g := &genStream{holds: map[int]int{}, closeAt: -1}
	var loud []bool
	quiet := func(ms int) { loud = append(loud, make([]bool, ms*24)...) }
	sound := func(ms int) {
		for range ms * 24 {
			loud = append(loud, true)
		}
	}
	quiet(300)
	baseMS := int64(100 + rng.IntN(400))
	lastArrival := 0
	answers := 2 + rng.IntN(2)
	for a := range answers {
		_ = a
		startMS := baseMS
		words := 4 + rng.IntN(6)
		for w := range words {
			dur := 200 + rng.IntN(200)
			// textAt is where the word's text arrives from: its audio's start,
			// but before a stall, which delays the audio and not the text.
			textAt := -1
			// The faults fall inside an answer, so most runs keep their anchor.
			if o.stalls && w > 0 && rng.IntN(5) == 0 {
				textAt = len(loud)
				quiet(300 + rng.IntN(1500))
			}
			if o.splits && w > 0 && rng.IntN(8) == 0 {
				quiet(2000 + rng.IntN(500)) // D1 splits the answer into two speeches
			}
			if o.untranscribed && w > 0 && rng.IntN(8) == 0 {
				sound(300 + rng.IntN(500))
				quiet(100)
			}
			if o.jumps && w > 0 && rng.IntN(5) == 0 {
				startMS += int64(100 + rng.IntN(300)) // a move inside the answer
			}
			audioAt := len(loud)
			if textAt < 0 {
				textAt = audioAt
			}
			sound(dur)
			quiet(60 + rng.IntN(80))
			// Text comes up to 700 ms before its audio and up to 100 ms after.
			skew := -100
			if o.skew {
				skew = -700 + rng.IntN(800)
			}
			arrival := max(lastArrival, (textAt+skew*24)/genDelta+1)
			lastArrival = arrival
			endMS := startMS + int64(dur) - 40
			word := len(g.words)
			switch {
			case w == 2 && a == 0:
				// One word in two fragments.
				mid := startMS + int64(dur/2)
				g.words = append(g.words, genWord{frags: []int{len(g.frags), len(g.frags) + 1}})
				g.frags = append(g.frags,
					genFragment{text: fmt.Sprintf(" sp%d", word), startMS: startMS, endMS: mid, at: arrival, words: []int{word}},
					genFragment{text: "lit", startMS: mid, endMS: endMS, at: arrival, words: []int{word}})
			case w == 3 && a == 0:
				// Two words in one fragment.
				g.words = append(g.words, genWord{frags: []int{len(g.frags)}}, genWord{frags: []int{len(g.frags)}})
				g.frags = append(g.frags, genFragment{text: fmt.Sprintf(" two%d words", word), startMS: startMS, endMS: endMS, at: arrival, words: []int{word, word + 1}})
			default:
				g.words = append(g.words, genWord{frags: []int{len(g.frags)}})
				g.frags = append(g.frags, genFragment{text: fmt.Sprintf(" w%d", word), startMS: startMS, endMS: endMS, at: arrival, words: []int{word}})
			}
			startMS = endMS + 40 + int64(60+rng.IntN(80))
		}
		// The timestamps pause as the audio does, so the next answer starts a
		// new run; with jumps, they move anywhere from no pause to a long
		// jump: the next answer may stay in this run, its anchor drifted.
		gapMS := 2500 + rng.IntN(1500)
		if o.jumps {
			gapMS = rng.IntN(6000)
		}
		baseMS = startMS + int64(gapMS)
		quiet(3000 + rng.IntN(1000))
	}
	quiet(6000)
	g.loud = loud
	for i := range g.frags {
		g.frags[i].key = fmt.Sprintf("f%d", i)
	}
	deltas := len(loud) / genDelta
	if o.holds {
		mode := 0
		for k := 5; k < deltas-60; k += 15 + rng.IntN(45) {
			next := rng.IntN(3)
			if next != mode {
				g.holds[k] = next
				mode = next
			}
		}
		if mode != 0 {
			g.holds[deltas-55] = 0
		}
	}
	if o.closeEarly {
		g.closeAt = 10 + rng.IntN(deltas-20)
	}
	return g
}

// modelFrame is one 20 ms frame of a delta as the model sees it: loud or
// not, its D1 speech (model numbering), the hold in force when it was sent
// (0 none, 1 plain, 2 act), and, when it was submitted, its Playback and the
// index of its first sample there.
type modelFrame struct {
	start, end int64
	loud       bool
	speech     int
	hold       int
	playback   *audio.Playback
	first      int64
}

// model is an independent account of D18 and D19 over what the test sent.
type model struct {
	frames   []modelFrame
	arrivals []int64 // the lettered fragments' arrivals
	fragN    []int64
	frags    []genFragment
	words    []genWord
	open     bool
	speech   int
	quiet    int64
}

// addDelta records a delta's frames with the hold in force, and D1's speech
// of each loud frame: a speech opens at a loud frame while none is open and
// closes at the end of the delta in which 2 s with no loud frame complete; a
// release closes it (release).
func (m *model) addDelta(start int64, loud []bool, hold int, pb *audio.Playback, first int64) {
	for off := 0; off < len(loud); off += loudFrame {
		f := modelFrame{start: start + int64(off), end: start + int64(off+loudFrame), hold: hold, playback: pb, first: first + int64(off)}
		f.loud = slices.Contains(loud[off:off+loudFrame], true)
		if f.loud {
			if !m.open {
				m.open = true
				m.speech++
			}
			m.quiet = 0
			f.speech = m.speech
		} else if m.open {
			m.quiet += loudFrame
		}
		m.frames = append(m.frames, f)
	}
	if m.open && m.quiet >= speechQuiet {
		m.open = false
	}
}

func (m *model) release() { m.open = false }

// anchor is a run's A from its first fragment's arrival, as D18 states it.
func (m *model) anchor(first int) (int64, bool) {
	n0 := m.fragN[first]
	for _, f := range m.frames {
		if !f.loud || f.end <= n0-300*24 {
			continue
		}
		if f.start < n0 {
			return 0, false // loud before the text
		}
		if f.start-n0 > 820*24 {
			return 0, false // audio too late
		}
		return f.start - m.frags[first].startMS*24, true
	}
	return 0, false
}

// runFirst is the first fragment of word w's run: runs start at a fragment
// whose start_ms is 2,000 ms or more after the previous one's end_ms.
func (m *model) runFirst(w int) int {
	first := m.words[w].frags[0]
	for first > 0 && m.frags[first].startMS-m.frags[first-1].endMS < 2000 {
		first--
	}
	return first
}

// window is word w's window with anchor a, counting as arrived the next
// word whose fragment arrived before by.
func (m *model) window(w int, a int64, by int64, withNext bool) (int64, int64) {
	f, l := m.words[w].frags[0], m.words[w].frags[len(m.words[w].frags)-1]
	start := min(m.frags[f].startMS*24+a-540*24, m.fragN[f]-320*24)
	byArrival := m.fragN[l] + 1860*24
	if withNext && w+1 < len(m.words) {
		if g := m.words[w+1].frags[0]; g < len(m.fragN) && m.fragN[g] <= by {
			byArrival = min(byArrival, m.fragN[g]+1140*24)
		}
	}
	return start, max(m.frags[l].endMS*24+a+1340*24, byArrival)
}

// quietBy says whether, at some 20 ms boundary in [from, by], the stream had
// had 2,000 ms with no loud frame and no lettered text arrival (H2).
func (m *model) quietBy(from, by int64) bool {
	for t := (from + loudFrame - 1) / loudFrame * loudFrame; t <= by; t += loudFrame {
		ok := true
		// The frames are every 20 ms of the stream from its start.
		for k := max(0, int((t-2000*24)/loudFrame)-1); k < len(m.frames) && m.frames[k].start < t; k++ {
			if f := &m.frames[k]; f.loud && f.end > t-2000*24 {
				ok = false
				break
			}
		}
		for _, a := range m.arrivals {
			if a <= t && a > t-2000*24 {
				ok = false
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// guarded says whether G-b fired between from and by: a loud frame ending
// in [from, by] more than 1,860 ms after the latest arrival before its end.
func (m *model) guarded(from, by int64) bool {
	for _, f := range m.frames {
		if !f.loud || f.end < from || f.end > by {
			continue
		}
		latest := int64(-1)
		for _, a := range m.arrivals {
			if a <= f.end {
				latest = a
			}
		}
		if latest >= 0 && f.end-latest > 1860*24 {
			return true
		}
	}
	return false
}

// check reports why word w, decided at "at" as outcome, breaks D18's
// conditions for that outcome over the window [start, end), or "".
func (m *model) checkWindow(w int, outcome voice.Outcome, at, start, end int64) string {
	if at < end {
		return fmt.Sprintf("decided at %d before its window ended at %d", at, end)
	}
	if !m.quietBy(end, at) {
		return fmt.Sprintf("decided at %d with no 2 s quiet after its window's end %d (H2)", at, end)
	}
	speeches := map[int]bool{}
	type need struct {
		pb    *audio.Playback
		count int64
	}
	var needs []need
	for _, f := range m.frames {
		if f.end <= start || f.start >= end {
			continue
		}
		if f.loud {
			speeches[f.speech] = true
		}
		switch {
		case f.hold == 2:
			return "an act hold lies in its window"
		case f.hold == 1 && outcome == voice.OutcomeConfirmed:
			return "a plain hold lies in its window"
		case f.playback != nil:
			needs = append(needs, need{f.playback, f.first + min(f.end, end) - f.start})
		}
	}
	if len(speeches) != 1 {
		return fmt.Sprintf("its window holds loud frames of %d speeches", len(speeches))
	}
	if outcome == voice.OutcomeConfirmed {
		for _, n := range needs {
			if settled, _ := n.pb.Settled(); settled < n.count {
				return fmt.Sprintf("its playback settled %d of the %d samples its window needs", settled, n.count)
			}
		}
	}
	return ""
}

// violation is why word w, decided at "at" as outcome, breaks D18, or "".
func (m *model) violation(w int, outcome voice.Outcome, at int64) string {
	if outcome == voice.OutcomeUnknown {
		return ""
	}
	first := m.runFirst(w)
	a, ok := m.anchor(first)
	if !ok {
		return "its run has no anchor"
	}
	arrival := m.fragN[m.words[w].frags[0]]
	if m.guarded(arrival, at) {
		return "G-b fired while it was undecided"
	}
	start, end := m.window(w, a, at, true)
	why := m.checkWindow(w, outcome, at, start, end)
	if why != "" {
		// A next word that arrived as it was decided may not yet have
		// counted: the window without it is wider and ends later.
		if s2, e2 := m.window(w, a, at-1, true); s2 != start || e2 != end {
			if m.checkWindow(w, outcome, at, s2, e2) == "" {
				return ""
			}
		}
	}
	return why
}

// TestFragmentOutcomesFollowTheirWindows drives generated streams through a
// session and checks every word's decision, after every delta, against an
// independent model of D18: a confirmed word's window is complete, settled,
// free of holds and drops, quiet per H2 and owned by one speech; a held word
// has none of an act hold in its window. No fragment is decided twice, each
// fragment's outcome is one its words allow (D19), and every fragment is
// decided by the end. Control: a fully played stream confirms every word, and
// Saved holds them.
func TestFragmentOutcomesFollowTheirWindows(t *testing.T) {
	rng := rand.New(rand.NewPCG(4592, 2026))
	cases := []struct {
		name string
		o    genOptions
	}{
		{name: "fully_played"},
		{name: "plain_and_act_holds", o: genOptions{holds: true}},
		{name: "text_early_and_late", o: genOptions{skew: true}},
		{name: "stalls_and_untranscribed_audio", o: genOptions{stalls: true, untranscribed: true}},
		{name: "speech_splits", o: genOptions{splits: true}},
		{name: "timestamp_jumps", o: genOptions{jumps: true}},
	}
	for i := range 6 {
		cases = append(cases, struct {
			name string
			o    genOptions
		}{name: fmt.Sprintf("generated_%d", i), o: genOptions{holds: true, stalls: i%2 == 0, splits: i%3 == 0, untranscribed: i%2 == 1, jumps: true, skew: true, closeEarly: i%3 == 1}})
	}
	for _, tc := range cases {
		g := generateStream(rng, tc.o)
		t.Run(tc.name, func(t *testing.T) {
			runGeneratedStream(t, g, tc.name == "fully_played")
		})
	}
}

func runGeneratedStream(t *testing.T, g *genStream, control bool) {
	t.Helper()
	output := fastOutput(t, &propertyStream{})
	s, _ := openLifecycleSession(t, output, nil)
	log := logEvents(s)
	m := &model{frags: g.frags, words: g.words}
	hold := 0
	next := 0
	checked := map[int]bool{}
	check := func() {
		t.Helper()
		s.mu.Lock()
		defer s.mu.Unlock()
		for i := range s.wordStates {
			st := s.wordStates[i]
			if st.outcome == 0 || checked[i] {
				continue
			}
			checked[i] = true
			if i >= len(m.words) {
				t.Fatalf("the session has word %d; the stream has %d", i, len(m.words))
			}
			if why := m.violation(i, st.outcome, st.at); why != "" {
				t.Fatalf("word %d (%q) decided %d at %d: %s", i, s.words[i].Norm, st.outcome, st.at, why)
			}
		}
		for _, f := range s.delivery {
			if f.outcome == 0 || f.outcome == voice.OutcomeUnknown {
				continue
			}
			for _, w := range g.frags[f.index].words {
				if st := s.wordStates[w]; st.outcome == 0 || st.outcome > f.outcome {
					t.Fatalf("fragment %s decided %d while its word %d is %d (D19)", f.key, f.outcome, w, st.outcome)
				}
			}
		}
	}
	deltas := len(g.loud) / genDelta
	closed := false
	for k := range deltas {
		for next < len(g.frags) && g.frags[next].at <= k {
			f := g.frags[next]
			s.mu.Lock()
			n := s.seg.n
			s.mu.Unlock()
			start, end := f.startMS, f.endMS
			s.said(&serverEvent{Delta: f.text, StartMS: &start, EndMS: &end, EventID: f.key})
			m.fragN = append(m.fragN, n)
			if strings.ContainsFunc(f.text, func(r rune) bool { return r >= 'a' && r <= 'z' || r >= '0' && r <= '9' }) {
				m.arrivals = append(m.arrivals, n)
			}
			next++
		}
		if mode, ok := g.holds[k]; ok {
			s.HoldAudioMode(mode != 0, mode == 2)
			if hold != 0 && mode == 0 {
				m.release()
			}
			hold = mode
		}
		if k == g.closeAt {
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			closed = true
			break
		}
		loud := g.loud[k*genDelta : (k+1)*genDelta]
		pcm := make([]int16, genDelta)
		voiced := false
		for i, l := range loud {
			if l {
				pcm[i] = 3000
				voiced = true
			}
		}
		s.mu.Lock()
		start := s.seg.n
		cur := s.current
		var first int64
		if cur != nil {
			cur.mu.Lock()
			first = cur.samples
			cur.mu.Unlock()
		}
		s.mu.Unlock()
		s.outputAudio(encodePCM(pcm))
		var pb *audio.Playback
		if hold == 0 {
			s.mu.Lock()
			if cur == nil && voiced && s.current != nil {
				cur = s.current
				cur.mu.Lock()
				first = cur.samples - genDelta
				cur.mu.Unlock()
			}
			s.mu.Unlock()
			if cur != nil {
				pb = cur.playback
			}
		}
		m.addDelta(start, loud, hold, pb, first)
		// GPT-Live streams in real time, which the speaker keeps up with: let
		// the Output settle all but the last 200 ms it was given before the
		// next delta comes.
		if pb != nil {
			target := first + genDelta - 2*genDelta
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
				if settled, gone := pb.Settled(); settled >= target || gone {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("control: the Output did not settle the speech's samples through %d", target)
				}
			}
		}
		check()
	}
	if !closed {
		deadline := time.Now().Add(20 * time.Second)
		for {
			s.mu.Lock()
			pending := len(s.pendingDelivery)
			s.mu.Unlock()
			if pending == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%d fragments were never decided", pending)
			}
			time.Sleep(10 * time.Millisecond)
		}
		check()
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	events := log.wait(t, "the session's close", 5*time.Second, func(events []timedEvent) bool {
		return len(ofKind(events, voice.Closed)) != 0
	})
	decided := map[string]int{}
	delivered := ofKind(events, voice.Delivered)
	for i := range delivered {
		for _, key := range delivered[i].Fragments {
			decided[key]++
		}
	}
	counts := map[voice.Outcome]int{}
	s.mu.Lock()
	for _, st := range s.wordStates {
		counts[st.outcome]++
	}
	s.mu.Unlock()
	t.Logf("%d words: %d confirmed, %d held, %d unknown, %d undecided at close", len(m.words), counts[voice.OutcomeConfirmed], counts[voice.OutcomeHeld], counts[voice.OutcomeUnknown], counts[0])
	for _, f := range g.frags[:next] {
		if decided[f.key] != 1 {
			t.Errorf("fragment %s was decided %d times, want once", f.key, decided[f.key])
		}
	}
	if !control {
		return
	}
	s.mu.Lock()
	for i, st := range s.wordStates {
		if st.outcome != voice.OutcomeConfirmed {
			t.Errorf("control: word %d (%q) decided %d, want confirmed", i, s.words[i].Norm, st.outcome)
		}
	}
	s.mu.Unlock()
	var want, got strings.Builder
	for _, f := range g.frags {
		want.WriteString(f.text)
	}
	for _, turn := range s.Saved() {
		if turn.Role == "assistant" {
			got.WriteString(turn.Text)
		}
	}
	if got.String() != want.String() {
		t.Errorf("control: Saved holds %q, want %q", got.String(), want.String())
	}
}
