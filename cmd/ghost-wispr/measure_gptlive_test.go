package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/memnet"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
)

// int64Ptr is v's address as an *int64, for a constant too: new(5000) is an
// *int.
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
// and whether it is the first word of its region (a D1 speech), which the
// measurement skips.
type synthWord struct {
	audioStart, audioEnd int64 // samples
	first                bool
}

// synthRun builds a primary stream of GPT-Live answers. Each word is 200 ms
// of a square wave whose amplitude names it (3000 + 10*id; fakeListen reads
// it back), with its own fragment " w<id>". The fragment arrives where the
// word's audio would begin, and holds the session timeline's slot there:
// start_ms that place less offset, end_ms 200 ms later. A late word's audio
// comes late ms after its fragment. It is frame aligned: every length is a
// whole number of 20 ms frames.
type synthRun struct {
	steps    []synthStep
	pending  []int16
	sent     int64
	nextID   int
	lastLoud int64 // the end of the last word's audio; -1 before any
	endAt    int64 // where D1 closes the open speech; -1 when none is open
	offset   int64 // ms: the stream's place less the timeline's
	words    []synthWord
}

func newSynthRun() *synthRun { return &synthRun{lastLoud: -1, endAt: -1} }

func (b *synthRun) total() int64 { return b.sent + int64(len(b.pending)) }

func (b *synthRun) flush() {
	for len(b.pending) >= synthDelta {
		b.send(synthDelta)
	}
}

// send gives the recorder one delta of the next samples pending, zeros past them.
func (b *synthRun) send(samples int) {
	if len(b.pending) < samples {
		b.pending = append(b.pending, make([]int16, samples-len(b.pending))...)
	}
	d := b.pending[:samples]
	b.steps = append(b.steps, synthStep{trace: &gptlive.TraceEvent{Kind: gptlive.TraceAudio, N: b.sent, Audio: int16Bytes(d)}})
	b.sent += int64(samples)
	b.pending = b.pending[samples:]
	// D1 closes a speech at the end of the delta in which Z (2 s) with no
	// loud frame completes; its SpeechEnded comes then.
	if b.endAt >= 0 && b.sent >= b.endAt {
		b.steps = append(b.steps, synthStep{speechEnd: true})
		b.endAt = -1
	}
}

// delta sends what is pending as 100 ms deltas, then one delta of samples: GPT-Live's
// primary connection sent three deltas that were not 100 ms among its 100 ms ones in session 3
// of the D23c run of 2026-12-16.
func (b *synthRun) delta(samples int) {
	b.flush()
	b.send(samples)
}

func (b *synthRun) quiet(ms int) {
	b.pending = append(b.pending, make([]int16, ms*24)...)
	b.flush()
}

func (b *synthRun) question(name string) {
	b.flush()
	b.steps = append(b.steps, synthStep{question: name})
}

func (b *synthRun) word(lateMS, pauseAfterMS int) {
	id := b.nextID
	b.nextID++
	startMS := b.total()/24 - b.offset
	b.steps = append(b.steps, synthStep{trace: &gptlive.TraceEvent{
		Kind: gptlive.TraceTranscript, N: b.sent, Text: fmt.Sprintf(" w%d", id),
		StartMS: int64Ptr(startMS), EndMS: int64Ptr(startMS + 200), EventID: fmt.Sprintf("event_%d", id),
	}})
	b.pending = append(b.pending, make([]int16, lateMS*24)...)
	s := b.total()
	e := s + 4800
	amp := int16(3000 + 10*id)
	for i := range 4800 {
		b.pending = append(b.pending, amp*int16(1-2*(i%2)))
	}
	b.words = append(b.words, synthWord{audioStart: s, audioEnd: e, first: b.lastLoud < 0 || s-b.lastLoud >= 2*gptlive.SampleRate})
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
			kind, err := timelineKindOf(s.question)
			if err != nil {
				panic(err)
			}
			r.questionStarted(s.question, kind)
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

// synthAnswers is eight list answers of 30 words, 240 words in nine regions:
// the fifth answer pauses 2.4 s after its sixteenth word, which splits it (D1)
// and starts a run, and the third 1.5 s after its eleventh, which does
// neither. The timeline gains 100 ms on the stream at each answer, as GPT-Live's
// timestamps jump between answers.
func synthAnswers() *synthRun {
	b := newSynthRun()
	b.quiet(1000)
	for a := range 8 {
		b.question(fmt.Sprintf("q%d.wav", a+1))
		b.offset = int64(700 + 100*a)
		b.quiet(500)
		for w := range 30 {
			pause := 100
			switch {
			case a == 2 && w == 10:
				pause = 1500
			case a == 4 && w == 15:
				pause = 2400
			case w == 29:
				pause = 0
			}
			b.word(0, pause)
		}
		b.quiet(5000)
	}
	return b
}

// fakeListen is Deepgram's prerecorded /v1/listen, over the synthetic
// streams: each run of loud 20 ms frames in the WAV is a word, named by its
// amplitude, from its first loud sample to its last. With stored, it answers a
// stored region's audio with its stored words, and the same audio with zeros
// inserted with those words moved past the zeros, as a transcriber whose
// times follow the audio. ignoreInsert makes it answer a WAV that holds the
// same words as one it answered before with the times it gave then.
type fakeListen struct {
	t            *testing.T
	ignoreInsert bool
	noWords      bool
	refuse       int
	stored       []storedRegion
	// edit, when set, renames each word it is given, or drops it (keep false),
	// in every answer, the insert control's included.
	edit func(name string) (renamed string, keep bool)
	// insertPad, when set, pads the end of each word it names by that many seconds in the
	// answer to a stored region with zeros inserted, control (b)'s, as a transcriber may pad a
	// word's end over silence in one transcription and not in another.
	insertPad map[string]float64
	// clip, when set, answers stored-region runs' audio that is no stored region, a re-listen's
	// clip (relistenOutside): with its words, or, with status, refused so.
	clip *fakeClip
	// server is on an in-memory network (memnet), which httpClient reaches, so a test in a
	// testing/synctest bubble can use it; onSocket serves the fake on a socket too.
	server     *httptest.Server
	httpClient *http.Client
	mu         sync.Mutex
	asked      []*http.Request
	answered   map[string]json.RawMessage
}

// fakeClip is the fake Deepgram's answer to a re-listen's clip, and how many clips it was asked.
type fakeClip struct {
	words  []deepgramWord
	status int
	asked  int
}

// storedRegion is one region's audio and Deepgram's words for it.
type storedRegion struct {
	pcm   []int16
	words []deepgramWord
}

func newFakeListen(t *testing.T) *fakeListen {
	f := &fakeListen{t: t, answered: map[string]json.RawMessage{}}
	f.server, f.httpClient = memHTTPServer(t, http.HandlerFunc(f.serve))
	return f
}

// onSocket serves f on a socket of its own, for a client the test does not build (a provider's),
// and returns its URL.
func (f *fakeListen) onSocket(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return srv.URL
}

// client is the instrument's Deepgram client at f, with no credential: the
// tests that check the credential build it from a provider (timelineDeepgramFor).
func (f *fakeListen) client() *timelineDeepgram {
	return &timelineDeepgram{url: f.server.URL + "/v1/listen?" + timelineDeepgramQuery, client: f.httpClient}
}

// memHTTPServer starts handler on an in-memory network (memnet), and returns the server and a
// client that reaches it. A test in a testing/synctest bubble makes both inside it, as every
// connection it waits on must be in memory: a goroutine blocked on a socket is not durably
// blocked, and the bubble's clock would stand still.
func memHTTPServer(t *testing.T, handler http.Handler) (*httptest.Server, *http.Client) {
	t.Helper()
	listener := memnet.Listen()
	srv := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	srv.Start()
	transport := &http.Transport{DialContext: listener.Dial}
	t.Cleanup(srv.Close)
	t.Cleanup(transport.CloseIdleConnections)
	return srv, &http.Client{Transport: transport}
}

func (f *fakeListen) requests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.asked)
}

