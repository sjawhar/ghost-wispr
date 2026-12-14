package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
)

// int64Ptr is v's address: the module's go 1.25 has no new(expr).
func int64Ptr(v int64) *int64 { return &v }

// synthDelta is one delta of the synthetic primary stream: 100 ms, as
// GPT-Live's primary connection sends.
const synthDelta = 2400

// synthStep is one thing the synthetic run gives the recorder, in order: a
// Trace event, a question's start, or a SpeechEnded.
type synthStep struct {
	trace     *gptlive.TraceEvent
	question  string
	speechEnd bool
}

// synthWord is one placed word: where its audio lies on the primary stream,
// the offsets its fragment was given, and whether it is the first word of
// its region (a D1 speech), which the measurement skips.
type synthWord struct {
	audioStart, audioEnd int64 // samples
	startOff, endOff     int64 // ms
	first                bool
}

// synthRun builds a primary stream of GPT-Live answers whose words lie at
// known offsets from their fragments. Each word is 200 ms of a square wave
// whose amplitude names it (3000 + 10*id; fakeWhisper reads it back), with
// its own fragment " w<id>". It is frame aligned: every length is a whole
// number of 20 ms frames.
type synthRun struct {
	steps    []synthStep
	pending  []int16
	sent     int64
	nextID   int
	lastLoud int64 // the end of the last word's audio; -1 before any
	endAt    int64 // where D1 closes the open speech; -1 when none is open
	words    []synthWord
}

func newSynthRun() *synthRun { return &synthRun{lastLoud: -1, endAt: -1} }

func (b *synthRun) total() int64 { return b.sent + int64(len(b.pending)) }

func (b *synthRun) flush() {
	for len(b.pending) >= synthDelta {
		d := b.pending[:synthDelta]
		b.steps = append(b.steps, synthStep{trace: &gptlive.TraceEvent{Kind: gptlive.TraceAudio, N: b.sent, Audio: int16Bytes(d)}})
		b.sent += synthDelta
		b.pending = b.pending[synthDelta:]
		// D1 closes a speech at the end of the delta in which Z (2 s) with
		// no loud frame completes; its SpeechEnded comes then.
		if b.endAt >= 0 && b.sent >= b.endAt {
			b.steps = append(b.steps, synthStep{speechEnd: true})
			b.endAt = -1
		}
	}
}

func (b *synthRun) quiet(ms int) {
	b.pending = append(b.pending, make([]int16, ms*24)...)
	b.flush()
}

func (b *synthRun) question(name string) {
	b.flush()
	b.steps = append(b.steps, synthStep{question: name})
}

func (b *synthRun) word(startOff, endOff int64, pauseAfterMS int) {
	id := b.nextID
	b.nextID++
	s := b.total()
	e := s + 4800
	b.steps = append(b.steps, synthStep{trace: &gptlive.TraceEvent{
		Kind: gptlive.TraceTranscript, N: b.sent, Text: fmt.Sprintf(" w%d", id),
		StartMS: int64Ptr(s/24 - startOff), EndMS: int64Ptr(e/24 - endOff), EventID: fmt.Sprintf("event_%d", id),
	}})
	amp := int16(3000 + 10*id)
	for i := range 4800 {
		b.pending = append(b.pending, amp*int16(1-2*(i%2)))
	}
	b.words = append(b.words, synthWord{audioStart: s, audioEnd: e, startOff: startOff, endOff: endOff, first: b.lastLoud < 0 || s-b.lastLoud >= 2*gptlive.SampleRate})
	b.lastLoud, b.endAt = e, e+2*gptlive.SampleRate
	b.pending = append(b.pending, make([]int16, pauseAfterMS*24)...)
	b.flush()
}

func (b *synthRun) feed(r *timelineRecorder) {
	for _, s := range b.steps {
		switch {
		case s.trace != nil:
			r.trace(*s.trace)
		case s.question != "":
			r.questionStarted(s.question)
		case s.speechEnd:
			r.speechEnded()
		}
	}
}

// matched is the words the measurement can match: all but the first of each
// region.
func (b *synthRun) matched() []synthWord {
	var out []synthWord
	for _, w := range b.words {
		if !w.first {
			out = append(out, w)
		}
	}
	return out
}

// synthAnswers is eight answers of 30 words, 240 words in nine regions: the
// fifth answer pauses 2.4 s after its sixteenth word, which splits it (D1),
// and the third 1.5 s after its eleventh, which does not. Word 57's fragment
// ends 1,600 ms before its audio and word 133's starts 680 ms before: the
// largest end offset and the smallest start offset.
func synthAnswers() *synthRun {
	b := newSynthRun()
	b.quiet(1000)
	for a := range 8 {
		b.question(fmt.Sprintf("q%d.wav", a+1))
		b.quiet(500)
		for w := range 30 {
			id := b.nextID
			startOff, endOff := int64(700+(id*53)%400), int64(700+(id*37)%800)
			switch id {
			case 57:
				endOff = 1600
			case 133:
				startOff = 680
			}
			pause := 100
			switch {
			case a == 2 && w == 10:
				pause = 1500
			case a == 4 && w == 15:
				pause = 2400
			case w == 29:
				pause = 0
			}
			b.word(startOff, endOff, pause)
		}
		b.quiet(5000)
	}
	return b
}

// fakeWhisper is OpenAI's transcription endpoint for whisper-1 with word
// timestamps, over the synthetic stream: each run of loud 20 ms frames in the
// WAV is a word, named by its amplitude, from its first loud sample to its
// last; the first word starts at 0, since whisper-1 puts a region's leading
// silence into its first word. ignoreInsert makes it answer a WAV that holds
// the same words as one it answered before with the times it gave then, as a
// transcriber whose times do not follow the audio.
type fakeWhisper struct {
	t            *testing.T
	server       *httptest.Server
	ignoreInsert bool
	noWords      bool
	// edit, when set, renames each word it is given, or drops it (keep false),
	// in every answer, the insert control's included.
	edit     func(name string) (renamed string, keep bool)
	mu       sync.Mutex
	asked    int
	answered map[string]json.RawMessage
}

func newFakeWhisper(t *testing.T) *fakeWhisper {
	f := &fakeWhisper{t: t, answered: map[string]json.RawMessage{}}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeWhisper) client() *whisperClient {
	return &whisperClient{url: f.server.URL + "/v1/audio/transcriptions", client: f.server.Client()}
}

