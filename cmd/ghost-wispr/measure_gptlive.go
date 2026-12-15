package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/wake/local"
)

// timelineUsageLine is the timeline measurement's command line, which the measure command's
// usage lists too.
const timelineUsageLine = "ghost-wispr measure gptlive-timeline -questions DIR [-minutes 10 | -once] [-out DIR] [-keep] | -score DIR"

const (
	timelineRate  = gptlive.SampleRate
	timelinePerMS = timelineRate / 1000
	// D1's measure, as the GPT-Live session reads its primary stream: a 20 ms frame, counted
	// from each delta's start, is loud when a sample reaches 1000 of 32767 (-30.3 dBFS), and a
	// speech closes at the end of the delta in which Z (2 s) with no loud frame completes.
	timelineLoudPeak = 1000
	timelineFrame    = 20 * timelineRate / 1000
	timelineZ        = 2 * timelineRate
	// timelineDeltaSamples is every audio delta of GPT-Live's primary connection: 100 ms.
	// -score cuts a kept primary.pcm into deltas of it.
	timelineDeltaSamples = timelineRate / 10
	// timelineRegionPad is how much of the primary stream Deepgram hears before a speech's
	// first loud frame and after its last.
	timelineRegionPad = timelineRate / 2
	// The verdict (D22) needs timelineKindWords measured words in each kind of question asked,
	// and, but in barge, at most timelineUnknownPercent percent of them unknown.
	timelineKindWords      = 100
	timelineUnknownPercent = 2
	// timelineShiftPast is how far past its window's bound control (a) moves a word's audio.
	timelineShiftPast = 100
	// Control (b) inserts timelineInsert samples of zeros (1,000 ms) in a region that holds at
	// least timelineInsertWords matched words; each word must move as the audio did, within
	// timelineInsertTolerance ms.
	timelineInsert          = timelineRate
	timelineInsertWords     = 8
	timelineInsertTolerance = 120
	// timelineQuestionRate is the questions' rate, the microphone's, and timelineFeedFrame how
	// much of them each input frame carries.
	timelineQuestionRate = local.SampleRate
	timelineFeedFrame    = timelineQuestionRate / 50
)

// The kinds of question (D23), each named by its WAV: NN-<kind>.wav. A name with no "-" is a
// list question. interrupt.wav is never asked: a barge question's answer gets it.
const (
	kindList    = "list"
	kindExplain = "explain"
	kindWeb     = "web"
	kindBack    = "back"
	kindBarge   = "barge"

	timelineInterruptName = "interrupt.wav"
)

// timelineKinds are the kinds, in the order the report gives them.
var timelineKinds = []string{kindList, kindExplain, kindWeb, kindBack, kindBarge}

// The files a run keeps in its directory, besides primary.pcm and transcript.jsonl.
const (
	timelineQuestionsFile = "questions.jsonl"
	timelineRegionsFile   = "deepgram-regions.json"
	timelineWindowsFile   = "windows.jsonl"
	timelineClockFile     = "adapter-clock.json"
	timelineEndFile       = "run-end.json"
)

// runMeasureGPTLiveTimeline checks D18's delivery window rule (dispatch://INFRA-4592, plan
// decisions D18 to D23) against where GPT-Live's words really play on its primary stream, on
// the unit, with GPT-Live built as the unit builds voice B.
//
//	ghost-wispr measure gptlive-timeline -questions DIR [-minutes 10 | -once] [-out DIR] [-keep]
//	ghost-wispr measure gptlive-timeline -score DIR
//
// A live run refuses unless -status-url reads the recorder paused with no active session,
// reads it again every 5 s from before it opens the session until it prints its report, and
// stops, closing its session, when that changes. Its Output plays on ALSA's null PCM, so nothing
// plays in the room, and its only input is the questions: each 16 kHz mono 16-bit WAV of
// -questions, NN-<kind>.wav, in name order, played into the session in real time. A list,
// explain or web question plays once the answer before it has had 5 s with no loud frame; a back
// question once it has had 2 s (its speech closed), and is recorded as barge when that answer is
// loud again while it plays; a barge question's answer gets interrupt.wav 4 s after its first
// loud frame, and the next question waits 5 s with no loud frame after it. With -once each
// question plays once and the run ends 5 s after the last answer; without it they play again
// from the first until -minutes of answer audio (each answer's first to last loud frame) were
// measured. The primary stream, the transcript deltas and the questions asked are kept in -out
// (mode 0700), deleted at the end unless -keep.
//
// Then each D1 speech of GPT-Live's own primary audio goes to Deepgram's nova-3, with the
// recorder's Deepgram host and key, for its word times (deepgram-regions.json). A word is
// measured only when its text occurs once in the run's transcript, rebuilt across its deltas,
// and once in Deepgram's words (timelineUniquePairs); no other word decides anything. Each
// measured word gets its window and its outcome from the rule's own functions
// (internal/voice/gptlive/window.go), the ones the session runs, and windows.jsonl holds them.
// -score scores a kept directory again, with no session, no status read and no paused recorder:
// it asks Deepgram only for what the directory does not hold.
//
// The verdict, per kind of question asked (D22): PASS when every kind has at least 100 measured
// words, every measured word's audio lies inside its window, and, but in barge, at most 2% of
// the measured words are unknown. FAIL: a measured word outside its window, or an adapter whose
// primary count is not the instrument's. UNKNOWN: a kind short of words or over 2% unknown, a
// control that does not fail, Deepgram's times not following the audio, the recorder leaving
// pause, or a run that ends short: the session ending, or three questions in a row with no
// answer within 30 s. A wrong argument exits 2; anything but PASS exits 1.
func runMeasureGPTLiveTimeline(args []string, stdout, stderr io.Writer) int {
	o := timelineOptions{
		quietAfter: 5 * time.Second, backAfter: 2 * time.Second, interruptAfter: 4 * time.Second,
		answerTimeout: 30 * time.Second, statusEvery: 5 * time.Second,
	}
	flags := flag.NewFlagSet("measure gptlive-timeline", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&o.questions, "questions", "", "a directory of 16 kHz mono 16-bit WAV questions, NN-<kind>.wav, played in name order, and interrupt.wav")
	flags.Float64Var(&o.minutes, "minutes", 10, "minutes of answer audio to measure, each answer from its first loud frame to its last")
	flags.BoolVar(&o.once, "once", false, "play each question once, in name order, and end once the last answer has had 5 s with no loud frame")
	flags.StringVar(&o.out, "out", "", "a directory to create, mode 0700, for the primary stream, the transcript deltas and the questions asked; empty: a new temporary one")
	flags.BoolVar(&o.keep, "keep", false, "keep -out after the run")
	flags.StringVar(&o.score, "score", "", "a kept run's directory to score again, with no session")
	flags.StringVar(&o.statusURL, "status-url", defaultStatusURL, "the local /api/status endpoint; it must say paused with no active recorder session")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	given := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { given[f.Name] = true })
	live := given["questions"] || given["minutes"] || given["once"] || given["out"] || given["keep"] || given["status-url"]
	if flags.NArg() != 0 || o.score != "" && live || o.score == "" && (o.questions == "" || o.minutes <= 0 || o.once && given["minutes"]) {
		_, _ = fmt.Fprintln(stderr, "usage: "+timelineUsageLine)
		return 2
	}
	cfgStore, _, err := loadRuntimeConfig(config.PathFromEnvironment())
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "measure gptlive-timeline: config: %v\n", err)
		return 1
	}
	cfg := cfgStore.Get()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if o.score != "" {
		dg, err := timelineDeepgramFor(&cfg)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "measure gptlive-timeline: %v\n", err)
			return 1
		}
		return scoreTimeline(ctx, &o, dg, stdout, stderr)
	}
	backends, err := timelineBackendsFor(&cfg)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "measure gptlive-timeline: %v\n", err)
		return 1
	}
	return runTimeline(ctx, &o, backends, stdout, stderr)
}

// timelineOptions are a run's flags, and its pacing: quietAfter of primary stream with no loud
// frame ends an answer, backAfter one before a back question, interruptAfter after a barge
// answer's first loud frame interrupt.wav plays, a question with no loud frame answerTimeout
// after its audio has none, and the recorder's status is read every statusEvery.
type timelineOptions struct {
	questions string
	minutes   float64
	once      bool
	out       string
	keep      bool
	score     string
	statusURL string

	quietAfter, backAfter, interruptAfter, answerTimeout, statusEvery time.Duration

	// window is the window rule the words are scored with; nil is D18's (timelineD18Window). A
	// test gives the rule D18 replaced to show the verdict can fail on it.
	window timelineWindowFunc
	// playRate is how many question samples the feeder plays a wall-clock second; 0 is
	// timelineQuestionRate, real time. A test plays faster, with GPT-Live's test stream sped up
	// as much: quietAfter, backAfter and interruptAfter count the primary stream's samples, not
	// the wall clock.
	playRate int
}

// timelineBackends are what a run talks to: GPT-Live as voice B, with its Trace; Deepgram at the
// recorder's transcription provider; and the Output its speeches play on.
type timelineBackends struct {
	voice    func(trace func(gptlive.TraceEvent)) (voice.Voice, error)
	deepgram *timelineDeepgram
	output   func() *audio.Output
}

// timelineBackendsFor builds a run's backends from the unit's config: GPT-Live as newVoiceB
// builds it (voiceBConfig), Deepgram as the recorder reaches it (timelineDeepgramFor), and an
// Output on ALSA's null PCM.
func timelineBackendsFor(cfg *config.Config) (timelineBackends, error) {
	live, _, err := voiceBConfig(cfg)
	if err != nil {
		return timelineBackends{}, err
	}
	deepgram, err := timelineDeepgramFor(cfg)
	if err != nil {
		return timelineBackends{}, err
	}
	return timelineBackends{
		voice: func(trace func(gptlive.TraceEvent)) (voice.Voice, error) {
			traced := live
			traced.Trace = trace
			return gptlive.New(traced)
		},
		deepgram: deepgram,
		output:   func() *audio.Output { return audio.NewOutput(audio.OutputConfig{Device: "null"}) },
	}, nil
}

// timelineDeepgramQuery is the drift analysis's request (drift-analysis/asr.py): nova-3,
// prerecorded, no punctuation or formatting, so its word times are the kind D18's constants
// were fitted on (D13); and, as every request of Ghost Wispr's to Deepgram, out of its Model
// Improvement Program.
const timelineDeepgramQuery = "model=nova-3&language=en&punctuate=false&smart_format=false&mip_opt_out=true"

// timelineDeepgramTimeout bounds one transcription.
const timelineDeepgramTimeout = 2 * time.Minute

// timelineDeepgram asks Deepgram's prerecorded API for nova-3's word times, at the recorder's
// transcription provider (transcription.model) with its key, as loadMeasurementDeepgram reads
// them. unready is why that provider cannot sign in: its key's setting is empty.
type timelineDeepgram struct {
	url     string
	client  *http.Client
	unready error
}

func timelineDeepgramFor(cfg *config.Config) (*timelineDeepgram, error) {
	p, _, err := unitProviders.of(cfg).Model(cfg, config.RoleTranscription, cfg.Transcription.Model)
	if err != nil {
		return nil, fmt.Errorf("find Deepgram provider: %w", err)
	}
	return &timelineDeepgram{
		url:     p.BaseURL() + "/v1/listen?" + timelineDeepgramQuery,
		client:  p.HTTPClient(&http.Client{Timeout: timelineDeepgramTimeout}),
		unready: p.Ready(),
	}, nil
}

// deepgramWord is one of Deepgram's words, with its times in seconds from its audio's start.
type deepgramWord struct {
	Word  string  `json:"word"`
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

// words is Deepgram's words in pcm, PCM16 LE at timelineRate. A refusal gives its HTTP status
// and Deepgram's err_code, and nothing of the key.
func (d *timelineDeepgram) words(ctx context.Context, pcm []byte) ([]deepgramWord, error) {
	if d.unready != nil {
		return nil, fmt.Errorf("deepgram: %w", d.unready)
	}
	body := append(pcmWAVHeader(len(pcm)/2, timelineRate), pcm[:len(pcm)/2*2]...)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "audio/wav")
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("deepgram: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("deepgram: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		var refused struct {
			ErrCode string `json:"err_code"`
		}
		_ = json.Unmarshal(data, &refused)
		return nil, fmt.Errorf("deepgram: HTTP %d err_code=%q", resp.StatusCode, refused.ErrCode)
	}
	var answer struct {
		Results struct {
			Channels []struct {
				Alternatives []struct {
					Words *[]deepgramWord `json:"words"`
				} `json:"alternatives"`
			} `json:"channels"`
		} `json:"results"`
	}
	if err := json.Unmarshal(data, &answer); err != nil {
		return nil, fmt.Errorf("deepgram: %w", err)
	}
	if len(answer.Results.Channels) == 0 || len(answer.Results.Channels[0].Alternatives) == 0 || answer.Results.Channels[0].Alternatives[0].Words == nil {
		return nil, errors.New("deepgram: no words in its answer")
	}
	return *answer.Results.Channels[0].Alternatives[0].Words, nil
}