func (f *fakeListen) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.asked = append(f.asked, r.Clone(context.Background()))
	f.mu.Unlock()
	if r.Method != http.MethodPost || r.URL.Path != "/v1/listen" {
		http.Error(w, "no such route", http.StatusNotFound)
		return
	}
	if f.refuse != 0 {
		w.WriteHeader(f.refuse)
		_, _ = io.WriteString(w, `{"err_code":"INVALID_AUTH","err_msg":"Invalid credentials.","request_id":"r-1"}`)
		return
	}
	for field, want := range map[string]string{"model": "nova-3", "language": "en", "punctuate": "false", "smart_format": "false", "mip_opt_out": "true"} {
		if got := r.URL.Query().Get(field); got != want {
			http.Error(w, fmt.Sprintf("%s = %q, want %q", field, got, want), http.StatusBadRequest)
			return
		}
	}
	data, _ := io.ReadAll(r.Body)
	pcm, rate, err := decodeListenWAV(data)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	words := []deepgramWord{}
	if f.stored != nil {
		stored, ok := f.storedWords(pcm)
		switch {
		case ok:
			words = stored
		case f.clip != nil:
			f.mu.Lock()
			f.clip.asked++
			f.mu.Unlock()
			if f.clip.status != 0 {
				http.Error(w, `{"err_code":"INTERNAL","err_msg":"the fake refuses the clip"}`, f.clip.status)
				return
			}
			words = f.clip.words
		default:
			f.t.Errorf("the fake Deepgram was asked for %d samples that are no stored region", len(pcm))
		}
	} else {
		for _, burst := range loudBursts(pcm) {
			name := fmt.Sprintf("w%d", (burst.peak-3000)/10)
			if f.edit != nil {
				renamed, keep := f.edit(name)
				if !keep {
					continue
				}
				name = renamed
			}
			words = append(words, deepgramWord{Word: name, Start: float64(burst.first) / float64(rate), End: float64(burst.last+1) / float64(rate)})
		}
	}
	if f.noWords {
		words = []deepgramWord{}
	}
	answer, _ := json.Marshal(words)
	var names []string
	for _, word := range words {
		names = append(names, word.Word)
	}
	key := strings.Join(names, " ")
	f.mu.Lock()
	if before, ok := f.answered[key]; ok && f.ignoreInsert {
		answer = before
	} else {
		f.answered[key] = answer
	}
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"metadata":{"models":["nova-3"]},"results":{"channels":[{"alternatives":[{"transcript":%q,"words":%s}]}]}}`, key, answer)
}

// storedWords is a stored region's words for pcm: the region itself, or the region with
// timelineInsert zeros inserted, whose words after the zeros move by them; ok false when pcm is
// neither.
func (f *fakeListen) storedWords(pcm []int16) (words []deepgramWord, ok bool) {
	for _, rg := range f.stored {
		switch len(pcm) {
		case len(rg.pcm):
			if slices.Equal(pcm, rg.pcm) {
				return rg.words, true
			}
		case len(rg.pcm) + timelineInsert:
			cut := 0
			for cut < len(rg.pcm) && pcm[cut] == rg.pcm[cut] {
				cut++
			}
			if !slices.Equal(pcm[cut+timelineInsert:], rg.pcm[cut:]) || slices.ContainsFunc(pcm[cut:cut+timelineInsert], func(v int16) bool { return v != 0 }) {
				continue
			}
			at := float64(cut) / gptlive.SampleRate
			moved := make([]deepgramWord, len(rg.words))
			for i, w := range rg.words {
				if w.Start >= at {
					w.Start++
				}
				if w.End >= at {
					w.End++
				}
				w.End += f.insertPad[w.Word]
				moved[i] = w
			}
			return moved, true
		}
	}
	return nil, false
}

// decodeListenWAV reads the canonical 44-byte header of a mono 16-bit WAV at 24 kHz (GPT-Live's
// stream) or 16 kHz (a question, -product's words of it), its samples and its rate.
func decodeListenWAV(data []byte) ([]int16, int, error) {
	le := binary.LittleEndian
	if len(data) < 44 || string(data[:4]) != "RIFF" || string(data[8:16]) != "WAVEfmt " || string(data[36:40]) != "data" {
		return nil, 0, fmt.Errorf("not a canonical WAV")
	}
	rate := int(le.Uint32(data[24:]))
	if le.Uint16(data[20:]) != 1 || le.Uint16(data[22:]) != 1 || rate != gptlive.SampleRate && rate != timelineQuestionRate || le.Uint16(data[34:]) != 16 {
		return nil, 0, fmt.Errorf("want PCM, 1 channel, %d or %d Hz, 16 bits", gptlive.SampleRate, timelineQuestionRate)
	}
	if int(le.Uint32(data[40:])) != len(data)-44 {
		return nil, 0, fmt.Errorf("data chunk size %d, file holds %d", le.Uint32(data[40:]), len(data)-44)
	}
	pcm := make([]int16, (len(data)-44)/2)
	for i := range pcm {
		pcm[i] = int16(le.Uint16(data[44+2*i:]))
	}
	return pcm, rate, nil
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

// analyseSynth records b and analyses it with dg as a live run is analysed.
func analyseSynth(t *testing.T, b *synthRun, dg *fakeListen) *timelineReport {
	t.Helper()
	return analyseTimeline(t.Context(), &recordSynth(t, b).timelineTrace, dg.client(), &timelineOptions{})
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

// TestTheTimelineScoresEveryWordByTheWindowRule fails if words whose audio
// lies where their fragments say are not each matched (each region's first
// word skipped) and scored by D18's rule: inside their windows, none unknown,
// with the runs and anchors the timeline's jumps give; if the report lacks the
// longest quiet run inside one answer, the split it made, or the delays; or if
// the run does not PASS with both control (a) moves FAILing and the insert
// control following the audio.
func TestTheTimelineScoresEveryWordByTheWindowRule(t *testing.T) {
	b := synthAnswers()
	report := analyseSynth(t, b, newFakeListen(t))
	matched := b.matched()
	if report.words != len(matched) || report.regions != 9 {
		t.Fatalf("matched %d words in %d regions, want %d in 9", report.words, report.regions, len(matched))
	}
	if report.longestPauseMS != 2400 || len(report.splits) != 1 || report.splits[0] != 2400 {
		t.Fatalf("longest quiet run %d ms, splits %v; want 2400 and one split of 2400", report.longestPauseMS, report.splits)
	}
	linesHold(t, report,
		fmt.Sprintf("%d words measured in 9 regions", len(matched)),
		"questions: 8 asked; 8 distinct ones answered",
		"runs: 9; anchors: 9",
		fmt.Sprintf("words list: %d measured, 0 outside their windows, 0 unknown", len(matched)),
		"delay list, from the word's audio end: window alone median",
		"G-b list: largest gap from the latest text to a loud frame's end",
		"matching: 240 transcript words and 240 Deepgram words; 240 occur once in each, 0 of them dropped as out of order",
		"longest run with no loud frame inside one answer: 2400 ms (q5.wav", "Z is 2000 ms",
		"split: q5.wav", "quiet run 2400 ms",
		"with its audio start before its window's start by 100 ms: FAIL: 1 of the measured words lie outside their windows (list 1)",
		"with its audio end past its window's end by 100 ms: FAIL: 1 of the measured words lie outside their windows (list 1)",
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
// lines 37 and 40), is not matched as one word. A reviewer's reproduction on PR
// #272: w57, split into " w" and "57", was dropped.
func TestAWordSplitAcrossDeltasIsMeasuredWhole(t *testing.T) {
	b := synthAnswers()
	i := b.transcriptStep(t, 57)
	e := *b.steps[i].trace
	b.steps = slices.Insert(slices.Delete(b.steps, i, i+1), i,
		synthStep{trace: &gptlive.TraceEvent{Kind: gptlive.TraceTranscript, N: e.N, Text: " w", StartMS: e.StartMS, EndMS: e.StartMS, EventID: "event_57a"}},
		synthStep{trace: &gptlive.TraceEvent{Kind: gptlive.TraceTranscript, N: e.N, Text: "57", StartMS: e.StartMS, EndMS: e.EndMS, EventID: "event_57b"}},
	)
	report := analyseSynth(t, b, newFakeListen(t))
	if report.words != len(b.matched()) {
		t.Fatalf("matched %d words, want %d: the split word is one word", report.words, len(b.matched()))
	}
	if !strings.HasPrefix(report.verdict, "PASS") {
		t.Fatalf("verdict %q, want PASS", report.verdict)
	}
}

// lateWordRun is five list answers of 30 words in which word 12 of the second has its audio
// 1,800 ms after both its text and its timeline slot, outside its window.
func lateWordRun() *synthRun {
	b := newSynthRun()
	b.quiet(1000)
	for a := range 5 {
		b.question(fmt.Sprintf("q%d.wav", a+1))
		b.offset = 700
		b.quiet(500)
		for w := range 30 {
			late := 0
			if a == 1 && w == 12 {
				late = 1800
			}
			b.word(late, 100)
		}
		b.quiet(5000)
	}
	return b
}

// TestALateWordIsMatchedByItsTextNotItsTime fails if a word whose audio comes
// 1,800 ms after both its text and its timeline slot is left out of the
// measurement, or does not FAIL the run: the instrument exists to find such
// words. A reviewer's reproduction on PR #272, round 1: words whose times lay far
// from their audio were not matched, and the run passed.
func TestALateWordIsMatchedByItsTextNotItsTime(t *testing.T) {
	b := lateWordRun()
	report := analyseSynth(t, b, newFakeListen(t))
	if report.words != len(b.matched()) {
		t.Fatalf("matched %d words, want %d: the late word is measured", report.words, len(b.matched()))
	}
	if report.verdict != "FAIL: 1 of the measured words lie outside their windows (list 1)" {
		t.Fatalf("verdict %q, want FAIL for the late word", report.verdict)
	}
}

// TestAQuestionPlayedTwiceIsNamed fails if the report does not name a
// question that played more than once: its answer's words repeat, and none of
// them is measured.
func TestAQuestionPlayedTwiceIsNamed(t *testing.T) {
	runParallel(t)
	b := synthAnswers()
	for i := range b.steps {
		if b.steps[i].question == "q8.wav" {
			b.steps[i].question = "q1.wav"
		}
	}
	report := analyseSynth(t, b, newFakeListen(t))
	linesHold(t, report, "questions: 8 asked; 7 distinct ones answered; asked more than once: q1.wav 2 times (words their answers repeat occur more than once and are not measured; give more questions)")
}

// TestARepeatedWordIsNotMeasured fails if a word whose text occurs more than
// once in the transcript or in Deepgram's words is measured, or if a word that
// occurs once in each is not. A reviewer's reproductions on PR #272, rounds 2 and 3:
// words 54 to 57 have their audio 1,800 ms late after their text and slot,
// word 54 is "the", and in the repeat cases word 57 is "the" too; Deepgram
// drops 55 to 57 in the drop cases. Matched by place, the kept "the" could be
// either transcript "the". By identity it is no word's match: it is not
// measured, and only a late word that occurs once in each puts a word outside
// its window.
func TestARepeatedWordIsNotMeasured(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name         string
		repeat, drop bool
		words        int
		outside      bool
	}{
		{"the repeat, nothing dropped: 55 and 56 measured", true, false, 230, true},
		{"the drops, no repeat: the one the measured", false, true, 229, true},
		{"the repeat, the words between dropped", true, true, 228, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newSynthRun()
			b.quiet(1000)
			for a := range 8 {
				b.question(fmt.Sprintf("q%d.wav", a+1))
				b.offset = 700
				b.quiet(500)
				for w := range 30 {
					late := 0
					if id := a*30 + w; id >= 54 && id <= 57 {
						late = 1800
					}
					b.word(late, 100)
				}
				b.quiet(5000)
			}
			b.steps[b.transcriptStep(t, 54)].trace.Text = " the"
			if tc.repeat {
				b.steps[b.transcriptStep(t, 57)].trace.Text = " the"
			}
			deepgram := newFakeListen(t)
			deepgram.edit = func(name string) (string, bool) {
				switch {
				case tc.drop && (name == "w55" || name == "w56" || name == "w57"):
					return "", false
				case name == "w54" || tc.repeat && name == "w57":
					return "the", true
				}
				return name, true
			}
			report := analyseSynth(t, b, deepgram)
			if report.words != tc.words || strings.HasPrefix(report.verdict, "FAIL") != tc.outside {
				t.Fatalf("measured %d words, verdict %q; want %d, and a FAIL: %v", report.words, report.verdict, tc.words, tc.outside)
			}
		})
	}
}

// TestOnlyWordsOnceInEachMeetTheMinimum fails if a word that occurs once in
// the transcript and twice in Deepgram's words counts toward the 100 words a
// kind needs. A reviewer's reproduction on PR #272, round 3: with exactly the
// minimum measurable, naming Deepgram's words 54 and 55 "the" with one
// transcript "the" passed at the minimum though at most one "the" can be its
// match.
func TestOnlyWordsOnceInEachMeetTheMinimum(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct{ mode, verdict string }{
		{"control: 54 and 55 named apart", "PASS"},
		{"control: 55 gone from both", "UNKNOWN: measured words by kind: list 99; each kind needs 100"},
		{"one transcript the, two heard", "UNKNOWN: measured words by kind: list 98; each kind needs 100"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			b := synthAnswers()
			e := b.steps[b.transcriptStep(t, 54)].trace
			e.Text = " the"
			w55 := b.steps[b.transcriptStep(t, 55)].trace
			w55.Text = " "
			apart := strings.HasPrefix(tc.mode, "control: 54 and 55")
			if apart {
				w55.Text = " other"
			}
			deepgram := newFakeListen(t)
			deepgram.edit = func(name string) (string, bool) {
				var id int
				_, _ = fmt.Sscanf(name, "w%d", &id)
				switch {
				case id >= 104:
					// Deepgram hears w0 to w103 alone: less the 4 that start a
					// region, 100 words can be measured.
					return "", false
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
			report := analyseSynth(t, b, deepgram)
			if !strings.HasPrefix(report.verdict, tc.verdict) || apart && report.words != 100 {
				t.Fatalf("verdict %q, measured %d; want %s (and 100 for the control)", report.verdict, report.words, tc.verdict)
			}
		})
	}
}

// TestTheInsertControlComparesOnlyWordsOnceInEach fails if control (b)
// compares a word that occurs twice in its second transcription. A reviewer's
// reproduction on PR #272, round 3: an extra "the" 500 ms after the real one
// made the control fail though every word it can match moved as the audio did.
func TestTheInsertControlComparesOnlyWordsOnceInEach(t *testing.T) {
	runParallel(t)
	for _, extra := range []bool{false, true} {
		t.Run(fmt.Sprintf("extra the: %v", extra), func(t *testing.T) {
			names := []string{"a", "b", "c", "the", "d", "e"}
			before := make([]deepgramWord, len(names))
			var after []deepgramWord
			for i, name := range names {
				before[i] = deepgramWord{Word: name, Start: float64(i), End: float64(i) + 0.2}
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
				_ = json.NewEncoder(w).Encode(map[string]any{"results": map[string]any{"channels": []any{map[string]any{"alternatives": []any{map[string]any{"words": after}}}}}})
			}))
			t.Cleanup(srv.Close)
			var tones [][2]float64
			for i := range names {
				tones = append(tones, [2]float64{float64(i), float64(i) + 0.2})
			}
			line, ok := insertControl(t.Context(), &timelineDeepgram{url: srv.URL, client: srv.Client()}, toneAt(tones...), before)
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

// TestTheTimelineWithNoMatchedWordIsUnknown fails if a run in which no word
// matched reads anything but UNKNOWN, naming its kind's count.
func TestTheTimelineWithNoMatchedWordIsUnknown(t *testing.T) {
	deepgram := newFakeListen(t)
	deepgram.noWords = true
	report := analyseSynth(t, synthAnswers(), deepgram)
	if report.verdict != "UNKNOWN: measured words by kind: list 0; each kind needs 100" {
		t.Fatalf("verdict %q, want UNKNOWN for no matched word", report.verdict)
	}
}

// TestATranscriberThatIgnoresTheInsertIsUnknown fails if word times that do
// not move with 1,000 ms of zeros inserted in the audio (control b) leave the
// run anything but UNKNOWN.
func TestATranscriberThatIgnoresTheInsertIsUnknown(t *testing.T) {
	deepgram := newFakeListen(t)
	deepgram.ignoreInsert = true
	report := analyseSynth(t, synthAnswers(), deepgram)
	if report.verdict != "UNKNOWN: Deepgram's word times do not follow the audio" {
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
	report := analyseSynth(t, b, newFakeListen(t))
	if !strings.HasPrefix(report.verdict, "FAIL: the adapter's clock is not the primary stream's") {
		t.Fatalf("verdict %q, want FAIL for the adapter's clock", report.verdict)
	}
}

// TestScoringKeepsTheAdaptersClockFault fails if a kept run whose live run found the adapter's
// count off the instrument's does not FAIL again under -score, or if a kept run with no record of
// that check (adapter-clock.json) can PASS: the windows rest on the adapter's counts, and the kept
// files alone cannot show the adapter counted every delta. A reviewer's reproduction on PR #275, round 1:
// an adapter that left the first silent 100 ms out of its count FAILed live and passed -score.
func TestScoringKeepsTheAdaptersClockFault(t *testing.T) {
	runParallel(t)
	b := synthAnswers()
	for i := range b.steps {
		if e := b.steps[i].trace; e != nil {
			shifted := *e
			shifted.N = max(0, e.N-synthDelta)
			b.steps[i].trace = &shifted
		}
	}
	deepgram := newFakeListen(t)
	r := recordSynth(t, b)
	// The control: the live analysis sees the fault in this trace.
	if live := analyseTimeline(t.Context(), &r.timelineTrace, deepgram.client(), &timelineOptions{}); !strings.HasPrefix(live.verdict, "FAIL: the adapter's clock is not the primary stream's") {
		t.Fatalf("live verdict %q, want FAIL for the adapter's clock", live.verdict)
	}
	var stdout, stderr strings.Builder
	code := scoreTimeline(t.Context(), &timelineOptions{score: r.dir}, deepgram.client(), &stdout, &stderr)
	if code != 1 || !strings.HasSuffix(stdout.String(), "\nFAIL: the adapter's clock is not the primary stream's (at an audio delta 0.100 s into the stream the adapter's n is 0, the instrument's count 2400)\n") {
		t.Fatalf("-score exit %d with\n%s\nwant 1 and the live run's clock FAIL", code, stdout.String())
	}

	good := recordSynth(t, synthAnswers())
	stdout.Reset()
	if code := scoreTimeline(t.Context(), &timelineOptions{score: good.dir}, deepgram.client(), &stdout, &stderr); code != 0 {
		t.Fatalf("control: a correct adapter's kept run: exit %d with\n%s\nwant 0", code, stdout.String())
	}
	if err := os.Remove(filepath.Join(good.dir, "adapter-clock.json")); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if code := scoreTimeline(t.Context(), &timelineOptions{score: good.dir}, deepgram.client(), &stdout, &stderr); code != 1 || !strings.Contains(stdout.String(), "\nUNKNOWN: ") || !strings.Contains(stdout.String(), "adapter-clock.json") {
		t.Fatalf("a kept run with no adapter-clock.json: exit %d with\n%s\nwant 1 and UNKNOWN naming the file", code, stdout.String())
	}
}

// TestATimelineResetMakesEveryLaterWordUnknown fails if, once GPT-Live's transcript timeline
// resets (a start_ms below the one before it), the words from the reset on are not unknown for
// it (D15), though a fresh anchor places their windows, or if the run can then pass. A reviewer's
// reproduction on PR #275, round 1: answer 5's timeline restarted at 0, and all 231 measured
// words were confirmed.
func TestATimelineResetMakesEveryLaterWordUnknown(t *testing.T) {
	b := synthAnswers()
	i := b.transcriptStep(t, 120)
	shift := *b.steps[i].trace.StartMS
	for _, s := range b.steps[i:] {
		if e := s.trace; e != nil && e.Kind == gptlive.TraceTranscript {
			e.StartMS, e.EndMS = int64Ptr(*e.StartMS-shift), int64Ptr(*e.EndMS-shift)
		}
	}
	report := analyseSynth(t, b, newFakeListen(t))
	after, reset := 0, 0
	for _, s := range report.scored {
		switch {
		case s.word.said < 120 && s.unknown != "":
			t.Errorf("word %d, before the reset, is unknown: %s", s.word.said, s.unknown)
		case s.word.said >= 120:
			after++
			if s.unknown == gptlive.UnknownReset {
				reset++
			}
		}
	}
	if len(report.scored) != 231 || after != 115 || reset != 115 {
		t.Fatalf("%d measured words, %d from the reset on, %d of them unknown for it; want 231, 115 and 115", len(report.scored), after, reset)
	}
	if report.verdict != "UNKNOWN: unknown words by kind: list 115 of 231, more than 2%" {
		t.Fatalf("verdict %q, want UNKNOWN for the unknown words", report.verdict)
	}
}

// TestAWordWithAFragmentMissingItsEventIDIsUnknown fails if a measured word whose fragment has no
// event_id is confirmed (D19), or if a word whose fragments all have one is made unknown. A reviewer's
// reproduction on PR #275, round 1: with every event_id removed, all 231 measured words were
// confirmed and the run passed.
func TestAWordWithAFragmentMissingItsEventIDIsUnknown(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name    string
		without func(id int) bool
		unknown int
		verdict string
	}{
		{"every event_id removed", func(int) bool { return true }, 231, "UNKNOWN: unknown words by kind: list 231 of 231, more than 2%"},
		{"w57's event_id removed", func(id int) bool { return id == 57 }, 1, "PASS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := synthAnswers()
			for id := range b.words {
				if tc.without(id) {
					b.steps[b.transcriptStep(t, id)].trace.EventID = ""
				}
			}
			report := analyseSynth(t, b, newFakeListen(t))
			unknown := 0
			for _, s := range report.scored {
				if s.unknown != "" {
					unknown++
					if s.unknown != gptlive.UnknownIncomplete {
						t.Errorf("word %d unknown for %q, want %q", s.word.said, s.unknown, gptlive.UnknownIncomplete)
					}
				}
			}
			if unknown != tc.unknown || !strings.HasPrefix(report.verdict, tc.verdict) {
				t.Fatalf("%d unknown, verdict %q; want %d and %s", unknown, report.verdict, tc.unknown, tc.verdict)
			}
		})
	}
}

// TestOnceKeepsThreeUnansweredQuestionsAtTheEnd fails if -once, whose last three questions get no
// answer in a session that answered none, ends without the short run's reason, which makes the run
// UNKNOWN, live and under -score of its kept directory, or goes on in a new session; if two
// unanswered at the end, which the instrument allows, give one; or if a kept directory with no
// run-end.json can PASS. A reviewer's reproductions on PR #275: round 1, a run whose earlier answers met
// the minimum passed; round 2, the live run read UNKNOWN and -score of the same directory passed.
func TestOnceKeepsThreeUnansweredQuestionsAtTheEnd(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		unanswered int
		short      string
	}{{3, "3 questions in a row were not answered"}, {2, ""}} {
		r, err := newTimelineRecorder(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		synthAnswers().feed(r)
		p := &timelinePlay{
			o:   &timelineOptions{once: true, quietAfter: 5 * time.Second, answerTimeout: time.Millisecond},
			rec: r, clips: make(chan []int16), clipDone: make(chan struct{}), stop: make(chan struct{}),
		}
		fed := make(chan struct{})
		go func() { // a feeder that plays each clip at once, into a GPT-Live that says nothing
			defer close(fed)
			for {
				select {
				case <-p.clips:
					select {
					case p.clipDone <- struct{}{}:
					case <-p.stop:
						return
					}
				case <-p.stop:
					return
				}
			}
		}()
		var questions []timelineQuestionClip
		for i := range tc.unanswered {
			questions = append(questions, timelineQuestionClip{name: fmt.Sprintf("q%d.wav", 9+i), kind: kindList, pcm: make([]int16, 320)})
		}
		p.ask(questions, nil, 0)
		p.end("")
		<-fed
		run := &timelineRun{dir: r.dir, sessions: []*timelineRecorder{r}}
		if reopen, err := run.settle(t.Context(), p); reopen || err != nil {
			t.Fatalf("%d unanswered at the end of a session that answered none: reopen %v, %v; want the run to end", tc.unanswered, reopen, err)
		}
		if err := r.close(); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(r.stopped, tc.short) || tc.short == "" && r.stopped != "" {
			t.Fatalf("%d unanswered at the end: the run ended short for %q, want %q", tc.unanswered, r.stopped, tc.short)
		}
		var stdout, stderr strings.Builder
		code := scoreTimeline(t.Context(), &timelineOptions{score: r.dir}, newFakeListen(t).client(), &stdout, &stderr)
		switch last := lastLine(stdout.String()); {
		case tc.short != "" && (code != 1 || !strings.HasPrefix(last, "UNKNOWN: "+tc.short)):
			t.Fatalf("-score of the kept run that ended short: exit %d, verdict %q; want 1 and UNKNOWN: %s", code, last, tc.short)
		case tc.short == "" && code != 0:
			t.Fatalf("control: -score of two unanswered at the end: exit %d, verdict %q; want 0", code, last)
		}
		if tc.short == "" {
			if err := os.Remove(filepath.Join(r.dir, "run-end.json")); err != nil {
				t.Fatal(err)
			}
			stdout.Reset()
			code := scoreTimeline(t.Context(), &timelineOptions{score: r.dir}, newFakeListen(t).client(), &stdout, &stderr)
			if last := lastLine(stdout.String()); code != 1 || !strings.HasPrefix(last, "UNKNOWN: ") || !strings.Contains(last, "run-end.json") {
				t.Fatalf("a kept run with no run-end.json: exit %d, verdict %q; want 1 and UNKNOWN naming the file", code, last)
			}
		}
	}
}

// keptRun2 is the run-2 fixture (internal/voice/gptlive/testdata/timeline-run2) as a kept
// directory (keptFixture). Run 2's live instrument checked the adapter's clock and found no
// fault, and did not end short: at 57531a6e it gave its window verdict, as
// run-keep-20261214-2119/report.txt's last line does, only once every Trace event's n matched its
// own count and the run had not ended short (a short end replaced that verdict with UNKNOWN).
// That release kept no record of either.
func keptRun2(t *testing.T) (dir string, deepgram *fakeListen) {
	t.Helper()
	return keptFixture(t, filepath.Join("..", "..", "internal", "voice", "gptlive", "testdata", "timeline-run2"))
}

// keptFixture is a fixture of kept-run files as a kept directory: primary.pcm built from
// loud.json, each frame a square wave at its peak when it gives each frame's peak (peaks), else
// a 2,000-peak tone in each loud frame and zeros elsewhere; transcript.jsonl,
// deepgram-regions.json and, when the fixture has one, questions.jsonl as it holds them; an
// adapter-clock.json with no fault and a final run-end.json with no stop. Its fake Deepgram
// answers each region's audio with the fixture's words, and control (b)'s with them moved past
// the zeros.
func keptFixture(t *testing.T, fixture string) (dir string, deepgram *fakeListen) {
	t.Helper()
	var loud struct {
		Samples   int64     `json:"samples"`
		Intervals [][]int64 `json:"intervals"`
		Peaks     []int16   `json:"peaks"`
	}
	readFixture(t, filepath.Join(fixture, "loud.json"), &loud)
	pcm := make([]int16, loud.Samples)
	for _, iv := range loud.Intervals {
		for i := iv[0] * timelineFrame; i < min(iv[1]*timelineFrame, loud.Samples) && loud.Peaks == nil; i++ {
			pcm[i] = int16(2000 * (1 - 2*(i%2)))
		}
	}
	for f, peak := range loud.Peaks {
		for i := int64(f) * timelineFrame; i < min(int64(f+1)*timelineFrame, loud.Samples); i++ {
			pcm[i] = peak * int16(1-2*(i%2))
		}
	}
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "primary.pcm"), int16Bytes(pcm), 0o600); err != nil {
		t.Fatal(err)
	}
	end := `{"stopped":"","final":true}`
	for _, name := range []string{"transcript.jsonl", timelineRegionsFile, timelineQuestionsFile} {
		data, err := os.ReadFile(filepath.Join(fixture, name))
		if name == timelineQuestionsFile && errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if name == timelineQuestionsFile {
			end = fmt.Sprintf(`{"stopped":"","final":true,"asked":[%d]}`, bytes.Count(bytes.TrimSpace(data), []byte("\n"))+1)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "adapter-clock.json"), []byte(`{"fault":""}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run-end.json"), []byte(end), 0o600); err != nil {
		t.Fatal(err)
	}
	var regions []timelineRegion
	readFixture(t, filepath.Join(fixture, timelineRegionsFile), &regions)
	deepgram = newFakeListen(t)
	for _, rg := range regions {
		deepgram.stored = append(deepgram.stored, storedRegion{pcm: pcm[rg.Region[0]:rg.Region[1]], words: rg.Words})
	}
	return dir, deepgram
}

