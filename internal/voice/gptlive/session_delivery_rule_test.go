package gptlive

import (
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// ruleRig drives a session's primary stream and transcript directly, 100 ms
// delta by delta, on an Output that settles faster than real time, and lets
// the Output settle each delta's audio before the next, as it keeps up with
// GPT-Live's real-time stream.
type ruleRig struct {
	t   *testing.T
	s   *session
	log *eventLog
}

func newRuleRig(t *testing.T) *ruleRig {
	t.Helper()
	s, _ := openLifecycleSession(t, fastOutput(t, &propertyStream{}), nil)
	return &ruleRig{t: t, s: s, log: logEvents(s)}
}

// ms is the stream's count now, in ms.
func (r *ruleRig) ms() int64 {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	return r.s.seg.n / perMS
}

// text sends a transcript fragment now.
func (r *ruleRig) text(text string, startMS, endMS int64, key string) {
	r.s.said(&serverEvent{Delta: text, StartMS: &startMS, EndMS: &endMS, EventID: key})
}

// audio sends ms of the stream, loud (a tone of 3000) from loudFrom to
// loudTo ms of the stream, in 100 ms deltas.
func (r *ruleRig) audio(ms int64, loudFrom, loudTo int64) {
	r.t.Helper()
	for range ms / 100 {
		r.s.mu.Lock()
		start := r.s.seg.n
		r.s.mu.Unlock()
		pcm := make([]int16, genDelta)
		for i := range pcm {
			if at := (start + int64(i)) / perMS; at >= loudFrom && at < loudTo {
				pcm[i] = 3000
			}
		}
		r.s.outputAudio(encodePCM(pcm))
		r.settle()
	}
}

// settle waits until the Output has settled all but the last 200 ms of the
// open speech's audio.
func (r *ruleRig) settle() { r.settleBack(2 * genDelta) }

// settleBack waits until the Output has settled all but the last back
// samples of the open speech's audio.
func (r *ruleRig) settleBack(back int64) {
	r.t.Helper()
	settleSpeech(r.t, r.s, back)
}

// settleSpeech waits until the Output has settled all but the last back
// samples of s's open speech's audio: the speaker keeps up with GPT-Live's
// real-time stream, so the session never runs further ahead of it than that.
func settleSpeech(t *testing.T, s *session, back int64) {
	t.Helper()
	s.mu.Lock()
	sp := s.current
	s.mu.Unlock()
	if sp == nil {
		return
	}
	sp.mu.Lock()
	target := sp.samples - back
	sp.mu.Unlock()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if settled, gone := sp.playback.Settled(); settled >= target || gone {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("control: the Output did not settle the speech through %d", target)
		}
	}
}

// outcome is the fragment's outcome, 0 while undecided.
func (r *ruleRig) outcome(key string) voice.Outcome {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	for _, f := range r.s.delivery {
		if f.key == key {
			return f.outcome
		}
	}
	r.t.Fatalf("no fragment %s", key)
	return 0
}

// TestNoWordIsDecidedBeforeItsAnswerGoesQuiet fails if a word is decided
// while its answer still plays, though its window ended long before: H2
// decides no word until the stream has had 2,000 ms with no loud frame and
// no lettered text. Control: once the answer goes quiet, the word confirms.
func TestNoWordIsDecidedBeforeItsAnswerGoesQuiet(t *testing.T) {
	runParallel(t)
	r := newRuleRig(t)
	r.audio(300, 0, 0)
	r.text(" one", 100, 340, "one")
	r.audio(500, 300, 680)
	// The answer goes on for 6 s: a word every 500 ms, each played at once.
	for i := range 12 {
		at := r.ms()
		r.text(" more", 600+int64(i)*500, 840+int64(i)*500, "more"+string(rune('a'+i)))
		r.audio(500, at, at+380)
		if r.outcome("one") != 0 {
			t.Fatalf("\"one\" was decided at %d ms, while its answer still played", r.ms())
		}
	}
	r.audio(2500, 0, 0)
	if got := r.outcome("one"); got != voice.OutcomeConfirmed {
		t.Fatalf("control: once its answer went quiet, \"one\" is %d, want confirmed", got)
	}
}