type timelineQuestionClip struct {
	name, kind string
	pcm        []int16
}

// readTimelineQuestions reads every WAV of dir, in name order, each 16 kHz mono 16-bit: the
// questions, each of the kind its name gives, and interrupt.wav, which a barge question needs.
func readTimelineQuestions(dir string) (questions []timelineQuestionClip, interrupt []int16, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	barge := false
	for _, e := range entries {
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".wav") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		pcm, err := local.ReadWAV(path)
		if err != nil {
			return nil, nil, fmt.Errorf("%w; convert it with ffmpeg -i IN -ar 16000 -ac 1 -sample_fmt s16 OUT.wav", err)
		}
		if len(pcm) == 0 {
			return nil, nil, fmt.Errorf("%s holds no audio", path)
		}
		if strings.EqualFold(e.Name(), timelineInterruptName) {
			interrupt = pcm
			continue
		}
		kind, err := timelineKindOf(e.Name())
		if err != nil {
			return nil, nil, err
		}
		barge = barge || kind == kindBarge
		questions = append(questions, timelineQuestionClip{name: e.Name(), kind: kind, pcm: pcm})
	}
	switch {
	case len(questions) == 0:
		return nil, nil, fmt.Errorf("%s holds no WAV question", dir)
	case barge && interrupt == nil:
		return nil, nil, fmt.Errorf("%s holds a barge question and no %s", dir, timelineInterruptName)
	}
	return questions, interrupt, nil
}

// timelineKindOf is a question's kind by its file name: the part after its first "-" and before
// ".wav"; list when it has no "-".
func timelineKindOf(name string) (string, error) {
	_, kind, found := strings.Cut(strings.TrimSuffix(name, filepath.Ext(name)), "-")
	if !found {
		return kindList, nil
	}
	if !slices.Contains(timelineKinds, kind) {
		return "", fmt.Errorf("%s: kind %q is none of %s", name, kind, strings.Join(timelineKinds, ", "))
	}
	return kind, nil
}

// runTimeline runs one live measurement: the status check, the session, the analysis and the
// report, whose last line is the verdict.
func runTimeline(ctx context.Context, o *timelineOptions, b timelineBackends, stdout, stderr io.Writer) int {
	unknown := func(format string, args ...any) int {
		_, _ = fmt.Fprintf(stdout, "UNKNOWN: "+format+"\n", args...)
		return 1
	}
	if err := checkSafeUnit(ctx, o.statusURL); err != nil {
		return unknown("%v", err)
	}
	questions, interrupt, err := readTimelineQuestions(o.questions)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "measure gptlive-timeline: -questions: %v\n", err)
		return 2
	}
	dir := o.out
	if dir == "" {
		dir, err = os.MkdirTemp("", "gptlive-timeline-")
	} else {
		err = os.Mkdir(dir, 0o700)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "measure gptlive-timeline: -out: %v\n", err)
		return 1
	}
	kept := func() {
		if o.keep {
			_, _ = fmt.Fprintf(stdout, "kept in %s\n", dir)
		}
	}
	defer func() {
		if !o.keep {
			_ = os.RemoveAll(dir)
		}
	}()
	rec, err := newTimelineRecorder(dir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "measure gptlive-timeline: %v\n", err)
		return 1
	}
	// The status reads go on past the recorder's close, through the analysis: its run-end.json
	// stays provisional until they and the interrupt checks are over, and each end below writes
	// it final with the reason the run reports.
	rec.holdEnd()
	stopUnknown := func(why string) int {
		if err := rec.finishEnd(why); err != nil {
			_, _ = fmt.Fprintf(stderr, "measure gptlive-timeline: %s: %v\n", timelineEndFile, err)
		}
		kept()
		return unknown("%s", why)
	}
	// The guard reads the status from here to the report. The open, the session and
	// Deepgram's requests run under its context, which a refusal cancels.
	guard := startTimelineGuard(ctx, o.statusURL, o.statusEvery)
	defer func() { _ = guard.stop() }()
	stopped := playTimeline(guard.ctx, o, b, rec, questions, interrupt, stderr)
	// A refusal wins over every other end of the session, its normal end included: settle
	// waits for a read still in flight, and reads once more, before Deepgram hears anything.
	// The recorder keeps why the session stopped early (run-end.json), so that -score of the
	// kept run reads it too: the files of a run cut short look like a shorter run.
	refused := guard.settle()
	switch {
	case refused != nil:
		rec.setStopped(refused.Error())
	case ctx.Err() != nil:
		rec.setStopped("interrupted")
	case stopped.abort != "":
		rec.setStopped(stopped.abort)
	}
	closeErr := rec.close()
	switch {
	case refused != nil:
		return stopUnknown(refused.Error())
	case ctx.Err() != nil:
		return stopUnknown("interrupted")
	case closeErr != nil:
		return stopUnknown(fmt.Sprintf("the primary stream could not be kept in %s: %v", dir, closeErr))
	case stopped.abort != "":
		return stopUnknown(stopped.abort)
	}
	report := analyseTimeline(guard.ctx, &rec.timelineTrace, b.deepgram, o)
	// A refusal or an interrupt during the analysis decides the run too, and the kept record
	// says so: -score of it must not pass what the live run did not.
	if err := guard.stop(); err != nil {
		return stopUnknown(err.Error())
	}
	if ctx.Err() != nil {
		return stopUnknown("interrupted")
	}
	if err := rec.finishEnd(rec.stopped); err != nil {
		report.verdict = fmt.Sprintf("UNKNOWN: %s could not be written final: %v", timelineEndFile, err)
	}
	return printTimeline(report, stdout, kept)
}

// scoreTimeline scores a kept run's directory again (-score): no session, no status read. A kept
// run whose run-end.json is not final reads UNKNOWN before every other verdict, the clock's FAIL
// included: its live run stopped before its last status read and interrupt check, so the run
// says nothing about its clock or its windows. The report is still printed.
func scoreTimeline(ctx context.Context, o *timelineOptions, dg *timelineDeepgram, stdout, stderr io.Writer) int {
	tr, err := loadTimelineTrace(o.score)
	var kept *timelineKeptError
	switch {
	case errors.As(err, &kept):
		_, _ = fmt.Fprintf(stdout, "UNKNOWN: %v\n", err)
		return 1
	case err != nil:
		_, _ = fmt.Fprintf(stderr, "measure gptlive-timeline: -score: %v\n", err)
		return 2
	}
	report := analyseTimeline(ctx, tr, dg, o)
	if ctx.Err() != nil {
		_, _ = fmt.Fprintln(stdout, "UNKNOWN: interrupted")
		return 1
	}
	if tr.endUnfinished {
		report.verdict = fmt.Sprintf("UNKNOWN: the kept run's %s is not final: the live run stopped before its last status read and interrupt check, so how it ended is not known", timelineEndFile)
	}
	return printTimeline(report, stdout, func() {})
}

// printTimeline prints a report and its verdict, and returns the exit code: 0 for PASS.
func printTimeline(report *timelineReport, stdout io.Writer, kept func()) int {
	for _, line := range report.lines {
		_, _ = fmt.Fprintln(stdout, line)
	}
	kept()
	_, _ = fmt.Fprintln(stdout, report.verdict)
	if strings.HasPrefix(report.verdict, "PASS") {
		return 0
	}
	return 1
}

// timelineGuard reads the recorder's status every interval while a run goes on. The first read
// that refuses is kept and cancels ctx, under which the run opens its session, plays it and asks
// Deepgram: the refusal stops each of them, and decides the run however else it ends.
type timelineGuard struct {
	url    string
	parent context.Context
	ctx    context.Context
	cancel context.CancelFunc
	// reading is held through each read, so that settle waits for a read in flight.
	reading  sync.Mutex
	mu       sync.Mutex
	err      error
	quit     chan struct{}
	quitOnce sync.Once
	done     chan struct{}
}

func startTimelineGuard(parent context.Context, url string, every time.Duration) *timelineGuard {
	ctx, cancel := context.WithCancel(parent)
	g := &timelineGuard{url: url, parent: parent, ctx: ctx, cancel: cancel, quit: make(chan struct{}), done: make(chan struct{})}
	go g.watch(every)
	return g
}

func (g *timelineGuard) watch(every time.Duration) {
	defer close(g.done)
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-g.quit:
			return
		case <-g.ctx.Done():
			return
		case <-ticker.C:
			_ = g.read()
		}
	}
}

// read reads the status once, unless a read refused before, and returns the first refusal. A
// read the run's interrupt cut short is no refusal.
func (g *timelineGuard) read() error {
	g.reading.Lock()
	defer g.reading.Unlock()
	if err := g.failure(); err != nil {
		return err
	}
	err := checkSafeUnit(g.parent, g.url)
	if err == nil || g.parent.Err() != nil {
		return nil
	}
	g.mu.Lock()
	g.err = err
	g.mu.Unlock()
	g.cancel()
	return err
}

func (g *timelineGuard) failure() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.err
}

// settle waits for a read in flight, reads once more, and returns the first refusal.
func (g *timelineGuard) settle() error { return g.read() }

// stop ends the reads, after the one in flight, and returns the first refusal.
func (g *timelineGuard) stop() error {
	g.quitOnce.Do(func() { close(g.quit) })
	<-g.done
	g.cancel()
	return g.failure()
}

// timelineStop is why a session stopped before its questions were done when the run must not
// go on to the analysis: a session that would not open or unmute. A short end, which the
// analysis reads, is the recorder's (timelineRecorder.noteStopped); a refusal of the status and
// an interrupt are the guard's and the context's, which runTimeline reads first.
type timelineStop struct {
	abort string
}

// playTimeline runs the session: it opens GPT-Live, unmutes it and releases its audio, as a
// wake does, plays the questions into it in real time, and closes it. ctx's end, a refusal of
// the status or an interrupt, stops it at any point, the open included.
func playTimeline(ctx context.Context, o *timelineOptions, b timelineBackends, rec *timelineRecorder, questions []timelineQuestionClip, interrupt []int16, stderr io.Writer) timelineStop {
	out := b.output()
	defer func() { _ = out.Close() }()
	v, err := b.voice(rec.trace)
	if err != nil {
		return timelineStop{abort: fmt.Sprintf("GPT-Live: %v", err)}
	}
	in := make(chan audio.Frame, 16)
	conv, err := v.Open(ctx, &voice.Start{SessionID: "gptlive-timeline", Audio: in, Out: out})
	if err != nil {
		return timelineStop{abort: fmt.Sprintf("GPT-Live did not open: %v", err)}
	}
	p := &timelinePlay{o: o, rec: rec, in: in, clips: make(chan []int16), clipDone: make(chan struct{}), stop: make(chan struct{})}
	var wg sync.WaitGroup
	wg.Go(func() { p.events(ctx, conv, stderr) })
	wg.Go(func() {
		select {
		case <-ctx.Done():
			p.end("")
		case <-p.stop:
		}
	})
	if err := conv.Mute(false); err != nil {
		_ = conv.Close()
		p.end("")
		wg.Wait()
		return timelineStop{abort: fmt.Sprintf("GPT-Live did not unmute: %v", err)}
	}
	conv.HoldAudio(false)
	wg.Go(p.feed)
	p.ask(questions, interrupt)
	p.end("")
	_ = conv.Close()
	wg.Wait()
	return timelineStop{}
}

// timelinePlay is one session's driving: the feeder plays clips into in, the asker waits for
// each answer on the recorder, and end stops every part.
type timelinePlay struct {
	o        *timelineOptions
	rec      *timelineRecorder
	in       chan<- audio.Frame
	clips    chan []int16
	clipDone chan struct{}
	stop     chan struct{}
	stopOnce sync.Once
	mu       sync.Mutex
	short    string // why the session ended short, the first reason given
	answered int64  // samples of answer audio measured
}

// end stops the session's driving. why, when not "", is why the session ended short: the
// first one given is kept, whether or not the driving had already stopped, and goes to the
// recorder, which keeps it with the run (run-end.json).
func (p *timelinePlay) end(why string) {
	if why != "" {
		p.mu.Lock()
		if p.short == "" {
			p.short = why
		}
		p.mu.Unlock()
		p.rec.noteStopped(why)
	}
	p.stopOnce.Do(func() { close(p.stop) })
}

