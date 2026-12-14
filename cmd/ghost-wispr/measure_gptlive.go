package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/wake/local"
)

// timelineUsageLine is the timeline measurement's command line, which the measure command's
// usage lists too.
const timelineUsageLine = "ghost-wispr measure gptlive-timeline -questions DIR [-minutes 10] [-out DIR] [-keep] [-window-end-ms 2000] [-window-start-ms 600]"

const (
	timelineRate = gptlive.SampleRate
	// D1's measure, as the GPT-Live session reads its primary stream: a 20 ms frame, counted
	// from each delta's start, is loud when a sample reaches 1000 of 32767 (-30.3 dBFS), and a
	// speech closes at the end of the delta in which Z (2 s) with no loud frame completes.
	timelineLoudPeak = 1000
	timelineFrame    = 20 * timelineRate / 1000
	timelineZ        = 2 * timelineRate
	// timelineRegionPad is how much of the primary stream whisper-1 hears before a speech's
	// first loud frame and after its last.
	timelineRegionPad = timelineRate / 2
	// The verdict needs timelineMinWords matched words, every end offset at most
	// timelineEndMargin under -window-end-ms, and every start offset at least
	// timelineStartMargin over -window-start-ms.
	timelineMinWords    = 200
	timelineEndMargin   = 300
	timelineStartMargin = 50
	// timelineShiftPast is how far past a bound control (a) moves the extreme offset.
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

// runMeasureGPTLiveTimeline measures where GPT-Live's words play on its primary stream against
// the transcript times its output transcript deltas give (start_ms, end_ms), on the unit, with
// GPT-Live built as the unit builds voice B: the bounds S2-0b's delivery window rests on.
//
//	ghost-wispr measure gptlive-timeline -questions DIR [-minutes 10] [-out DIR] [-keep]
//
// It refuses unless -status-url reads the recorder paused with no active session, reads it
// again every 5 s from before it opens the session until it prints its report, and stops,
// closing its session, when that changes. Its Output plays on ALSA's null PCM, so nothing
// plays in the room, and its only input is the questions. It plays each 16 kHz mono 16-bit WAV
// of -questions, in name order and again from the first, into the session in real time, the
// next once the answer has had 5 s with no loud frame, until -minutes of answer audio (each
// answer's first to last loud frame) were measured. Then it sends each speech of GPT-Live's own
// primary audio to OpenAI's whisper-1, with the voice's credential, for its word times, and
// reports. A word is measured only when its text occurs once in the run's transcript, rebuilt
// across its deltas, and once in whisper-1's words (timelineUniquePairs); no other word decides
// anything. The primary stream and the transcript deltas are kept in -out (mode 0700), deleted
// at the end unless -keep.
//
// PASS: at least 200 words measured, each word's audio ending at most -window-end-ms - 300 ms
// after its end_ms and starting at least -window-start-ms + 50 ms after its start_ms. FAIL: a
// measured word outside them, or an adapter whose primary count is not the instrument's.
// UNKNOWN: fewer measured words, a control that does not fail, the recorder leaving pause, or a
// run that ends short: the session ending, or three questions in a row with no answer within
// 30 s. A wrong argument exits 2; anything but PASS exits 1.
func runMeasureGPTLiveTimeline(args []string, stdout, stderr io.Writer) int {
	o := timelineOptions{quietAfter: 5 * time.Second, answerTimeout: 30 * time.Second, statusEvery: 5 * time.Second}
	flags := flag.NewFlagSet("measure gptlive-timeline", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&o.questions, "questions", "", "a directory of 16 kHz mono 16-bit WAV questions, played in name order")
	flags.Float64Var(&o.minutes, "minutes", 10, "minutes of answer audio to measure, each answer from its first loud frame to its last")
	flags.StringVar(&o.out, "out", "", "a directory to create, mode 0700, for the primary stream and the transcript deltas; empty: a new temporary one")
	flags.BoolVar(&o.keep, "keep", false, "keep -out after the run")
	flags.Int64Var(&o.windowEndMS, "window-end-ms", 2000, "B: a fragment's window ends this long after its end_ms; every word must end 300 ms before")
	flags.Int64Var(&o.windowStartMS, "window-start-ms", 600, "a fragment's window starts this long after its start_ms; every word must start 50 ms after")
	flags.StringVar(&o.statusURL, "status-url", defaultStatusURL, "the local /api/status endpoint; it must say paused with no active recorder session")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if o.questions == "" || flags.NArg() != 0 || o.minutes <= 0 {
		_, _ = fmt.Fprintln(stderr, "usage: "+timelineUsageLine)
		return 2
	}
	cfgStore, _, err := loadRuntimeConfig(config.PathFromEnvironment())
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "measure gptlive-timeline: config: %v\n", err)
		return 1
	}
	cfg := cfgStore.Get()
	backends, err := timelineBackendsFor(&cfg)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "measure gptlive-timeline: %v\n", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runTimeline(ctx, &o, backends, stdout, stderr)
}