func readFixture(t *testing.T, path string, v any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

// readWindows reads windows.jsonl.
func readWindows(t *testing.T, dir string) []timelineWindowLine {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, timelineWindowsFile))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var lines []timelineWindowLine
	for scan := bufio.NewScanner(f); scan.Scan(); {
		var line timelineWindowLine
		if err := json.Unmarshal(scan.Bytes(), &line); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, line)
	}
	return lines
}

// TestScoringTheKeptRun2ReproducesTheAnalysis fails if -score, on run 2's fixture as a kept
// directory with no questions.jsonl, does not rebuild the analysis's 742 measured words (each
// over words.json's Deepgram span less the silent frames at its ends; the fixture holds sound in
// its loud frames only, so within that span, from a loud frame's start to a loud frame's end),
// score them as one list kind with 0 outside their windows and 0 unknown, give the delays the
// second scorer gives on the same kept files with the
// same trim (recommended.py --score, 2026-12-15: window alone median 840, 90th percentile 1,120,
// max 1,440, min 415 ms; with H2 median 9,250, 90th percentile 15,296, max 21,260 ms; the
// analysis published 795, 1,040, 1,245, 375 and 9,158, 15,260, 21,260 on untrimmed spans), write
// one windows.jsonl line per measured word, run control (a) with each move FAILing, and PASS.
func TestScoringTheKeptRun2ReproducesTheAnalysis(t *testing.T) {
	runParallel(t)
	dir, deepgram := keptRun2(t)
	var stdout, stderr strings.Builder
	code := scoreTimeline(t.Context(), &timelineOptions{score: dir}, deepgram.client(), &stdout, &stderr)
	report := stdout.String()
	for _, want := range []string{
		"gptlive-timeline: no questions.jsonl, so the run is one list question; 742 words measured in 39 regions",
		"primary stream: 1006.5 s",
		"runs: 39; anchors: 39",
		"words list: 742 measured, 0 outside their windows, 0 unknown",
		"0 with only digital silence inside Deepgram's span in its region, not measured",
		"G-b list: largest gap from the latest text to a loud frame's end 1260 ms; G-b fires past 1860 ms",
		`with its audio start before its window's start by 100 ms: FAIL: 1 of the measured words lie outside their windows (list 1)`,
		`with its audio end past its window's end by 100 ms: FAIL: 1 of the measured words lie outside their windows (list 1)`,
		"control (b): 1000 ms of zeros after word 3 of the speech at 4.66 s",
		"\nPASS: every measured word lies inside its window; list 742 measured, 0 unknown\n",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("the report lacks %q:\n%s%s", want, report, stderr.String())
		}
	}
	if code != 0 {
		t.Fatalf("exit %d, want 0", code)
	}
	var analysed []struct {
		SaidIndex  int     `json:"said_index"`
		AudioStart float64 `json:"audio_start"`
		AudioEnd   float64 `json:"audio_end"`
	}
	readFixture(t, filepath.Join("..", "..", "internal", "voice", "gptlive", "testdata", "timeline-run2", "words.json"), &analysed)
	lines := readWindows(t, dir)
	if len(lines) != 742 || len(analysed) != 742 {
		t.Fatalf("windows.jsonl holds %d lines, the analysis %d words; want 742 and 742", len(lines), len(analysed))
	}
	pcm, err := os.ReadFile(filepath.Join(dir, "primary.pcm"))
	if err != nil {
		t.Fatal(err)
	}
	loudAt := func(sample int64) bool { // the 20 ms frame that holds sample is loud
		f := sample / timelineFrame * timelineFrame
		for i := f; i < f+timelineFrame && 2*i+2 <= int64(len(pcm)); i++ {
			if v := int16(binary.LittleEndian.Uint16(pcm[2*i:])); v >= timelineLoudPeak || v <= -timelineLoudPeak {
				return true
			}
		}
		return false
	}
	var delays, h2 []float64
	for i, line := range lines {
		want := analysed[i]
		start, end := line.AudioStart/timelinePerMS, line.AudioEnd/timelinePerMS
		if line.Word != want.SaidIndex || start < want.AudioStart-1e-6 || end > want.AudioEnd+1e-6 || start >= end ||
			!loudAt(int64(math.Floor(line.AudioStart))) || !loudAt(int64(math.Ceil(line.AudioEnd))-1) {
			t.Fatalf("measured word %d is transcript word %d over [%.1f, %.1f] ms; the analysis has %d over [%.1f, %.1f] ms, which it must lie in, from a loud frame to a loud frame", i, line.Word, start, end, want.SaidIndex, want.AudioStart, want.AudioEnd)
		}
		if line.Kind != kindList || line.Outcome != "confirmed" || line.Covered == nil || !*line.Covered || line.DelayMS == nil || line.H2DelayMS == nil {
			t.Fatalf("windows.jsonl line %d = %+v, want a covered, confirmed list word with its delays", i+1, line)
		}
		delays, h2 = append(delays, *line.DelayMS), append(h2, *line.H2DelayMS)
	}
	slices.Sort(delays)
	slices.Sort(h2)
	near := func(got, want, within float64) bool { return math.Abs(got-want) <= within }
	if md, p90 := timelinePercentile(delays, 50), timelinePercentile(delays, 90); !near(md, 840, 1) || !near(p90, 1120, 1) || !near(delays[741], 1440, 1) || !near(delays[0], 415, 1) {
		t.Errorf("delay median %.1f, p90 %.1f, max %.1f, min %.1f ms; want 840, 1120, 1440, 415 within 1 ms", md, p90, delays[741], delays[0])
	}
	if md, p90 := timelinePercentile(h2, 50), timelinePercentile(h2, 90); !near(md, 9250, 20) || !near(p90, 15296, 20) || !near(h2[741], 21260, 20) {
		t.Errorf("with H2: delay median %.1f, p90 %.1f, max %.1f ms; want 9250, 15296, 21260 within 20 ms", md, p90, h2[741])
	}
}