// shortOf is why a session ended short, with how much answer audio was measured.
func (p *timelinePlay) shortOf(why string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.o.once {
		return fmt.Sprintf("%s after %.1f s of answer audio", why, float64(p.answered)/timelineRate)
	}
	return fmt.Sprintf("%s after %.1f of the %.1f s of answer audio asked for", why, float64(p.answered)/timelineRate, p.o.minutes*60)
}

// timelineUnanswered is how many questions in a row may go unanswered before a run stops.
const timelineUnanswered = 3

func samplesOf(d time.Duration) int64 { return int64(d.Seconds() * timelineRate) }

// ask plays the questions in name order, each once the answer before it has had quietAfter with
// no loud frame, or backAfter before a back question; with -once each once, and else from the
// first again after the last until enough answer audio is measured. A back question whose
// predecessor's answer went on after the question started (timelineRecorder.resumed) is recorded
// as barge. A barge question's answer gets interrupt (answer). It stops too when
// timelineUnanswered questions in a row go unanswered, the last ones of -once included, and at a
// stop.
func (p *timelinePlay) ask(questions []timelineQuestionClip, interrupt []int16) {
	wanted := int64(math.Ceil(p.o.minutes * 60 * timelineRate))
	unanswered := 0
	for k := 0; ; k++ {
		if unanswered == timelineUnanswered {
			p.end(p.shortOf(fmt.Sprintf("%d questions in a row were not answered", unanswered)))
			return
		}
		if p.o.once && k == len(questions) {
			return
		}
		p.mu.Lock()
		done := !p.o.once && p.answered >= wanted
		p.mu.Unlock()
		if done {
			return
		}
		q := questions[k%len(questions)]
		i, start := p.rec.questionStarted(q.name, q.kind)
		if !p.play(q.pcm) {
			return
		}
		end := p.rec.count()
		quiet, cut := p.o.quietAfter, []int16(nil)
		switch next := (k + 1) % len(questions); {
		case q.kind == kindBarge:
			cut = interrupt
		case (!p.o.once || k+1 < len(questions)) && questions[next].kind == kindBack:
			quiet = p.o.backAfter
		}
		heard, ok := p.answer(i, start, samplesOf(quiet), cut)
		if q.kind == kindBack && p.rec.resumed(start, end) {
			p.rec.recordKind(i, kindBarge)
		}
		if !ok {
			return
		}
		if heard {
			unanswered = 0
		} else {
			unanswered++
		}
	}
}

// answer waits for question i's answer, the stream from start: until it has had quiet with no
// loud frame, or, with none loud, answerTimeout. With cut, it plays cut once the answer's first
// loud frame is interruptAfter old, and then waits until quiet with no loud frame after cut
// began. heard is whether the answer had a loud frame; ok is false at a stop.
func (p *timelinePlay) answer(i int, start, quiet int64, cut []int16) (heard, ok bool) {
	interruptAfter := samplesOf(p.o.interruptAfter)
	quietFrom := start
	asked := time.Now()
	poll := time.NewTimer(0)
	defer poll.Stop()
	for {
		first, last, now, loud := p.rec.answerSince(start)
		switch {
		case loud && cut != nil && now-first >= interruptAfter:
			quietFrom = p.rec.interruptStarted(i)
			if !p.play(cut) {
				return true, false
			}
			cut = nil
			continue
		case loud && cut == nil && now-max(last, quietFrom) >= quiet:
			p.mu.Lock()
			p.answered += last - first
			p.mu.Unlock()
			return true, true
		case !loud && time.Since(asked) > p.o.answerTimeout:
			return false, true
		}
		poll.Reset(50 * time.Millisecond)
		select {
		case <-p.rec.changed:
		case <-poll.C:
		case <-p.stop:
			return loud, false
		}
	}
}

// play has the feeder play pcm, and returns once it has, or false at a stop.
func (p *timelinePlay) play(pcm []int16) bool {
	select {
	case p.clips <- pcm:
	case <-p.stop:
		return false
	}
	select {
	case <-p.clipDone:
		return true
	case <-p.stop:
		return false
	}
}

// feed sends the session 20 ms of input every 20 ms on the wall clock (playRate's pace in a
// test): a clip's audio while one plays, else silence.
func (p *timelinePlay) feed() {
	rate := time.Duration(cmp.Or(p.o.playRate, timelineQuestionRate))
	silence := make([]int16, timelineFeedFrame)
	var clip []int16
	playing := false
	timer := time.NewTimer(0)
	defer timer.Stop()
	next := time.Now()
	for {
		if !playing {
			select {
			case clip = <-p.clips:
				playing = true
			default:
			}
		}
		frame := silence
		if playing {
			frame = clip[:min(timelineFeedFrame, len(clip))]
			clip = clip[len(frame):]
		}
		select {
		case p.in <- audio.Frame{PCM: frame, Rate: timelineQuestionRate, Channels: 1}:
		case <-p.stop:
			return
		}
		if playing && len(clip) == 0 {
			playing = false
			select {
			case p.clipDone <- struct{}{}:
			case <-p.stop:
				return
			}
		}
		next = next.Add(time.Second * time.Duration(len(frame)) / rate)
		timer.Reset(time.Until(next))
		select {
		case <-timer.C:
		case <-p.stop:
			return
		}
	}
}

// events takes the conversation's events until they close: each SpeechEnded on the recorder,
// each error on stderr, and a close that neither the run nor ctx's end asked for as a short
// end.
func (p *timelinePlay) events(ctx context.Context, conv voice.Conversation, stderr io.Writer) {
	for event := range conv.Events() {
		switch event.Kind {
		case voice.SpeechEnded:
			p.rec.speechEnded()
		case voice.Err:
			_, _ = fmt.Fprintf(stderr, "measure gptlive-timeline: GPT-Live: %v\n", event.Err)
		case voice.Closed:
			select {
			case <-p.stop:
			default:
				if ctx.Err() == nil {
					p.end(p.shortOf("the session ended"))
				}
			}
		}
	}
}

// timelineDelta is one output audio delta: its first sample's index on the primary stream, its
// length, which of its 20 ms frames (from its start) are loud, and the offset of its first frame
// that holds a nonzero sample (-1 for none).
type timelineDelta struct {
	start   int64
	samples int
	loud    []bool
	voiced  int
}

// timelineDeltaOf is the delta whose PCM16 LE audio starts at start on the primary stream.
func timelineDeltaOf(start int64, pcm []byte) timelineDelta {
	d := timelineDelta{start: start, samples: len(pcm) / 2, voiced: -1}
	for off := 0; off < d.samples; off += timelineFrame {
		end := min(off+timelineFrame, d.samples)
		loud := false
		for i := off; i < end; i++ {
			v := int16(binary.LittleEndian.Uint16(pcm[2*i:]))
			if v != 0 && d.voiced < 0 {
				d.voiced = off
			}
			loud = loud || v >= timelineLoudPeak || v <= -timelineLoudPeak
		}
		d.loud = append(d.loud, loud)
	}
	return d
}

// timelineQuestion is one question asked: its name and kind (a back question recorded as
// barge), the primary stream's count when its audio began, and when interrupt.wav began in its
// answer (-1 when it did not play).
type timelineQuestion struct {
	name, kind string
	start      int64
	interrupt  int64
}

// timelineQuestionLine is one line of questions.jsonl.
type timelineQuestionLine struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	N         int64  `json:"n"`
	Interrupt *int64 `json:"interrupt_n,omitempty"`
}

// timelineTrace is one run as the analysis reads it: the primary stream's length and deltas,
// the transcript's fragments, the questions asked, each SpeechEnded's count, the first count of
// the adapter's that was not the instrument's, from the live run or its adapter-clock.json, and
// why the live run stopped before its questions were done ("" when it did not), from the live
// run or its run-end.json. dir holds primary.pcm. noQuestions is set for a kept run with no
// questions.jsonl, whose answers' starts are not known; clockUnchecked for one with no
// adapter-clock.json, whose adapter's count nothing checked; endUnchecked for one with no
// run-end.json, whose end nothing recorded; endUnfinished for one whose run-end.json is not
// final, whose live run stopped before it could record how it ended.
type timelineTrace struct {
	dir            string
	n              int64
	deltas         []timelineDelta
	fragments      []gptlive.Fragment
	questions      []timelineQuestion
	speechEnds     []int64
	clockFault     string
	stopped        string
	noQuestions    bool
	clockUnchecked bool
	endUnchecked   bool
	endUnfinished  bool
}

// timelineRecorder keeps what the session's Trace gives: the primary stream, counted by the
// instrument itself, in primary.pcm, and the transcript deltas in transcript.jsonl, under its
// directory; with when each question began and each SpeechEnded came on that count, which it
// writes to questions.jsonl when it closes. endHeld leaves run-end.json provisional at close,
// for a run whose status reads go on after it (holdEnd, finishEnd).
type timelineRecorder struct {
	timelineTrace
	changed chan struct{} // signalled at each audio delta

	mu       sync.Mutex
	closed   bool
	endHeld  bool
	pcmFile  *os.File
	pcm      *bufio.Writer
	fragFile *os.File
	frag     *bufio.Writer
	writeErr error
}

func newTimelineRecorder(dir string) (*timelineRecorder, error) {
	pcmFile, err := os.OpenFile(filepath.Join(dir, "primary.pcm"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	fragFile, err := os.OpenFile(filepath.Join(dir, "transcript.jsonl"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		_ = pcmFile.Close()
		return nil, err
	}
	return &timelineRecorder{
		timelineTrace: timelineTrace{dir: dir}, changed: make(chan struct{}, 1),
		pcmFile: pcmFile, pcm: bufio.NewWriter(pcmFile), fragFile: fragFile, frag: bufio.NewWriter(fragFile),
	}, nil
}

// trace is the session's Config.Trace: it counts each audio delta's samples itself, and keeps
// the first delta at which the adapter's count differs from its own.
//
//nolint:gocritic // gptlive.Config.Trace passes TraceEvent by value.
func (r *timelineRecorder) trace(e gptlive.TraceEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	if e.N != r.n && r.clockFault == "" {
		kind := "an audio"
		if e.Kind == gptlive.TraceTranscript {
			kind = "a transcript"
		}
		r.clockFault = fmt.Sprintf("at %s delta %.3f s into the stream the adapter's n is %d, the instrument's count %d", kind, float64(r.n)/timelineRate, e.N, r.n)
	}
	switch e.Kind {
	case gptlive.TraceAudio:
		d := timelineDeltaOf(r.n, e.Audio[:len(e.Audio)/2*2])
		r.deltas = append(r.deltas, d)
		r.n += int64(d.samples)
		r.keep(r.pcm.Write(e.Audio[:2*d.samples]))
		select {
		case r.changed <- struct{}{}:
		default:
		}
	case gptlive.TraceTranscript:
		f := gptlive.Fragment{Text: e.Text, StartMS: e.StartMS, EndMS: e.EndMS, EventID: e.EventID, N: e.N}
		r.fragments = append(r.fragments, f)
		line, err := json.Marshal(f)
		if err == nil {
			_, err = r.frag.Write(append(line, '\n'))
		}
		r.keep(0, err)
	}
}

func (r *timelineRecorder) keep(_ int, err error) {
	if err != nil && r.writeErr == nil {
		r.writeErr = err
	}
}

// questionStarted notes that a question's audio begins now, and returns its index and the
// stream's count.
func (r *timelineRecorder) questionStarted(name, kind string) (int, int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.questions = append(r.questions, timelineQuestion{name: name, kind: kind, start: r.n, interrupt: -1})
	return len(r.questions) - 1, r.n
}

// recordKind records question i as of kind.
func (r *timelineRecorder) recordKind(i int, kind string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.questions[i].kind = kind
}

// interruptStarted notes that interrupt.wav begins now in question i's answer, and returns the
// stream's count.
func (r *timelineRecorder) interruptStarted(i int) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.questions[i].interrupt = r.n
	return r.n
}

// speechEnded notes that a SpeechEnded came now.
func (r *timelineRecorder) speechEnded() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed {
		r.speechEnds = append(r.speechEnds, r.n)
	}
}

// answerSince is the stream since from: the first loud frame's start and the last one's end,
// the count now, and whether any frame was loud.
func (r *timelineRecorder) answerSince(from int64) (first, last, now int64, heard bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	i := sort.Search(len(r.deltas), func(i int) bool { return r.deltas[i].start >= from })
	for _, d := range r.deltas[i:] {
		for f, loud := range d.loud {
			if !loud {
				continue
			}
			at := d.start + int64(f*timelineFrame)
			if !heard {
				first, heard = at, true
			}
			last = min(at+timelineFrame, d.start+int64(d.samples))
		}
	}
	return first, last, r.n, heard
}

// noteStopped keeps why the session ended short, the first reason given.
func (r *timelineRecorder) noteStopped(why string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped == "" {
		r.stopped = why
	}
}

// setStopped keeps why the session stopped, in place of any short end noted before: a refusal of
// the recorder's status, an interrupt, or a session that would not open.
func (r *timelineRecorder) setStopped(why string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopped = why
}

// holdEnd makes close write run-end.json provisional (not final): the run's status reads go on
// past close, through the analysis, and finishEnd writes the record final once they are over.
// A run that never gets there, killed during its analysis, leaves it provisional, and -score of
// it reads UNKNOWN.
func (r *timelineRecorder) holdEnd() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.endHeld = true
}