// TestAudioOutrunningItsTextMakesPendingWordsUnknown fails unless a loud
// frame ending more than 1,860 ms after the latest text (G-b) makes every
// undecided word unknown, and one ending 1,800 ms after it changes nothing.
func TestAudioOutrunningItsTextMakesPendingWordsUnknown(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		gapMS int64
		want  voice.Outcome
	}{{1900, voice.OutcomeUnknown}, {1800, voice.OutcomeConfirmed}} {
		t.Run(time.Duration(tc.gapMS*int64(time.Millisecond)).String(), func(t *testing.T) {
			r := newRuleRig(t)
			r.audio(300, 0, 0)
			r.text(" first", 100, 300, "first")
			r.audio(300, 400, 600)
			r.text(" last", 400, 600, "last")
			at := r.ms()
			// Its audio, and then untranscribed audio, until gap after it.
			r.audio(2000, at+100, at+tc.gapMS)
			r.audio(3000, 0, 0)
			for _, key := range []string{"first", "last"} {
				if got := r.outcome(key); got != tc.want {
					t.Errorf("%s: %d, want %d", key, got, tc.want)
				}
			}
		})
	}
}

// TestAWordBetweenTwoSpeechesIsUnknown fails unless a word whose window holds
// loud frames of two speeches is unknown and names no speech. Its text comes
// late, in the 2.2 s pause that splits the answer, so its window reaches the
// next speech. Control: on time, its window lies in the first speech and it
// confirms under that speech.
func TestAWordBetweenTwoSpeechesIsUnknown(t *testing.T) {
	runParallel(t)
	for _, late := range []bool{true, false} {
		name := "on time"
		if late {
			name = "late"
		}
		t.Run(name, func(t *testing.T) {
			r := newRuleRig(t)
			r.audio(300, 0, 0)
			r.text(" first", 100, 400, "first")
			if late {
				r.audio(1600, 300, 900)
				r.text(" bridge", 500, 700, "bridge")
			} else {
				r.audio(300, 300, 900)
				r.text(" bridge", 500, 700, "bridge")
				r.audio(1300, 300, 900)
			}
			r.audio(1000, 0, 0) // 2.2 s of quiet in all: D1 closes the first speech
			r.text(" second", 2700, 2900, "second")
			r.audio(500, 3100, 3500)
			r.audio(4000, 0, 0)
			want := voice.OutcomeConfirmed
			if late {
				want = voice.OutcomeUnknown
			}
			if got := r.outcome("bridge"); got != want {
				t.Fatalf("bridge: %d, want %d", got, want)
			}
			for _, e := range ofKind(r.log.all(), voice.Delivered) {
				if len(e.Fragments) == 1 && e.Fragments[0] == "bridge" && late != (e.Speech == 0) {
					t.Fatalf("bridge's delivery names speech %d", e.Speech)
				}
			}
			if got := r.outcome("second"); got != voice.OutcomeConfirmed {
				t.Fatalf("control: the second speech's word is %d, want confirmed", got)
			}
		})
	}
}

// TestARunLoudBeforeItsTextIsUnknown fails unless a run whose audio is loud
// in the 300 ms before its first text has no anchor, and its words are
// unknown. Control: the text 200 ms before the audio confirms.
func TestARunLoudBeforeItsTextIsUnknown(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		textMS int64
		want   voice.Outcome
	}{{1200, voice.OutcomeUnknown}, {800, voice.OutcomeConfirmed}} {
		t.Run(time.Duration(tc.textMS*int64(time.Millisecond)).String(), func(t *testing.T) {
			r := newRuleRig(t)
			r.audio(tc.textMS, 1000, 1600)
			r.text(" early", 100, 500, "early")
			r.audio(4500, 1000, 1600)
			if got := r.outcome("early"); got != tc.want {
				t.Fatalf("text at %d ms, audio from 1000 ms: %d, want %d", tc.textMS, got, tc.want)
			}
		})
	}
}

// TestARunWhoseAudioComesTooLateIsUnknown fails unless a run whose first loud
// frame starts more than 820 ms after its first text has no anchor, and its
// words are unknown. Control: 700 ms after it confirms.
func TestARunWhoseAudioComesTooLateIsUnknown(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		audioMS int64
		want    voice.Outcome
	}{{1900, voice.OutcomeUnknown}, {1700, voice.OutcomeConfirmed}} {
		t.Run(time.Duration(tc.audioMS*int64(time.Millisecond)).String(), func(t *testing.T) {
			r := newRuleRig(t)
			r.audio(1000, 0, 0)
			r.text(" late", 100, 500, "late")
			r.audio(5000, tc.audioMS, tc.audioMS+500)
			if got := r.outcome("late"); got != tc.want {
				t.Fatalf("text at 1000 ms, audio from %d ms: %d, want %d", tc.audioMS, got, tc.want)
			}
		})
	}
}