// timelineOptions are a timeline run's flags, and its pacing: quietAfter of primary stream
// with no loud frame ends an answer, a question with no loud frame answerTimeout after its
// audio has none, and the recorder's status is read every statusEvery.
type timelineOptions struct {
	questions                  string
	minutes                    float64
	out                        string
	keep                       bool
	windowEndMS, windowStartMS int64
	statusURL                  string

	quietAfter, answerTimeout, statusEvery time.Duration
}

// timelineBackends are what a run talks to: GPT-Live as voice B, with its Trace; whisper-1 on
// the same provider; and the Output its speeches play on.
type timelineBackends struct {
	voice   func(trace func(gptlive.TraceEvent)) (voice.Voice, error)
	whisper *whisperClient
	output  func() *audio.Output
}

// timelineWhisperTimeout bounds one transcription.
const timelineWhisperTimeout = 2 * time.Minute

// timelineBackendsFor builds a run's backends from the unit's config: GPT-Live as newVoiceB
// builds it (voiceBConfig), whisper-1 at that provider with its credential, and an Output on
// ALSA's null PCM.
func timelineBackendsFor(cfg *config.Config) (timelineBackends, error) {
	live, p, err := voiceBConfig(cfg)
	if err != nil {
		return timelineBackends{}, err
	}
	return timelineBackends{
		voice: func(trace func(gptlive.TraceEvent)) (voice.Voice, error) {
			traced := live
			traced.Trace = trace
			return gptlive.New(traced)
		},
		whisper: &whisperClient{url: p.BaseURL() + "/audio/transcriptions", client: p.HTTPClient(&http.Client{Timeout: timelineWhisperTimeout})},
		output:  func() *audio.Output { return audio.NewOutput(audio.OutputConfig{Device: "null"}) },
	}, nil
}

type timelineQuestionClip struct {
	name string
	pcm  []int16
}

// readTimelineQuestions reads every WAV of dir, in name order: each must be 16 kHz mono 16-bit.
func readTimelineQuestions(dir string) ([]timelineQuestionClip, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var clips []timelineQuestionClip
	for _, e := range entries {
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".wav") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		pcm, err := local.ReadWAV(path)
		if err != nil {
			return nil, fmt.Errorf("%w; convert it with ffmpeg -i IN -ar 16000 -ac 1 -sample_fmt s16 OUT.wav", err)
		}
		if len(pcm) == 0 {
			return nil, fmt.Errorf("%s holds no audio", path)
		}
		clips = append(clips, timelineQuestionClip{name: e.Name(), pcm: pcm})
	}
	if len(clips) == 0 {
		return nil, fmt.Errorf("%s holds no WAV question", dir)
	}
	return clips, nil
}