// finishEnd writes run-end.json final, with why the run ended as the live run reports it ("" for
// a normal end).
func (r *timelineRecorder) finishEnd(why string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopped = why
	return writeTimelineEnd(r.dir, why, true)
}

// count is the stream's count now.
func (r *timelineRecorder) count() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.n
}

// resumed says whether the answer playing before a question went on after the question's clip
// started at start and ended at end (D23): a loud frame that starts before end, when no answer to
// the question can have begun; or a loud frame that starts at or after end whose text came after
// start, has its start_ms and end_ms, and falls in the predecessor's run. A loud frame's text is
// the last lettered fragment that arrived at or before its start (text leads its audio), and the
// predecessor's run is D18's run of the last lettered fragment that arrived before start: a run
// is one answer. A timed fragment's run follows from its own times, so it shows the answer went
// on; an untimed one stays in the run before it whoever's it is, so it shows nothing. Audio with
// no such text counts as the question's own answer, and the question stays back, whose unknown
// words are bounded: on the wire a new answer's timeline comes 2 s or more after the last one
// (run 2: 9.8 s or more apart), so it starts a new run.
func (r *timelineRecorder) resumed(start, end int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	words := gptlive.TranscriptWords(r.fragments)
	runs := gptlive.DeliveryRule.Runs(r.fragments, words)
	runOf := func(fragment int) int {
		return sort.Search(len(runs), func(k int) bool { return runs[k].First > fragment }) - 1
	}
	var lettered []int // the lettered fragments, in arrival order
	for i := range r.fragments {
		if r.fragments[i].Lettered() {
			lettered = append(lettered, i)
		}
	}
	textAt := func(at int64) int { // the last lettered fragment that arrived at or before at; -1 for none
		k := sort.Search(len(lettered), func(k int) bool { return r.fragments[lettered[k]].N > at }) - 1
		if k < 0 {
			return -1
		}
		return lettered[k]
	}
	before := sort.Search(len(lettered), func(k int) bool { return r.fragments[lettered[k]].N >= start }) - 1
	if before < 0 {
		return false
	}
	predecessor := runOf(lettered[before])
	i := sort.Search(len(r.deltas), func(i int) bool { return r.deltas[i].start >= start })
	for _, d := range r.deltas[i:] {
		for f, loud := range d.loud {
			if !loud {
				continue
			}
			at := d.start + int64(f*timelineFrame)
			if at < end {
				return true
			}
			if text := textAt(at); text >= 0 && r.fragments[text].N >= start && r.fragments[text].StartMS != nil && r.fragments[text].EndMS != nil && runOf(text) == predecessor {
				return true
			}
		}
	}
	return false
}

// close ends the recording: later Trace calls are dropped, and the files are written out,
// questions.jsonl, adapter-clock.json and run-end.json among them.
func (r *timelineRecorder) close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return r.writeErr
	}
	r.closed = true
	r.keep(0, r.pcm.Flush())
	r.keep(0, r.pcmFile.Close())
	r.keep(0, r.frag.Flush())
	r.keep(0, r.fragFile.Close())
	r.keep(0, writeTimelineQuestions(r.dir, r.questions))
	r.keep(0, writeTimelineClock(r.dir, r.clockFault))
	r.keep(0, writeTimelineEnd(r.dir, r.stopped, !r.endHeld))
	return r.writeErr
}

// timelineClockLine is adapter-clock.json: the live run's check that every Trace event's n was
// the instrument's own count of the primary stream, and its first fault ("" when none). The kept
// files cannot show it again: a count the adapter skipped leaves them consistent with each other.
type timelineClockLine struct {
	Fault *string `json:"fault"`
}

// writeTimelineClock writes adapter-clock.json with the live run's clock fault, "" for none.
func writeTimelineClock(dir, fault string) error {
	data, err := json.Marshal(timelineClockLine{Fault: &fault})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, timelineClockFile), append(data, '\n'), 0o600)
}

// timelineEndLine is run-end.json: why the live run stopped before its questions were done ("" when
// it did not): the recorder leaving pause, an interrupt, a session that would not open, or a short
// end (the session ending; timelineUnanswered questions in a row with no answer). The kept files
// cannot show it: a run cut short looks like a shorter run. Final is set once nothing more can
// change how the run ended: its last status read and interrupt check are over.
type timelineEndLine struct {
	Stopped *string `json:"stopped"`
	Final   bool    `json:"final"`
}

// writeTimelineEnd writes run-end.json with why the live run stopped early, "" for a normal end,
// final or provisional.
func writeTimelineEnd(dir, stopped string, final bool) error {
	data, err := json.Marshal(timelineEndLine{Stopped: &stopped, Final: final})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, timelineEndFile), append(data, '\n'), 0o600)
}

// writeTimelineQuestions writes questions.jsonl: one line per question asked, in order.
func writeTimelineQuestions(dir string, questions []timelineQuestion) error {
	var buf bytes.Buffer
	for _, q := range questions {
		line := timelineQuestionLine{Name: q.name, Kind: q.kind, N: q.start}
		if q.interrupt >= 0 {
			line.Interrupt = &q.interrupt
		}
		data, err := json.Marshal(line)
		if err != nil {
			return err
		}
		buf.Write(append(data, '\n'))
	}
	return os.WriteFile(filepath.Join(dir, timelineQuestionsFile), buf.Bytes(), 0o600)
}

// timelineKeptError is why a kept directory cannot be scored: its files disagree with each other.
type timelineKeptError struct{ err error }

func (e *timelineKeptError) Error() string { return e.err.Error() }

func keptErrorf(format string, args ...any) error {
	return &timelineKeptError{err: fmt.Errorf(format, args...)}
}

