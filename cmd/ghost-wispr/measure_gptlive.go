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
	// timelineMatchAhead is how many transcript words ahead a whisper-1 word may match
	// (gptlive-timeline-20261214/wordoff.py).
	timelineMatchAhead = 4
	// timelineFragmentsBefore is how long before a region's start a fragment may end and still
	// be read for its words.
	timelineFragmentsBefore = 2000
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
// again every 5 s, and stops, closing its session, when that changes. Its Output plays on
// ALSA's null PCM, so nothing plays in the room, and its only input is the questions. It plays
// each 16 kHz mono 16-bit WAV of -questions, in name order and again from the first, into the
// session in real time, the next once the answer has had 5 s with no loud frame, until
// -minutes of answer audio (each answer's first to last loud frame) were measured. Then it
// sends each speech of GPT-Live's own primary audio to OpenAI's whisper-1, with the voice's
// credential, for its word times, and reports. The primary stream and the transcript deltas
// are kept in -out (mode 0700), deleted at the end unless -keep.
//
// PASS: at least 200 words matched, each word's audio ending at most -window-end-ms - 300 ms
// after its fragment's end_ms and starting at least -window-start-ms + 50 ms after its
// start_ms. FAIL: a word outside them, or an adapter whose primary count is not the
// instrument's. UNKNOWN: fewer words, a control that does not fail, the recorder leaving
// pause, or a run that ends short: the session ending, or three questions in a row with no
// answer within 30 s. A wrong argument exits 2; anything but PASS exits 1.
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
	stopped := playTimeline(ctx, o, b, rec, questions, stderr)
	if err := rec.close(); err != nil {
		kept()
		return unknown("the primary stream could not be kept in %s: %v", dir, err)
	}
	if stopped.abort != "" {
		kept()
		return unknown("%s", stopped.abort)
	}
	report := analyseTimeline(ctx, rec, b.whisper, o)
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

// timelineStop is why a session stopped before -minutes of answer audio: abort when the run
// must not go on to the analysis (the recorder left pause, an interrupt, a session that would
// not open), short when it may but the verdict cannot rest on it.
type timelineStop struct {
	abort, short string
}

// playTimeline runs the session: it opens GPT-Live, unmutes it and releases its audio, as a
// wake does, plays the questions into it in real time, and closes it.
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
	if err := conv.Mute(false); err != nil {
		p.halt(timelineStop{abort: fmt.Sprintf("GPT-Live did not unmute: %v", err)})
	}
	conv.HoldAudio(false)
	wg.Go(p.feed)
	wg.Go(func() { p.guard(ctx) })
	p.ask(questions)
	p.halt(timelineStop{})
	_ = conv.Close()
	wg.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.why
}

// timelinePlay is one session's driving: the feeder plays clips into in, the asker waits for
// each answer on the recorder, and the first stop halts every part.
type timelinePlay struct {
	o        *timelineOptions
	rec      *timelineRecorder
	in       chan<- audio.Frame
	clips    chan []int16
	clipDone chan struct{}
	stop     chan struct{}
	once     sync.Once
	mu       sync.Mutex
	why      timelineStop
	answered int64 // samples of answer audio measured
}

func (p *timelinePlay) halt(why timelineStop) {
	p.once.Do(func() {
		p.mu.Lock()
		p.why = why
		p.mu.Unlock()
		close(p.stop)
	})
}