// TestTheEarlierFixedWindowFailsTheKeptRun2 fails if the same kept directory, scored with the
// fixed window D18 replaced ([start_ms + 600, end_ms + 2000]) as a test-only rule, does not
// FAIL with 426 words outside their windows (434 on Deepgram's untrimmed spans; 426 by
// recommended.py's trimmed spans too, 2026-12-15): the coverage check that passes run 2 can
// fail. Each of the 426 beside a word Deepgram left out is heard again (relistenOutside); the fake
// Deepgram hears nothing in those clips, which is no evidence, so each stays outside.
func TestTheEarlierFixedWindowFailsTheKeptRun2(t *testing.T) {
	runParallel(t)
	dir, deepgram := keptRun2(t)
	deepgram.clip = &fakeClip{words: []deepgramWord{}}
	fixed := func(_ []gptlive.Fragment, words []gptlive.Word, i int, _ gptlive.Anchored) (gptlive.Span, bool) {
		w := words[i]
		return gptlive.Span{Start: (w.StartMS + 600) * timelinePerMS, End: (w.EndMS + 2000) * timelinePerMS}, w.Timed
	}
	var stdout, stderr strings.Builder
	code := scoreTimeline(t.Context(), &timelineOptions{score: dir, window: fixed}, deepgram.client(), &stdout, &stderr)
	if code != 1 || !strings.HasSuffix(stdout.String(), "\nFAIL: 426 of the measured words lie outside their windows (list 426)\n") {
		t.Fatalf("exit %d with\n%s\nwant 1, and FAIL with 426 words outside their windows", code, stdout.String())
	}
	data, err := os.ReadFile(filepath.Join(dir, timelineWindowsFile))
	if err != nil {
		t.Fatal(err)
	}
	relistened := 0
	for _, raw := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var line relistenLine
		if err := json.Unmarshal(raw, &line); err != nil {
			t.Fatal(err)
		}
		if line.Relisten == nil {
			continue
		}
		relistened++
		if len(line.OmittedBeside) == 0 || line.UnknownReason == unknownReheard {
			t.Errorf("%q: re-heard with %q left out beside it, %q; want a word left out, and it not re-heard inside its window", line.Text, line.OmittedBeside, line.UnknownReason)
		}
	}
	if relistened == 0 || relistened != deepgram.clip.asked {
		t.Fatalf("%d words re-heard in windows.jsonl, %d clips asked; want the same, and some", relistened, deepgram.clip.asked)
	}
}

// deepgramProvider is a config whose transcription provider is Deepgram's API at url, with the
// key key (none when "").
func deepgramProvider(url, key string) *config.Config {
	const keyEnv = "EXAMPLE_DG_KEY"
	return &config.Config{
		Providers:     map[string]config.Provider{"dg-example": {API: config.APIDeepgram, URL: url, Auth: config.ProviderAuth{Kind: config.AuthAPIKey, Env: keyEnv}}},
		ProviderKeys:  map[string]string{keyEnv: key},
		Transcription: config.Transcription{Model: "dg-example/nova-3"},
	}
}