// loadTimelineTrace reads a kept run's directory for -score: primary.pcm, cut into the 100 ms
// deltas GPT-Live's primary connection sends; transcript.jsonl; questions.jsonl, or, with none (a
// run kept before the kinds, as run 2), one list question from the stream's start;
// adapter-clock.json, the live run's check of the adapter's count; and run-end.json, why the
// live run stopped early. Each SpeechEnded is placed where D1 closes its speech. An unreadable
// directory or file is an error; files that disagree are a timelineKeptError.
func loadTimelineTrace(dir string) (*timelineTrace, error) {
	tr := &timelineTrace{dir: dir}
	pcm, err := os.Open(filepath.Join(dir, "primary.pcm"))
	if err != nil {
		return nil, err
	}
	defer func() { _ = pcm.Close() }()
	read := bufio.NewReaderSize(pcm, 1<<16)
	buf := make([]byte, 2*timelineDeltaSamples)
	for {
		got, err := io.ReadFull(read, buf)
		if got >= 2 {
			d := timelineDeltaOf(tr.n, buf[:got/2*2])
			tr.deltas = append(tr.deltas, d)
			tr.n += int64(d.samples)
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "transcript.jsonl"))
	if err != nil {
		return nil, err
	}
	for k, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var f gptlive.Fragment
		if err := json.Unmarshal(line, &f); err != nil {
			return nil, keptErrorf("transcript.jsonl line %d: %v", k+1, err)
		}
		switch {
		case f.N < 0 || f.N > tr.n:
			return nil, keptErrorf("transcript.jsonl line %d arrived at sample %d, outside primary.pcm's %d", k+1, f.N, tr.n)
		case f.N%timelineDeltaSamples != 0:
			return nil, keptErrorf("transcript.jsonl line %d arrived at sample %d, inside a 100 ms delta: the kept stream's deltas were not all 100 ms", k+1, f.N)
		case len(tr.fragments) > 0 && f.N < tr.fragments[len(tr.fragments)-1].N:
			return nil, keptErrorf("transcript.jsonl line %d arrived before the line above it", k+1)
		}
		tr.fragments = append(tr.fragments, f)
	}
	data, err = os.ReadFile(filepath.Join(dir, timelineQuestionsFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		tr.questions, tr.noQuestions = []timelineQuestion{{name: "the whole run", kind: kindList, interrupt: -1}}, true
	case err != nil:
		return nil, err
	default:
		for k, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
			var q timelineQuestionLine
			if err := json.Unmarshal(line, &q); err != nil {
				return nil, keptErrorf("%s line %d: %v", timelineQuestionsFile, k+1, err)
			}
			if !slices.Contains(timelineKinds, q.Kind) || q.N < 0 || q.N > tr.n || len(tr.questions) > 0 && q.N < tr.questions[len(tr.questions)-1].start {
				return nil, keptErrorf("%s line %d: kind %q at sample %d is no question of this run", timelineQuestionsFile, k+1, q.Kind, q.N)
			}
			question := timelineQuestion{name: q.Name, kind: q.Kind, start: q.N, interrupt: -1}
			if q.Interrupt != nil {
				question.interrupt = *q.Interrupt
			}
			tr.questions = append(tr.questions, question)
		}
		if len(tr.questions) == 0 {
			return nil, keptErrorf("%s names no question", timelineQuestionsFile)
		}
	}
	data, err = os.ReadFile(filepath.Join(dir, timelineClockFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		tr.clockUnchecked = true
	case err != nil:
		return nil, err
	default:
		var clock timelineClockLine
		if err := json.Unmarshal(data, &clock); err != nil || clock.Fault == nil {
			return nil, keptErrorf("%s holds no fault, not even \"\": %s", timelineClockFile, bytes.TrimSpace(data))
		}
		tr.clockFault = *clock.Fault
	}
	data, err = os.ReadFile(filepath.Join(dir, timelineEndFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		tr.endUnchecked = true
	case err != nil:
		return nil, err
	default:
		var end timelineEndLine
		if err := json.Unmarshal(data, &end); err != nil || end.Stopped == nil {
			return nil, keptErrorf("%s holds no stop reason, not even \"\": %s", timelineEndFile, bytes.TrimSpace(data))
		}
		tr.stopped, tr.endUnfinished = *end.Stopped, !end.Final
	}
	for _, sp := range timelineSpeeches(tr.deltas) {
		tr.speechEnds = append(tr.speechEnds, sp.out.end)
	}
	return tr, nil
}

// timelineSpan is [start, end) on the primary stream, in samples.
type timelineSpan struct{ start, end int64 }

// timelineSpeech is one of D1's speeches: its first loud frame's start, its last loud frame's
// end, and the samples of it the Output got (out), from its pre-roll's first voiced frame (D3)
// to the end of its closing delta.
type timelineSpeech struct {
	firstLoud, lastLoudEnd int64
	out                    timelineSpan
}

// timelineSpeeches applies D1 and D3 to the stream as the session does: a speech opens at the
// first delta holding a loud frame, with the up-to-two deltas just before it that lay outside
// any speech as its pre-roll, from their first voiced frame, and closes at the end of the delta
// in which Z with no loud frame completes.
func timelineSpeeches(deltas []timelineDelta) []timelineSpeech {
	var speeches []timelineSpeech
	open := false
	var quiet int64
	var recent []int
	for i, d := range deltas {
		opened := false
		for f, loud := range d.loud {
			from := d.start + int64(f*timelineFrame)
			to := min(from+timelineFrame, d.start+int64(d.samples))
			switch {
			case loud:
				if !open {
					open, opened = true, true
					speeches = append(speeches, timelineSpeech{firstLoud: from, out: timelineSpan{start: d.start}})
				}
				quiet = 0
				speeches[len(speeches)-1].lastLoudEnd = to
			case open:
				quiet += to - from
			}
		}
		if !open {
			if recent = append(recent, i); len(recent) > 2 {
				recent = recent[1:]
			}
			continue
		}
		sp := &speeches[len(speeches)-1]
		if opened {
			from, next := len(recent), d.start
			for from > 0 && deltas[recent[from-1]].start+int64(deltas[recent[from-1]].samples) == next {
				from--
				next = deltas[recent[from]].start
			}
			for _, k := range recent[from:] {
				if deltas[k].voiced >= 0 {
					sp.out.start = deltas[k].start + int64(deltas[k].voiced)
					break
				}
			}
			recent = recent[:0]
		}
		sp.out.end = d.start + int64(d.samples)
		if quiet >= timelineZ {
			open = false
		}
	}
	return speeches
}

// timelineLoudFrames is the stream's loud 20 ms frames as the rule reads them, each with its
// speech's id: its index among speeches, from 1.
func timelineLoudFrames(deltas []timelineDelta, speeches []timelineSpeech) []gptlive.LoudFrame {
	var out []gptlive.LoudFrame
	s := 0
	for _, d := range deltas {
		for f, loud := range d.loud {
			if !loud {
				continue
			}
			from := d.start + int64(f*timelineFrame)
			for s+1 < len(speeches) && speeches[s+1].firstLoud <= from {
				s++
			}
			out = append(out, gptlive.LoudFrame{Span: gptlive.Span{Start: from, End: min(from+timelineFrame, d.start+int64(d.samples))}, Speech: uint64(s + 1)})
		}
	}
	return out
}

// timelineWord is one Deepgram word matched to the transcript word it is: that word's index
// among the transcript's words, its audio on the primary stream, in ms, and its offsets from
// its transcript times, in ms.
type timelineWord struct {
	said                     int
	text                     string
	audioStartMS, audioEndMS float64
	endOff, startOff         int64
}

// coverageWord is a word returned by Deepgram, including those excluded from the
// measurement. end is on the primary sample clock.
type coverageWord struct {
	end      int64
	speech   int
	measured bool
}

// timelineReport is a run's report: its lines, its verdict, and the numbers they give.
type timelineReport struct {
	lines          []string
	verdict        string
	words, regions int
	longestPauseMS int64
	splits         []int64
	scored         []timelineScored
}

func (rep *timelineReport) printf(format string, args ...any) {
	rep.lines = append(rep.lines, fmt.Sprintf(format, args...))
}

func samplesMS(n int64) float64 { return float64(n) * 1000 / timelineRate }

// timelineRegion is Deepgram's answer for one speech's region of the primary stream, as
// deepgram-regions.json holds it: [start, end) in samples, and its words, timed from its start.
type timelineRegion struct {
	Region [2]int64       `json:"region"`
	Words  []deepgramWord `json:"words"`
}

// timelineRegions is Deepgram's words for each speech's region, from timelineRegionPad before
// its first loud frame to timelineRegionPad after its last: as deepgram-regions.json holds
// them when the run's directory has it, which must give this run's regions, else asked of
// Deepgram and written there.
func timelineRegions(ctx context.Context, tr *timelineTrace, dg *timelineDeepgram, speeches []timelineSpeech, pcm io.ReaderAt) ([]timelineRegion, error) {
	spans := make([]timelineSpan, len(speeches))
	for k, sp := range speeches {
		spans[k] = timelineSpan{max(0, sp.firstLoud-timelineRegionPad), min(tr.n, sp.lastLoudEnd+timelineRegionPad)}
	}
	path := filepath.Join(tr.dir, timelineRegionsFile)
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		var regions []timelineRegion
		if err := json.Unmarshal(data, &regions); err != nil {
			return nil, fmt.Errorf("%s: %w", timelineRegionsFile, err)
		}
		if len(regions) != len(spans) {
			return nil, fmt.Errorf("%s holds %d regions; this run has %d speeches", timelineRegionsFile, len(regions), len(spans))
		}
		for k, rg := range regions {
			if rg.Region != [2]int64{spans[k].start, spans[k].end} {
				return nil, fmt.Errorf("%s's region %d is %v; this run's speech %d gives [%d %d]", timelineRegionsFile, k+1, rg.Region, k+1, spans[k].start, spans[k].end)
			}
		}
		return regions, nil
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	regions := make([]timelineRegion, len(spans))
	for k, span := range spans {
		audio := make([]byte, 2*(span.end-span.start))
		if _, err := pcm.ReadAt(audio, 2*span.start); err != nil {
			return nil, fmt.Errorf("the primary stream: %w", err)
		}
		words, err := dg.words(ctx, audio)
		if err != nil {
			return nil, fmt.Errorf("the speech at %.2f s (%d of %d) was not transcribed: %w", samplesMS(span.start)/1000, k+1, len(spans), err)
		}
		regions[k] = timelineRegion{Region: [2]int64{span.start, span.end}, Words: words}
	}
	data, err = json.Marshal(regions)
	if err == nil {
		err = os.WriteFile(path, data, 0o600)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", timelineRegionsFile, err)
	}
	return regions, nil
}

// analyseTimeline reads a run: the answers and their quiet runs; each speech's word times from
// Deepgram, matched to the transcript's words; each measured word's window and outcome by D18's
// rule; the report per kind of question, windows.jsonl, the controls, and the verdict.
func analyseTimeline(ctx context.Context, tr *timelineTrace, dg *timelineDeepgram, o *timelineOptions) *timelineReport {
	rep := &timelineReport{}
	// Deepgram hears every run, the scoring of a kept one included: control (b) asks it again.
	if dg.unready != nil {
		rep.verdict = fmt.Sprintf("UNKNOWN: deepgram: %v", dg.unready)
		return rep
	}
	speeches := timelineSpeeches(tr.deltas)
	loud := timelineLoudFrames(tr.deltas, speeches)
	spans := make([]timelineSpan, len(loud))
	for i, f := range loud {
		spans[i] = timelineSpan{f.Start, f.End}
	}
	answers := timelineAnswers(tr, spans)
	rep.longestPauseMS = int64(math.Round(samplesMS(answers.longest)))
	for _, s := range answers.splits {
		rep.splits = append(rep.splits, s.quietMS)
	}
	pcm, err := os.Open(filepath.Join(tr.dir, "primary.pcm"))
	if err != nil {
		rep.verdict = fmt.Sprintf("UNKNOWN: the primary stream cannot be read: %v", err)
		return rep
	}
	defer func() { _ = pcm.Close() }()
	regions, err := timelineRegions(ctx, tr, dg, speeches, pcm)
	if err != nil {
		rep.verdict = "UNKNOWN: " + err.Error()
		return rep
	}
	// A word is measured only when its text occurs once in the whole transcript and once in
	// Deepgram's words for the run: then the two can be nothing but each other, whatever
	// their times, and a word whose audio lies far from its transcript times is still found.
	// Every other word, "the" and every repeat, is not measured and decides nothing.
	said := gptlive.TranscriptWords(tr.fragments)
	saidNorms := make([]string, len(said))
	for i := range said {
		saidNorms[i] = said[i].Norm
	}
	var heardNorms []string
	for _, rg := range regions {
		for _, hw := range rg.Words {
			heardNorms = append(heardNorms, gptlive.NormWord(hw.Word))
		}
	}
	pairs, crossed := timelineUniquePairs(saidNorms, heardNorms)
	match := make(map[int]int, len(pairs)) // heard index → said index
	for _, p := range pairs {
		match[p.heard] = p.said
	}
	var words []timelineWord
	var coverage []coverageWord
	matched := make([]int, len(regions))
	untimed, next := 0, 0
	for k, rg := range regions {
		baseMS := samplesMS(rg.Region[0])
		for i, hw := range rg.Words {
			m, ok := match[next]
			next++
			coverage = append(coverage, coverageWord{
				end: int64(math.Round((baseMS + hw.End*1000) * timelinePerMS)), speech: k,
			})
			// The instrument skips each region's first word, which whisper-1 gave the region's
			// leading silence; the drift analysis measured Deepgram's the same way.
			if !ok || i == 0 {
				continue
			}
			if !said[m].Timed {
				untimed++
				continue
			}
			start, end := baseMS+hw.Start*1000, baseMS+hw.End*1000
			words = append(words, timelineWord{
				said: m, text: said[m].Norm, audioStartMS: start, audioEndMS: end,
				endOff:   int64(math.Round(end - float64(said[m].EndMS))),
				startOff: int64(math.Round(start - float64(said[m].StartMS))),
			})
			matched[k]++
			coverage[len(coverage)-1].measured = true
		}
	}
	window := o.window
	if window == nil {
		window = timelineD18Window
	}
	ruled := timelineRule(tr, said, loud)
	scored := ruled.score(tr, said, words, window)
	rep.scored, rep.words, rep.regions = scored, len(words), len(regions)

	if tr.noQuestions {
		rep.printf("gptlive-timeline: no %s, so the run is one list question; %d words measured in %d regions", timelineQuestionsFile, len(words), len(regions))
	} else {
		rep.printf("gptlive-timeline: %d questions, %.1f s of answer audio; %d words measured in %d regions", len(tr.questions), float64(answers.audio)/timelineRate, len(words), len(regions))
	}
	rep.printf("primary stream: %.1f s", samplesMS(tr.n)/1000)
	if !tr.noQuestions {
		reportTimelineQuestions(rep, tr, spans)
	}
	anchored := 0
	for _, a := range ruled.anchors {
		if a.Reason == "" {
			anchored++
		}
	}
	rep.printf("runs: %d; anchors: %d", len(ruled.runs), anchored)
	for k, a := range ruled.anchors {
		if a.Reason != "" {
			first := tr.fragments[ruled.runs[k].First]
			rep.printf("run %d (from fragment %d, which arrived at %.2f s): no anchor: %s", k+1, ruled.runs[k].First, samplesMS(first.N)/1000, a.Reason)
		}
	}
	kinds := tr.kinds()
	tallies := tallyTimeline(tr, scored, loud, ruled.arrivals, kinds)
	for _, kind := range append([]string{"overall"}, kinds...) {
		reportTimelineTally(rep, kind, tallies[kind])
	}
	if before := tallies[""]; before != nil && before.measured > 0 {
		rep.printf("NOTE: %d measured words came before the first question and are in no kind", before.measured)
	}
	uncovered := ""
	if tr.noQuestions {
		rep.printf("NOTE: with no %s, where each answer starts is not known: the positional coverage, the quiet runs inside an answer and its splits are not reported", timelineQuestionsFile)
	} else {
		uncovered = reportTimelineCoverage(rep, tr.questions, coverage, spans, speeches)
	}
	rep.printf("matching: %d transcript words and %d Deepgram words; %d occur once in each, %d of them dropped as out of order; no other word is measured", len(said), len(heardNorms), len(pairs)+crossed, crossed)
	if untimed > 0 {
		rep.printf("NOTE: %d words that occur once in each have a delta with no start_ms or end_ms, and are not measured", untimed)
	}
	ends, starts := make([]int64, len(words)), make([]int64, len(words))
	for i, word := range words {
		ends[i], starts[i] = word.endOff, word.startOff
	}
	rep.printf("end offset (word audio end - fragment end_ms): %s", offsetStats(ends, true))
	rep.printf("start offset (word audio start - fragment start_ms): %s", offsetStats(starts, false))
	mid := samplesMS(tr.n) / 2
	for _, half := range []struct {
		name  string
		first bool
	}{{"first half", true}, {"second half", false}} {
		var e, s []int64
		for _, word := range words {
			if (word.audioEndMS < mid) == half.first {
				e, s = append(e, word.endOff), append(s, word.startOff)
			}
		}
		rep.printf("%s: %d words; end %s; start %s", half.name, len(e), offsetStats(e, true), offsetStats(s, false))
	}
	if !tr.noQuestions {
		if answers.longestQ == "" {
			rep.printf("longest run with no loud frame inside one answer: none; Z is %d ms", timelineZ*1000/timelineRate)
		} else {
			rep.printf("longest run with no loud frame inside one answer: %d ms (%s, at %.2f s); Z is %d ms", rep.longestPauseMS, answers.longestQ, samplesMS(answers.longestAt)/1000, timelineZ*1000/timelineRate)
		}
		for _, s := range answers.splits {
			rep.printf("split: %s at %.2f s, quiet run %d ms", s.question, samplesMS(s.at)/1000, s.quietMS)
		}
	}
	var unsubmitted int64
	for _, word := range words {
		at := int64(word.audioEndMS * timelinePerMS)
		got := int64(0)
		for _, sp := range speeches {
			got += max(0, min(sp.out.end, at)-sp.out.start)
		}
		unsubmitted = max(unsubmitted, at-got)
	}
	rep.printf("NOTE: on the Output's clock (submitted samples only) a word's time moves by up to %d ms: the Output never gets the deltas between speeches, which the primary clock counts", int64(math.Round(samplesMS(unsubmitted))))
	for _, rg := range tr.fragmentResets() {
		rep.printf("NOTE: a fragment's start_ms (%d) is below the one before it: the session's timeline reset, and every word from the first such fragment on is unknown (D15)", rg)
	}
	if err := writeTimelineWindows(tr, said, scored); err != nil {
		rep.verdict = fmt.Sprintf("UNKNOWN: %s could not be written: %v", timelineWindowsFile, err)
		return rep
	}

	if tr.clockFault != "" {
		rep.verdict = "FAIL: the adapter's clock is not the primary stream's (" + tr.clockFault + ")"
		return rep
	}
	// Control (a) and the verdict take the one decision, timelineOutside: a control that the
	// decision lets through means the decision that passes the run cannot fail.
	controlA := controlTimelineCoverage(rep, scored, tr)
	insertOK, insertRan := false, false
	for k, rg := range regions {
		if matched[k] < timelineInsertWords || len(rg.Words) < 4 {
			continue
		}
		audio := make([]byte, 2*(rg.Region[1]-rg.Region[0]))
		if _, err := pcm.ReadAt(audio, 2*rg.Region[0]); err != nil {
			rep.printf("control (b): %v", err)
			break
		}
		line, ok := insertControl(ctx, dg, audio, rg.Words)
		rep.printf("control (b): 1000 ms of zeros after word 3 of the speech at %.2f s: %s", samplesMS(rg.Region[0])/1000, line)
		insertOK, insertRan = ok, true
		break
	}
	rep.verdict = timelineVerdict(tr, scored, tallies, kinds, controlA, insertOK, insertRan, uncovered)
	return rep
}

// timelineVerdict is a run's verdict (D22), per kind of question asked, once its controls ran.
// A word outside its window FAILs the run only on word times control (b) showed follow the
// audio, only once control (a) showed the check can fail, and only on arrival counts the live
// run checked; a kind short of words, or of known words, then makes it UNKNOWN.
func timelineVerdict(tr *timelineTrace, scored []timelineScored, tallies map[string]*timelineTally, kinds []string, controlA string, insertOK, insertRan bool, sample string) string {
	windowed := slices.ContainsFunc(scored, func(s timelineScored) bool { return s.windowed })
	var short, unknown, counts []string
	for _, kind := range kinds {
		t := tallies[kind]
		counts = append(counts, fmt.Sprintf("%s %d measured, %d unknown", kind, t.measured, t.unknown))
		if t.measured < timelineKindWords {
			short = append(short, fmt.Sprintf("%s %d", kind, t.measured))
		}
		if kind != kindBarge && t.unknown*100 > timelineUnknownPercent*t.measured {
			unknown = append(unknown, fmt.Sprintf("%s %d of %d", kind, t.unknown, t.measured))
		}
	}
	switch outside := timelineOutside(scored, tr); {
	case tr.stopped != "":
		return "UNKNOWN: " + tr.stopped
	case insertRan && !insertOK:
		return "UNKNOWN: Deepgram's word times do not follow the audio"
	case controlA != "":
		return "UNKNOWN: the coverage check cannot fail (" + controlA + ")"
	case tr.clockUnchecked:
		return fmt.Sprintf("UNKNOWN: the kept run holds no %s, the live run's check that the adapter counted the primary stream as the instrument did; every window rests on those counts", timelineClockFile)
	case tr.endUnchecked:
		return fmt.Sprintf("UNKNOWN: the kept run holds no %s, which says whether the live run stopped before its questions were done", timelineEndFile)
	case outside != "" && insertRan:
		return "FAIL: " + outside
	case len(short) > 0:
		return fmt.Sprintf("UNKNOWN: measured words by kind: %s; each kind needs %d", strings.Join(short, ", "), timelineKindWords)
	case !insertRan:
		return fmt.Sprintf("UNKNOWN: control (b) did not run: no speech has %d measured words", timelineInsertWords)
	case !windowed:
		return "UNKNOWN: the coverage check cannot fail: no measured word has a window"
	case len(unknown) > 0:
		return fmt.Sprintf("UNKNOWN: unknown words by kind: %s, more than %d%%", strings.Join(unknown, ", "), timelineUnknownPercent)
	case sample != "":
		return fmt.Sprintf("PASS (sample; %s): every measured word lies inside its window; %s", sample, strings.Join(counts, "; "))
	}
	return "PASS: every measured word lies inside its window; " + strings.Join(counts, "; ")
}

// kinds is the kinds of the questions asked, in the report's order.
func (tr *timelineTrace) kinds() []string {
	var kinds []string
	for _, kind := range timelineKinds {
		if slices.ContainsFunc(tr.questions, func(q timelineQuestion) bool { return q.kind == kind }) {
			kinds = append(kinds, kind)
		}
	}
	return kinds
}

// questionAt is the question whose answer holds sample at: the last asked at or before it; -1
// before the first.
func (tr *timelineTrace) questionAt(at float64) int {
	return sort.Search(len(tr.questions), func(i int) bool { return float64(tr.questions[i].start) > at }) - 1
}

// kindAt is the kind of the question whose answer holds sample at; "" before the first.
func (tr *timelineTrace) kindAt(at float64) string {
	if q := tr.questionAt(at); q >= 0 {
		return tr.questions[q].kind
	}
	return ""
}

// reportTimelineQuestions reports the questions: how many were asked, how many distinct ones
// were answered (a loud frame in their answer), and each asked more than once.
func reportTimelineQuestions(rep *timelineReport, tr *timelineTrace, loud []timelineSpan) {
	asked := map[string]int{}
	answered := map[string]bool{}
	for i, q := range tr.questions {
		asked[q.name]++
		end := int64(math.MaxInt64)
		if i+1 < len(tr.questions) {
			end = tr.questions[i+1].start
		}
		if k := sort.Search(len(loud), func(k int) bool { return loud[k].start >= q.start }); k < len(loud) && loud[k].start < end {
			answered[q.name] = true
		}
	}
	var twice []string
	for _, q := range tr.questions {
		if n := asked[q.name]; n > 1 {
			twice = append(twice, fmt.Sprintf("%s %d times", q.name, n))
			asked[q.name] = 0
		}
	}
	line := fmt.Sprintf("questions: %d asked; %d distinct ones answered", len(tr.questions), len(answered))
	if len(twice) > 0 {
		line += "; asked more than once: " + strings.Join(twice, ", ") + " (words their answers repeat occur more than once and are not measured; give more questions)"
	}
	rep.printf("%s", line)
}

// timelineWindowFunc is a window rule: word i's window from its run's anchor, or ok false when
// it has none.
type timelineWindowFunc func(fragments []gptlive.Fragment, words []gptlive.Word, i int, anchor gptlive.Anchored) (window gptlive.Span, ok bool)

// timelineD18Window is D18's window: none when the run has no anchor.
func timelineD18Window(fragments []gptlive.Fragment, words []gptlive.Word, i int, anchor gptlive.Anchored) (gptlive.Span, bool) {
	if anchor.Reason != "" {
		return gptlive.Span{}, false
	}
	return gptlive.DeliveryRule.WordWindow(fragments, words, i, anchor.A)
}

// Why a measured word with a window is unknown (D18's outcome); a word whose run has no anchor
// is unknown for its anchor's reason.
const (
	unknownGuard       = "G-b"
	unknownTwoSpeeches = "two speeches"
	unknownNoLoud      = "no loud frame"
	unknownUndecided   = "undecided at the stream's end"
)

// timelineReasons are the reasons the report counts, in its order.
var timelineReasons = []string{gptlive.UnknownReset, gptlive.UnknownIncomplete, gptlive.NoAnchorLoudBefore, gptlive.NoAnchorTooLate, unknownGuard, unknownTwoSpeeches, unknownNoLoud}

// timelineRuled is D18's rule over a whole run: its runs, each run's anchor, each transcript
// word's run (-1 in none), the lettered fragments' arrivals, each time G-b fires, and the
// session's timeline reset (-1 for none).
type timelineRuled struct {
	runs     []gptlive.Run
	anchors  []gptlive.Anchored
	runOf    []int
	arrivals []int64
	firings  []int64
	loud     []gptlive.LoudFrame
	reset    int
}

func timelineRule(tr *timelineTrace, said []gptlive.Word, loud []gptlive.LoudFrame) *timelineRuled {
	rule := gptlive.DeliveryRule
	r := &timelineRuled{runs: rule.Runs(tr.fragments, said), runOf: slices.Repeat([]int{-1}, len(said)), loud: loud, reset: gptlive.Reset(tr.fragments)}
	for i := range tr.fragments {
		if tr.fragments[i].Lettered() {
			r.arrivals = append(r.arrivals, tr.fragments[i].N)
		}
	}
	for k, run := range r.runs {
		a, decided := rule.Anchor(&tr.fragments[run.First], loud, tr.n)
		if !decided {
			a = gptlive.Anchored{Reason: unknownUndecided}
		}
		r.anchors = append(r.anchors, a)
		for _, w := range run.Words {
			r.runOf[w] = k
		}
	}
	for after := int64(-1); ; {
		f, fired := rule.Guard(loud, r.arrivals, after)
		if !fired {
			break
		}
		r.firings = append(r.firings, f.End)
		after = f.End
	}
	return r
}

// timelineScored is one measured word as D18 decides it: its question, run and anchor, its
// window (windowed false when it has none), its owner, its decision (H2's release, -1 when the
// stream ended first), why it is unknown ("" when confirmed), and its audio, in samples.
type timelineScored struct {
	word                 timelineWord
	question, run        int
	anchor               gptlive.Anchored
	window               gptlive.Span
	windowed             bool
	owner                uint64
	ambiguous            bool
	decided              int64
	unknown              string
	audioStart, audioEnd float64
}

// outside says whether the word's audio lies outside its window.
func (s *timelineScored) outside() bool {
	return s.windowed && (float64(s.window.Start) > s.audioStart || float64(s.window.End) < s.audioEnd)
}

// score decides each measured word as the session would: unknown when it holds a fragment at or
// after the session's timeline reset or one with no times or event_id (D15, D19), when its run
// has no anchor, when G-b fires between its first lettered text's arrival and its decision, when
// loud frames of two speeches lie in its window, or when no frame in its window is loud; else
// confirmed. The instrument holds and drops nothing it can see, so no word is held. A word
// unknown under D15 or D19 keeps its window, which the coverage check still reads.
func (r *timelineRuled) score(tr *timelineTrace, said []gptlive.Word, words []timelineWord, window timelineWindowFunc) []timelineScored {
	out := make([]timelineScored, len(words))
	for i, w := range words {
		s := timelineScored{word: w, run: r.runOf[w.said], decided: -1, audioStart: w.audioStartMS * timelinePerMS, audioEnd: w.audioEndMS * timelinePerMS}
		s.question = tr.questionAt(s.audioStart)
		s.anchor = gptlive.Anchored{Reason: gptlive.NoAnchorNoTimes}
		if s.run >= 0 {
			s.anchor = r.anchors[s.run]
		}
		s.window, s.windowed = window(tr.fragments, said, w.said, s.anchor)
		invalid := gptlive.Invalid(tr.fragments, &said[w.said], r.reset)
		if !s.windowed {
			s.unknown = cmp.Or(invalid, s.anchor.Reason)
			out[i] = s
			continue
		}
		decided, ok := gptlive.DeliveryRule.Quiet(s.window.End, r.loud, r.arrivals, tr.n)
		if ok {
			s.decided = decided
		}
		arrived := tr.fragments[said[w.said].First].N
		s.owner, s.ambiguous = gptlive.Owner(s.window, r.loud)
		switch {
		case invalid != "":
			s.unknown = invalid
		case slices.ContainsFunc(r.firings, func(at int64) bool { return arrived <= at && (!ok || at <= decided) }):
			s.unknown = unknownGuard
		case s.ambiguous:
			s.unknown = unknownTwoSpeeches
		case s.owner == 0:
			s.unknown = unknownNoLoud
		case !ok:
			s.unknown = unknownUndecided
		}
		out[i] = s
	}
	return out
}

// timelineTally is one kind's measured words: how many, how many outside their windows and
// unknown, by reason, their delays after their audio ends with the window alone and with H2,
// in ms, and the largest gap from the latest lettered text to a loud frame's end (-1 for none).
type timelineTally struct {
	measured, outside, unknown int
	reasons                    map[string]int
	delays, h2                 []float64
	gap                        int64
}

// tallyTimeline tallies the measured words and loud frames overall and per kind: a word's kind
// is its question's, a loud frame's that of the question whose answer it starts in. "" holds
// those before the first question.
func tallyTimeline(tr *timelineTrace, scored []timelineScored, loud []gptlive.LoudFrame, arrivals []int64, kinds []string) map[string]*timelineTally {
	tallies := map[string]*timelineTally{}
	for _, kind := range append([]string{"overall", ""}, kinds...) {
		tallies[kind] = &timelineTally{reasons: map[string]int{}, gap: -1}
	}
	for i := range scored {
		s, kind := &scored[i], ""
		if s.question >= 0 {
			kind = tr.questions[s.question].kind
		}
		for _, t := range []*timelineTally{tallies["overall"], tallies[kind]} {
			t.measured++
			if s.outside() {
				t.outside++
			}
			if s.unknown != "" {
				t.unknown++
				t.reasons[s.unknown]++
			}
			if s.windowed {
				t.delays = append(t.delays, (float64(s.window.End)-s.audioEnd)/timelinePerMS)
				if s.decided >= 0 {
					t.h2 = append(t.h2, (float64(s.decided)-s.audioEnd)/timelinePerMS)
				}
			}
		}
	}
	j := 0
	for _, f := range loud {
		for j < len(arrivals) && arrivals[j] <= f.End {
			j++
		}
		if j == 0 {
			continue
		}
		gap := f.End - arrivals[j-1]
		for _, t := range []*timelineTally{tallies["overall"], tallies[tr.kindAt(float64(f.Start))]} {
			t.gap = max(t.gap, gap)
		}
	}
	return tallies
}

// reportTimelineTally reports one kind's tally.
func reportTimelineTally(rep *timelineReport, kind string, t *timelineTally) {
	var reasons []string
	for _, r := range timelineReasons {
		reasons = append(reasons, fmt.Sprintf("%s %d", r, t.reasons[r]))
	}
	if n := t.reasons[unknownUndecided]; n > 0 {
		reasons = append(reasons, fmt.Sprintf("%s %d", unknownUndecided, n))
	}
	if n := t.reasons[gptlive.NoAnchorNoTimes]; n > 0 {
		reasons = append(reasons, fmt.Sprintf("%s %d", gptlive.NoAnchorNoTimes, n))
	}
	rep.printf("words %s: %d measured, %d outside their windows, %d unknown (%s; holds and drops are not seen here)", kind, t.measured, t.outside, t.unknown, strings.Join(reasons, ", "))
	rep.printf("delay %s, from the word's audio end: window alone %s; with H2 %s", kind, delayStats(t.delays), delayStats(t.h2))
	if t.gap < 0 {
		rep.printf("G-b %s: no loud frame after text", kind)
	} else {
		rep.printf("G-b %s: largest gap from the latest text to a loud frame's end %d ms; G-b fires past %d ms", kind, int64(math.Round(samplesMS(t.gap))), gptlive.DeliveryRule.GuardMS)
	}
}

// delayStats is the median, 90th percentile, max and min of delays, in ms.
func delayStats(delays []float64) string {
	if len(delays) == 0 {
		return "none"
	}
	s := slices.Sorted(slices.Values(delays))
	return fmt.Sprintf("median %.0f, p90 %.0f, max %.0f, min %.0f ms", timelinePercentile(s, 50), timelinePercentile(s, 90), s[len(s)-1], s[0])
}

// timelinePercentile is the p-th percentile of sorted, interpolated linearly between its closest
// ranks, as numpy's default.
func timelinePercentile(sorted []float64, p float64) float64 {
	at := p / 100 * float64(len(sorted)-1)
	lo := int(math.Floor(at))
	hi := min(lo+1, len(sorted)-1)
	return sorted[lo] + (sorted[hi]-sorted[lo])*(at-float64(lo))
}

// timelineOutside is the coverage check, the one the verdict and control (a) take: the measured
// words whose audio lies outside their windows, by kind; "" when none does.
func timelineOutside(scored []timelineScored, tr *timelineTrace) string {
	byKind := map[string]int{}
	total := 0
	for i := range scored {
		if scored[i].outside() {
			total++
			kind := ""
			if q := scored[i].question; q >= 0 {
				kind = tr.questions[q].kind
			}
			byKind[kind]++
		}
	}
	if total == 0 {
		return ""
	}
	var kinds []string
	for _, kind := range append(slices.Clone(timelineKinds), "") {
		if n := byKind[kind]; n > 0 {
			name := kind
			if name == "" {
				name = "before the first question"
			}
			kinds = append(kinds, fmt.Sprintf("%s %d", name, n))
		}
	}
	return fmt.Sprintf("%d of the measured words lie outside their windows (%s)", total, strings.Join(kinds, ", "))
}

// controlTimelineCoverage is control (a): the measured word with the least margin at its
// window's start has its audio start moved timelineShiftPast ms before that start, and, apart,
// the word with the least margin at its window's end has its audio end moved timelineShiftPast
// ms past that end. Each move must make the coverage check fail; it returns why the check
// cannot fail, "" when both did, or when no measured word has a window.
func controlTimelineCoverage(rep *timelineReport, scored []timelineScored, tr *timelineTrace) string {
	byStart, byEnd := -1, -1
	for i := range scored {
		s := &scored[i]
		if !s.windowed {
			continue
		}
		if byStart < 0 || s.audioStart-float64(s.window.Start) < scored[byStart].audioStart-float64(scored[byStart].window.Start) {
			byStart = i
		}
		if byEnd < 0 || float64(s.window.End)-s.audioEnd < float64(scored[byEnd].window.End)-scored[byEnd].audioEnd {
			byEnd = i
		}
	}
	if byStart < 0 {
		return ""
	}
	var failed []string
	for _, move := range []struct {
		name string
		i    int
		set  func(s *timelineScored)
	}{
		{"start before its window's start", byStart, func(s *timelineScored) {
			s.audioStart = float64(s.window.Start - timelineShiftPast*timelinePerMS)
		}},
		{"end past its window's end", byEnd, func(s *timelineScored) { s.audioEnd = float64(s.window.End + timelineShiftPast*timelinePerMS) }},
	} {
		moved := slices.Clone(scored)
		move.set(&moved[move.i])
		why := timelineOutside(moved, tr)
		result := "FAIL: " + why
		if why == "" {
			result = "PASS"
			failed = append(failed, "a word's audio "+move.name)
		}
		rep.printf("control (a): %q with its audio %s by %d ms: %s", scored[move.i].word.text, move.name, timelineShiftPast, result)
	}
	return strings.Join(failed, ", ")
}

// timelineWindowLine is one line of windows.jsonl: one measured word, its window and outcome.
// Samples are on the primary clock; window and audio bounds are in samples, delays in ms.
type timelineWindowLine struct {
	Word          int      `json:"word"`
	Text          string   `json:"text"`
	Question      string   `json:"question"`
	Kind          string   `json:"kind"`
	FirstFragment int      `json:"first_fragment"`
	LastFragment  int      `json:"last_fragment"`
	Run           int      `json:"run"`
	AnchorMS      *float64 `json:"anchor_ms"`
	AnchorReason  string   `json:"anchor_reason"`
	WindowStart   *int64   `json:"window_start"`
	WindowEnd     *int64   `json:"window_end"`
	AudioStart    float64  `json:"audio_start"`
	AudioEnd      float64  `json:"audio_end"`
	Owner         any      `json:"owner"`
	Covered       *bool    `json:"covered"`
	DelayMS       *float64 `json:"delay_ms"`
	H2DelayMS     *float64 `json:"h2_delay_ms"`
	Outcome       string   `json:"outcome"`
	UnknownReason string   `json:"unknown_reason"`
}

// writeTimelineWindows writes windows.jsonl to the run's directory: one line per measured word.
func writeTimelineWindows(tr *timelineTrace, said []gptlive.Word, scored []timelineScored) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for i := range scored {
		s := &scored[i]
		w := said[s.word.said]
		line := timelineWindowLine{
			Word: s.word.said, Text: s.word.text, FirstFragment: w.First, LastFragment: w.Last, Run: s.run,
			AnchorReason: s.anchor.Reason, AudioStart: s.audioStart, AudioEnd: s.audioEnd,
			Outcome: "confirmed", UnknownReason: s.unknown,
		}
		if s.question >= 0 {
			line.Question, line.Kind = tr.questions[s.question].name, tr.questions[s.question].kind
		}
		if s.run >= 0 && s.anchor.Reason == "" {
			a := float64(s.anchor.A) / timelinePerMS
			line.AnchorMS = &a
		}
		if s.unknown != "" {
			line.Outcome = "unknown"
		}
		line.Owner = s.owner
		if s.ambiguous {
			line.Owner = unknownTwoSpeeches
		}
		if s.windowed {
			start, end, covered := s.window.Start, s.window.End, !s.outside()
			delay := (float64(end) - s.audioEnd) / timelinePerMS
			line.WindowStart, line.WindowEnd, line.Covered, line.DelayMS = &start, &end, &covered, &delay
			if s.decided >= 0 {
				h2 := (float64(s.decided) - s.audioEnd) / timelinePerMS
				line.H2DelayMS = &h2
			}
		}
		if err := enc.Encode(line); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(tr.dir, timelineWindowsFile), buf.Bytes(), 0o600)
}