// TestAFragmentTakesTheWorstOfItsWords fails unless a fragment takes the
// worst outcome of the words whose text it holds (D19): a fragment of two
// words, confirmed and held, is held; both fragments of one unknown word are
// unknown; a fragment that holds no word takes the outcome of the word before
// it, once no later fragment can join it to a word, and is unknown with no
// word before it; and a fragment that came after its word was decided is
// unknown.
func TestAFragmentTakesTheWorstOfItsWords(t *testing.T) {
	runParallel(t)
	s, _ := openLifecycleSession(t, discardOutput(t), nil)
	s.mu.Lock()
	add := func(text string) *deliveryFragment {
		start, end := int64(100), int64(200)
		f := &deliveryFragment{key: text, text: text}
		s.addTranscriptLocked(Fragment{Text: text, StartMS: &start, EndMS: &end, EventID: text}, f)
		return f
	}
	lone := add(" ,")
	pair := add(" alpha beta")
	gam, ma := add(" gam"), add("ma,")
	dot := add(" .")
	if len(s.words) != 3 {
		s.mu.Unlock()
		t.Fatalf("control: %d words, want alpha, beta, gamma", len(s.words))
	}
	set := func(w int, outcome voice.Outcome) {
		s.wordStates[w] = wordState{outcome: outcome, frags: len(s.frags)}
	}
	set(0, voice.OutcomeConfirmed)
	set(1, voice.OutcomeHeld)
	set(2, voice.OutcomeHeld)
	for _, f := range []*deliveryFragment{lone, pair, gam, ma, dot} {
		s.decideFragmentWordsLocked(f)
	}
	if dot.outcome != 0 {
		s.mu.Unlock()
		t.Fatalf("\" .\" was decided %d before a later fragment ended its text", dot.outcome)
	}
	delta := add(" delta")
	s.decideFragmentWordsLocked(dot)
	set(3, voice.OutcomeConfirmed)
	late := add("s")
	s.decideFragmentWordsLocked(delta)
	s.decideFragmentWordsLocked(late)
	s.mu.Unlock()
	for _, tc := range []struct {
		f    *deliveryFragment
		want voice.Outcome
	}{
		{lone, voice.OutcomeUnknown}, // no word before it
		{pair, voice.OutcomeHeld},    // confirmed and held
		{gam, voice.OutcomeHeld},     // its word's
		{ma, voice.OutcomeHeld},      // its word's
		{dot, voice.OutcomeHeld},     // the word before it
		{delta, voice.OutcomeConfirmed},
		{late, voice.OutcomeUnknown}, // came after "delta" was decided
	} {
		if tc.f.outcome != tc.want {
			t.Errorf("%q: %d, want %d", tc.f.key, tc.f.outcome, tc.want)
		}
	}
	// Control on gamma: one unknown word makes both its fragments unknown.
	s2, _ := openLifecycleSession(t, discardOutput(t), nil)
	s2.mu.Lock()
	start, end := int64(100), int64(200)
	g1, g2 := &deliveryFragment{key: "g1"}, &deliveryFragment{key: "g2"}
	s2.addTranscriptLocked(Fragment{Text: " gam", StartMS: &start, EndMS: &end, EventID: "g1"}, g1)
	s2.addTranscriptLocked(Fragment{Text: "ma", StartMS: &start, EndMS: &end, EventID: "g2"}, g2)
	s2.wordStates[0] = wordState{outcome: voice.OutcomeUnknown, frags: len(s2.frags)}
	s2.decideFragmentWordsLocked(g1)
	s2.decideFragmentWordsLocked(g2)
	s2.mu.Unlock()
	if g1.outcome != voice.OutcomeUnknown || g2.outcome != voice.OutcomeUnknown {
		t.Errorf("an unknown word's fragments: %d, %d, want unknown", g1.outcome, g2.outcome)
	}
}