// TestDeepgramIsAskedWithTheRecordersProviderAndKey fails if -score, on a kept run with no
// deepgram-regions.json, does not ask the recorder's Deepgram provider for nova-3 with the
// analysis's query and its key as a Deepgram token, keep the answers in deepgram-regions.json,
// and on the next scoring ask only for control (b); if Deepgram's refusal does not make the run
// UNKNOWN with its HTTP status and no key; or if no key makes it UNKNOWN naming the key's
// setting. It runs in a process of its own (runInOwnProcess): the recorder's provider is the
// unit's providers' (unitProviders), which other tests' configs change.
func TestDeepgramIsAskedWithTheRecordersProviderAndKey(t *testing.T) {
	if runInOwnProcess(t) {
		return
	}
	deepgram := newFakeListen(t)
	dir := recordSynth(t, synthAnswers()).dir
	dg, err := timelineDeepgramFor(deepgramProvider(deepgram.onSocket(t), "dg-secret-1"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr strings.Builder
	if code := scoreTimeline(t.Context(), &timelineOptions{score: dir}, dg, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d with %s%s, want 0", code, stdout.String(), stderr.String())
	}
	asked := deepgram.requests()
	if asked != 10 {
		t.Fatalf("Deepgram was asked %d times, want 10: 9 regions and control (b)", asked)
	}
	for _, r := range deepgram.asked {
		q := r.URL.Query()
		if r.Header.Get("Authorization") != "Token dg-secret-1" || q.Get("model") != "nova-3" || q.Get("language") != "en" || q.Get("punctuate") != "false" || q.Get("smart_format") != "false" || r.Header.Get("Content-Type") != "audio/wav" {
			t.Fatalf("Deepgram was asked with Authorization %q, Content-Type %q and query %v; want the key as a token, a WAV, and nova-3 unpunctuated in English", r.Header.Get("Authorization"), r.Header.Get("Content-Type"), q)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, timelineRegionsFile)); err != nil {
		t.Fatalf("%s after the scoring: %v", timelineRegionsFile, err)
	}
	stdout.Reset()
	if code := scoreTimeline(t.Context(), &timelineOptions{score: dir}, dg, &stdout, &stderr); code != 0 || deepgram.requests() != asked+1 {
		t.Fatalf("the second scoring exited %d and asked Deepgram %d more times; want 0 and 1, control (b)", code, deepgram.requests()-asked)
	}

	refused := newFakeListen(t)
	refused.refuse = http.StatusUnauthorized
	again := recordSynth(t, synthAnswers()).dir
	refusedURL := refused.onSocket(t)
	dg, err = timelineDeepgramFor(deepgramProvider(refusedURL, "dg-secret-1"))
	if err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	code := scoreTimeline(t.Context(), &timelineOptions{score: again}, dg, &stdout, &stderr)
	if code != 1 || !strings.Contains(stdout.String(), `UNKNOWN: the speech at 1.00 s (1 of 9) was not transcribed: deepgram: HTTP 401 err_code="INVALID_AUTH"`) || strings.Contains(stdout.String(), "dg-secret-1") {
		t.Fatalf("exit %d with %q; want 1, UNKNOWN with the HTTP status and no key", code, stdout.String())
	}

	dg, err = timelineDeepgramFor(deepgramProvider(refusedURL, ""))
	if err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if code := scoreTimeline(t.Context(), &timelineOptions{score: again}, dg, &stdout, &stderr); code != 1 || !strings.Contains(stdout.String(), "UNKNOWN: deepgram: provider \"dg-example\" signs in with a key from EXAMPLE_DG_KEY") {
		t.Fatalf("exit %d with %q; want 1 and UNKNOWN naming the key's setting", code, stdout.String())
	}
}

// TestAKeptDirectoryThatDisagreesWithItselfIsUnknown fails if -score scores a directory whose
// transcript arrives inside a delta, or whose deepgram-regions.json is not its speeches', or
// takes a directory with no primary.pcm as anything but a wrong argument.
func TestAKeptDirectoryThatDisagreesWithItselfIsUnknown(t *testing.T) {
	runParallel(t)
	deepgram := newFakeListen(t)
	var stdout, stderr strings.Builder
	if code := scoreTimeline(t.Context(), &timelineOptions{score: t.TempDir()}, deepgram.client(), &stdout, &stderr); code != 2 {
		t.Fatalf("an empty directory: exit %d, want 2", code)
	}
	dir := recordSynth(t, synthAnswers()).dir
	path := filepath.Join(dir, "transcript.jsonl")
	data, _ := os.ReadFile(path)
	if err := os.WriteFile(path, bytes.Replace(data, []byte(`"n":`), []byte(`"n":1`), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := scoreTimeline(t.Context(), &timelineOptions{score: dir}, deepgram.client(), &stdout, &stderr); code != 1 || !strings.Contains(stdout.String(), "inside a delta "+timelineDeltasFile+" gives") {
		t.Fatalf("a fragment inside a delta: exit %d with %q, want 1 and UNKNOWN", code, stdout.String())
	}
	dir = recordSynth(t, synthAnswers()).dir
	if err := os.WriteFile(filepath.Join(dir, timelineRegionsFile), []byte(`[{"region":[0,2400],"words":[]}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if code := scoreTimeline(t.Context(), &timelineOptions{score: dir}, deepgram.client(), &stdout, &stderr); code != 1 || !strings.Contains(stdout.String(), "UNKNOWN: deepgram-regions.json holds 1 regions; this run has 9 speeches") {
		t.Fatalf("regions of another run: exit %d with %q, want 1 and UNKNOWN", code, stdout.String())
	}
}

// TestTheQuestionsKindsComeFromTheirNames fails if a question's kind is not the part of its name
// after its first "-", list when there is none; if a kind the plan does not name is taken; or
// if a directory with a barge question and no interrupt.wav is not refused.
func TestTheQuestionsKindsComeFromTheirNames(t *testing.T) {
	for name, want := range map[string]string{"q1.wav": kindList, "001-explain.wav": kindExplain, "07-web.WAV": kindWeb, "3-back.wav": kindBack, "4-barge.wav": kindBarge} {
		if got, err := timelineKindOf(name); err != nil || got != want {
			t.Errorf("%s: kind %q, %v; want %q", name, got, err, want)
		}
	}
	if _, err := timelineKindOf("5-chat.wav"); err == nil {
		t.Error("kind chat taken")
	}
	dir := writeQuestions(t, []string{"1-list.wav", "2-barge.wav"}, 400)
	if _, _, err := readTimelineQuestions(dir); err == nil || !strings.Contains(err.Error(), "holds a barge question and no interrupt.wav") {
		t.Fatalf("a barge question with no interrupt.wav: %v, want it refused", err)
	}
	writeTone(t, filepath.Join(dir, timelineInterruptName), 400)
	questions, interrupt, err := readTimelineQuestions(dir)
	if err != nil || len(questions) != 2 || interrupt == nil || questions[1].kind != kindBarge {
		t.Fatalf("questions %v, interrupt %d samples, %v; want 2 questions, the second barge, and interrupt.wav", questions, len(interrupt), err)
	}
	var stdout, stderr strings.Builder
	o := &timelineOptions{questions: writeQuestions(t, []string{"1-chat.wav"}, 400)}
	o.statusURL, o.statusClient = statusServer(t, new(atomic.Bool))
	if code := runTimeline(t.Context(), o, fakeLiveBackends(gptlivetest.NewMemServer(t), newFakeListen(t), 1), &stdout, &stderr); code != 2 {
		t.Fatalf("a question of no kind: exit %d, want 2", code)
	}
}

// TestTheTimelineFlagsAreChecked fails if -score with a live run's flag, -once with -minutes,
// -burst without -product, -input-buffer without -product, beside -burst, or of no more than
// 20 ms, more than 1 s or not whole ms, or no -questions is not a usage error; or if a valid
// -product -input-buffer 250ms is one.
func TestTheTimelineFlagsAreChecked(t *testing.T) {
	for _, args := range [][]string{
		{"-score", "DIR", "-questions", "Q"},
		{"-score", "DIR", "-keep"},
		{"-score", "DIR", "-burst"},
		{"-score", "DIR", "-input-buffer", "250ms"},
		{"-questions", "Q", "-once", "-minutes", "5"},
		{"-questions", "Q", "-once", "-burst"},
		{"-questions", "Q", "-once", "-input-buffer", "250ms"},
		{"-questions", "Q", "-once", "-product", "-burst", "-input-buffer", "250ms"},
		{"-questions", "Q", "-once", "-product", "-input-buffer", "20ms"},
		{"-questions", "Q", "-once", "-product", "-input-buffer", "1500ms"},
		{"-questions", "Q", "-once", "-product", "-input-buffer", "250500us"},
		{"-out", "O"},
		{"-score", "DIR", "extra"},
	} {
		var stdout, stderr strings.Builder
		if code := runMeasureGPTLiveTimeline(args, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "usage: "+timelineUsageLine) {
			t.Errorf("%v: exit %d with %q, want 2 and the usage", args, code, stderr.String())
		}
	}
	args := []string{"-questions", t.TempDir(), "-once", "-product", "-input-buffer", "250ms", "-status-url", "http://127.0.0.1:1/api/status"}
	var stdout, stderr strings.Builder
	if code := runMeasureGPTLiveTimeline(args, &stdout, &stderr); code == 2 || strings.Contains(stderr.String(), "usage:") {
		t.Errorf("control: %v: exit %d with %q; a valid -input-buffer is no usage error", args, code, stderr.String())
	}
}

// statusServer answers GET /api/status with the recorder idle and paused,
// or with a session active once active is set, on an in-memory network
// (memHTTPServer); it returns the status's URL and a client that reaches it.
func statusServer(t *testing.T, active *atomic.Bool) (string, *http.Client) {
	t.Helper()
	srv, client := memHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		id := ""
		if active.Load() {
			id = "2026-12-14-meeting"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"paused": id == "", "capturing": id != "", "active_session_id": id})
	}))
	return srv.URL + "/api/status", client
}

// statusRig answers GET /api/status as statusServer does, at url through
// client, counts the reads, and holds read number hold (from 1; 0 holds none)
// until release closes, closing held when it comes.
type statusRig struct {
	url      string
	client   *http.Client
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
	srv, client := memHTTPServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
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
	// A held read must end before the server's cleanup, which waits for it.
	t.Cleanup(func() { r.released.Do(func() { close(r.release) }) })
	r.url, r.client = srv.URL+"/api/status", client
	return r
}

// meetingStarts makes the status read a session active, and answers a held
// read so.
func (r *statusRig) meetingStarts() {
	r.active.Store(true)
	r.released.Do(func() { close(r.release) })
}

// writeTone writes ms of a 16 kHz tone to path as a WAV.
func writeTone(t *testing.T, path string, ms int) {
	t.Helper()
	pcm := make([]int16, ms*16)
	for j := range pcm {
		pcm[j] = int16(5000 * (1 - 2*((j/8)%2)))
	}
	if err := writeCorpusWAV(path, pcm); err != nil {
		t.Fatal(err)
	}
}

// writeQuestions writes a question of ms of a 16 kHz tone under each name.
func writeQuestions(t *testing.T, names []string, ms int) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range names {
		writeTone(t, filepath.Join(dir, name), ms)
	}
	return dir
}

// listQuestions is n list questions, q1.wav to qn.wav.
func listQuestions(n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("q%d.wav", i+1)
	}
	return names
}

// fakeLiveBackends is the instrument's GPT-Live on the test server, which is
// in memory (gptlivetest.NewMemServer), its Output on a speaker that plays
// nothing, speed times as fast as real time, and Deepgram on f.
func fakeLiveBackends(server *gptlivetest.Server, f *fakeListen, speed int) timelineBackends {
	return timelineBackends{
		voice: func(trace func(gptlive.TraceEvent)) (voice.Voice, error) {
			return gptlive.New(&gptlive.Config{URL: server.URL(), Model: "gpt-live-1.1", BackendModel: "gpt-5.2",
				Token: func(context.Context) (string, error) { return "access-token", nil }, Trace: trace, Dial: server.Dial()})
		},
		deepgram: f.client(),
		output: func() *audio.Output {
			return audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
				return &pacedSilence{rate: gptlive.SampleRate * speed}, gptlive.SampleRate, nil
			}})
		},
	}
}

// liveSpeed is how many times as fast as real time liveRun runs GPT-Live's
// test stream, the questions and the speaker. The instrument's pacing counts
// the primary stream's samples, so it sees the run real time gives; only its
// answer timeout, its stream stall and its status reads count the clock, and
// the live tests' values for them are set at this speed.
const liveSpeed = 10

// liveAnswer is how the fake GPT-Live answers one question: words words, each
// its fragment " w<id>" and then, in the stream's next 100 ms delta, 20 ms of
// a tone whose amplitude names it (fakeListen) and 80 ms of zeros. Each
// fragment holds the timeline's next slot, 100 ms on, as the audio goes. A
// late word's audio comes 2,400 ms after its fragment, 540 ms past its
// window's end (the fragment's arrival and ArrivalEndMS, 1,860 ms), with a
// loud frame that is no word halfway, so that the answer stays one D1
// speech (Z, 2,000 ms) and the late word is not its region's first, which
// the measurement skips: at 1,900 ms with no such frame, 60 ms past the
// window and 20 ms short of Z, a delta's delay hid it, 6 runs in 30 on main
// 7bd85fc2 under load. After a word of pause, the answer has that many ms of
// quiet. After a word of resume, it is quiet until GPT-Live has heard that
// many ms of the next question's audio, and then goes on: timed by that
// question's own audio, not by the stream's ticks or the wall clock. From the
// word reset on, the timeline starts again below the slot before it: a new
// run, whose first fragment comes while the answer is loud, so its words are
// unknown. With ack, the first ack words are an
// acknowledgement, after which GPT-Live begins a search (a Responses
// delegation) that ends search ms
// of stream later, its timeline going on as the stream does, and then says
// the rest; with search -1 the search never ends and GPT-Live says no more.
// Before its first word it sends events, server events as they are. With
// wake, GPT-Live answers the question's wake word as it hears it begin, with
// one word on a timeline of its own ("Yep."), as it did through the D23 run of
// 2026-12-15; and its answer begins delay ms after the question's audio ends
// as the stream counts it: once the stream has gone the question's length and
// then delay ms past where it stood when GPT-Live heard the question begin,
// whenever the question's audio ended on the wall clock; or once the answer
// before it has been said, when that is later.
type liveAnswer struct {
	words, late, reset int
	pause, resume      map[int]int
	ack, search        int
	events             []map[string]any
	wake               bool
	delay              int
}

// plainAnswer is an answer of n words, none late, no run reset.
func plainAnswer(n int) *liveAnswer { return &liveAnswer{words: n, late: -1, reset: -1} }

// speakAnswers plays GPT-Live on conn: it streams, and once a question's
// audio has come and stopped, it answers with answerFor's answer to it (none
// when nil), as liveAnswer says. It says one answer at a time, as GPT-Live
// does: an answer begins once the one before it has been said, so two
// answers' words never interleave on the wire. It reports each question heard
// on heard, and closes closed when the client sends session.close, or ends
// the connection, as the adapter does when its close's write and
// acknowledgement outlast their 500 ms (closeWait); either stops any answer
// it is speaking.
func speakAnswers(t *testing.T, conn *gptlivetest.Conn, answerFor func(question int) *liveAnswer, heard chan<- int, closed chan<- struct{}) {
	speakAnswersSeeing(t, conn, answerFor, heard, closed, nil)
}

// speakAnswersSeeing is speakAnswers that gives seen, when set, each client event it takes, in
// order.
func speakAnswersSeeing(t *testing.T, conn *gptlivetest.Conn, answerFor func(question int) *liveAnswer, heard chan<- int, closed chan<- struct{}, seen func(gptlivetest.ClientEvent)) {
	inQuestion, questions, id := false, 0, 0
	slot := int64(1000)
	stop := make(chan struct{})
	ears := &questionEars{began: map[int]int64{}, heard: map[int]int{}}
	said := make(chan struct{}) // closed once the last answer begun has been said
	close(said)
	for {
		var event gptlivetest.ClientEvent
		select {
		case event = <-conn.Events():
		case <-conn.Done():
			close(stop)
			close(closed)
			return
		}
		if seen != nil {
			seen(event)
		}
		switch event.Type {
		case gptlivetest.SessionClose:
			close(stop)
			conn.SessionClosed()
			close(closed)
			return
		case gptlivetest.SessionAudioAppend:
			raw, _ := base64.StdEncoding.DecodeString(event.Audio)
			sound := strings.Trim(string(raw), "\x00") != ""
			switch {
			case sound && !inQuestion:
				inQuestion = true
				ears.begin(questions+1, conn.PrimarySamples())
				if a := answerFor(questions + 1); a != nil && a.wake {
					slot += 5000
					conn.OutputTranscriptAt(fmt.Sprintf(" w%d", id), slot, slot+200, fmt.Sprintf("event_%d", id))
					pcm := make([]int16, 2400)
					for j := range 480 {
						pcm[j] = int16(3000+10*id) * int16(1-2*(j%2))
					}
					conn.QueueAudio(pcm)
					id++
					slot += 100
				}
			case !sound && inQuestion:
				inQuestion = false
				questions++
				heard <- questions
				answer := answerFor(questions)
				if answer == nil {
					continue
				}
				first := id
				id += answer.words
				slot += 10000
				from := slot
				slot += int64(answer.words)*100 + int64(max(answer.search, 0)) + int64(answer.delay)
				question, before, done := questions, said, make(chan struct{})
				said = done
				go func() {
					defer close(done)
					select {
					case <-before:
					case <-stop:
						return
					}
					speakAnswer(speakerTB{t}, conn, answer, first, from, stop, ears, question)
				}()
			}
			if inQuestion {
				ears.hear(questions+1, len(raw)/2)
			}
		}
	}
}

// questionEars keeps, by each question's number, the stream's count when GPT-Live's test server
// heard the question's first sound, and how many samples of its audio it has heard from then to
// its end; and wakes each answer waiting on an amount of it (liveAnswer's resume).
type questionEars struct {
	mu    sync.Mutex
	began map[int]int64
	heard map[int]int
	waits []questionEarWait
}

type questionEarWait struct {
	question, samples int
	ch                chan struct{}
}

// begin notes that question's first sound was heard when the stream's count was at.
func (e *questionEars) begin(question int, at int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.began[question] = at
}

// ended is where question's audio ends as the stream counts it: where the stream stood when its
// first sound was heard, and its length on from there.
func (e *questionEars) ended(question int) int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.began[question] + int64(e.heard[question])
}

// hear notes samples more of question's audio, and wakes the waits it fulfils.
func (e *questionEars) hear(question, samples int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.heard[question] += samples
	kept := e.waits[:0]
	for _, w := range e.waits {
		if e.heard[w.question] >= w.samples {
			close(w.ch)
			continue
		}
		kept = append(kept, w)
	}
	e.waits = kept
}

// after is a channel closed once the server has heard samples of question's audio.
func (e *questionEars) after(question, samples int) <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	ch := make(chan struct{})
	if e.heard[question] >= samples {
		close(ch)
		return ch
	}
	e.waits = append(e.waits, questionEarWait{question: question, samples: samples, ch: ch})
	return ch
}

// speakerTB is a fake speaker's t: a wait that fails, as one does once the
// session closes under it, ends the speaker and not the test.
type speakerTB struct{ testing.TB }

func (speakerTB) Fatalf(string, ...any) { runtime.Goexit() }

// speakAnswer says a, the answer to question, its first word's id first, from the timeline's slot
// on, until stop; ears is what GPT-Live has heard of the questions.
func speakAnswer(t testing.TB, conn *gptlivetest.Conn, a *liveAnswer, first int, slot int64, stop <-chan struct{}, ears *questionEars, question int) {
	for _, e := range a.events {
		conn.Send(e)
	}
	if a.delay > 0 { // the stream's zeros meanwhile, with nothing queued that would hold back audio sent sooner
		if !conn.WaitPrimaryBefore(ears.ended(question)+int64(a.delay)*24, stop) {
			return
		}
		slot += int64(a.delay)
	}
	for i := range a.words {
		select {
		case <-stop:
			return
		default:
		}
		if a.ack > 0 && i == a.ack {
			id := fmt.Sprintf("deleg_%d", first)
			conn.DelegationCreated(id, "resp_"+id)
			if a.search < 0 {
				return
			}
			conn.QueueAudio(make([]int16, a.search*24))
			if !conn.WaitSentBefore(t, stop) { // the client ended the session: no answer comes
				return
			}
			conn.ResponseCompleted(id)
			slot += int64(a.search)
		}
		id := first + i
		if i == a.reset {
			slot -= 5000
		}
		conn.OutputTranscriptAt(fmt.Sprintf(" w%d", id), slot, slot+200, fmt.Sprintf("event_%d", id))
		slot += 100
		var pcm []int16
		if i == a.late {
			pcm = make([]int16, 2400*24)
			for j := 1200 * 24; j < 1220*24; j++ {
				pcm[j] = 1500 * int16(1-2*(j%2)) // fakeListen hears "w-150", no word of the transcript
			}
		}
		amp := int16(3000 + 10*id)
		for j := range 480 {
			pcm = append(pcm, amp*int16(1-2*(j%2)))
		}
		pcm = append(pcm, make([]int16, 1920+a.pause[i]*24)...)
		conn.QueueAudio(pcm)
		if !conn.WaitSentBefore(t, stop) {
			return
		}
		if ms, ok := a.resume[i]; ok {
			select {
			case <-ears.after(question+1, ms*24):
			case <-stop:
				return
			}
		}
	}
}

// streamLive starts conn's stream, at speed times real time, a quarter of a feed frame from now,
// the instant the instrument's feed starts. A feed's frames, and the tap's, come at multiples of
// 5 ms of real time from that instant, and the deltas then never do: an instant of a
// testing/synctest bubble that held both a delta and a frame would let the order of two
// goroutines decide whether the instrument read the delta's samples, or the fake its frame, first.
func streamLive(t *testing.T, conn *gptlivetest.Conn, speed int) {
	t.Helper()
	time.Sleep(timelineFeedDuration / 4 / time.Duration(speed))
	conn.StreamEvery(t, gptlivetest.StreamDelta/time.Duration(speed))
}

// liveRun runs the instrument against GPT-Live's test server, which answers as answerFor says,
// liveSpeed times as fast as real time, and returns its exit code, its report and the questions
// the server heard. It serves each session the run opens, a new one after a short end included:
// answerFor numbers the questions across them, from 1. After a session closes it waits, within
// the run's 90 s, for the next session or the run's end, its analysis included, however long
// that takes (the review of PR #277, round 2). Call it in a testing/synctest bubble, which o
// and deepgram were made in: the clock is the bubble's, so nothing but the run decides when a
// part of it acts.
func liveRun(t *testing.T, o *timelineOptions, deepgram *fakeListen, answerFor func(int) *liveAnswer) (code int, report string, heard int) {
	t.Helper()
	server := gptlivetest.NewMemServer(t)
	var stdout, stderr strings.Builder
	o.playRate = timelineQuestionRate * liveSpeed
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		code = runTimeline(t.Context(), o, fakeLiveBackends(server, deepgram, liveSpeed), &stdout, &stderr)
	}()
	questions := make(chan int, 256)
	deadlineAt := time.Now().Add(90 * time.Second)
	deadline := time.After(time.Until(deadlineAt))
	for first := true; ; first = false {
		var conn *gptlivetest.Conn
		if first {
			conn = server.Connection(t)
		} else if conn = server.ConnectionBefore(t, finished, time.Until(deadlineAt)); conn == nil {
			break
		}
		conn.Start(t)
		conn.Expect(t, gptlivetest.SessionUnmute)
		streamLive(t, conn, liveSpeed)
		closed, before := make(chan struct{}), len(questions)
		go speakAnswers(t, conn, func(q int) *liveAnswer { return answerFor(before + q) }, questions, closed)
		select {
		case <-closed:
			continue
		case <-finished:
		case <-deadline:
			t.Fatal("the run did not end")
		}
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("the run ended without closing its session")
		}
		break
	}
	<-finished
	return code, stdout.String() + stderr.String(), len(questions)
}

// liveOptions are a live run's options for the tests: the questions, -once, the status
// always paused, and the real pacing but for the answer timeout.
func liveOptions(t *testing.T, questions string) *timelineOptions {
	o := &timelineOptions{
		questions: questions, once: true,
		quietAfter: 5 * time.Second, backAfter: 2 * time.Second, interruptAfter: 4 * time.Second,
		answerTimeout: 10 * time.Second, statusEvery: 100 * time.Millisecond, searchWait: 90 * time.Second, streamStall: 10 * time.Second,
	}
	o.statusURL, o.statusClient = statusServer(t, new(atomic.Bool))
	return o
}

// verdictOfOneAnswer runs one question over GPT-Live's test server, answered as answer says, and
// fails if the report lacks want.
func verdictOfOneAnswer(t *testing.T, question string, answer *liveAnswer, want string) {
	t.Helper()
	dir := writeQuestions(t, []string{question}, 400)
	writeTone(t, filepath.Join(dir, timelineInterruptName), 400)
	_, report, _ := liveRun(t, liveOptions(t, dir), newFakeListen(t), func(q int) *liveAnswer {
		if q == 1 {
			return answer
		}
		return nil
	})
	if !strings.Contains(report, want) {
		t.Errorf("the report lacks %q:\n%s", want, report)
	}
}

// TestAKindWith99MeasuredWordsIsUnknown fails if, over GPT-Live's test server and a fake
// Deepgram, a kind with 99 measured words is not UNKNOWN naming the kind (D22).
func TestAKindWith99MeasuredWordsIsUnknown(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		verdictOfOneAnswer(t, "1-list.wav", plainAnswer(100), "\nUNKNOWN: measured words by kind: list 99; each kind needs 100\n")
	})
}

// TestAWebWordOutsideItsWindowFails fails if one measured word of a web answer outside its window
// does not FAIL the run naming web (D22).
func TestAWebWordOutsideItsWindowFails(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		verdictOfOneAnswer(t, "1-web.wav", &liveAnswer{words: 102, late: 50, reset: -1}, "\nFAIL: 1 of the measured words lie outside their windows (web 1)\n")
	})
}

// unknownTail is an answer whose last 3 words are unknown: from word 101 a new run starts while
// the answer is loud. They are 3 of its 103 measured words.
func unknownTail() *liveAnswer { return &liveAnswer{words: 104, late: -1, reset: 101} }

// TestUnknownWordsInBargeAreNotBounded fails if 3% of a barge answer's measured words unknown
// does not pass: barge's unknown words are reported and not bounded (D22).
func TestUnknownWordsInBargeAreNotBounded(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		verdictOfOneAnswer(t, "1-barge.wav", unknownTail(), "every measured word lies inside its window; barge 103 measured, 3 unknown\n")
	})
}

// TestUnknownWordsInExplainAreBounded fails if 3% of an explain answer's measured words unknown
// does not make the run UNKNOWN naming explain (D22).
func TestUnknownWordsInExplainAreBounded(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		verdictOfOneAnswer(t, "1-explain.wav", unknownTail(), "\nUNKNOWN: unknown words by kind: explain 3 of 103, more than 2%\n")
	})
}

// questionsKept reads questions.jsonl.
func questionsKept(t *testing.T, dir string) []timelineQuestionLine {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, timelineQuestionsFile))
	if err != nil {
		t.Fatal(err)
	}
	var lines []timelineQuestionLine
	for _, raw := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var line timelineQuestionLine
		if err := json.Unmarshal(raw, &line); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, line)
	}
	return lines
}

// keptLoud is the kept primary.pcm's loud 20 ms frames' starts, in samples.
func keptLoud(t *testing.T, dir string) []int64 {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "primary.pcm"))
	if err != nil {
		t.Fatal(err)
	}
	var starts []int64
	for f := 0; 2*(f+1)*timelineFrame <= len(data); f++ {
		for i := f * timelineFrame; i < (f+1)*timelineFrame; i++ {
			if v := int16(binary.LittleEndian.Uint16(data[2*i:])); v >= timelineLoudPeak || v <= -timelineLoudPeak {
				starts = append(starts, int64(f*timelineFrame))
				break
			}
		}
	}
	return starts
}

// firstLoudFrom is the start of the first of loud's frames (keptLoud) at or after at. A stream
// with none there fails t, as a check that finds no answer there does, where indexing past loud
// panicked and ended the package's run with every test in it.
func firstLoudFrom(t *testing.T, loud []int64, at int64) int64 {
	t.Helper()
	i := sort.Search(len(loud), func(i int) bool { return loud[i] >= at })
	if i == len(loud) {
		t.Fatalf("the kept stream has no loud frame at or after %.0f ms", float64(at)/timelinePerMS)
	}
	return loud[i]
}

// lastLoudEnd is the end of the last of loud's frames (keptLoud) before at. A stream with none
// before it fails t (firstLoudFrom).
func lastLoudEnd(t *testing.T, loud []int64, at int64) int64 {
	t.Helper()
	i := sort.Search(len(loud), func(i int) bool { return loud[i] >= at }) - 1
	if i < 0 {
		t.Fatalf("the kept stream has no loud frame before %.0f ms", float64(at)/timelinePerMS)
	}
	return loud[i] + timelineFrame
}

// keptAnswerAudio is each kept question's answer audio, in samples, as the report counts it:
// from the first loud frame at or after the question's start to the end of the last before the
// next question's.
func keptAnswerAudio(t *testing.T, dir string) []int64 {
	t.Helper()
	loud, questions := keptLoud(t, dir), questionsKept(t, dir)
	out := make([]int64, len(questions))
	for i, q := range questions {
		end := int64(math.MaxInt64)
		if i+1 < len(questions) {
			end = questions[i+1].N
		}
		from := sort.Search(len(loud), func(k int) bool { return loud[k] >= q.N })
		to := sort.Search(len(loud), func(k int) bool { return loud[k] >= end })
		if to > from {
			out[i] = loud[to-1] + timelineFrame - loud[from]
		}
	}
	return out
}

// keptAmp is the amplitude of the kept primary.pcm's frame that starts at sample at: the largest
// magnitude in it, which names a fake answer's word (3000 + 10*id).
func keptAmp(t *testing.T, dir string, at int64) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "primary.pcm"))
	if err != nil {
		t.Fatal(err)
	}
	amp := 0
	for i := at; i < at+timelineFrame && 2*i+2 <= int64(len(data)); i++ {
		v := int(int16(binary.LittleEndian.Uint16(data[2*i:])))
		amp = max(amp, v, -v)
	}
	return amp
}

// TestTheQuestionsArePacedByKind fails if, over GPT-Live's test server with -once: a back
// question does not start 2,000 +- 100 ms after the previous answer's last loud frame; one
// whose predecessor turns loud again while it plays is not recorded as barge; interrupt.wav does
// not start 4,000 +- 100 ms after a barge answer's first loud frame; questions.jsonl does not
// record each question's kind and start and the interrupt's; or the run asks a question twice
// or goes on past its last answer.
func TestTheQuestionsArePacedByKind(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		dir := writeQuestions(t, []string{"1-list.wav", "2-back.wav", "3-list.wav", "4-back.wav", "5-barge.wav"}, 1000)
		writeTone(t, filepath.Join(dir, timelineInterruptName), 400)
		out := filepath.Join(t.TempDir(), "run")
		o := liveOptions(t, dir)
		o.out, o.keep = out, true
		answers := map[int]*liveAnswer{
			1: plainAnswer(5),
			2: plainAnswer(5),
			// A pause inside the answer that ends 700 ms into the back question's 1 s clip: the back
			// question starts once the answer has had 2 s of quiet, the answer goes on once GPT-Live
			// has heard 700 ms of the clip, and the back question's own answer waits for it. So the
			// resumed words come after the back question began and before any word of the next
			// answer, as D18 must see them to keep them in the answer's run.
			3: {words: 10, late: -1, reset: -1, resume: map[int]int{4: 700}},
			4: plainAnswer(3),
			// The barge answer begins 1,000 ms after its clip on the stream: once the stream has gone
			// 2,000 ms past where it stood when GPT-Live heard the clip begin, so that its first loud
			// frame lies past the check's 1,500 ms below.
			5: {words: 60, late: -1, reset: -1, delay: 1000},
		}
		_, report, heard := liveRun(t, o, newFakeListen(t), func(q int) *liveAnswer { return answers[q] })
		if heard != 6 {
			t.Fatalf("the server heard %d questions, want 6: five and interrupt.wav\n%s", heard, report)
		}
		kept := questionsKept(t, out)
		loud := keptLoud(t, out)
		var names, kinds []string
		for _, q := range kept {
			names, kinds = append(names, q.Name), append(kinds, q.Kind)
		}
		if !slices.Equal(names, []string{"1-list.wav", "2-back.wav", "3-list.wav", "4-back.wav", "5-barge.wav"}) || !slices.Equal(kinds, []string{"list", "back", "list", "barge", "barge"}) {
			t.Fatalf("questions.jsonl names %v of kinds %v; want each question once, 4-back.wav recorded as barge", names, kinds)
		}
		lastLoudBefore := func(at int64) int64 { return lastLoudEnd(t, loud, at) }
		firstLoudAfter := func(at int64) int64 { return firstLoudFrom(t, loud, at) }
		within := func(got, wantMS int64) bool {
			return got >= wantMS*timelinePerMS && got <= (wantMS+paceSlack)*timelinePerMS
		}
		if gap := kept[1].N - lastLoudBefore(kept[1].N); !within(gap, 2000) {
			t.Errorf("2-back.wav started %.0f ms after the answer before it, want 2000 to %d", float64(gap)/timelinePerMS, 2000+paceSlack)
		}
		if gap := kept[3].N - lastLoudBefore(kept[3].N); !within(gap, 2000) {
			t.Errorf("4-back.wav started %.0f ms after the answer's last loud frame before it, want 2000 to %d", float64(gap)/timelinePerMS, 2000+paceSlack)
		}
		if kept[4].Interrupt == nil {
			t.Fatal("questions.jsonl records no interrupt for 5-barge.wav")
		}
		// An answer is the audio after its question's 1,000 ms clip (the reply to a wake word is not
		// one); this one begins 1,000 ms after it.
		if gap := *kept[4].Interrupt - firstLoudAfter(kept[4].N+1500*timelinePerMS); !within(gap, 4000) {
			t.Errorf("interrupt.wav started %.0f ms after the barge answer's first loud frame, want 4000 to %d", float64(gap)/timelinePerMS, 4000+paceSlack)
		}
		if gap := kept[2].N - lastLoudBefore(kept[2].N); gap < 5000*timelinePerMS {
			t.Errorf("3-list.wav started %.0f ms after the answer before it, want 5000 or more", float64(gap)/timelinePerMS)
		}
		if n := kept[0].Interrupt; n != nil {
			t.Errorf("1-list.wav has an interrupt at %d", *n)
		}
	})
}

// TestABackQuestionWhosePredecessorResumesAfterItIsBarge fails if a back question whose
// predecessor's answer goes on after the back question's clip has ended, in the same run of
// transcript (D18: a run is one answer), is not recorded as barge (D23). A reviewer's reproduction on PR
// #275, round 1: the answer paused 3.5 s, the back clip played 2 s into the pause and ended
// before the answer went on, and the question stayed back.
func TestABackQuestionWhosePredecessorResumesAfterItIsBarge(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "run")
		o := liveOptions(t, writeQuestions(t, []string{"1-list.wav", "2-back.wav"}, 400))
		o.out, o.keep = out, true
		resuming := &liveAnswer{words: 10, late: -1, reset: -1, pause: map[int]int{4: 3500}}
		_, report, _ := liveRun(t, o, newFakeListen(t), func(q int) *liveAnswer {
			if q == 1 {
				return resuming
			}
			return nil
		})
		kept := questionsKept(t, out)
		if len(kept) != 2 {
			t.Fatalf("questions.jsonl holds %+v, want two questions\n%s", kept, report)
		}
		// The control the case needs: the answer went on only after the 400 ms clip had ended.
		loud := keptLoud(t, out)
		resumed := firstLoudFrom(t, loud, kept[1].N)
		if resumed < kept[1].N+600*timelinePerMS {
			t.Fatalf("the answer went on %.0f ms after the back clip started, within it; the case needs it after the clip", float64(resumed-kept[1].N)/timelinePerMS)
		}
		if kept[1].Kind != kindBarge {
			t.Fatalf("2-back.wav, whose predecessor went on %.0f ms after it started, is recorded as %s, want barge\n%s", float64(resumed-kept[1].N)/timelinePerMS, kept[1].Kind, report)
		}
	})
}

// TestOnlyTimedTextContinuingTheAnswerMakesABackQuestionBarge fails if audio after a back clip
// counts as its predecessor going on when the text it follows has no times: D18's runs keep such
// a fragment in the run before it, so its run shows nothing of whose answer it is, and the
// question must stay back, whose unknown words are bounded. A reviewer's reproduction on PR #275, round
// 2: an untimed first fragment of a new answer made the back question barge. The controls: the
// same fragment timed as a new answer stays back; timed as the predecessor's next slot it is
// barge.
func TestOnlyTimedTextContinuingTheAnswerMakesABackQuestionBarge(t *testing.T) {
	pcm := make([]int16, synthDelta)
	for i := range pcm {
		pcm[i] = 2000
	}
	for _, tc := range []struct {
		name           string
		startMS, endMS *int64
		barge          bool
	}{
		{"untimed", nil, nil, false},
		{"timed as a new answer", int64Ptr(5000), int64Ptr(5200), false},
		{"timed as the predecessor's next slot", int64Ptr(200), int64Ptr(400), true},
	} {
		r := &timelineRecorder{timelineTrace: timelineTrace{
			fragments: []gptlive.Fragment{
				{Text: " previous", StartMS: int64Ptr(0), EndMS: int64Ptr(200), EventID: "previous", N: 0},
				{Text: " next", StartMS: tc.startMS, EndMS: tc.endMS, EventID: "next", N: 96000},
				{Text: " answer", StartMS: int64Ptr(5200), EndMS: int64Ptr(5400), EventID: "answer", N: 98400},
			},
			deltas: []timelineDelta{timelineDeltaOf(96000, int16Bytes(pcm))},
		}}
		// The back clip is [72000, 81600), 3,000 to 3,400 ms; the audio starts at 4,000 ms.
		if got := r.resumed(72000, 81600); got != tc.barge {
			t.Errorf("%s: resumed %v, want %v", tc.name, got, tc.barge)
		}
	}
}

// TestAnUntimedNewAnswerKeepsItsBackQuestionsBound fails if back answers whose first fragments
// have no times are made barge, which takes their unknown words out of the 2% bound and turns the
// run's UNKNOWN into a PASS. A reviewer's reproduction on PR #275, round 2: questions 2, 4, 6 and 8 back,
// words 30, 90, 150 and 210 with no times; four promotions, and the 116 unknown words passed as
// barge. The control: with every time kept, no question is promoted and the run passes.
func TestAnUntimedNewAnswerKeepsItsBackQuestionsBound(t *testing.T) {
	runParallel(t)
	for _, untimed := range []bool{false, true} {
		b := synthAnswers()
		question := 0
		for i := range b.steps {
			if b.steps[i].question != "" {
				if question++; question%2 == 0 {
					b.steps[i].question = fmt.Sprintf("q%d-back.wav", question)
				}
			}
		}
		if untimed {
			for _, id := range []int{30, 90, 150, 210} {
				e := b.steps[b.transcriptStep(t, id)].trace
				e.StartMS, e.EndMS = nil, nil
			}
		}
		r := recordSynth(t, b)
		strict := analyseTimeline(t.Context(), &r.timelineTrace, newFakeListen(t).client(), &timelineOptions{})
		promoted := 0
		for _, q := range r.questions {
			if q.kind == kindBack && r.resumed(q.start, q.start+400*timelinePerMS) {
				promoted++
			}
		}
		switch {
		case promoted != 0:
			t.Errorf("untimed %v: %d back questions promoted to barge, want none", untimed, promoted)
		case untimed && !strings.HasPrefix(strict.verdict, "UNKNOWN: unknown words by kind: back"):
			t.Errorf("untimed: verdict %q, want UNKNOWN for back's unknown words", strict.verdict)
		case !untimed && !strings.HasPrefix(strict.verdict, "PASS"):
			t.Errorf("control: verdict %q, want PASS", strict.verdict)
		}
	}
}

// TestScoringKeepsTheLiveRunsRefusal fails if a run that stopped because the recorder left pause,
// kept with -keep, does not read UNKNOWN for that reason under -score: the kept files of a run cut
// short look like a shorter run.
func TestScoringKeepsTheLiveRunsRefusal(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		server, deepgram := gptlivetest.NewMemServer(t), newFakeListen(t)
		active := new(atomic.Bool)
		out := filepath.Join(t.TempDir(), "run")
		o := &timelineOptions{
			questions: writeQuestions(t, listQuestions(3), 400), minutes: 10, out: out, keep: true,
			quietAfter: 400 * time.Millisecond, answerTimeout: 5 * time.Second, statusEvery: 100 * time.Millisecond,
		}
		o.statusURL, o.statusClient = statusServer(t, active)
		var stdout, stderr strings.Builder
		done := make(chan int, 1)
		go func() { done <- runTimeline(t.Context(), o, fakeLiveBackends(server, deepgram, 1), &stdout, &stderr) }()
		conn := server.Connection(t)
		conn.Start(t)
		streamLive(t, conn, 1)
		heard, closed := make(chan int, 8), make(chan struct{})
		go speakAnswers(t, conn, func(int) *liveAnswer { return plainAnswer(8) }, heard, closed)
		<-heard
		active.Store(true)
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("the session stayed open after the unit left pause")
		}
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the run did not end")
		}
		live := stdout.String()
		if !strings.Contains(live, "UNKNOWN: refusing to run while recording") {
			t.Fatalf("live run: %q, want UNKNOWN for the recorder", live)
		}
		stdout.Reset()
		code := scoreTimeline(t.Context(), &timelineOptions{score: out}, deepgram.client(), &stdout, &stderr)
		if last := lastLine(stdout.String()); code != 1 || !strings.HasPrefix(last, "UNKNOWN: refusing to run while recording") {
			t.Fatalf("-score of the kept run: exit %d, verdict %q; want 1 and the live run's refusal", code, last)
		}
	})
}

// TestALateRefusalOrInterruptIsKeptWithTheRun fails if a refusal of the recorder's status, or an
// interrupt, that comes while the analysis asks Deepgram, after the recorder closed, makes the
// live run UNKNOWN but leaves run-end.json saying the run ended normally, so that -score of the
// kept run passes. A reviewer's reproduction on PR #275, round 3 (TestReviewR3LateStopPersists): the
// recorder takes synthAnswers' trace, and at the analysis's first request to Deepgram the status
// reads a meeting, or the run is interrupted. The controls: a normal end passes live and under
// -score; a refusal before the analysis is UNKNOWN in both.
func TestALateRefusalOrInterruptIsKeptWithTheRun(t *testing.T) {
	runParallel(t)
	for _, stop := range []string{"normal", "refusal before the analysis", "refusal during the analysis", "interrupt during the analysis"} {
		t.Run(stop, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server, deepgram := gptlivetest.NewMemServer(t), newFakeListen(t)
				status := newStatusRig(t, 0)
				out := filepath.Join(t.TempDir(), "run")
				o := liveOptions(t, writeQuestions(t, listQuestions(1), 20))
				o.out, o.keep, o.statusURL, o.statusClient, o.statusEvery = out, true, status.url, status.client, 10*time.Millisecond
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				backends := fakeLiveBackends(server, deepgram, 1)
				live := backends.voice
				traced := make(chan func(gptlive.TraceEvent), 1)
				backends.voice = func(trace func(gptlive.TraceEvent)) (voice.Voice, error) {
					traced <- trace
					// The recorder takes synthAnswers' trace alone, not the test socket's stream.
					return live(func(gptlive.TraceEvent) {})
				}
				if strings.HasSuffix(stop, "during the analysis") {
					backends.deepgram.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						data, err := os.ReadFile(filepath.Join(out, "run-end.json"))
						if err != nil {
							return nil, fmt.Errorf("the analysis began before run-end.json was written: %w", err)
						}
						// While the status reads go on, the record must not claim to be final.
						if !bytes.Contains(data, []byte(`"final":false`)) {
							t.Errorf("run-end.json during the analysis is %s, want it provisional", bytes.TrimSpace(data))
						}
						if strings.HasPrefix(stop, "refusal") {
							status.meetingStarts()
						} else {
							cancel()
						}
						select {
						case <-req.Context().Done():
							return nil, req.Context().Err()
						case <-time.After(3 * time.Second):
							return nil, errors.New("the stop never cancelled the analysis")
						}
					})}
				}
				var stdout, stderr strings.Builder
				done := make(chan int, 1)
				go func() { done <- runTimeline(ctx, o, backends, &stdout, &stderr) }()
				conn := server.Connection(t)
				conn.Start(t)
				conn.Expect(t, gptlivetest.SessionUnmute)
				streamLive(t, conn, 1)
				trace := <-traced
				fed := make(chan struct{})
				go func() {
					defer close(fed)
					// The trace comes once the question's audio has stopped, as an answer does:
					// after the run has read where the question ended.
					heard, injected := false, false
					for event := range conn.Events() {
						switch event.Type {
						case gptlivetest.SessionAudioAppend:
							raw, _ := base64.StdEncoding.DecodeString(event.Audio)
							sound := strings.Trim(string(raw), "\x00") != ""
							if !injected && heard && !sound {
								injected = true
								for _, step := range synthAnswers().steps {
									if step.trace != nil {
										trace(*step.trace)
									}
								}
							}
							heard = heard || sound
						case gptlivetest.SessionClose:
							if stop == "refusal before the analysis" {
								status.meetingStarts()
							}
							conn.SessionClosed()
							return
						}
					}
				}()
				var code int
				select {
				case code = <-done:
				case <-time.After(10 * time.Second):
					t.Fatal("the run did not end")
				}
				<-fed
				verdict := lastLine(stdout.String())
				end, err := os.ReadFile(filepath.Join(out, "run-end.json"))
				if err != nil {
					t.Fatal(err)
				}
				stdout.Reset()
				rescored := scoreTimeline(t.Context(), &timelineOptions{score: out}, deepgram.client(), &stdout, &stderr)
				again := lastLine(stdout.String())
				t.Logf("live exit %d: %s; run-end.json %s; -score exit %d: %s", code, verdict, bytes.TrimSpace(end), rescored, again)
				switch {
				case stop == "normal" && (code != 0 || rescored != 0):
					t.Fatalf("control: a normal end: live exit %d, -score exit %d; want 0 and 0", code, rescored)
				case stop != "normal" && (code != 1 || !strings.HasPrefix(verdict, "UNKNOWN: ")):
					t.Fatalf("control: the live run that stopped reads %q, exit %d; want UNKNOWN", verdict, code)
				case stop != "normal" && (rescored != 1 || again != verdict):
					t.Fatalf("-score of the kept run that stopped: exit %d, %q; want 1 and the live run's %q", rescored, again, verdict)
				}
			})
		})
	}
}

// TestARunEndNotMarkedFinalIsUnknown fails if -score gives any verdict but UNKNOWN for a kept run
// whose run-end.json is not marked final: the live run wrote it when its recorder closed and
// stopped before its last status read could rewrite it, so the run says nothing about its clock
// or its windows. A reviewer's reproduction on PR #275, round 4 (TestReviewR4StandaloneAndUnfinished):
// a run whose adapter left the first 100 ms out of its count FAILed on its clock with the record
// provisional. The controls: each record marked final keeps its verdict, PASS, the clock's FAIL,
// and the FAIL of a word outside its window (lateWordRun).
func TestARunEndNotMarkedFinalIsUnknown(t *testing.T) {
	runParallel(t)
	clockFault := synthAnswers()
	for i := range clockFault.steps {
		if e := clockFault.steps[i].trace; e != nil {
			shifted := *e
			shifted.N = max(0, e.N-synthDelta)
			clockFault.steps[i].trace = &shifted
		}
	}
	const notFinal = "UNKNOWN: the kept run's run-end.json is not final"
	for _, run := range []struct {
		name, dir, final string
	}{
		{"a correct adapter", recordSynth(t, synthAnswers()).dir, "PASS"},
		{"an adapter that left 100 ms out of its count", recordSynth(t, clockFault).dir, "FAIL: the adapter's clock is not the primary stream's"},
		{"a word outside its window", recordSynth(t, lateWordRun()).dir, "FAIL: 1 of the measured words lie outside their windows"},
	} {
		for _, tc := range []struct{ record, want string }{
			{`{"stopped":"","final":true}`, run.final},
			{`{"stopped":"","final":false}`, notFinal},
			{`{"stopped":""}`, notFinal},
		} {
			if err := os.WriteFile(filepath.Join(run.dir, "run-end.json"), []byte(tc.record), 0o600); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr strings.Builder
			code := scoreTimeline(t.Context(), &timelineOptions{score: run.dir}, newFakeListen(t).client(), &stdout, &stderr)
			wantCode := 1
			if tc.want == "PASS" {
				wantCode = 0
			}
			if last := lastLine(stdout.String()); code != wantCode || !strings.HasPrefix(last, tc.want) {
				t.Errorf("%s, run-end.json %s: exit %d, %q; want %d and %s", run.name, tc.record, code, last, wantCode, tc.want)
			}
		}
	}
}

// TestTheTimelinePlaysEachQuestionAndKeepsTheStream fails if the command,
// against GPT-Live's test server, does not unmute the session, play each
// question into its input in real time, the next once the answer has had
// quietAfter with no loud frame, stop once -minutes of answer audio were
// measured, close its session, and keep the primary stream, the transcript
// deltas, the questions asked, Deepgram's answers and windows.jsonl under
// -out with -keep; or if a correct adapter's clock FAILs it. Its few words
// make it UNKNOWN. quietAfter is 2.1 s, past Z, so each answer is a speech of
// its own. The answer audio it expects is the kept stream's, as the report's
// is, and so are how many questions the -minutes stop asks. Each answer is 8
// words in one region, 7 of them measured, 0.72 s, and two of them hold the
// 1.2 s asked for.
func TestTheTimelinePlaysEachQuestionAndKeepsTheStream(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "run")
		o := liveOptions(t, writeQuestions(t, listQuestions(3), 400))
		o.once, o.minutes, o.out, o.keep, o.quietAfter = false, 1.2/60, out, true, 2100*time.Millisecond
		code, report, heard := liveRun(t, o, newFakeListen(t), func(int) *liveAnswer { return plainAnswer(8) })
		audio := keptAnswerAudio(t, out)
		k, total := len(audio), int64(0)
		for _, a := range audio {
			total += a
		}
		if wanted := int64(1.2 * timelineRate); k == 0 || heard != k || total-audio[k-1] >= wanted || total < wanted {
			t.Fatalf("the server heard %d questions and the kept answers hold %v samples: the run stopped before or after the 1.2 s asked for", heard, audio)
		}
		for _, want := range []string{
			fmt.Sprintf("%d questions, %.1f s of answer audio", k, float64(total)/timelineRate),
			fmt.Sprintf("%d words measured in %d regions", 7*k, k),
			fmt.Sprintf("UNKNOWN: measured words by kind: list %d; each kind needs 100", 7*k),
			"kept in " + out,
		} {
			if !strings.Contains(report, want) {
				t.Errorf("the report lacks %q:\n%s", want, report)
			}
		}
		if code != 1 || strings.Contains(report, "\nFAIL") {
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
		if lines != 8*k {
			t.Fatalf("transcript.jsonl holds %d fragments, want %d", lines, 8*k)
		}
		if kept := questionsKept(t, out); kept[0].Name != "q1.wav" || kept[k-1].Kind != kindList {
			t.Fatalf("questions.jsonl holds %+v, want q1.wav on, list", kept)
		}
		if windows := readWindows(t, out); len(windows) != 7*k {
			t.Fatalf("windows.jsonl holds %d lines, want one per measured word, %d", len(windows), 7*k)
		}
		if _, err := os.Stat(filepath.Join(out, timelineRegionsFile)); err != nil {
			t.Fatalf("%s: %v", timelineRegionsFile, err)
		}
	})
}

// TestTheTimelineStopsWhenTheUnitLeavesPause fails if the command, once GET
// /api/status reads a session active, does not close its session and stop
// UNKNOWN, deleting -out, with no audio sent to Deepgram.
func TestTheTimelineStopsWhenTheUnitLeavesPause(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		server, deepgram := gptlivetest.NewMemServer(t), newFakeListen(t)
		active := new(atomic.Bool)
		out := filepath.Join(t.TempDir(), "run")
		o := &timelineOptions{
			questions: writeQuestions(t, listQuestions(3), 400), minutes: 10, out: out,
			quietAfter: 400 * time.Millisecond, answerTimeout: 5 * time.Second, statusEvery: 100 * time.Millisecond,
		}
		o.statusURL, o.statusClient = statusServer(t, active)
		var stdout, stderr strings.Builder
		done := make(chan int, 1)
		go func() { done <- runTimeline(t.Context(), o, fakeLiveBackends(server, deepgram, 1), &stdout, &stderr) }()
		conn := server.Connection(t)
		conn.Start(t)
		streamLive(t, conn, 1)
		heard, closed := make(chan int, 8), make(chan struct{})
		go speakAnswers(t, conn, func(int) *liveAnswer { return plainAnswer(8) }, heard, closed)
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
		if deepgram.requests() != 0 {
			t.Errorf("Deepgram was asked %d times after the unit left pause, want none", deepgram.requests())
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Fatalf("-out after the run: %v, want it deleted", err)
		}
	})
}

// TestTheTimelineRefusesWhileASessionIsActive fails if the command, while GET
// /api/status reads a session active, opens GPT-Live, creates -out or
// exits other than 1 with UNKNOWN.
func TestTheTimelineRefusesWhileASessionIsActive(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		server, deepgram := gptlivetest.NewMemServer(t), newFakeListen(t)
		active := new(atomic.Bool)
		active.Store(true)
		out := filepath.Join(t.TempDir(), "run")
		o := &timelineOptions{questions: writeQuestions(t, listQuestions(1), 400), minutes: 10, out: out}
		o.statusURL, o.statusClient = statusServer(t, active)
		var stdout, stderr strings.Builder
		code := runTimeline(t.Context(), o, fakeLiveBackends(server, deepgram, 1), &stdout, &stderr)
		server.RequireNoConnection(t, 300*time.Millisecond)
		if code != 1 || !strings.HasPrefix(stdout.String(), "UNKNOWN: refusing to run while recording") {
			t.Fatalf("exit %d with %q, want 1 and UNKNOWN", code, stdout.String())
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Fatalf("-out: %v, want it not created", err)
		}
	})
}

// TestAMeetingFoundAsTheRunEndsStopsIt fails if a status read in flight when
// the session ends normally, which then reads a session active, does not stop
// the run UNKNOWN before Deepgram is asked anything. A reviewer's reproduction on PR
// #272: the normal end took the stop first, the read's refusal was dropped,
// and the run uploaded a speech.
func TestAMeetingFoundAsTheRunEndsStopsIt(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		server, deepgram := gptlivetest.NewMemServer(t), newFakeListen(t)
		status := newStatusRig(t, 2) // the first read after the start's
		o := &timelineOptions{
			questions: writeQuestions(t, listQuestions(1), 400), minutes: 0.1 / 60, statusURL: status.url, statusClient: status.client,
			quietAfter: 300 * time.Millisecond, answerTimeout: 5 * time.Second, statusEvery: 50 * time.Millisecond,
		}
		var stdout, stderr strings.Builder
		done := make(chan int, 1)
		go func() { done <- runTimeline(t.Context(), o, fakeLiveBackends(server, deepgram, 1), &stdout, &stderr) }()
		conn := server.Connection(t)
		conn.Start(t)
		streamLive(t, conn, 1)
		heard, closed := make(chan int, 8), make(chan struct{})
		go speakAnswers(t, conn, func(int) *liveAnswer { return plainAnswer(2) }, heard, closed)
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
		// asks Deepgram meanwhile.
		for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if n := deepgram.requests(); n != 0 {
				t.Fatalf("Deepgram was asked %d times while a status read was still under way", n)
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
		if n := deepgram.requests(); n != 0 {
			t.Fatalf("Deepgram was asked %d times, want none: the status read found a meeting before the analysis", n)
		}
	})
}

// TestTheStatusIsReadWhileGPTLiveOpens fails if the run does not read the
// status every statusEvery while GPT-Live has not yet started the session,
// or if a meeting found then does not stop the open UNKNOWN, with no unmute
// and no question sent. A reviewer's reproduction on PR #272: no read in five
// intervals of a held start.
func TestTheStatusIsReadWhileGPTLiveOpens(t *testing.T) {
	runParallel(t)
	synctest.Test(t, func(t *testing.T) {
		server, deepgram := gptlivetest.NewMemServer(t), newFakeListen(t)
		status := newStatusRig(t, 0)
		o := &timelineOptions{
			questions: writeQuestions(t, listQuestions(1), 400), minutes: 10, statusURL: status.url, statusClient: status.client,
			quietAfter: 300 * time.Millisecond, answerTimeout: 5 * time.Second, statusEvery: 20 * time.Millisecond,
		}
		var stdout, stderr strings.Builder
		done := make(chan int, 1)
		go func() { done <- runTimeline(t.Context(), o, fakeLiveBackends(server, deepgram, 1), &stdout, &stderr) }()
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
	})
}

// TestTheTimelineDialsTheVoicesProvider fails if the instrument does not
// open GPT-Live as voice B does (newVoiceB: the provider voice.gptlive.model
// names, its credential, the model and voice.backend_model), or sends
// Deepgram's requests anywhere but the recorder's transcription provider,
// with its key as a Deepgram token.
func TestTheTimelineDialsTheVoicesProvider(t *testing.T) {
	const keyEnv = "EXAMPLE_LIVE_KEY"
	calls, url := startProviderSocket(t, "")
	cfg := deepgramProvider(url, "dg-1")
	cfg.Providers["office-live"] = config.Provider{API: config.APIOpenAI, URL: url + "/v1", Auth: config.ProviderAuth{Kind: config.AuthAPIKey, Env: keyEnv}}
	cfg.ProviderKeys[keyEnv] = "sk-1"
	cfg.Voice = config.Voice{Engine: config.VoiceEngineGPTLive, BackendModel: "gpt-backend-example", GPTLive: config.GPTLive{Model: "office-live/gpt-live-example"}}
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
	if _, err := b.deepgram.words(t.Context(), make([]byte, 4800)); err == nil {
		t.Fatal("the provider socket answered a transcription")
	}
	if call := takeSocketCall(t, calls); call.path != "/v1/listen" || call.auth != "Token dg-1" {
		t.Fatalf("Deepgram went to %q with Authorization %q; want the transcription provider's /v1/listen with its key as a token", call.path, call.auth)
	}
}

// TestTheTimelineSendsTheBackendSettingsTheEnvironmentNames fails if
// GHOST_WISPR_VOICE_GPTLIVE_REASONING_EFFORT and
// GHOST_WISPR_VOICE_GPTLIVE_SERVICE_TIER, read by the config loader
// measure gptlive-timeline and voice replay run (loadRuntimeConfig), do not
// reach the session.start the instrument sends as delegation.responses'
// reasoning.effort and service_tier. The control: with neither variable
// set, the start carries the defaults, low and auto.
func TestTheTimelineSendsTheBackendSettingsTheEnvironmentNames(t *testing.T) {
	for _, tc := range []struct {
		name, effort, tier, wantEffort, wantTier string
	}{
		{"set", "none", "priority", "none", "priority"},
		{"unset", "", "", "low", "auto"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(config.EnvPrefix+"VOICE_GPTLIVE_REASONING_EFFORT", tc.effort)
			t.Setenv(config.EnvPrefix+"VOICE_GPTLIVE_SERVICE_TIER", tc.tier)
			store, _, err := loadRuntimeConfig(filepath.Join(t.TempDir(), "ghost-wispr.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			const keyEnv = "EXAMPLE_LIVE_KEY"
			calls, url := startProviderSocket(t, "")
			cfg := deepgramProvider(url, "dg-1")
			cfg.Providers["office-live"] = config.Provider{API: config.APIOpenAI, URL: url + "/v1", Auth: config.ProviderAuth{Kind: config.AuthAPIKey, Env: keyEnv}}
			cfg.ProviderKeys[keyEnv] = "sk-1"
			cfg.Voice = store.Get().Voice
			cfg.Voice.GPTLive.Model, cfg.Voice.BackendModel = "office-live/gpt-live-example", "gpt-backend-example"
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
					Delegation struct {
						Responses struct {
							Reasoning struct {
								Effort string `json:"effort"`
							} `json:"reasoning"`
							ServiceTier string `json:"service_tier"`
						} `json:"responses"`
					} `json:"delegation"`
				} `json:"session"`
			}
			if err := json.Unmarshal(call.first, &start); err != nil {
				t.Fatalf("session.start %s: %v", call.first, err)
			}
			if r := start.Session.Delegation.Responses; r.Reasoning.Effort != tc.wantEffort || r.ServiceTier != tc.wantTier {
				t.Fatalf("the instrument started reasoning.effort %q, service_tier %q; want %q and %q: %s", r.Reasoning.Effort, r.ServiceTier, tc.wantEffort, tc.wantTier, call.first)
			}
		})
	}
}

func TestMeasureUsageNamesTheTimeline(t *testing.T) {
	if !strings.Contains(measureUsage, "ghost-wispr measure gptlive-timeline -questions DIR [-minutes 10 | -once] [-product [-burst | -input-buffer 250ms]] [-out DIR] [-keep] | -score DIR") {
		t.Fatalf("measureUsage does not name measure gptlive-timeline:\n%s", measureUsage)
	}
}

// TestRunbookSaysHowToMeasureGPTLiveWordTiming fails if docs/pi-setup.md does
// not say how to make the questions of each kind, how to run the measurement
// with the recorder's environment, how a web answer and a stalled session are
// waited for and kept, how to score a kept run, what the verdict asks of each
// kind, and where its report goes.
func TestRunbookSaysHowToMeasureGPTLiveWordTiming(t *testing.T) {
	section := runbookSection(t, "## Measure GPT-Live's word timing")
	for _, words := range []string{
		"`ffmpeg -i IN -ar 16000 -ac 1 -sample_fmt s16 OUT.wav`",
		"`NNN-<kind>.wav`",
		"`interrupt.wav`",
		"`list`", "`explain`", "`web`", "`back`", "`barge`",
		"--property=EnvironmentFile=/opt/ghost-wispr/.env",
		`/opt/ghost-wispr/ghost-wispr measure gptlive-timeline -questions "$HOME/gptlive-questions" -once -keep -out "$HOME/gptlive-run/keep"`,
		`/opt/ghost-wispr/ghost-wispr measure gptlive-timeline -score "$HOME/gptlive-run/keep"`,
		"with the unit paused and no session active",
		"ALSA's `null` PCM",
		"Deepgram's `nova-3`",
		"`deepgram-regions.json`", "`windows.jsonl`", "`questions.jsonl`", "`adapter-clock.json`", "`run-end.json`", "`events.jsonl`", "`deltas.json`",
		"`search_timeout`", "`session-2`", "`asked`",
		"It cuts each `primary.pcm` into the deltas `deltas.json` gives (100 ms each in a run kept before it), and a fragment that did not arrive at a delta's start makes the run UNKNOWN",
		"The report's `primary stream` line names the deltas that were not 100 ms",
		"With `-product` each session opens as the unit's voice opens GPT-Live, from the unit's own code",
		"An answer that no back question follows ends its exchange once it has had 10 s with no loud frame",
		"Every function call is refused, and nothing is written to Dispatch, Envoy or the record; the one read is Dispatch's project keys",
		"The questions' words are asked for once the run reads the recorder's status, under the same guard as the session",
		"the report gives each answer's pacing (`pacing NN-<kind>.wav`)",
		"as G-b reads the session's stream across answers",
		"the loud frames the session's own G-b fired on and the words it made unknown, as its `voice delivery guard` lines count them",
		"`guard.jsonl` keeps each firing of the session's own G-b; a run kept before it says \"not recorded\"",
		"With `-product -burst` each exchange (a question and the back questions after it) has a session of its own",
		"The burst way sends it as the unit's tap does",
		"GPT-Live gets the replay and what queued while it connected at once, then the room live",
		"each way's pacing over all sessions",
		"With `-product -input-buffer 250ms` the run keeps one session, as `-product` does, with `-product`'s seed",
		"by exchange in pairs from the first (250 ms, 250 ms, 20 ms, 20 ms, and on)",
		"through the unit's own `voice.Tap`, written 250 ms at a time once that much has played",
		"`-score` reads UNKNOWN for a question whose way is not its exchange's",
		"each way's pacing with the session's own G-b, by kind, and after an exchange of each way",
		"for exchanges that do not run 0, 1, 2 and on, a back question staying in the exchange of the question before it",
		"the report then says its ways' answers are of more than one session and gives each way's pacing in the first session alone",
		`"the session ended (gptlive: Live connection ended: websocket: close 1006 (abnormal closure))"`,
		`Ask for a list GPT-Live speaks itself: "Wispr, name fifteen different kinds of tea, one after another."`,
		"ends the session there, since the late answer could still come in it and would be taken for the next question's",
		"A later session with no `questions.jsonl`, or a session whose `questions.jsonl` holds fewer or more questions than `run-end.json`'s `asked` says, reads UNKNOWN",
		"it belongs to the question whose search timed out and is unknown",
		"So does a run kept by d11c3210, whose format no kept run uses: a `search_timeout` of `true`, which does not say where the run stopped waiting, or more than one session and no `asked`",
		"A measured word's audio is Deepgram's span for it less the silent frames at its ends, inside the speech Deepgram was given, never past Deepgram's span. A 20 ms frame is silent only when every sample in it is zero",
		"so every frame that holds a nonzero sample stays in the word, loud or not",
		"A matched word with only silence inside its span is not measured, and the report's matching line counts it",
		"it is unknown (\"only a neighbouring word's audio\"), keeps its window but has no coverage, and does not count toward its kind's 100 words. The rule never takes a word whose own audio lies outside its window",
		"Such a word is unknown (\"re-heard inside its window\"), keeps its window but has no coverage, and does not count toward its kind's 100 words, only when both hold",
		"the matching left a transcript word right before or after it unmatched, no retained pair holds it, and Deepgram heard it nowhere in the session (named in `omitted_beside` and in the report): a word dropped from the matching as crossing another, or as repeated, does not count",
		"Deepgram, given a wide clip alone (its span for the word widened by 1.5 s on each side, short of the retained matches beside it), hears the word itself there, its normalised text the same, exactly once, and that audio, moved back to the stream and less its silent ends, lies inside the word's window and more than one 20 ms frame from the clip's start and end",
		"A frame the clip cuts keeps its part inside the clip, when that part holds sound: the clip's edges need not fall on frames. Nearer the edge, the clip cannot show whether the word's audio goes on past it",
		"Any other hearing (not at all, twice, a homophone, a clipped, numeral or contracted form) leaves the word outside, and it FAILs",
		"Deepgram's answer is kept with the SHA-256 of the clip in `deepgram-relisten.json`, and used again only for the same audio",
		"When either move does not fail the check, the run reads `UNKNOWN: the coverage check cannot fail`, never PASS",
		"it requires the two lines in every report (`TestControlARunsAndABrokenOneNeverPasses`)",
		"comparing only words that occur once in each of its two transcriptions and whose loud frames the zeros do not split, in either transcription",
		`Put each right after a ` + "`list`" + ` question, and ask for new, different items of its kind: "Wispr, name six more different fruits, none you named already."`,
		"Make 220 distinct questions, as step 1 says: 50 `list`, 50 `explain`, 30 `web`, 40 `back`",
		"40 of them about 190, and at least 100 even at half that rate",
		"50 of them about 155, and at least 114 at the lowest session's rate",
		"how low and how many of the questions asked after the highest the session answered",
		"where on its stream and why each session it went on from ended",
		"the next question waits for that answer",
		"opens a new GPT-Live session and asks again from the first question the old one left unanswered",
		"Each session is scored on its own stream",
		"its reply to the wake word while the question plays (\"Yep.\") is not the answer",
		"a stream that brings nothing for 30 s while an answer waits on it",
		"a kept directory with no `adapter-clock.json`, no `run-end.json`, or a `run-end.json` not marked final (a run killed before it ended) reads UNKNOWN",
		"marked final only once its last status read and interrupt check are over",
		"a reason in `run-end.json` makes it UNKNOWN again",
		"the last three of `-once` included",
		"whatever window a later anchor gives it",
		"audio whose text continues that answer's run of transcript (the rule's runs: one run is one answer), text that came before the follow-up while it plays, or text with its `start_ms` and `end_ms` while it plays or after it",
		"so does the reply to its own wake word, which comes on a timeline of its own",
		"Text with no times shows nothing of whose answer it is, so the question stays `back`",
		"at least 100 measured words",
		"at most 2%",
		"recommended.py --score",
		"dispatch://INFRA-7459",
		"A word is measured only when its text occurs exactly once in its session's whole transcript and exactly once in all of Deepgram's words for that session",
		"when two pairs cross, one of them is a misheard word and nothing tells which, so both are dropped",
	} {
		if !strings.Contains(section, words) {
			t.Errorf("the runbook's \"Measure GPT-Live's word timing\" does not say %q", words)
		}
	}
}