// timelineAnswerStats is what the answers' loud frames give: the answer audio, first to last
// loud frame of each answer; the longest run with no loud frame inside one answer, where it
// began and in whose answer; and each split, a SpeechEnded followed by a loud frame of the same
// answer.
type timelineAnswerStats struct {
	audio, longest, longestAt int64
	longestQ                  string
	splits                    []timelineSplit
}

// timelineSplit is one split: whose answer, where its quiet run began, and its length in ms.
type timelineSplit struct {
	question string
	at       int64
	quietMS  int64
}

// timelineAnswers reads each question's answer: the loud frames from its start to the next
// question's.
func timelineAnswers(tr *timelineTrace, loud []timelineSpan) timelineAnswerStats {
	type answer struct {
		name  string
		start int64
		loud  []timelineSpan
	}
	var stats timelineAnswerStats
	answers := make([]answer, len(tr.questions))
	for i, q := range tr.questions {
		end := int64(math.MaxInt64)
		if i+1 < len(tr.questions) {
			end = tr.questions[i+1].start
		}
		from := sort.Search(len(loud), func(k int) bool { return loud[k].start >= q.start })
		to := sort.Search(len(loud), func(k int) bool { return loud[k].start >= end })
		a := loud[from:to]
		answers[i] = answer{name: q.name, start: q.start, loud: a}
		if len(a) > 0 {
			stats.audio += a[len(a)-1].end - a[0].start
		}
		for k := 1; k < len(a); k++ {
			if gap := a[k].start - a[k-1].end; gap > stats.longest {
				stats.longest, stats.longestAt, stats.longestQ = gap, a[k-1].end, q.name
			}
		}
	}
	// A SpeechEnded is placed at the stream's count when it reached the instrument: the
	// session emits it with the delta that closed its speech, the next delta comes 100 ms
	// later, and a loud frame after it in the same answer means the answer went on in another
	// speech. Its quiet run is the one it came in. A cut at the session's close is followed by
	// no loud frame.
	seen := map[int64]bool{}
	for _, at := range tr.speechEnds {
		i := sort.Search(len(answers), func(k int) bool { return answers[k].start > at }) - 1
		if i < 0 {
			continue
		}
		a := answers[i].loud
		k := sort.Search(len(a), func(k int) bool { return a[k].end > at }) - 1
		if k < 0 || k+1 >= len(a) || seen[a[k].end] {
			continue
		}
		seen[a[k].end] = true
		stats.splits = append(stats.splits, timelineSplit{question: answers[i].name, at: a[k].end, quietMS: int64(math.Round(samplesMS(a[k+1].start - a[k].end)))})
	}
	return stats
}