func (f *fakeWhisper) requests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.asked
}

func (f *fakeWhisper) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.asked++
	f.mu.Unlock()
	if r.Method != http.MethodPost || r.URL.Path != "/v1/audio/transcriptions" {
		http.Error(w, "no such route", http.StatusNotFound)
		return
	}
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	for field, want := range map[string]string{"model": "whisper-1", "response_format": "verbose_json", "timestamp_granularities[]": "word"} {
		if got := r.FormValue(field); got != want {
			http.Error(w, fmt.Sprintf("%s = %q, want %q", field, got, want), http.StatusBadRequest)
			return
		}
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	data, _ := io.ReadAll(file)
	pcm, err := decode24kWAV(data)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var words []map[string]any
	var names []string
	for k, burst := range loudBursts(pcm) {
		start := float64(burst.first) / gptlive.SampleRate
		if k == 0 {
			start = 0
		}
		name := fmt.Sprintf("w%d", (burst.peak-3000)/10)
		if f.edit != nil {
			renamed, keep := f.edit(name)
			if !keep {
				continue
			}
			name = renamed
		}
		names = append(names, name)
		words = append(words, map[string]any{"word": name, "start": start, "end": float64(burst.last+1) / gptlive.SampleRate})
	}
	if f.noWords {
		words = []map[string]any{}
	}
	answer, _ := json.Marshal(words)
	key := strings.Join(names, " ")
	f.mu.Lock()
	if before, ok := f.answered[key]; ok && f.ignoreInsert {
		answer = before
	} else {
		f.answered[key] = answer
	}
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"task":"transcribe","language":"english","text":%q,"words":%s}`, key, answer)
}

// decode24kWAV reads the canonical 44-byte header of a 24 kHz mono 16-bit
// WAV and its samples.
func decode24kWAV(data []byte) ([]int16, error) {
	le := binary.LittleEndian
	if len(data) < 44 || string(data[:4]) != "RIFF" || string(data[8:16]) != "WAVEfmt " || string(data[36:40]) != "data" {
		return nil, fmt.Errorf("not a canonical WAV")
	}
	if le.Uint16(data[20:]) != 1 || le.Uint16(data[22:]) != 1 || le.Uint32(data[24:]) != gptlive.SampleRate || le.Uint16(data[34:]) != 16 {
		return nil, fmt.Errorf("want PCM, 1 channel, 24000 Hz, 16 bits")
	}
	if int(le.Uint32(data[40:])) != len(data)-44 {
		return nil, fmt.Errorf("data chunk size %d, file holds %d", le.Uint32(data[40:]), len(data)-44)
	}
	pcm := make([]int16, (len(data)-44)/2)
	for i := range pcm {
		pcm[i] = int16(le.Uint16(data[44+2*i:]))
	}
	return pcm, nil
}

type loudBurst struct {
	first, last int
	peak        int
}

// loudBursts is the runs of loud 20 ms frames in pcm: each with its first and
// last loud sample and its peak.
func loudBursts(pcm []int16) []loudBurst {
	var out []loudBurst
	open := false
	for f := 0; f*480 < len(pcm); f++ {
		loud := false
		for i := f * 480; i < min((f+1)*480, len(pcm)); i++ {
			v := int(pcm[i])
			if v >= 1000 || v <= -1000 {
				if !open {
					out = append(out, loudBurst{first: i})
					open = true
				}
				b := &out[len(out)-1]
				b.last, b.peak, loud = i, max(b.peak, abs(v)), true
			}
		}
		if !loud {
			open = false
		}
	}
	return out
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func recordSynth(t *testing.T, b *synthRun) *timelineRecorder {
	t.Helper()
	r, err := newTimelineRecorder(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b.feed(r)
	if err := r.close(); err != nil {
		t.Fatal(err)
	}
	return r
}

func defaultTimelineOptions() *timelineOptions {
	return &timelineOptions{windowEndMS: 2000, windowStartMS: 600}
}

func linesHold(t *testing.T, report *timelineReport, want ...string) {
	t.Helper()
	all := strings.Join(report.lines, "\n")
	for _, w := range want {
		if !strings.Contains(all, w) {
			t.Errorf("the report lacks %q:\n%s", w, all)
		}
	}
}

// TestTheTimelineFindsTheKnownOffsets fails if words whose audio lies at
// known offsets from their fragments do not give the largest end offset
// (1,600 ms) and the smallest start offset (680 ms) on the primary clock, the
// matched words and regions (each region's first word skipped), each half's
// extremes, the longest quiet run inside one answer and the split it made,
// and PASS with both shifted controls FAILing and the insert control
// following the audio.
func TestTheTimelineFindsTheKnownOffsets(t *testing.T) {
	b := synthAnswers()
	report := analyseTimeline(t.Context(), recordSynth(t, b), newFakeWhisper(t).client(), defaultTimelineOptions())
	matched := b.matched()
	if report.words != len(matched) || report.regions != 9 {
		t.Fatalf("matched %d words in %d regions, want %d in 9", report.words, report.regions, len(matched))
	}
	if report.maxEndMS != 1600 || report.minStartMS != 680 {
		t.Fatalf("largest end offset %d ms, smallest start offset %d ms; want 1600 and 680", report.maxEndMS, report.minStartMS)
	}
	if report.longestPauseMS != 2400 || len(report.splits) != 1 || report.splits[0] != 2400 {
		t.Fatalf("longest quiet run %d ms, splits %v; want 2400 and one split of 2400", report.longestPauseMS, report.splits)
	}
	mid := b.sent / 2
	var firstHalf, secondHalf int
	firstMax, secondMin := int64(0), int64(1<<62)
	for _, w := range matched {
		if w.audioEnd < mid {
			firstHalf++
			firstMax = max(firstMax, w.endOff)
		} else {
			secondHalf++
			secondMin = min(secondMin, w.startOff)
		}
	}
	linesHold(t, report,
		fmt.Sprintf("%d words measured in 9 regions", len(matched)),
		"matching: 240 transcript words and 240 whisper-1 words; 240 occur once in each, 0 of them dropped as out of order",
		"end offset (word audio end - fragment end_ms): max 1600 ms",
		"start offset (word audio start - fragment start_ms): min 680 ms",
		fmt.Sprintf("first half: %d words; end max %d ms", firstHalf, firstMax),
		fmt.Sprintf("second half: %d words;", secondHalf), fmt.Sprintf("start min %d ms", secondMin),
		"longest run with no loud frame inside one answer: 2400 ms (q5.wav", "Z is 2000 ms",
		"split: q5.wav", "quiet run 2400 ms",
		"control (a): ends moved 500 ms later: FAIL: the largest end offset is 2100 ms, past 1700 ms",
		"control (a): starts moved 180 ms earlier: FAIL: the smallest start offset is 500 ms, under 650 ms",
		"control (b): 1000 ms of zeros after word 3",
		"NOTE: on the Output's clock",
	)
	if !strings.HasPrefix(report.verdict, "PASS") {
		t.Fatalf("verdict %q, want PASS", report.verdict)
	}
}

// transcriptStep is the index in b.steps of word id's transcript delta.
func (b *synthRun) transcriptStep(t *testing.T, id int) int {
	t.Helper()
	for i, s := range b.steps {
		if s.trace != nil && s.trace.Kind == gptlive.TraceTranscript && s.trace.Text == fmt.Sprintf(" w%d", id) {
			return i
		}
	}
	t.Fatalf("no transcript delta for w%d", id)
	return -1
}

// TestAWordSplitAcrossDeltasIsMeasuredWhole fails if a word whose transcript
// comes in two deltas, as GPT-Live sends " raind" then "rops," (wire-run2
// lines 37 and 40), is not matched as one word from its first delta's
// start_ms to its last delta's end_ms. Sol's reproduction on PR #272: w57,
// its audio ending 2,000 ms after its transcript, split into " w" and "57",
// was dropped, and the run passed.
func TestAWordSplitAcrossDeltasIsMeasuredWhole(t *testing.T) {
	b := synthAnswers()
	i := b.transcriptStep(t, 57)
	n := b.steps[i].trace.N
	e := b.words[57].audioEnd/24 - 2000
	b.steps = slices.Insert(slices.Delete(b.steps, i, i+1), i,
		synthStep{trace: &gptlive.TraceEvent{Kind: gptlive.TraceTranscript, N: n, Text: " w", StartMS: int64Ptr(e - 400), EndMS: int64Ptr(e - 200), EventID: "event_57a"}},
		synthStep{trace: &gptlive.TraceEvent{Kind: gptlive.TraceTranscript, N: n, Text: "57", StartMS: int64Ptr(e - 200), EndMS: int64Ptr(e), EventID: "event_57b"}},
	)
	report := analyseTimeline(t.Context(), recordSynth(t, b), newFakeWhisper(t).client(), defaultTimelineOptions())
	if report.words != len(b.matched()) || report.maxEndMS != 2000 {
		t.Fatalf("matched %d words, largest end offset %d ms; want %d and 2000: the split word is one word", report.words, report.maxEndMS, len(b.matched()))
	}
	if report.verdict != "FAIL: the largest end offset is 2000 ms, past 1700 ms" {
		t.Fatalf("verdict %q, want FAIL for the split word's end", report.verdict)
	}
}

// TestALateWordIsMatchedByItsTextNotItsTime fails if a word whose audio lies
// far after its transcript times is left out of the measurement: the
// instrument exists to find such words. Sol's reproduction on PR #272, round
// 1: w30 and w31, the first two words of the second answer, given transcript
// times 3,100 ms before their audio, were not matched, and the run passed.
func TestALateWordIsMatchedByItsTextNotItsTime(t *testing.T) {
	b := synthAnswers()
	for _, id := range []int{30, 31} {
		e := b.steps[b.transcriptStep(t, id)].trace
		e.StartMS, e.EndMS = int64Ptr(b.words[id].audioStart/24-3100), int64Ptr(b.words[id].audioEnd/24-3100)
	}
	report := analyseTimeline(t.Context(), recordSynth(t, b), newFakeWhisper(t).client(), defaultTimelineOptions())
	if report.words != len(b.matched()) || report.maxEndMS != 3100 {
		t.Fatalf("matched %d words, largest end offset %d ms; want %d and 3100: w31 is measured", report.words, report.maxEndMS, len(b.matched()))
	}
	if report.verdict != "FAIL: the largest end offset is 3100 ms, past 1700 ms" {
		t.Fatalf("verdict %q, want FAIL for the late word", report.verdict)
	}
}

// TestAQuestionPlayedTwiceIsNamed fails if the report does not name a
// question that played more than once: its answer's words repeat, and none of
// them is measured.
func TestAQuestionPlayedTwiceIsNamed(t *testing.T) {
	b := synthAnswers()
	for i := range b.steps {
		if b.steps[i].question == "q8.wav" {
			b.steps[i].question = "q1.wav"
		}
	}
	report := analyseTimeline(t.Context(), recordSynth(t, b), newFakeWhisper(t).client(), defaultTimelineOptions())
	linesHold(t, report, "NOTE: q1.wav played 2 times: words its answers repeat occur more than once and are not measured; give more questions")
}

// TestARepeatedWordIsNotMeasured fails if a word whose text occurs more than
// once in the transcript or in whisper-1's words is measured, or if a word
// that occurs once in each is not. Sol's reproductions on PR #272, rounds 2
// and 3 (TestR2RepeatedWordOutlier, TestR3RepeatedWordOutlier,
// TestR3UncertainUntimed): words 54 to 57 have their audio late after their
// times, word 54 is "the", and in the repeat cases word 57 is "the" too;
// whisper-1 drops 55 to 57 in the drop cases. Matched by place, the kept
// "the" could be either transcript "the", and as the later one its real
// 2,300 ms end offset read 1,400 ms. By identity it is no word's match: it is
// not measured, so it decides nothing, and the verdict rests on the words that
// occur once in each.
func TestARepeatedWordIsNotMeasured(t *testing.T) {
	for _, tc := range []struct {
		name         string
		repeat, drop bool
		late         int64
		untimed      bool
		words        int
		verdict      string
	}{
		{"the repeat, nothing dropped: 55 and 56 measured", true, false, 2300, false, 229, "FAIL: the largest end offset is 2300 ms, past 1700 ms"},
		{"the drops, no repeat: the one the measured", false, true, 2300, false, 228, "FAIL: the largest end offset is 2300 ms, past 1700 ms"},
		{"the repeat, the words between dropped", true, true, 2300, false, 227, "PASS"},
		{"the repeat, the words between dropped, 3300 ms late", true, true, 3300, false, 227, "PASS"},
		{"the repeat, the words between dropped, the later the with no end_ms", true, true, 3300, true, 227, "PASS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := synthAnswers()
			for _, id := range []int{54, 55, 56, 57} {
				e := b.steps[b.transcriptStep(t, id)].trace
				e.StartMS, e.EndMS = int64Ptr(b.words[id].audioStart/24-tc.late-200), int64Ptr(b.words[id].audioEnd/24-tc.late)
			}
			the54, the57 := b.steps[b.transcriptStep(t, 54)].trace, b.steps[b.transcriptStep(t, 57)].trace
			the54.Text = " the"
			if tc.repeat {
				the57.Text = " the"
			}
			if tc.untimed {
				the57.EndMS = nil
			}
			whisper := newFakeWhisper(t)
			whisper.edit = func(name string) (string, bool) {
				switch {
				case tc.drop && (name == "w55" || name == "w56" || name == "w57"):
					return "", false
				case name == "w54" || tc.repeat && name == "w57":
					return "the", true
				}
				return name, true
			}
			report := analyseTimeline(t.Context(), recordSynth(t, b), whisper.client(), defaultTimelineOptions())
			if report.words != tc.words || !strings.HasPrefix(report.verdict, tc.verdict) {
				t.Fatalf("measured %d words, verdict %q; want %d and %s", report.words, report.verdict, tc.words, tc.verdict)
			}
		})
	}
}

// TestOnlyWordsOnceInEachMeetTheMinimum fails if a word that occurs once in
// the transcript and twice in whisper-1's words counts toward the 200 words
// the verdict needs. Sol's reproduction on PR #272, round 3
// (TestR3OptionalSingletonThreshold): with 31 words' transcript text removed,
// 200 words are measurable; naming whisper-1's words 54 and 55 "the" with one
// transcript "the" passed at 200 words though at most one "the" can be its
// match.
func TestOnlyWordsOnceInEachMeetTheMinimum(t *testing.T) {
	for _, tc := range []struct{ mode, verdict string }{
		{"control: 54 and 55 named apart", "PASS (sample; uncovered answers: 7"},
		{"control: 55 gone from both", "UNKNOWN: measured 199 words"},
		{"one transcript the, two heard", "UNKNOWN: measured 198 words"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			b := synthAnswers()
			for id := 181; id <= 212; id++ {
				if id != 210 {
					b.steps[b.transcriptStep(t, id)].trace.Text = " "
				}
			}
			e := b.steps[b.transcriptStep(t, 54)].trace
			e.Text, e.StartMS, e.EndMS = " the", int64Ptr(b.words[54].audioStart/24-800), int64Ptr(b.words[54].audioEnd/24-1000)
			w55 := b.steps[b.transcriptStep(t, 55)].trace
			w55.Text = " "
			apart := strings.HasPrefix(tc.mode, "control: 54 and 55")
			if apart {
				w55.Text = " other"
			}
			whisper := newFakeWhisper(t)
			whisper.edit = func(name string) (string, bool) {
				switch {
				case name == "w54":
					return "the", true
				case name == "w55" && apart:
					return "other", true
				case name == "w55" && strings.HasPrefix(tc.mode, "control: 55 gone"):
					return "", false
				case name == "w55":
					return "the", true
				}
				return name, true
			}
			report := analyseTimeline(t.Context(), recordSynth(t, b), whisper.client(), defaultTimelineOptions())
			if !strings.HasPrefix(report.verdict, tc.verdict) || apart && report.words != 200 {
				t.Fatalf("verdict %q, measured %d; want %s (and 200 for the control)", report.verdict, report.words, tc.verdict)
			}
		})
	}
}

// TestTheInsertControlComparesOnlyWordsOnceInEach fails if control (b)
// compares a word that occurs twice in its second transcription. Sol's
// reproduction on PR #272, round 3 (TestR3InsertionComparesOnlyCertainWords):
// an extra "the" 500 ms after the real one made the control fail though every
// word it can match moved as the audio did.
func TestTheInsertControlComparesOnlyWordsOnceInEach(t *testing.T) {
	for _, extra := range []bool{false, true} {
		t.Run(fmt.Sprintf("extra the: %v", extra), func(t *testing.T) {
			names := []string{"a", "b", "c", "the", "d", "e"}
			before := make([]whisperWord, len(names))
			var after []whisperWord
			for i, name := range names {
				before[i] = whisperWord{Word: name, Start: float64(i), End: float64(i) + 0.2}
				w := before[i]
				if i >= 3 {
					w.Start++
					w.End++
				}
				after = append(after, w)
				if extra && i == 3 {
					w.Start += 0.5
					w.End += 0.5
					after = append(after, w)
				}
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"words": after})
			}))
			t.Cleanup(srv.Close)
			line, ok := insertControl(t.Context(), &whisperClient{url: srv.URL, client: srv.Client()}, make([]byte, 12*timelineRate), before)
			if !ok {
				t.Fatalf("control (b) = %q, false; want true: every word once in each moved as the audio did", line)
			}
		})
	}
}

// TestWordsAreMatchedOnlyByIdentity fails if a pair is made of a word that
// occurs more than once on either side, if a pair whose order crosses another
// pair's is kept, or if the crossing pairs are not counted.
func TestWordsAreMatchedOnlyByIdentity(t *testing.T) {
	for _, tc := range []struct {
		said, heard string
		want        []timelinePair
		crossed     int
	}{
		{"the", "the the", nil, 0},
		{"the the", "the", nil, 0},
		{"a b", "b a", nil, 2},
		{"a b c d", "a c b d", []timelinePair{{0, 0}, {3, 3}}, 2},
		{"the cat the", "the cat", []timelinePair{{1, 1}}, 0},
		{"a b c", "a x b y c", []timelinePair{{0, 0}, {1, 2}, {2, 4}}, 0},
	} {
		got, crossed := timelineUniquePairs(strings.Fields(tc.said), strings.Fields(tc.heard))
		if !slices.Equal(got, tc.want) || crossed != tc.crossed {
			t.Errorf("%q against %q: pairs %v, %d crossed; want %v, %d", tc.heard, tc.said, got, crossed, tc.want, tc.crossed)
		}
	}
	if got, _ := timelineUniquePairs([]string{"", "a"}, []string{"", "a"}); !slices.Equal(got, []timelinePair{{1, 1}}) {
		t.Errorf("empty words: %v, want an empty word to match nothing", got)
	}
}

// TestTheWireRunsWordsAreRebuiltAcrossDeltas fails if the transcript words
// rebuilt from the probe's recorded wire (internal/voice/gptlive/testdata) do
// not join " raind" and "rops," into "raindrops" over both deltas' times, keep
// a "." delta from moving " Paris"'s end, or start a new word at "10" after a
// delta that is a space alone.
func TestTheWireRunsWordsAreRebuiltAcrossDeltas(t *testing.T) {
	rebuilt := map[string][]timelineTranscriptWord{}
	for _, run := range []string{"wire-run1.jsonl", "wire-run2.jsonl"} {
		f, err := os.Open(filepath.Join("..", "..", "internal", "voice", "gptlive", "testdata", run))
		if err != nil {
			t.Fatal(err)
		}
		var fragments []timelineFragment
		for scan := bufio.NewScanner(f); scan.Scan(); {
			var e struct {
				Kind    string `json:"kind"`
				Text    string `json:"text"`
				StartMS *int64 `json:"start_ms"`
				EndMS   *int64 `json:"end_ms"`
			}
			if err := json.Unmarshal(scan.Bytes(), &e); err != nil {
				t.Fatalf("%s: %v", run, err)
			}
			if e.Kind == "text" {
				fragments = append(fragments, timelineFragment{Text: e.Text, StartMS: e.StartMS, EndMS: e.EndMS})
			}
		}
		_ = f.Close()
		rebuilt[run] = timelineTranscriptWords(fragments)
	}
	for _, want := range []struct {
		run, norm  string
		start, end int64
	}{
		{"wire-run2.jsonl", "raindrops", 2400, 2800},
		{"wire-run2.jsonl", "raindrops", 15600, 16000},
		{"wire-run1.jsonl", "paris", 200, 400},
		{"wire-run1.jsonl", "or", 54600, 54800},
		{"wire-run1.jsonl", "ten", 55000, 55200},
	} {
		if !slices.Contains(rebuilt[want.run], timelineTranscriptWord{norm: want.norm, startMS: want.start, endMS: want.end, timed: true}) {
			t.Errorf("%s: no word %q over [%d, %d] ms in %v", want.run, want.norm, want.start, want.end, rebuilt[want.run])
		}
	}
	for run, words := range rebuilt {
		for _, w := range words {
			if w.norm == "raind" || w.norm == "rops" || w.norm == "orten" {
				t.Errorf("%s: a word %q rebuilt from parts of others", run, w.norm)
			}
		}
	}
}

// TestTheTimelineFailsAWordPastTheWindow fails if an end offset past
// -window-end-ms - 300, or a start offset before -window-start-ms + 50,
// does not FAIL the run.
func TestTheTimelineFailsAWordPastTheWindow(t *testing.T) {
	r := recordSynth(t, synthAnswers())
	whisper := newFakeWhisper(t).client()
	for _, tc := range []struct {
		name string
		o    timelineOptions
	}{
		{"an end offset past B - 300 ms (B 1,800 ms: 1,500 ms)", timelineOptions{windowEndMS: 1800, windowStartMS: 600}},
		{"a start offset under the start + 50 ms (start 640 ms: 690 ms)", timelineOptions{windowEndMS: 2000, windowStartMS: 640}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := analyseTimeline(t.Context(), r, whisper, &tc.o)
			if !strings.HasPrefix(report.verdict, "FAIL") {
				t.Fatalf("verdict %q, want FAIL", report.verdict)
			}
		})
	}
}

// TestTheTimelineWithNoMatchedWordIsUnknown fails if a run in which no word
// matched reads anything but UNKNOWN.
func TestTheTimelineWithNoMatchedWordIsUnknown(t *testing.T) {
	whisper := newFakeWhisper(t)
	whisper.noWords = true
	report := analyseTimeline(t.Context(), recordSynth(t, synthAnswers()), whisper.client(), defaultTimelineOptions())
	if report.verdict != "UNKNOWN: measured 0 words that occur once in the transcript and once in whisper-1's words; the verdict needs 200" {
		t.Fatalf("verdict %q, want UNKNOWN for no matched word", report.verdict)
	}
}

// TestATranscriberThatIgnoresTheInsertIsUnknown fails if word times that do
// not move with 1,000 ms of zeros inserted in the audio (control b) leave the
// run anything but UNKNOWN.
func TestATranscriberThatIgnoresTheInsertIsUnknown(t *testing.T) {
	whisper := newFakeWhisper(t)
	whisper.ignoreInsert = true
	report := analyseTimeline(t.Context(), recordSynth(t, synthAnswers()), whisper.client(), defaultTimelineOptions())
	if report.verdict != "UNKNOWN: whisper-1's word times do not follow the audio" {
		t.Fatalf("verdict %q, want UNKNOWN for word times that ignore the insert", report.verdict)
	}
}

// TestATraceThatSkipsUnsubmittedDeltasFails fails if a Trace whose n counts
// only the deltas the Output got (the deltas that hold sound) does not FAIL
// the run: the instrument counts every delta itself.
func TestATraceThatSkipsUnsubmittedDeltasFails(t *testing.T) {
	b := synthAnswers()
	var submitted int64
	for i := range b.steps {
		e := b.steps[i].trace
		if e == nil {
			continue
		}
		skipped := *e
		skipped.N = submitted
		b.steps[i].trace = &skipped
		if e.Kind == gptlive.TraceAudio && strings.Trim(string(e.Audio), "\x00") != "" {
			submitted += int64(len(e.Audio) / 2)
		}
	}
	report := analyseTimeline(t.Context(), recordSynth(t, b), newFakeWhisper(t).client(), defaultTimelineOptions())
	if !strings.HasPrefix(report.verdict, "FAIL: the adapter's clock is not the primary stream's") {
		t.Fatalf("verdict %q, want FAIL for the adapter's clock", report.verdict)
	}
}

// statusServer answers GET /api/status with the recorder idle and paused,
// or with a session active once active is set.
func statusServer(t *testing.T, active *atomic.Bool) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		id := ""
		if active.Load() {
			id = "2026-12-14-meeting"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"paused": id == "", "capturing": id != "", "active_session_id": id})
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/api/status"
}

// statusRig answers GET /api/status as statusServer does, counts the reads,
// and holds read number hold (from 1; 0 holds none) until release closes,
// closing held when it comes.
type statusRig struct {
	url      string
	active   atomic.Bool
	reads    atomic.Int64
	hold     int64
	held     chan struct{}
	release  chan struct{}
	released sync.Once
}

func newStatusRig(t *testing.T, hold int64) *statusRig {
	t.Helper()
	r := &statusRig{hold: hold, held: make(chan struct{}), release: make(chan struct{})}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if r.reads.Add(1) == r.hold {
			close(r.held)
			<-r.release
		}
		id := ""
		if r.active.Load() {
			id = "2026-12-14-meeting"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"paused": id == "", "capturing": id != "", "active_session_id": id})
	}))
	t.Cleanup(func() {
		r.released.Do(func() { close(r.release) })
		srv.Close()
	})
	r.url = srv.URL + "/api/status"
	return r
}

// meetingStarts makes the status read a session active, and answers a held
// read so.
func (r *statusRig) meetingStarts() {
	r.active.Store(true)
	r.released.Do(func() { close(r.release) })
}

// writeQuestions writes n questions, each 400 ms of a 16 kHz tone.
func writeQuestions(t *testing.T, n int) string {
	t.Helper()
	dir := t.TempDir()
	for i := range n {
		pcm := make([]int16, 6400)
		for j := range pcm {
			pcm[j] = int16(5000 * (1 - 2*((j/8)%2)))
		}
		if err := writeCorpusWAV(filepath.Join(dir, fmt.Sprintf("q%d.wav", i+1)), pcm); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// fakeLiveBackends is the instrument's GPT-Live on the test server, its
// Output on a speaker that plays nothing in real time, and whisper-1 on f.
func fakeLiveBackends(server *gptlivetest.Server, f *fakeWhisper) timelineBackends {
	return timelineBackends{
		voice: func(trace func(gptlive.TraceEvent)) (voice.Voice, error) {
			return gptlive.New(gptlive.Config{URL: server.URL(), Model: "gpt-live-1.1", BackendModel: "gpt-5.2",
				Token: func(context.Context) (string, error) { return "access-token", nil }, Trace: trace})
		},
		whisper: f.client(),
		output: func() *audio.Output {
			return audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
				return pacedSilence{rate: gptlive.SampleRate}, gptlive.SampleRate, nil
			}})
		},
	}
}

// answerQuestions plays GPT-Live on conn: it streams, and once a question's
// audio has come and stopped it answers with words words, each 200 ms of
// sound and 100 ms of quiet, each with its fragment at 0 ms (the words match
// their fragments by their text). It reports each question heard on heard,
// and closes closed when the client sends session.close.
func answerQuestions(conn *gptlivetest.Conn, words int, heard chan<- int, closed chan<- struct{}) {
	inQuestion, questions, sent := false, 0, 0
	for event := range conn.Events() {
		switch event.Type {
		case gptlivetest.SessionClose:
			conn.SessionClosed()
			close(closed)
			return
		case gptlivetest.SessionAudioAppend:
			raw, _ := base64.StdEncoding.DecodeString(event.Audio)
			sound := strings.Trim(string(raw), "\x00") != ""
			switch {
			case sound && !inQuestion:
				inQuestion = true
			case !sound && inQuestion:
				inQuestion = false
				questions++
				heard <- questions
				var pcm []int16
				for range words {
					conn.OutputTranscriptAt(fmt.Sprintf(" w%d", sent), 0, 0, fmt.Sprintf("event_%d", sent))
					amp := int16(3000 + 10*sent)
					for i := range 4800 {
						pcm = append(pcm, amp*int16(1-2*(i%2)))
					}
					pcm = append(pcm, make([]int16, 2400)...)
					sent++
				}
				conn.QueueAudio(pcm)
			}
		}
	}
}

// TestTheTimelinePlaysEachQuestionAndKeepsTheStream fails if the command,
// against GPT-Live's test server, does not unmute the session, play each
// question into its input in real time, the next once the answer has had
// quietAfter with no loud frame, stop once -minutes of answer audio were
// measured, close its session, and keep the primary stream and the
// transcript deltas under -out with -keep; or if a correct adapter's clock
// FAILs it. Its few words make it UNKNOWN. quietAfter is 2.1 s, past Z, so
// each answer is a speech of its own.
func TestTheTimelinePlaysEachQuestionAndKeepsTheStream(t *testing.T) {
	server, whisper := gptlivetest.NewServer(t), newFakeWhisper(t)
	out := filepath.Join(t.TempDir(), "run")
	o := &timelineOptions{
		questions: writeQuestions(t, 3), minutes: 3.6 / 60, out: out, keep: true,
		windowEndMS: 2000, windowStartMS: 600, statusURL: statusServer(t, new(atomic.Bool)),
		quietAfter: 2100 * time.Millisecond, answerTimeout: 5 * time.Second, statusEvery: 100 * time.Millisecond,
	}
	var stdout, stderr strings.Builder
	done := make(chan int, 1)
	go func() { done <- runTimeline(t.Context(), o, fakeLiveBackends(server, whisper), &stdout, &stderr) }()
	conn := server.Connection(t)
	conn.Start(t)
	// The unmute comes first: no question plays into a muted session.
	conn.Expect(t, gptlivetest.SessionUnmute)
	conn.Stream(t)
	heard, closed := make(chan int, 8), make(chan struct{})
	go answerQuestions(conn, 8, heard, closed)
	var code int
	select {
	case code = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the run did not end")
	}
	select {
	case <-closed:
	default:
		t.Fatal("the run ended without closing its session")
	}
	if n := len(heard); n != 2 {
		t.Fatalf("the server heard %d questions, want 2: two answers of 2.3 s hold the 3.6 s asked for", n)
	}
	report := stdout.String()
	for _, want := range []string{"2 questions, 4.6 s of answer audio", "14 words measured in 2 regions", "UNKNOWN: measured 14 words that occur once in the transcript and once in whisper-1's words; the verdict needs 200", "kept in " + out} {
		if !strings.Contains(report, want) {
			t.Errorf("the report lacks %q:\n%s%s", want, report, stderr.String())
		}
	}
	if code != 1 || strings.Contains(report, "FAIL") {
		t.Fatalf("exit %d with %q, want 1 and no FAIL", code, report)
	}
	info, err := os.Stat(out)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("-out %s: %v, mode %v; want a directory of mode 0700", out, err, info)
	}
	pcm, err := os.ReadFile(filepath.Join(out, "primary.pcm"))
	if err != nil || len(pcm) == 0 || len(pcm)%(2*synthDelta) != 0 {
		t.Fatalf("primary.pcm: %d bytes, %v; want the whole stream in 100 ms deltas", len(pcm), err)
	}
	f, err := os.Open(filepath.Join(out, "transcript.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var lines int
	for scan := bufio.NewScanner(f); scan.Scan(); lines++ {
		var fragment struct {
			Text    string `json:"text"`
			StartMS *int64 `json:"start_ms"`
			EndMS   *int64 `json:"end_ms"`
			EventID string `json:"event_id"`
			N       *int64 `json:"n"`
		}
		if err := json.Unmarshal(scan.Bytes(), &fragment); err != nil || fragment.Text != fmt.Sprintf(" w%d", lines) || fragment.StartMS == nil || fragment.EndMS == nil || fragment.EventID == "" || fragment.N == nil {
			t.Fatalf("transcript.jsonl line %d = %s (%v), want fragment w%d with its times, event_id and n", lines+1, scan.Text(), err, lines)
		}
	}
	if lines != 16 {
		t.Fatalf("transcript.jsonl holds %d fragments, want 16", lines)
	}
}

// TestTheTimelineStopsWhenTheUnitLeavesPause fails if the command, once GET
// /api/status reads a session active, does not close its session and stop
// UNKNOWN, deleting -out.
func TestTheTimelineStopsWhenTheUnitLeavesPause(t *testing.T) {
	server, whisper := gptlivetest.NewServer(t), newFakeWhisper(t)
	active := new(atomic.Bool)
	out := filepath.Join(t.TempDir(), "run")
	o := &timelineOptions{
		questions: writeQuestions(t, 3), minutes: 10, out: out,
		windowEndMS: 2000, windowStartMS: 600, statusURL: statusServer(t, active),
		quietAfter: 400 * time.Millisecond, answerTimeout: 5 * time.Second, statusEvery: 100 * time.Millisecond,
	}
	var stdout, stderr strings.Builder
	done := make(chan int, 1)
	go func() { done <- runTimeline(t.Context(), o, fakeLiveBackends(server, whisper), &stdout, &stderr) }()
	conn := server.Connection(t)
	conn.Start(t)
	conn.Stream(t)
	heard, closed := make(chan int, 8), make(chan struct{})
	go answerQuestions(conn, 8, heard, closed)
	<-heard
	active.Store(true)
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the session stayed open after the unit left pause")
	}
	var code int
	select {
	case code = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the run did not end")
	}
	if code != 1 || !strings.Contains(stdout.String(), "UNKNOWN: refusing to run while recording") {
		t.Fatalf("exit %d with %q, want 1 and UNKNOWN for the recorder", code, stdout.String())
	}
	if whisper.requests() != 0 {
		t.Errorf("whisper-1 was asked %d times after the unit left pause, want none", whisper.requests())
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("-out after the run: %v, want it deleted", err)
	}
}

// TestTheTimelineRefusesWhileASessionIsActive fails if the command, while GET
// /api/status reads a session active, opens GPT-Live, creates -out or
// exits other than 1 with UNKNOWN.
func TestTheTimelineRefusesWhileASessionIsActive(t *testing.T) {
	server, whisper := gptlivetest.NewServer(t), newFakeWhisper(t)
	active := new(atomic.Bool)
	active.Store(true)
	out := filepath.Join(t.TempDir(), "run")
	o := &timelineOptions{questions: writeQuestions(t, 1), minutes: 10, out: out, windowEndMS: 2000, windowStartMS: 600, statusURL: statusServer(t, active)}
	var stdout, stderr strings.Builder
	code := runTimeline(t.Context(), o, fakeLiveBackends(server, whisper), &stdout, &stderr)
	server.RequireNoConnection(t, 300*time.Millisecond)
	if code != 1 || !strings.HasPrefix(stdout.String(), "UNKNOWN: refusing to run while recording") {
		t.Fatalf("exit %d with %q, want 1 and UNKNOWN", code, stdout.String())
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("-out: %v, want it not created", err)
	}
}

// TestAMeetingFoundAsTheRunEndsStopsIt fails if a status read in flight when
// the session ends normally, which then reads a session active, does not stop
// the run UNKNOWN before whisper-1 is asked anything. Sol's reproduction on PR
// #272: the normal end took the stop first, the read's refusal was dropped,
// and the run uploaded a speech.
func TestAMeetingFoundAsTheRunEndsStopsIt(t *testing.T) {
	server, whisper := gptlivetest.NewServer(t), newFakeWhisper(t)
	status := newStatusRig(t, 2) // the first read after the start's
	o := &timelineOptions{
		questions: writeQuestions(t, 1), minutes: 0.3 / 60, windowEndMS: 2000, windowStartMS: 600, statusURL: status.url,
		quietAfter: 300 * time.Millisecond, answerTimeout: 5 * time.Second, statusEvery: 50 * time.Millisecond,
	}
	var stdout, stderr strings.Builder
	done := make(chan int, 1)
	go func() { done <- runTimeline(t.Context(), o, fakeLiveBackends(server, whisper), &stdout, &stderr) }()
	conn := server.Connection(t)
	conn.Start(t)
	conn.Stream(t)
	heard, closed := make(chan int, 8), make(chan struct{})
	go answerQuestions(conn, 2, heard, closed)
	select {
	case <-status.held:
	case <-time.After(3 * time.Second):
		t.Fatal("the run read the status no second time")
	}
	select {
	case <-closed:
	case <-time.After(4 * time.Second):
		t.Fatal("the run did not end its session")
	}
	// The read stays under way 1 s past the session's end: a run that does not wait for it
	// asks whisper-1 meanwhile.
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if n := whisper.requests(); n != 0 {
			t.Fatalf("whisper-1 was asked %d times while a status read was still under way", n)
		}
	}
	status.meetingStarts()
	var code int
	select {
	case code = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the run did not end")
	}
	if code != 1 || !strings.Contains(stdout.String(), "UNKNOWN: refusing to run while recording") {
		t.Fatalf("exit %d with %q, want 1 and UNKNOWN for the recorder", code, stdout.String())
	}
	if n := whisper.requests(); n != 0 {
		t.Fatalf("whisper-1 was asked %d times, want none: the status read found a meeting before the analysis", n)
	}
}

// TestTheStatusIsReadWhileGPTLiveOpens fails if the run does not read the
// status every statusEvery while GPT-Live has not yet started the session,
// or if a meeting found then does not stop the open UNKNOWN, with no unmute
// and no question sent. Sol's reproduction on PR #272: no read in five
// intervals of a held start.
func TestTheStatusIsReadWhileGPTLiveOpens(t *testing.T) {
	server, whisper := gptlivetest.NewServer(t), newFakeWhisper(t)
	status := newStatusRig(t, 0)
	o := &timelineOptions{
		questions: writeQuestions(t, 1), minutes: 10, windowEndMS: 2000, windowStartMS: 600, statusURL: status.url,
		quietAfter: 300 * time.Millisecond, answerTimeout: 5 * time.Second, statusEvery: 20 * time.Millisecond,
	}
	var stdout, stderr strings.Builder
	done := make(chan int, 1)
	go func() { done <- runTimeline(t.Context(), o, fakeLiveBackends(server, whisper), &stdout, &stderr) }()
	conn := server.Connection(t)
	conn.Expect(t, gptlivetest.SessionStart) // and no session.started
	for deadline := time.Now().Add(time.Second); status.reads.Load() < 4; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the status was read %d times in 1 s while GPT-Live opened, want 4 or more", status.reads.Load())
		}
	}
	status.meetingStarts()
	var code int
	select {
	case code = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the open went on after the unit left pause")
	}
	if code != 1 || !strings.Contains(stdout.String(), "UNKNOWN: refusing to run while recording") {
		t.Fatalf("exit %d with %q, want 1 and UNKNOWN for the recorder", code, stdout.String())
	}
	for {
		select {
		case event := <-conn.Events():
			if event.Type == gptlivetest.SessionUnmute || event.Type == gptlivetest.SessionAudioAppend {
				t.Fatalf("the run sent %s after the unit left pause", event.Type)
			}
			continue
		case <-time.After(100 * time.Millisecond):
		}
		break
	}
}

// TestTheTimelineDialsTheVoicesProvider fails if the instrument does not
// open GPT-Live as voice B does (newVoiceB: the provider voice.gptlive.model
// names, its credential, the model and voice.backend_model), or sends
// whisper-1's requests anywhere but that provider, with its credential.
func TestTheTimelineDialsTheVoicesProvider(t *testing.T) {
	const keyEnv = "EXAMPLE_LIVE_KEY"
	calls, url := startProviderSocket(t, "")
	cfg := &config.Config{
		Providers: map[string]config.Provider{
			"office-live": {API: config.APIOpenAI, URL: url + "/v1", Auth: config.ProviderAuth{Kind: config.AuthAPIKey, Env: keyEnv}},
		},
		ProviderKeys: map[string]string{keyEnv: "sk-1"},
		Voice: config.Voice{Engine: config.VoiceEngineGPTLive, BackendModel: "gpt-backend-example",
			GPTLive: config.GPTLive{Model: "office-live/gpt-live-example"}},
	}
	b, err := timelineBackendsFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	v, err := b.voice(func(gptlive.TraceEvent) {})
	if err != nil {
		t.Fatal(err)
	}
	openSession(t, v)
	call := takeSocketCall(t, calls)
	var start struct {
		Session struct {
			Model      string `json:"model"`
			Delegation struct {
				Responses struct {
					Model string            `json:"model"`
					Tools []json.RawMessage `json:"tools"`
				} `json:"responses"`
			} `json:"delegation"`
		} `json:"session"`
	}
	_ = json.Unmarshal(call.first, &start)
	if call.path != "/v1/live/sessions" || call.auth != "Bearer sk-1" || start.Session.Model != "gpt-live-example" || start.Session.Delegation.Responses.Model != "gpt-backend-example" {
		t.Fatalf("the instrument dialled %q with Authorization %q and started %s; want voice B's session", call.path, call.auth, call.first)
	}
	if _, err := b.whisper.words(t.Context(), make([]byte, 4800)); err == nil {
		t.Fatal("the provider socket answered a transcription")
	}
	if call := takeSocketCall(t, calls); call.path != "/v1/audio/transcriptions" || call.auth != "Bearer sk-1" {
		t.Fatalf("whisper-1 went to %q with Authorization %q; want the provider's /v1/audio/transcriptions with its key", call.path, call.auth)
	}
}

func TestMeasureUsageNamesTheTimeline(t *testing.T) {
	if !strings.Contains(measureUsage, "ghost-wispr measure gptlive-timeline -questions DIR") {
		t.Fatalf("measureUsage does not name measure gptlive-timeline:\n%s", measureUsage)
	}
}

// TestRunbookSaysHowToMeasureGPTLiveWordTiming fails if docs/pi-setup.md does
// not say how to make the questions, how to run the measurement with the
// recorder's environment, and where its report goes.
func TestRunbookSaysHowToMeasureGPTLiveWordTiming(t *testing.T) {
	section := runbookSection(t, "## Measure GPT-Live's word timing")
	for _, words := range []string{
		"`ffmpeg -i IN -ar 16000 -ac 1 -sample_fmt s16 OUT.wav`",
		`"Wispr, name twenty different fruits, one after another."`,
		"make enough that none plays twice",
		"--property=EnvironmentFile=/opt/ghost-wispr/.env",
		`/opt/ghost-wispr/ghost-wispr measure gptlive-timeline -questions "$HOME/gptlive-questions"`,
		"with the unit paused and no session active",
		"ALSA's `null` PCM",
		"`-keep`",
		"dispatch://INFRA-7459",
		"A word is measured only when its text occurs exactly once in the run's whole transcript and exactly once in all of whisper-1's words for the run",
		"when two pairs cross, one of them is a misheard word and nothing tells which, so both are dropped",
		"cannot change the verdict even when its audio lies outside the window",
	} {
		if !strings.Contains(section, words) {
			t.Errorf("the runbook's \"Measure GPT-Live's word timing\" does not say %q", words)
		}
	}
}