// TestAWordUndecidedTenMinutesIsUnknown fails unless a word still undecided
// 10 minutes of the primary stream after its window's start is unknown. A
// held answer's audio and text go on, never quiet, so H2 never decides it.
// Control: a second before, it is still undecided.
func TestAWordUndecidedTenMinutesIsUnknown(t *testing.T) {
	runParallel(t)
	r := newRuleRig(t)
	r.s.HoldAudio(true)
	r.audio(300, 0, 0)
	r.text(" w0", 100, 300, "w0")
	r.s.mu.Lock()
	n0 := r.s.seg.n
	r.s.mu.Unlock()
	// Text every 1.8 s keeps G-b from firing.
	var start int64
	for i := int64(1); ; i++ {
		r.s.mu.Lock()
		n := r.s.seg.n
		if anchor, ok := r.s.anchors[r.s.runs[0].First]; ok {
			window, _ := DeliveryRule.WordWindow(r.s.frags, r.s.words, 0, anchor.A)
			start = window.Start
		}
		decided := r.s.wordStates[0].outcome
		r.s.mu.Unlock()
		if decided != 0 {
			if decided != voice.OutcomeUnknown || start == 0 || n-start < deliveryLongest {
				t.Fatalf("w0 decided %d at %d ms, %d ms after its window's start", decided, n/perMS, (n-start)/perMS)
			}
			break
		}
		if n-n0 > deliveryLongest+30*SampleRate {
			t.Fatal("w0 still undecided past 10 minutes")
		}
		r.text(" w", 300+i*1800, 500+i*1800, "w"+time.Duration(i).String())
		pcm := make([]int16, 18*genDelta)
		for k := range pcm {
			pcm[k] = 3000
		}
		for k := 0; k < 18; k++ {
			r.s.outputAudio(encodePCM(pcm[k*genDelta : (k+1)*genDelta]))
		}
	}
	if got := r.outcome("w0"); got != voice.OutcomeUnknown {
		t.Fatalf("w0's fragment: %d, want unknown", got)
	}
}

// TestAReleaseMidAnswerHoldsOnlyTheStraddlingFragments plays an answer, holds
// its audio plainly from the middle of a word, and releases it before the
// answer's last words, after a pause: each word whose window lies before the
// hold confirms, each whose window meets the held audio of the first speech
// is held, and each whose window lies in the speech the release opens
// confirms. Control: at least one of each.
func TestAReleaseMidAnswerHoldsOnlyTheStraddlingFragments(t *testing.T) {
	runParallel(t)
	r := newRuleRig(t)
	r.audio(300, 0, 0)
	// Words 1.8 s apart, so a window before the hold ends before it.
	var keys []string
	at := int64(300)
	for i, w := range []string{" one", " two", " three"} {
		key := w[1:]
		keys = append(keys, key)
		r.text(w, 100+int64(i)*1800, 400+int64(i)*1800, key)
		r.audio(1800, at, at+300)
		at += 1800
	}
	// "four" plays 100 ms, then the hold; "five" plays held.
	r.text(" four", 100+3*1800, 400+3*1800, "four")
	r.audio(100, at, at+300)
	holdAt := r.ms()
	// The room heard all it got before the hold, which cuts what plays.
	r.settleBack(0)
	r.s.HoldAudio(true)
	r.audio(1700, at, at+300)
	at += 1800
	r.text(" five", 100+4*1800, 400+4*1800, "five")
	r.audio(500, at, at+300)
	r.s.HoldAudio(false)
	releaseAt := r.ms()
	// A pause, then the released speech's words.
	r.audio(3000, 0, 0)
	at = r.ms()
	r.text(" six", 100+7*1800, 400+7*1800, "six")
	r.audio(1800, at, at+300)
	r.text(" seven", 100+8*1800, 400+8*1800, "seven")
	r.audio(500, at+1800, at+2100)
	r.audio(4500, 0, 0)
	keys = append(keys, "four", "five", "six", "seven")
	_, windows := sentenceWindows(t, r.s)
	counts := map[voice.Outcome]int{}
	for i, key := range keys {
		w := windows[i]
		want := voice.OutcomeHeld
		switch {
		case w.End <= holdAt*perMS:
			want = voice.OutcomeConfirmed
		case w.Start >= releaseAt*perMS:
			want = voice.OutcomeConfirmed
		}
		got := r.outcome(key)
		if got != want {
			t.Errorf("%s, window %d-%d ms, hold %d-%d ms: %d, want %d", key, w.Start/perMS, w.End/perMS, holdAt, releaseAt, got, want)
		}
		counts[got]++
	}
	if counts[voice.OutcomeConfirmed] < 2 || counts[voice.OutcomeHeld] < 1 {
		t.Fatalf("control: outcomes %v, want words confirmed before and after and held across the hold", counts)
	}
}