// fragmentResets is the start_ms of each fragment whose start_ms is below the one before it's.
func (tr *timelineTrace) fragmentResets() []int64 {
	var resets []int64
	last := int64(math.MinInt64)
	for _, f := range tr.fragments {
		if f.StartMS == nil {
			continue
		}
		if *f.StartMS < last {
			resets = append(resets, *f.StartMS)
		}
		last = *f.StartMS
	}
	return resets
}

// timelinePair is a transcript word and a Deepgram word matched by identity: their normalised
// text occurs once in the transcript and once in Deepgram's words, so they can be nothing but
// each other.
type timelinePair struct {
	said, heard int
}

// timelineUniquePairs matches heard to said, two sequences of normalised words, by identity
// alone: a word is paired only when its text occurs exactly once in said and exactly once in
// heard. It returns the pairs in said's order, and how many pairs it dropped because their
// order crosses another pair's: one of two crossing pairs is wrong (a word the transcriber
// misheard as another's text), and nothing tells which, so both go. An empty word is never
// paired.
func timelineUniquePairs(said, heard []string) (pairs []timelinePair, crossed int) {
	heardAt := timelineOnce(heard)
	saidAt := timelineOnce(said)
	var found []timelinePair
	for i, w := range said {
		if j, ok := heardAt[w]; ok && j >= 0 && saidAt[w] == i {
			found = append(found, timelinePair{said: i, heard: j})
		}
	}
	// A pair crosses another when a pair before it in said comes after it in heard, or one
	// after it in said comes before it in heard.
	later := make([]int, len(found)+1) // later[k]: the least heard index of found[k:]
	later[len(found)] = len(heard)
	for k := len(found) - 1; k >= 0; k-- {
		later[k] = min(later[k+1], found[k].heard)
	}
	earlier := -1 // the greatest heard index of found[:k]
	for k, p := range found {
		if earlier > p.heard || later[k+1] < p.heard {
			crossed++
		} else {
			pairs = append(pairs, p)
		}
		earlier = max(earlier, p.heard)
	}
	return pairs, crossed
}