// shortOf is a short stop: why, and how much of the answer audio asked for was measured.
func (p *timelinePlay) shortOf(why string) timelineStop {
	p.mu.Lock()
	defer p.mu.Unlock()
	return timelineStop{short: fmt.Sprintf("%s after %.1f of the %.1f s of answer audio asked for", why, float64(p.answered)/timelineRate, p.o.minutes*60)}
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
			p.halt(p.shortOf(fmt.Sprintf("%d questions in a row were not answered", unanswered)))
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

// guard reads the recorder's status every statusEvery and stops the run once it does not
// read paused with no active session; an interrupt stops it too.
func (p *timelinePlay) guard(ctx context.Context) {
	ticker := time.NewTicker(p.o.statusEvery)
	defer ticker.Stop()
	for {
		select {
		case <-p.stop:
			return
		case <-ctx.Done():
			p.halt(timelineStop{abort: "interrupted"})
			return
		case <-ticker.C:
			if err := checkSafeUnit(ctx, p.o.statusURL); err != nil {
				p.halt(timelineStop{abort: err.Error()})
				return
			}
		}
	}
}

// events takes the conversation's events until they close: each SpeechEnded on the recorder,
// each error on stderr, and a close the run did not ask for as a short stop, or, after an
// interrupt, which closes the session too, as the interrupt.
func (p *timelinePlay) events(ctx context.Context, conv voice.Conversation, stderr io.Writer) {
	for event := range conv.Events() {
		switch event.Kind {
		case voice.SpeechEnded:
			p.rec.speechEnded()
		case voice.Err:
			_, _ = fmt.Fprintf(stderr, "measure gptlive-timeline: GPT-Live: %v\n", event.Err)
		case voice.Closed:
			if ctx.Err() != nil {
				p.halt(timelineStop{abort: "interrupted"})
			}
			p.halt(p.shortOf("the session ended"))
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

// timelineWord is one whisper-1 word matched to the fragment that holds it: its audio on the
// primary stream and its offsets, in ms.
type timelineWord struct {
	text                     string
	audioStartMS, audioEndMS float64
	endOff, startOff         int64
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
// word times from whisper-1 matched to the fragments, the offsets on the primary clock, the
// controls, and the verdict.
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
	}
	var regions []region
	var words []timelineWord
	var refused []string
	for _, sp := range speeches {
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
		matched := matchTimelineWords(heard, r.fragments, samplesMS(span.start))
		regions = append(regions, region{span: span, words: heard, matched: len(matched)})
		words = append(words, matched...)
	}
	rep.words, rep.regions = len(words), len(regions)
	rep.printf("gptlive-timeline: %d questions, %.1f s of answer audio; %d words matched in %d regions", len(r.questions), float64(answers.audio)/timelineRate, len(words), len(regions))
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
		rep.verdict = fmt.Sprintf("UNKNOWN: matched %d words; the verdict needs %d", len(words), timelineMinWords)
		return rep
	}
	endLimit, startLimit := o.windowEndMS-timelineEndMargin, o.windowStartMS+timelineStartMargin
	endShift := o.windowEndMS - rep.maxEndMS + timelineShiftPast
	startShift := rep.minStartMS - o.windowStartMS + timelineShiftPast
	shiftedEnds, shiftedStarts := make([]int64, len(words)), make([]int64, len(words))
	for i := range words {
		shiftedEnds[i], shiftedStarts[i] = ends[i]+endShift, starts[i]-startShift
	}
	endsControl := timelineWindowHolds(shiftedEnds, starts, endLimit, startLimit)
	startsControl := timelineWindowHolds(ends, shiftedStarts, endLimit, startLimit)
	rep.printf("control (a): ends moved %d ms later: %s", endShift, passFail(endsControl))
	rep.printf("control (a): starts moved %d ms earlier: %s", startShift, passFail(startsControl))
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
	switch {
	case endsControl || startsControl:
		rep.verdict = "UNKNOWN: the window check cannot fail"
	case !insertOK:
		rep.verdict = "UNKNOWN: whisper-1's word times do not follow the audio"
	case rep.maxEndMS > endLimit:
		rep.verdict = fmt.Sprintf("FAIL: the largest end offset is %d ms, past %d ms", rep.maxEndMS, endLimit)
	case rep.minStartMS < startLimit:
		rep.verdict = fmt.Sprintf("FAIL: the smallest start offset is %d ms, under %d ms", rep.minStartMS, startLimit)
	default:
		rep.verdict = fmt.Sprintf("PASS: %d words, every end offset at most %d ms and every start offset at least %d ms", len(words), endLimit, startLimit)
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

// matchTimelineWords matches whisper-1's words of a region that starts at baseMS on the primary
// stream, in order, to the words of the fragments that end no more than 2 s before it, each
// within four words ahead of the last match (wordoff.py). The region's first word is matched
// but not kept: whisper-1 puts the region's leading silence into it.
func matchTimelineWords(heard []whisperWord, fragments []timelineFragment, baseMS float64) []timelineWord {
	type token struct {
		word string
		f    *timelineFragment
	}
	var seq []token
	for i := range fragments {
		f := &fragments[i]
		if f.StartMS == nil || f.EndMS == nil || float64(*f.EndMS+timelineFragmentsBefore) < baseMS {
			continue
		}
		for _, w := range strings.Fields(f.Text) {
			if n := timelineNorm(w); n != "" {
				seq = append(seq, token{n, f})
			}
		}
	}
	var out []timelineWord
	j := 0
	for k, w := range heard {
		n := timelineNorm(w.Word)
		for jj := j; jj < min(j+timelineMatchAhead, len(seq)); jj++ {
			if seq[jj].word != n {
				continue
			}
			if k > 0 {
				start, end := baseMS+w.Start*1000, baseMS+w.End*1000
				out = append(out, timelineWord{
					text: n, audioStartMS: start, audioEndMS: end,
					endOff:   int64(math.Round(end - float64(*seq[jj].f.EndMS))),
					startOff: int64(math.Round(start - float64(*seq[jj].f.StartMS))),
				})
			}
			j = jj + 1
			break
		}
	}
	return out
}

// timelineWindowHolds says whether every end offset is at most endLimit and every start offset
// at least startLimit.
func timelineWindowHolds(ends, starts []int64, endLimit, startLimit int64) bool {
	for _, e := range ends {
		if e > endLimit {
			return false
		}
	}
	for _, s := range starts {
		if s < startLimit {
			return false
		}
	}
	return true
}

func passFail(pass bool) string {
	if pass {
		return "PASS"
	}
	return "FAIL"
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
// between its third and fourth words, transcribed again. Each word matched in both must move as
// the audio did: by at most 120 ms before the insert, by 1,000 +- 120 ms after it. The two
// edges that touch the zeros, the third word's end and the fourth's start, are not checked:
// whisper-1 puts silence into the word beside it, as it puts a region's leading silence into
// its first word.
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
	j := 0
	for i, word := range before {
		n := timelineNorm(word.Word)
		for jj := j; jj < min(j+timelineMatchAhead, len(after)); jj++ {
			if timelineNorm(after[jj].Word) != n {
				continue
			}
			// Before the zeros, the third word's end touches them; after, the fourth's start.
			moves := []float64{(after[jj].Start - word.Start) * 1000, (after[jj].End - word.End) * 1000}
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
			j = jj + 1
			break
		}
	}
	if nBefore == 0 || nAfter == 0 {
		return fmt.Sprintf("matched %d words before the zeros and %d after", nBefore, nAfter), false
	}
	return fmt.Sprintf("%d words before moved at most %.0f ms, %d words after moved %.0f to %.0f ms", nBefore, worstBefore, nAfter, lowAfter, highAfter), ok
}