// runTimeline runs one measurement: the status check, the session, the analysis and the
// report, whose last line is the verdict.
func runTimeline(ctx context.Context, o *timelineOptions, b timelineBackends, stdout, stderr io.Writer) int {
	unknown := func(format string, args ...any) int {
		_, _ = fmt.Fprintf(stdout, "UNKNOWN: "+format+"\n", args...)
		return 1
	}
	if err := checkSafeUnit(ctx, o.statusURL); err != nil {
		return unknown("%v", err)
	}
	questions, err := readTimelineQuestions(o.questions)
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
	// The guard reads the status from here to the report. The open, the session and
	// whisper-1's requests run under its context, which a refusal cancels.
	guard := startTimelineGuard(ctx, o.statusURL, o.statusEvery)
	defer func() { _ = guard.stop() }()
	stopped := playTimeline(guard.ctx, o, b, rec, questions, stderr)
	closeErr := rec.close()
	// A refusal wins over every other end of the session, its normal end included: settle
	// waits for a read still in flight, and reads once more, before whisper-1 hears anything.
	if err := guard.settle(); err != nil {
		kept()
		return unknown("%v", err)
	}
	switch {
	case ctx.Err() != nil:
		kept()
		return unknown("interrupted")
	case closeErr != nil:
		kept()
		return unknown("the primary stream could not be kept in %s: %v", dir, closeErr)
	case stopped.abort != "":
		kept()
		return unknown("%s", stopped.abort)
	}
	report := analyseTimeline(guard.ctx, rec, b.whisper, o)
	if err := guard.stop(); err != nil {
		kept()
		return unknown("%v", err)
	}
	if ctx.Err() != nil {
		kept()
		return unknown("interrupted")
	}
	if stopped.short != "" && !strings.HasPrefix(report.verdict, "FAIL: the adapter's clock") {
		report.verdict = "UNKNOWN: " + stopped.short
	}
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
// whisper-1: the refusal stops each of them, and decides the run however else it ends.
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

// timelineStop is why a session stopped before -minutes of answer audio: abort when the run
// must not go on to the analysis (a session that would not open or unmute), short when it
// may but the verdict cannot rest on it. A refusal of the status and an interrupt are the
// guard's and the context's, which runTimeline reads first.
type timelineStop struct {
	abort, short string
}

// playTimeline runs the session: it opens GPT-Live, unmutes it and releases its audio, as a
// wake does, plays the questions into it in real time, and closes it. ctx's end, a refusal of
// the status or an interrupt, stops it at any point, the open included.
func playTimeline(ctx context.Context, o *timelineOptions, b timelineBackends, rec *timelineRecorder, questions []timelineQuestionClip, stderr io.Writer) timelineStop {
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
	p.ask(questions)
	p.end("")
	_ = conv.Close()
	wg.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	return timelineStop{short: p.short}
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
// first one given is kept, whether or not the driving had already stopped.
func (p *timelinePlay) end(why string) {
	if why != "" {
		p.mu.Lock()
		if p.short == "" {
			p.short = why
		}
		p.mu.Unlock()
	}
	p.stopOnce.Do(func() { close(p.stop) })
}

// shortOf is why a session ended short, with how much of the answer audio asked for was
// measured.
func (p *timelinePlay) shortOf(why string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return fmt.Sprintf("%s after %.1f of the %.1f s of answer audio asked for", why, float64(p.answered)/timelineRate, p.o.minutes*60)
}

// timelineUnanswered is how many questions in a row may go unanswered before a run stops.
const timelineUnanswered = 3

// ask plays the questions in turn, from the first again after the last, each once the
// answer before it has had quietAfter with no loud frame, until enough answer audio is
// measured, timelineUnanswered questions in a row go unanswered, or a stop.
func (p *timelinePlay) ask(questions []timelineQuestionClip) {
	quiet := int64(p.o.quietAfter.Seconds() * timelineRate)
	wanted := int64(math.Ceil(p.o.minutes * 60 * timelineRate))
	poll := time.NewTimer(0)
	defer poll.Stop()
	unanswered := 0
	for k := 0; ; k++ {
		p.mu.Lock()
		done := p.answered >= wanted
		p.mu.Unlock()
		if done {
			return
		}
		if unanswered == timelineUnanswered {
			p.end(p.shortOf(fmt.Sprintf("%d questions in a row were not answered", unanswered)))
			return
		}
		q := questions[k%len(questions)]
		start := p.rec.questionStarted(q.name)
		select {
		case p.clips <- q.pcm:
		case <-p.stop:
			return
		}
		select {
		case <-p.clipDone:
		case <-p.stop:
			return
		}
		asked := time.Now()
		for {
			first, last, now, heard := p.rec.answerSince(start)
			if heard && now-last >= quiet {
				p.mu.Lock()
				p.answered += last - first
				p.mu.Unlock()
				unanswered = 0
				break
			}
			if !heard && time.Since(asked) > p.o.answerTimeout {
				unanswered++
				break
			}
			poll.Reset(50 * time.Millisecond)
			select {
			case <-p.rec.changed:
			case <-poll.C:
			case <-p.stop:
				return
			}
		}
	}
}

// feed sends the session 20 ms of input every 20 ms on the wall clock: a question's audio
// while one plays, else silence.
func (p *timelinePlay) feed() {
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
		next = next.Add(time.Second * time.Duration(len(frame)) / timelineQuestionRate)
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

// whisperClient asks OpenAI's transcription endpoint for whisper-1's word times.
type whisperClient struct {
	url    string
	client *http.Client
}

type whisperWord struct {
	Word  string  `json:"word"`
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

// words is whisper-1's words in pcm, PCM16 LE at timelineRate, with their times in seconds
// from its start.
func (w *whisperClient) words(ctx context.Context, pcm []byte) ([]whisperWord, error) {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for _, field := range [][2]string{{"model", "whisper-1"}, {"response_format", "verbose_json"}, {"timestamp_granularities[]", "word"}, {"language", "en"}} {
		if err := form.WriteField(field[0], field[1]); err != nil {
			return nil, err
		}
	}
	part, err := form.CreateFormFile("file", "speech.wav")
	if err != nil {
		return nil, err
	}
	if _, err := part.Write(pcmWAVHeader(len(pcm)/2, timelineRate)); err != nil {
		return nil, err
	}
	if _, err := part.Write(pcm[:len(pcm)/2*2]); err != nil {
		return nil, err
	}
	if err := form.Close(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.url, bytes.NewReader(body.Bytes()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	resp, err := w.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("whisper-1: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("whisper-1: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		var refused struct {
			Error struct {
				Code string `json:"code"`
				Type string `json:"type"`
			} `json:"error"`
		}
		_ = json.Unmarshal(data, &refused)
		return nil, fmt.Errorf("whisper-1: HTTP %d code=%q type=%q", resp.StatusCode, refused.Error.Code, refused.Error.Type)
	}
	var answer struct {
		Words *[]whisperWord `json:"words"`
	}
	if err := json.Unmarshal(data, &answer); err != nil {
		return nil, fmt.Errorf("whisper-1: %w", err)
	}
	if answer.Words == nil {
		return nil, errors.New("whisper-1: no words in its answer")
	}
	return *answer.Words, nil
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

// timelineFragment is one output transcript delta as the wire gave it, with the adapter's n
// when it came; transcript.jsonl holds one a line.
type timelineFragment struct {
	Text    string `json:"text"`
	StartMS *int64 `json:"start_ms"`
	EndMS   *int64 `json:"end_ms"`
	EventID string `json:"event_id"`
	N       int64  `json:"n"`
}

type timelineQuestion struct {
	name  string
	start int64 // the primary stream's count when its audio began
}

// timelineRecorder keeps what the session's Trace gives: the primary stream, counted by the
// instrument itself, in primary.pcm, and the transcript deltas in transcript.jsonl, under its
// directory; with when each question began and each SpeechEnded came on that count.
type timelineRecorder struct {
	dir     string
	changed chan struct{} // signalled at each audio delta

	mu          sync.Mutex
	closed      bool
	pcmFile     *os.File
	pcm         *bufio.Writer
	fragFile    *os.File
	frag        *bufio.Writer
	writeErr    error
	n           int64
	lastLoudEnd int64
	deltas      []timelineDelta
	fragments   []timelineFragment
	questions   []timelineQuestion
	speechEnds  []int64
	clockFault  string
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
		dir: dir, changed: make(chan struct{}, 1), lastLoudEnd: -1,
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
		d := timelineDelta{start: r.n, samples: len(e.Audio) / 2, voiced: -1}
		for off := 0; off < d.samples; off += timelineFrame {
			end := min(off+timelineFrame, d.samples)
			loud := false
			for i := off; i < end; i++ {
				v := int16(binary.LittleEndian.Uint16(e.Audio[2*i:]))
				if v != 0 && d.voiced < 0 {
					d.voiced = off
				}
				loud = loud || v >= timelineLoudPeak || v <= -timelineLoudPeak
			}
			d.loud = append(d.loud, loud)
			if loud {
				r.lastLoudEnd = r.n + int64(end)
			}
		}
		r.deltas = append(r.deltas, d)
		r.n += int64(d.samples)
		r.keep(r.pcm.Write(e.Audio[:2*d.samples]))
		select {
		case r.changed <- struct{}{}:
		default:
		}
	case gptlive.TraceTranscript:
		f := timelineFragment{Text: e.Text, StartMS: e.StartMS, EndMS: e.EndMS, EventID: e.EventID, N: e.N}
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

// questionStarted notes that a question's audio begins now, and returns the stream's count.
func (r *timelineRecorder) questionStarted(name string) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.questions = append(r.questions, timelineQuestion{name: name, start: r.n})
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

// close ends the recording: later Trace calls are dropped, and the files are written out.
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
	return r.writeErr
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

// timelineWord is one whisper-1 word matched to the transcript word it is: its audio on the
// primary stream and its offsets, in ms.
type timelineWord struct {
	text                     string
	audioStartMS, audioEndMS float64
	endOff, startOff         int64
}

// coverageWord is a word returned by whisper-1, including those excluded from
// the measurement. end is on the primary sample clock.
type coverageWord struct {
	end      int64
	speech   int
	measured bool
}

// timelineReport is a run's report: its lines, its verdict, and the numbers they give.
type timelineReport struct {
	lines                []string
	verdict              string
	words, regions       int
	maxEndMS, minStartMS int64
	longestPauseMS       int64
	splits               []int64
}

func (rep *timelineReport) printf(format string, args ...any) {
	rep.lines = append(rep.lines, fmt.Sprintf(format, args...))
}

func samplesMS(n int64) float64 { return float64(n) * 1000 / timelineRate }

// analyseTimeline reads a closed recorder: the answers and their quiet runs, each speech's
// word times from whisper-1 matched to the transcript's words, the offsets on the primary
// clock, the controls, and the verdict.
func analyseTimeline(ctx context.Context, r *timelineRecorder, w *whisperClient, o *timelineOptions) *timelineReport {
	rep := &timelineReport{}
	speeches := timelineSpeeches(r.deltas)
	var loud []timelineSpan
	for _, d := range r.deltas {
		for f, l := range d.loud {
			if l {
				from := d.start + int64(f*timelineFrame)
				loud = append(loud, timelineSpan{from, min(from+timelineFrame, d.start+int64(d.samples))})
			}
		}
	}
	answers := timelineAnswers(r, loud)
	rep.longestPauseMS = int64(math.Round(samplesMS(answers.longest)))
	for _, s := range answers.splits {
		rep.splits = append(rep.splits, s.quietMS)
	}

	pcm, err := os.Open(filepath.Join(r.dir, "primary.pcm"))
	if err != nil {
		rep.verdict = fmt.Sprintf("UNKNOWN: the primary stream cannot be read: %v", err)
		return rep
	}
	defer func() { _ = pcm.Close() }()
	type region struct {
		span    timelineSpan
		words   []whisperWord
		matched int
		speech  int
	}
	var regions []region
	var refused []string
	for speech, sp := range speeches {
		span := timelineSpan{max(0, sp.firstLoud-timelineRegionPad), min(r.n, sp.lastLoudEnd+timelineRegionPad)}
		audio := make([]byte, 2*(span.end-span.start))
		if _, err := pcm.ReadAt(audio, 2*span.start); err != nil {
			refused = append(refused, err.Error())
			continue
		}
		heard, err := w.words(ctx, audio)
		if err != nil {
			refused = append(refused, err.Error())
			continue
		}
		regions = append(regions, region{span: span, words: heard, speech: speech})
	}
	// A word is measured only when its text occurs once in the whole transcript and once in
	// whisper-1's words for the run: then the two can be nothing but each other, whatever
	// their times, and a word whose audio lies far from its transcript times is still found.
	// Every other word, "the" and every repeat, is not measured and decides nothing.
	said := timelineTranscriptWords(r.fragments)
	saidNorms := make([]string, len(said))
	for i := range said {
		saidNorms[i] = said[i].norm
	}
	var heardNorms []string
	for _, rg := range regions {
		for _, hw := range rg.words {
			heardNorms = append(heardNorms, timelineNorm(hw.Word))
		}
	}
	pairs, crossed := timelineUniquePairs(saidNorms, heardNorms)
	match := make(map[int]int, len(pairs)) // heard index → said index
	for _, p := range pairs {
		match[p.heard] = p.said
	}
	var words []timelineWord
	var coverage []coverageWord
	untimed, next := 0, 0
	for k := range regions {
		rg := &regions[k]
		baseMS := samplesMS(rg.span.start)
		for i, hw := range rg.words {
			m, ok := match[next]
			next++
			coverage = append(coverage, coverageWord{
				end: int64(math.Round((baseMS + hw.End*1000) * timelineRate / 1000)), speech: rg.speech,
			})
			// whisper-1 puts a region's leading silence into its first word.
			if !ok || i == 0 {
				continue
			}
			if !said[m].timed {
				untimed++
				continue
			}
			start, end := baseMS+hw.Start*1000, baseMS+hw.End*1000
			words = append(words, timelineWord{
				text: said[m].norm, audioStartMS: start, audioEndMS: end,
				endOff:   int64(math.Round(end - float64(said[m].endMS))),
				startOff: int64(math.Round(start - float64(said[m].startMS))),
			})
			rg.matched++
			coverage[len(coverage)-1].measured = true
		}
	}
	rep.words, rep.regions = len(words), len(regions)
	rep.printf("gptlive-timeline: %d questions, %.1f s of answer audio; %d words measured in %d regions", len(r.questions), float64(answers.audio)/timelineRate, len(words), len(regions))
	uncovered := reportTimelineCoverage(rep, r.questions, coverage, loud, speeches)
	rep.printf("matching: %d transcript words and %d whisper-1 words; %d occur once in each, %d of them dropped as out of order; no other word is measured", len(said), len(heardNorms), len(pairs)+crossed, crossed)
	if untimed > 0 {
		rep.printf("NOTE: %d words that occur once in each have a delta with no start_ms or end_ms, and are not measured", untimed)
	}
	plays := map[string]int{}
	for _, q := range r.questions {
		plays[q.name]++
	}
	for _, q := range r.questions {
		if n := plays[q.name]; n > 1 {
			rep.printf("NOTE: %s played %d times: words its answers repeat occur more than once and are not measured; give more questions", q.name, n)
			plays[q.name] = 0
		}
	}
	if len(refused) > 0 {
		rep.printf("NOTE: %d of %d speeches were not transcribed; the first: %s", len(refused), len(speeches), refused[0])
	}
	ends, starts := make([]int64, len(words)), make([]int64, len(words))
	for i, word := range words {
		ends[i], starts[i] = word.endOff, word.startOff
	}
	if len(words) > 0 {
		rep.maxEndMS, rep.minStartMS = slices.Max(ends), slices.Min(starts)
	}
	rep.printf("end offset (word audio end - fragment end_ms): %s", offsetStats(ends, true))
	rep.printf("start offset (word audio start - fragment start_ms): %s", offsetStats(starts, false))
	mid := samplesMS(r.n) / 2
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
	if answers.longestQ == "" {
		rep.printf("longest run with no loud frame inside one answer: none; Z is %d ms", timelineZ*1000/timelineRate)
	} else {
		rep.printf("longest run with no loud frame inside one answer: %d ms (%s, at %.2f s); Z is %d ms", rep.longestPauseMS, answers.longestQ, samplesMS(answers.longestAt)/1000, timelineZ*1000/timelineRate)
	}
	for _, s := range answers.splits {
		rep.printf("split: %s at %.2f s, quiet run %d ms", s.question, samplesMS(s.at)/1000, s.quietMS)
	}
	var unsubmitted int64
	for _, word := range words {
		at := int64(word.audioEndMS * timelineRate / 1000)
		got := int64(0)
		for _, sp := range speeches {
			got += max(0, min(sp.out.end, at)-sp.out.start)
		}
		unsubmitted = max(unsubmitted, at-got)
	}
	rep.printf("NOTE: on the Output's clock (submitted samples only) a word's time moves by up to %d ms: the Output never gets the deltas between speeches, which the primary clock counts", int64(math.Round(samplesMS(unsubmitted))))
	for _, rg := range r.fragmentResets() {
		rep.printf("NOTE: a fragment's start_ms (%d) is below the one before it: the session's timeline reset", rg)
	}

	switch {
	case r.clockFault != "":
		rep.verdict = "FAIL: the adapter's clock is not the primary stream's (" + r.clockFault + ")"
		return rep
	case len(words) < timelineMinWords:
		rep.verdict = fmt.Sprintf("UNKNOWN: measured %d words that occur once in the transcript and once in whisper-1's words; the verdict needs %d", len(words), timelineMinWords)
		return rep
	}
	// Control (a) and the verdict take the one decision, timelineWindow.fails: a control that
	// the decision lets through means the decision that passes the run cannot fail.
	window := timelineWindow{endLimit: o.windowEndMS - timelineEndMargin, startLimit: o.windowStartMS + timelineStartMargin}
	endShift := o.windowEndMS - rep.maxEndMS + timelineShiftPast
	startShift := rep.minStartMS - o.windowStartMS + timelineShiftPast
	shiftedEnds, shiftedStarts := make([]int64, len(words)), make([]int64, len(words))
	for i := range words {
		shiftedEnds[i], shiftedStarts[i] = ends[i]+endShift, starts[i]-startShift
	}
	endsControl := window.fails(shiftedEnds, starts)
	startsControl := window.fails(ends, shiftedStarts)
	rep.printf("control (a): ends moved %d ms later: %s", endShift, failOrPass(endsControl))
	rep.printf("control (a): starts moved %d ms earlier: %s", startShift, failOrPass(startsControl))
	insertOK := false
	for _, rg := range regions {
		if rg.matched < timelineInsertWords || len(rg.words) < 4 {
			continue
		}
		audio := make([]byte, 2*(rg.span.end-rg.span.start))
		if _, err := pcm.ReadAt(audio, 2*rg.span.start); err != nil {
			rep.printf("control (b): %v", err)
			break
		}
		line, ok := insertControl(ctx, w, audio, rg.words)
		rep.printf("control (b): 1000 ms of zeros after word 3 of the speech at %.2f s: %s", samplesMS(rg.span.start)/1000, line)
		insertOK = ok
		break
	}
	switch why := window.fails(ends, starts); {
	case endsControl == "" || startsControl == "":
		rep.verdict = "UNKNOWN: the window check cannot fail"
	case !insertOK:
		rep.verdict = "UNKNOWN: whisper-1's word times do not follow the audio"
	case why != "":
		rep.verdict = "FAIL: " + why
	default:
		if uncovered != "" {
			rep.verdict = fmt.Sprintf("PASS (sample; %s): %d words, every end offset at most %d ms and every start offset at least %d ms", uncovered, len(words), window.endLimit, window.startLimit)
		} else {
			rep.verdict = fmt.Sprintf("PASS: %d words, every end offset at most %d ms and every start offset at least %d ms", len(words), window.endLimit, window.startLimit)
		}
	}
	return rep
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
func timelineAnswers(r *timelineRecorder, loud []timelineSpan) timelineAnswerStats {
	type answer struct {
		name  string
		start int64
		loud  []timelineSpan
	}
	var stats timelineAnswerStats
	answers := make([]answer, len(r.questions))
	for i, q := range r.questions {
		end := int64(math.MaxInt64)
		if i+1 < len(r.questions) {
			end = r.questions[i+1].start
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
	for _, at := range r.speechEnds {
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
func (r *timelineRecorder) fragmentResets() []int64 {
	var resets []int64
	last := int64(math.MinInt64)
	for _, f := range r.fragments {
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

// timelineNumberWords are the numbers whisper-1 writes as digits and a transcript may spell
// out (wordoff.py's).
var timelineNumberWords = map[string]string{
	"1": "one", "2": "two", "3": "three", "4": "four", "5": "five", "6": "six", "7": "seven", "8": "eight", "9": "nine",
	"10": "ten", "11": "eleven", "12": "twelve", "13": "thirteen", "14": "fourteen", "15": "fifteen", "16": "sixteen",
	"17": "seventeen", "18": "eighteen", "19": "nineteen", "20": "twenty",
}

var timelineNotWord = regexp.MustCompile(`[^a-z0-9']`)

// timelineNorm is a word as the matcher compares it: lower case, letters, digits and
// apostrophes only, and a number up to twenty as a word.
func timelineNorm(word string) string {
	w := timelineNotWord.ReplaceAllString(strings.ReplaceAll(strings.ToLower(word), "’", "'"), "")
	if n, ok := timelineNumberWords[w]; ok {
		return n
	}
	return w
}

// timelineTranscriptWord is one word of GPT-Live's transcript, rebuilt from its deltas, as the
// matcher compares it (timelineNorm). Its start_ms is that of the first delta that holds one of
// its letters or digits, and its end_ms that of the last: punctuation in a delta of its own,
// as "." after " Paris", moves neither. timed is false when either delta gave no time.
type timelineTranscriptWord struct {
	norm           string
	startMS, endMS int64
	timed          bool
}

// timelineTranscriptWords rebuilds the transcript's words from its deltas, which split words
// where they will: a delta that starts with no space goes on with the word the delta before it
// ended in, as " raind" and "rops," make "raindrops,"; a delta that ends with a space, or holds
// nothing but space, ends the word.
func timelineTranscriptWords(fragments []timelineFragment) []timelineTranscriptWord {
	var out []timelineTranscriptWord
	var raw strings.Builder
	var start, end *int64
	spoken, open := false, false
	flush := func() {
		if n := timelineNorm(raw.String()); open && n != "" {
			w := timelineTranscriptWord{norm: n, timed: start != nil && end != nil}
			if w.timed {
				w.startMS, w.endMS = *start, *end
			}
			out = append(out, w)
		}
		raw.Reset()
		start, end, spoken, open = nil, nil, false, false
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
			if strings.IndexFunc(piece, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) >= 0 {
				if !spoken {
					start, spoken = f.StartMS, true
				}
				end = f.EndMS
			}
		}
		if len(pieces) == 0 || unicode.IsSpace(last) {
			flush()
		}
	}
	flush()
	return out
}

// timelinePair is a transcript word and a whisper-1 word matched by identity: their normalised
// text occurs once in the transcript and once in whisper-1's words, so they can be nothing but
// each other.
type timelinePair struct {
	said, heard int
}

// timelineUniquePairs matches heard to said, two sequences of normalised words, by identity
// alone: a word is paired only when its text occurs exactly once in said and exactly once in
// heard. It returns the pairs in said's order, and how many pairs it dropped because their
// order crosses another pair's: one of two crossing pairs is wrong (a word whisper-1 misheard as
// another's text), and nothing tells which, so both go. An empty word is never paired.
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

// timelineWindow is the window's decision on a run's offsets, the one the verdict and its
// shifted controls all take: every end offset at most endLimit, every start offset at least
// startLimit.
type timelineWindow struct {
	endLimit, startLimit int64
}

// fails is why a word lies outside the window, or "" when every word lies inside.
func (w timelineWindow) fails(ends, starts []int64) string {
	if len(ends) > 0 && slices.Max(ends) > w.endLimit {
		return fmt.Sprintf("the largest end offset is %d ms, past %d ms", slices.Max(ends), w.endLimit)
	}
	if len(starts) > 0 && slices.Min(starts) < w.startLimit {
		return fmt.Sprintf("the smallest start offset is %d ms, under %d ms", slices.Min(starts), w.startLimit)
	}
	return ""
}

// failOrPass is a control's line for the window's decision on it.
func failOrPass(why string) string {
	if why == "" {
		return "PASS"
	}
	return "FAIL: " + why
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
// end and the fourth's start, are not checked: whisper-1 puts silence into the word beside it,
// as it puts a region's leading silence into its first word.
func insertControl(ctx context.Context, w *whisperClient, audio []byte, before []whisperWord) (string, bool) {
	cut := int64(math.Round((before[2].End + before[3].Start) / 2 * timelineRate))
	cut = max(0, min(cut, int64(len(audio)/2)))
	inserted := make([]byte, 0, len(audio)+2*timelineInsert)
	inserted = append(inserted, audio[:2*cut]...)
	inserted = append(inserted, make([]byte, 2*timelineInsert)...)
	inserted = append(inserted, audio[2*cut:]...)
	after, err := w.words(ctx, inserted)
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
		beforeNorms[i] = timelineNorm(before[i].Word)
	}
	for j := range after {
		afterNorms[j] = timelineNorm(after[j].Word)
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

// coverageCount counts all whisper-1 words available at a position, including
// region-first words, untimed words and words excluded by identity matching.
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
// Available means words returned by whisper-1, not all words actually spoken.
// First and last groups overlap for answers shorter than ten words; middle is
// everything outside both. An after-pause word is the first whisper word whose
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
	// whisper-1 returns no word. A later pause must not borrow its word for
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