// timelineOnce is where each nonempty word of words occurs: its index when it occurs once, -1
// when it occurs more than once.
func timelineOnce(words []string) map[string]int {
	at := make(map[string]int, len(words))
	for i, w := range words {
		if w == "" {
			continue
		}
		if _, seen := at[w]; seen {
			at[w] = -1
		} else {
			at[w] = i
		}
	}
	return at
}

// offsetStats is the extreme (the largest when high, else the smallest), the median and the
// 90th percentile of offsets, in ms.
func offsetStats(offsets []int64, high bool) string {
	if len(offsets) == 0 {
		return "none"
	}
	sorted := slices.Sorted(slices.Values(offsets))
	name, extreme := "min", sorted[0]
	if high {
		name, extreme = "max", sorted[len(sorted)-1]
	}
	return fmt.Sprintf("%s %d ms, median %d ms, p90 %d ms", name, extreme, sorted[len(sorted)/2], sorted[9*len(sorted)/10])
}

// insertControl is control (b): a copy of a region's audio with 1,000 ms of zeros inserted
// between its third and fourth words, transcribed again. Each word that occurs once in each
// transcription (timelineUniquePairs) must move as the audio did: by at most 120 ms before the
// insert, by 1,000 +- 120 ms after it. The two edges that touch the zeros, the third word's
// end and the fourth's start, are not checked: a transcriber may give silence to the word
// beside it.
func insertControl(ctx context.Context, dg *timelineDeepgram, audio []byte, before []deepgramWord) (string, bool) {
	cut := int64(math.Round((before[2].End + before[3].Start) / 2 * timelineRate))
	cut = max(0, min(cut, int64(len(audio)/2)))
	inserted := make([]byte, 0, len(audio)+2*timelineInsert)
	inserted = append(inserted, audio[:2*cut]...)
	inserted = append(inserted, make([]byte, 2*timelineInsert)...)
	inserted = append(inserted, audio[2*cut:]...)
	after, err := dg.words(ctx, inserted)
	if err != nil {
		return err.Error(), false
	}
	moved := float64(timelineInsert) * 1000 / timelineRate
	var nBefore, nAfter int
	var worstBefore float64
	lowAfter, highAfter := math.Inf(1), math.Inf(-1)
	ok := true
	beforeNorms, afterNorms := make([]string, len(before)), make([]string, len(after))
	for i := range before {
		beforeNorms[i] = gptlive.NormWord(before[i].Word)
	}
	for j := range after {
		afterNorms[j] = gptlive.NormWord(after[j].Word)
	}
	// A word is compared only with the one word of its text in the other transcription.
	pairs, _ := timelineUniquePairs(beforeNorms, afterNorms)
	for _, p := range pairs {
		i, j := p.said, p.heard
		// Before the zeros, the third word's end touches them; after, the fourth's start.
		moves := []float64{(after[j].Start - before[i].Start) * 1000, (after[j].End - before[i].End) * 1000}
		if i <= 2 {
			nBefore++
			if i == 2 {
				moves = moves[:1]
			}
			for _, d := range moves {
				worstBefore = max(worstBefore, math.Abs(d))
				ok = ok && math.Abs(d) <= timelineInsertTolerance
			}
		} else {
			nAfter++
			if i == 3 {
				moves = moves[1:]
			}
			for _, d := range moves {
				lowAfter, highAfter = min(lowAfter, d), max(highAfter, d)
				ok = ok && math.Abs(d-moved) <= timelineInsertTolerance
			}
		}
	}
	if nBefore == 0 || nAfter == 0 {
		return fmt.Sprintf("matched %d words before the zeros and %d after", nBefore, nAfter), false
	}
	return fmt.Sprintf("%d words before moved at most %.0f ms, %d words after moved %.0f to %.0f ms", nBefore, worstBefore, nAfter, lowAfter, highAfter), ok
}

// coverageCount counts all Deepgram words available at a position, including region-first
// words, untimed words and words excluded by identity matching.
type coverageCount struct{ measured, available int }

func (c *coverageCount) add(measured bool) {
	c.available++
	if measured {
		c.measured++
	}
}

type coveragePositions struct {
	total, first, last, pause, middle coverageCount
}

func (c *coveragePositions) add(words []coverageWord, indices []int, afterPause []bool) {
	for pos, index := range indices {
		measured := words[index].measured
		c.total.add(measured)
		if pos < 5 {
			c.first.add(measured)
		}
		if pos >= len(indices)-5 {
			c.last.add(measured)
		}
		if pos >= 5 && pos < len(indices)-5 {
			c.middle.add(measured)
		}
		if afterPause[index] {
			c.pause.add(measured)
		}
	}
}

func (c *coveragePositions) line() string {
	return fmt.Sprintf("%d/%d measured; first 5: %d/%d; last 5: %d/%d; after pause: %d/%d; middle: %d/%d",
		c.total.measured, c.total.available, c.first.measured, c.first.available,
		c.last.measured, c.last.available, c.pause.measured, c.pause.available,
		c.middle.measured, c.middle.available)
}

// emptyAvailable names groups with words available but none measured. An
// absent group (0/0) is shown in the report and in the aggregate verdict.
func (c *coveragePositions) emptyAvailable(prefix string) []string {
	var missing []string
	for _, group := range []struct {
		name  string
		count coverageCount
	}{{"first 5", c.first}, {"last 5", c.last}, {"after pause", c.pause}, {"middle", c.middle}} {
		if group.count.available > 0 && group.count.measured == 0 {
			missing = append(missing, prefix+":"+group.name)
		}
	}
	return missing
}

// reportTimelineCoverage reports the sample selected by identity matching.
// Available means words returned by Deepgram, not all words actually spoken.
// First and last groups overlap for answers shorter than ten words; middle is
// everything outside both. An after-pause word is the first Deepgram word whose
// end follows the resumed loud frame after at least 1.5 seconds without a loud
// frame inside the same answer. This threshold includes the measured 1.5-second
// in-answer pause in the probe; it is independent of the speech split Z.
func reportTimelineCoverage(rep *timelineReport, questions []timelineQuestion, words []coverageWord, loud []timelineSpan, speeches []timelineSpeech) string {
	answers := make([][]int, len(questions))
	bySpeech := make([][]int, len(speeches))
	var unassigned int
	for i, word := range words {
		answer := sort.Search(len(questions), func(j int) bool { return questions[j].start >= word.end }) - 1
		if answer < 0 {
			unassigned++
		} else {
			answers[answer] = append(answers[answer], i)
		}
		if word.speech >= 0 && word.speech < len(bySpeech) {
			bySpeech[word.speech] = append(bySpeech[word.speech], i)
		}
	}
	// Keep each pause from the primary audio, including pauses after which
	// Deepgram returns no word. A later pause must not borrow its word for
	// an earlier pause whose whole following segment was omitted.
	type observedPause struct {
		answer, speech int
		resume         int64
	}
	var pauses []observedPause
	answerPauses := make([]int, len(questions))
	speechPauses := make([]int, len(speeches))
	for i := 1; i < len(loud); i++ {
		if loud[i].start-loud[i-1].end < 1500*timelineRate/1000 {
			continue
		}
		before := sort.Search(len(questions), func(j int) bool { return questions[j].start > loud[i-1].end }) - 1
		after := sort.Search(len(questions), func(j int) bool { return questions[j].start > loud[i].start }) - 1
		if before < 0 || before != after {
			continue
		}
		speech := sort.Search(len(speeches), func(j int) bool { return speeches[j].lastLoudEnd > loud[i].start })
		if speech == len(speeches) || speeches[speech].firstLoud > loud[i].start {
			speech = -1
		} else {
			speechPauses[speech]++
		}
		answerPauses[after]++
		pauses = append(pauses, observedPause{answer: after, speech: speech, resume: loud[i].start})
	}
	afterPause := make([]bool, len(words))
	uncoveredPause := map[string]bool{}
	for i, pause := range pauses {
		found := false
		for _, index := range answers[pause.answer] {
			if words[index].end <= pause.resume || words[index].speech != pause.speech {
				continue
			}
			if i+1 < len(pauses) && pauses[i+1].answer == pause.answer && words[index].end > pauses[i+1].resume {
				break
			}
			afterPause[index] = true
			found = words[index].measured
			break
		}
		if !found {
			uncoveredPause[fmt.Sprintf("answer %d:after pause", pause.answer+1)] = true
			if pause.speech >= 0 {
				uncoveredPause[fmt.Sprintf("speech %d:after pause", pause.speech+1)] = true
			}
		}
	}
	var total coveragePositions
	var emptyAnswers, emptySpeeches, emptyPositions []string
	for i, indices := range answers {
		var positions coveragePositions
		positions.add(words, indices, afterPause)
		total.add(words, indices, afterPause)
		rep.printf("coverage answer %d (%s): %s; observed pauses: %d", i+1, questions[i].name, positions.line(), answerPauses[i])
		if positions.total.measured == 0 {
			emptyAnswers = append(emptyAnswers, fmt.Sprint(i+1))
		} else {
			emptyPositions = append(emptyPositions, positions.emptyAvailable(fmt.Sprintf("answer %d", i+1))...)
		}
	}
	for i, indices := range bySpeech {
		var positions coveragePositions
		positions.add(words, indices, afterPause)
		rep.printf("coverage speech %d: %s; observed pauses: %d", i+1, positions.line(), speechPauses[i])
		if positions.total.measured == 0 {
			emptySpeeches = append(emptySpeeches, fmt.Sprint(i+1))
		} else {
			emptyPositions = append(emptyPositions, positions.emptyAvailable(fmt.Sprintf("speech %d", i+1))...)
		}
	}
	rep.printf("coverage positions across answers (after pause >= 1500 ms): %s; %d words unassigned to an answer", total.line(), unassigned)
	var missing []string
	for _, group := range []struct {
		name  string
		count coverageCount
	}{{"first 5", total.first}, {"last 5", total.last}, {"after pause", total.pause}, {"middle", total.middle}} {
		if group.count.measured == 0 {
			missing = append(missing, group.name)
		}
	}
	// An aggregate empty group already describes every local instance. Keep
	// local details for the groups that are covered elsewhere.
	emptyPositions = slices.DeleteFunc(emptyPositions, func(position string) bool {
		for _, group := range missing {
			if strings.HasSuffix(position, ":"+group) {
				return true
			}
		}
		return false
	})
	// An observed pause with no measured word is material even when other
	// pauses in the same answer, speech or aggregate were measured.
	for i := range answerPauses {
		label := fmt.Sprintf("answer %d:after pause", i+1)
		if uncoveredPause[label] && !slices.Contains(emptyPositions, label) {
			emptyPositions = append(emptyPositions, label)
		}
	}
	for i := range speechPauses {
		label := fmt.Sprintf("speech %d:after pause", i+1)
		if uncoveredPause[label] && !slices.Contains(emptyPositions, label) {
			emptyPositions = append(emptyPositions, label)
		}
	}
	var notes []string
	if len(missing) > 0 {
		notes = append(notes, "uncovered: "+strings.Join(missing, ", "))
	}
	if len(emptyAnswers) > 0 {
		notes = append(notes, "uncovered answers: "+strings.Join(emptyAnswers, ", "))
	}
	if len(emptySpeeches) > 0 {
		notes = append(notes, "uncovered speeches: "+strings.Join(emptySpeeches, ", "))
	}
	if len(emptyPositions) > 0 {
		notes = append(notes, "uncovered positions: "+strings.Join(emptyPositions, ", "))
	}
	if unassigned > 0 {
		notes = append(notes, fmt.Sprintf("%d words unassigned to answers", unassigned))
	}
	return strings.Join(notes, "; ")
}
