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
	"log/slog"
	"maps"
	"math"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
const timelineUsageLine = "ghost-wispr measure gptlive-timeline -questions DIR [-minutes 10 | -once] [-product [-burst | -input-buffer 250ms]] [-out DIR] [-keep] | -score DIR"

const (
	timelineRate  = gptlive.SampleRate
	timelinePerMS = timelineRate / 1000
	// D1's measure, as the GPT-Live session reads its primary stream: a 20 ms frame, counted
	// from each delta's start, is loud when a sample reaches 1000 of 32767 (-30.3 dBFS), and a
	// speech closes at the end of the delta in which Z (2 s) with no loud frame completes.
	timelineLoudPeak = 1000
	timelineFrame    = 20 * timelineRate / 1000
	timelineZ        = 2 * timelineRate
	// timelineSilentPeak is the most a sample of a silent frame reaches: a measured word's audio
	// is Deepgram's span less the silent frames at its ends (timelineTrimmed). GPT-Live's padding
	// is digital silence: the D23b rerun of 2026-12-15 gave exact zeros after its answers and at
	// the end of "cup"'s and "bandsaw"'s padded spans. Its pauses inside a speech are not: the
	// frames in the middle of its gaps of 100 ms to 2 s peaked at 55 (median), 195 (90th
	// percentile) and 852 (99th), as high as a quiet last sound of a word, so nothing but exact
	// zero tells silence from speech.
	timelineSilentPeak = 0
	// timelineDeltaSamples is every audio delta of GPT-Live's primary connection, but a few: 100 ms.
	// -score cuts a kept primary.pcm into deltas of it when the run kept no deltas.json.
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
	timelineRelistenFile  = "deepgram-relisten.json"
	timelineWindowsFile   = "windows.jsonl"
	timelineClockFile     = "adapter-clock.json"
	timelineEndFile       = "run-end.json"
	timelineEventsFile    = "events.jsonl"
	timelineDeltasFile    = "deltas.json"
)

// runMeasureGPTLiveTimeline checks D18's delivery window rule (dispatch://INFRA-4592, plan
// decisions D18 to D23) against where GPT-Live's words really play on its primary stream, on
// the unit, with GPT-Live built as the unit builds voice B.
//
//	ghost-wispr measure gptlive-timeline -questions DIR [-minutes 10 | -once] [-product [-burst | -input-buffer 250ms]] [-out DIR] [-keep]
//	ghost-wispr measure gptlive-timeline -score DIR
//
// A live run refuses unless -status-url reads the recorder paused with no active session,
// reads it again every 5 s from before it opens the session until it prints its report, and
// stops, closing its session, when that changes. Its Output plays on ALSA's null PCM, so nothing
// plays in the room, and its only input is the questions: each 16 kHz mono 16-bit WAV of
// -questions, NN-<kind>.wav, in name order, played into the session in real time. An answer is
// the loud audio after its question's audio ends, not GPT-Live's reply to the wake word while the
// question plays. A list, explain or web question plays once the answer before it has had 5 s
// with no loud frame, a web answer's search answered first (up to 90 s after the question); a
// back question once it has had 2 s (its speech closed), and is recorded as barge when that
// answer goes on (timelineRecorder.resumed); a barge question's answer gets interrupt.wav 4 s
// after its first loud frame, and the next question waits 5 s with no loud frame after it. With
// -once each question plays once and the run ends 5 s after the last answer; without it they
// play again from the first until -minutes of answer audio (each answer's first to last loud
// frame) were measured. A session that answered a question and then ends, answers none of three
// questions in a row within 30 s, or whose stream brings nothing for 30 s while an answer waits
// on it, is followed by a new one, which asks again from the first left unanswered; one in which
// a web question's search did not answer within 90 s, by a new one that asks from the question
// after it. Each session's primary stream, each of its deltas' length (deltas.json; GPT-Live's
// are 100 ms but a few), transcript deltas, other server events and questions asked are kept in
// -out (mode 0700), the first's in -out itself and each later one's in session-N, deleted at the
// end unless -keep.
//
// With -product each session opens as the unit's voice loop opens GPT-Live, from its own code: it
// declares the functions the unit's function set declares (voiceFunctions, with Dispatch, Envoy
// and Dispatch's project keys as the unit's config gives them), and with them the backend's
// instructions; its seed is the conversation the run's earlier sessions saved and the room's
// words of the questions of the last two minutes, the one about to play included (voice.NewSeed;
// each question's words are Deepgram's for its clip, asked for under the status guard, which reads
// the status again before the first session opens: hearTimelineRoom); and it is told that no
// earlier result is held. An answer ends its exchange, unless a back question follows it, once it has
// had 10 s with no loud frame (voice.ExchangeQuietWait): the room's audio stops, the session's
// audio is held and its input muted. The next question wakes it again: its audio is released, its
// input unmuted, it is told that no earlier result is held, and the room's audio goes to it. Each
// function GPT-Live calls is refused, and nothing is written; Dispatch's project keys are read as
// the unit reads them. product.json keeps the functions declared. The report gives each answer's
// pacing either way: how much loud audio came after its own last text, how long its text took to
// arrive over how long its audio is, and, as G-b reads the session's stream across answers, the
// largest gap from the latest text to its loud frames, the frames G-b fired on and its words G-b
// made unknown, beside the words the session's own G-b made unknown (guard.jsonl).
//
// With -product, -burst gives each exchange (a question and the back questions after it) a session
// of its own, and sends its question to GPT-Live in one of two ways, in turn from the first: the
// burst way, as the unit's tap sends it (openExchange): the question plays into a voice.Tap as the
// microphone writes it, and when the unit would hear its wake, timelineWakeHeard after its first
// word starts (as Deepgram hears the clip), the tap opens with the replay from that word and the
// session opens, so GPT-Live gets the replay and what queued while it connected at once, then the
// room live; and the real-time way, with the session open first and the question played into it
// in real time. A back question plays live in its exchange's session and takes its way. Each
// session's seed holds the room's words before its question, as a wake before the question's
// final gives. The report gives each answer's way, and each way's pacing over all sessions.
//
// With -product, -input-buffer D keeps one session, as -product does, and sends each exchange's
// room audio, a question and the back questions after it, in one of two ways, by exchange in
// pairs from the first (D, D, 20 ms, 20 ms, and on: timelineBufferWay): through the unit's own
// voice.Tap, written D at a time once that much has played, as the unit's microphone writes it,
// the tap opened with no replay at the exchange's wake and its frames going to the session's input
// until the exchange ends; or in the 20 ms frames -product sends. The tap gives the session its
// live audio in 20 ms frames, one each 20 ms from each write (voice.Tap), so on the wire both ways
// are 20 ms appends, and the D way is the unit's path, D later. The seed is -product's. The
// report gives each answer's way, each way's pacing, and each way's pacing after an exchange of
// either way, which shows whether one way's exchange changes the pacing of the next.
//
// Then each D1 speech of GPT-Live's own primary audio goes to Deepgram's nova-3, with the
// recorder's Deepgram host and key, for its word times (deepgram-regions.json). A word is
// measured only when its text occurs once in its session's transcript, rebuilt across its
// deltas, and once in Deepgram's words for the session (timelineUniquePairs); no other word
// decides anything. A measured word's audio is Deepgram's span less the silent frames at its ends
// (timelineTrimmed), a span of silence is not measured, and a word whose audio is only the edge
// of a neighbouring word's is unknown (timelineOnlyNeighbours). Each measured word gets its window
// and its outcome from the rule's own functions (internal/voice/gptlive/window.go), the ones the
// session runs, on its session's own stream, and windows.jsonl holds them. -score scores a kept
// directory again, with no session, no status read and no paused recorder: it asks Deepgram only
// for what the directory does not hold.
//
// The verdict, per kind of question asked over every session (D22): PASS when every kind has at
// least 100 measured words, every measured word's audio lies inside its window, and, but in
// barge, at most 2% of the measured words are unknown. FAIL: a measured word outside its window,
// or an adapter whose primary count is not the instrument's. UNKNOWN: a kind short of words or
// over 2% unknown, a control that does not fail, Deepgram's times not following the audio, the
// recorder leaving pause, or a run that ends short: a session that answered no question ending,
// or answering none of three in a row within 30 s. A wrong argument exits 2; anything but PASS
// exits 1.
func runMeasureGPTLiveTimeline(args []string, stdout, stderr io.Writer) int {
	o := timelineOptions{
		quietAfter: 5 * time.Second, backAfter: 2 * time.Second, interruptAfter: 4 * time.Second,
		answerTimeout: 30 * time.Second, searchWait: 90 * time.Second, streamStall: 30 * time.Second, statusEvery: 5 * time.Second,
	}
	flags := flag.NewFlagSet("measure gptlive-timeline", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&o.questions, "questions", "", "a directory of 16 kHz mono 16-bit WAV questions, NN-<kind>.wav, played in name order, and interrupt.wav")
	flags.Float64Var(&o.minutes, "minutes", 10, "minutes of answer audio to measure, each answer from its first loud frame to its last")
	flags.BoolVar(&o.once, "once", false, "play each question once, in name order, and end once the last answer has had 5 s with no loud frame")
	product := flags.Bool("product", false, "open each GPT-Live session as the unit does: its functions, seed, contexts, and mute and unmute between exchanges; every call is refused")
	flags.BoolVar(&o.burst, "burst", false, "with -product, give each exchange a session of its own and send its question, in turn, as the unit's tap does (the session opens at the wake word and gets the replay and what queued at once) or in real time into a session opened first")
	flags.DurationVar(&o.inputBuffer, "input-buffer", 0, "with -product, in one session, send each exchange's room audio through the unit's tap in buffers this long, by exchange in pairs with the 20 ms frames -product sends (more than 20ms, at most 1s, in whole ms)")
	flags.StringVar(&o.out, "out", "", "a directory to create, mode 0700, for the primary stream, the transcript deltas and the questions asked; empty: a new temporary one")
	flags.BoolVar(&o.keep, "keep", false, "keep -out after the run")
	flags.StringVar(&o.score, "score", "", "a kept run's directory to score again, with no session")
	flags.StringVar(&o.statusURL, "status-url", defaultStatusURL, "the local /api/status endpoint; it must say paused with no active recorder session")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	given := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { given[f.Name] = true })
	live := given["questions"] || given["minutes"] || given["once"] || given["product"] || given["burst"] || given["input-buffer"] || given["out"] || given["keep"] || given["status-url"]
	badBuffer := given["input-buffer"] && (!*product || o.burst || o.inputBuffer <= timelineFeedDuration || o.inputBuffer > time.Second || o.inputBuffer%time.Millisecond != 0)
	if flags.NArg() != 0 || o.score != "" && live || o.score == "" && (o.questions == "" || o.minutes <= 0 || o.once && given["minutes"] || o.burst && !*product || badBuffer) {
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
	if *product {
		o.product = timelineProductFor(ctx, &cfg, slog.Default())
	}
	return runTimeline(ctx, &o, backends, stdout, stderr)
}

// timelineOptions are a run's flags, and its pacing: quietAfter of primary stream with no loud
// frame ends an answer, backAfter one before a back question, interruptAfter after a barge
// answer's first loud frame interrupt.wav plays, a question with no loud frame answerTimeout
// after its audio has none, a web question's answer waits at most searchWait after its audio for
// its search's answer, a primary stream that brings nothing for streamStall while an answer waits
// on it ends the session (answerTimeout when 0), and the recorder's status is read every
// statusEvery.
type timelineOptions struct {
	questions string
	minutes   float64
	once      bool
	out       string
	keep      bool
	score     string
	statusURL string

	quietAfter, backAfter, interruptAfter, answerTimeout, searchWait, streamStall, statusEvery time.Duration

	// window is the window rule the words are scored with; nil is D18's (timelineD18Window). A
	// test gives the rule D18 replaced to show the verdict can fail on it.
	window timelineWindowFunc
	// playRate is how many question samples the feeder plays a second of its clock; 0 is
	// timelineQuestionRate, real time. A test plays faster, with GPT-Live's test stream sped up
	// as much: quietAfter, backAfter and interruptAfter count the primary stream's samples, not
	// the wall clock.
	playRate int
	// clock is the clock the feeder plays on and -burst's wake waits on; nil is the wall clock
	// (wallClock). A test gives a virtual one, to count what a session is given at each instant
	// whatever the machine's load.
	clock timelineClock
	// controlAPastMS is how far past a window's bound control (a) moves a word's audio; nil is
	// timelineShiftPast. A test gives 0 to break control (a) on purpose: its moves then stay on
	// the bounds, which the check does not count as outside, and the verdict must not PASS.
	controlAPastMS *int64
	// product, when set, opens each session as the unit opens GPT-Live (-product); burst gives
	// each exchange a session of its own, its question sent in turn in each way (timelineWays);
	// inputBuffer, when not 0, sends exchanges' room audio through the tap in buffers that long,
	// by exchange in pairs with 20 ms frames, in one session (timelineBufferWay).
	product     *timelineProduct
	burst       bool
	inputBuffer time.Duration
}

// timelineClock is the clock the feeder plays the room's audio on, -burst's wake waits on, and
// the tap paces its frames on (feed, openExchange, voice.NewTapOn: a timelineClock is a
// voice.LoopTime): the wall clock, or a test's virtual one.
type timelineClock interface {
	Now() time.Time
	NewTimer(d time.Duration) timelineTimer
	After(d time.Duration) <-chan time.Time
	AfterFunc(d time.Duration, f func()) interface{ Stop() bool }
}

// timelineTimer is a timelineClock's timer, as a time.Timer is the wall clock's.
type timelineTimer interface {
	Chan() <-chan time.Time
	Reset(d time.Duration) bool
	Stop() bool
}

// The timeline's wall clock is the replay's (wallClock, voice_replay_play.go), with its timers.
func (wallClock) NewTimer(d time.Duration) timelineTimer { return wallTimer{time.NewTimer(d)} }
func (wallClock) After(d time.Duration) <-chan time.Time { return time.After(d) }
func (wallClock) AfterFunc(d time.Duration, f func()) interface{ Stop() bool } {
	return time.AfterFunc(d, f)
}

// wallTimer is a time.Timer as a timelineTimer.
type wallTimer struct{ *time.Timer }

func (t wallTimer) Chan() <-chan time.Time { return t.C }

// clockOf is o's clock: the wall clock unless a test gave another.
func (o *timelineOptions) clockOf() timelineClock {
	if o.clock == nil {
		return wallClock{}
	}
	return o.clock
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
			return gptlive.New(&traced)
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

// words is Deepgram's words in pcm, PCM16 LE at timelineRate (wordsAt).
func (d *timelineDeepgram) words(ctx context.Context, pcm []byte) ([]deepgramWord, error) {
	return d.wordsAt(ctx, pcm, timelineRate)
}

// wordsAt is Deepgram's words in pcm, PCM16 LE at rate. A refusal gives its HTTP status and
// Deepgram's err_code, and nothing of the key.
func (d *timelineDeepgram) wordsAt(ctx context.Context, pcm []byte, rate int) ([]deepgramWord, error) {
	if d.unready != nil {
		return nil, fmt.Errorf("deepgram: %w", d.unready)
	}
	body := append(pcmWAVHeader(len(pcm)/2, rate), pcm[:len(pcm)/2*2]...)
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

// timelineQuestionClip is one question: its name, its kind, its audio, and, with -product, its
// words in the room and the start of its first word, in samples (timelineQuestionTexts).
type timelineQuestionClip struct {
	name, kind, text string
	pcm              []int16
	wakeStart        int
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
	run, err := newTimelineRun(dir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "measure gptlive-timeline: %v\n", err)
		return 1
	}
	rec := run.first()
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
	// The guard reads the status from here to the report. -product's requests for the
	// questions' words, the open, the session and Deepgram's requests run under its context,
	// which a refusal cancels.
	guard := startTimelineGuard(ctx, o.statusURL, o.statusEvery)
	defer func() { _ = guard.stop() }()
	var stopped timelineStop
	if o.product != nil {
		stopped = hearTimelineRoom(guard, b.deepgram, run, questions, interrupt)
	}
	if stopped.abort == "" && guard.ctx.Err() == nil {
		stopped = playTimeline(guard.ctx, o, b, run, questions, interrupt, stderr)
	}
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
	closeErr := run.close()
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
	report := analyseRun(guard.ctx, run.traces(), b.deepgram, o)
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

// scoreTimeline scores a kept run's directory again (-score), each of its sessions
// (loadTimelineRun): no session, no status read. A kept run whose run-end.json is not final reads
// UNKNOWN before every other verdict, the clock's FAIL included: its live run stopped before its
// last status read and interrupt check, so the run says nothing about its clock or its windows.
// The report is still printed.
func scoreTimeline(ctx context.Context, o *timelineOptions, dg *timelineDeepgram, stdout, stderr io.Writer) int {
	trs, err := loadTimelineRun(o.score)
	var kept *timelineKeptError
	switch {
	case errors.As(err, &kept):
		_, _ = fmt.Fprintf(stdout, "UNKNOWN: %v\n", err)
		return 1
	case err != nil:
		_, _ = fmt.Fprintf(stderr, "measure gptlive-timeline: -score: %v\n", err)
		return 2
	}
	report := analyseRun(ctx, trs, dg, o)
	if ctx.Err() != nil {
		_, _ = fmt.Fprintln(stdout, "UNKNOWN: interrupted")
		return 1
	}
	if trs[0].endUnfinished {
		report.verdict = fmt.Sprintf("UNKNOWN: the kept run's %s is not final: the live run stopped before its last status read and interrupt check, so how it ended is not known", timelineEndFile)
	}
	return printTimeline(report, stdout, func() {})
}

// loadTimelineRun reads a kept run's directory for -score: its first session in the directory
// itself, and each later one in session-2, session-3 and on, as many as run-end.json says the run
// went on in (reopened). A kept directory whose session directories are not exactly those, one
// after a gap or one run-end.json does not name included, is a timelineKeptError: every session
// the run kept is scored, or none. A later session's directory holds no run-end.json, the run's
// being the first's, and may hold no question: a run stopped while it opened keeps one. Each
// session's questions.jsonl must hold as many questions as run-end.json says it asked (asked), a
// final record naming every session: a question whose line is lost would take its kind out of
// the verdict and give its words to another (Sol's reproduction on PR #277). A run of more than
// one session whose run-end.json keeps no asked, the format of d11c3210, is a timelineKeptError
// too: no such kept run exists, and nothing could check its questions. So is a question whose way
// is not its session's (checkTimelineWays).
func loadTimelineRun(dir string) ([]*timelineTrace, error) {
	first, err := loadTimelineTrace(dir, false)
	if err != nil {
		return nil, err
	}
	if len(first.reopened) > 0 && first.asked == nil {
		return nil, keptErrorf("%s names %d more sessions and keeps no asked, the format of d11c3210: nothing checks that each session's %s holds every question it asked", timelineEndFile, len(first.reopened), timelineQuestionsFile)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var held []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "session-") {
			held = append(held, e.Name())
		}
	}
	var named []string
	for n := range first.reopened {
		named = append(named, filepath.Base(timelineSessionDir(dir, n+2)))
	}
	slices.Sort(held)
	if slices.Sort(named); !slices.Equal(held, named) {
		return nil, keptErrorf("%s says the run went on in %d more sessions (%s), and %s holds %s", timelineEndFile, len(named), strings.Join(named, ", "), dir, cmp.Or(strings.Join(held, ", "), "none"))
	}
	trs := []*timelineTrace{first}
	for n := 2; n <= len(named)+1; n++ {
		tr, err := loadTimelineTrace(timelineSessionDir(dir, n), true)
		if err != nil {
			return nil, fmt.Errorf("session %d: %w", n, err)
		}
		tr.endUnchecked = false
		trs = append(trs, tr)
	}
	if first.asked != nil {
		if !first.endUnfinished && len(first.asked) != len(trs) {
			return nil, keptErrorf("%s says the run's sessions asked %v questions, and the run holds %d sessions", timelineEndFile, first.asked, len(trs))
		}
		for k := range min(len(first.asked), len(trs)) {
			if held := len(trs[k].questions); trs[k].noQuestions || held != first.asked[k] {
				if trs[k].noQuestions {
					held = 0
				}
				return nil, keptErrorf("session %d's %s holds %d questions, and %s says it asked %d", k+1, timelineQuestionsFile, held, timelineEndFile, first.asked[k])
			}
		}
	}
	if err := checkTimelineWays(trs); err != nil {
		return nil, err
	}
	return trs, nil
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
// go on to the analysis: a session that would not open or unmute, or a new session that could
// not be kept. A short end, which the analysis reads, is the run's (timelineRun.settle); a
// refusal of the status and an interrupt are the guard's and the context's, which runTimeline
// reads first.
type timelineStop struct {
	abort string
}

// playTimeline runs the questions over GPT-Live, one session at a time (playTimelineSession). A
// session that ends short, closed by GPT-Live or with timelineUnanswered questions in a row
// unanswered, after it answered a question, is followed by a new one, kept in session-N, which
// asks again from the first question the old one left unanswered: GPT-Live can stop answering
// a session without closing it (the D23 run of 2026-12-15, 3,305 s into its stream). A session
// that answered none ends the run short (timelineRun.settle). With -burst each exchange's session
// ends with it, and the next exchange's opens in session-N (timelineBurstEnd). ctx's end, a
// refusal of the status or an interrupt, stops it at any point, an open included.
func playTimeline(ctx context.Context, o *timelineOptions, b timelineBackends, run *timelineRun, questions []timelineQuestionClip, interrupt []int16, stderr io.Writer) timelineStop {
	out := b.output()
	defer func() { _ = out.Close() }()
	var answered int64
	for from := 0; ; {
		p, stop := playTimelineSession(ctx, o, b, run, out, questions, interrupt, from, answered, stderr)
		if stop.abort != "" {
			return stop
		}
		run.unanswered = p.unanswered
		reopen, err := false, error(nil)
		if o.burst && p.shortReason() == "" && !p.done && ctx.Err() == nil {
			reopen, err = true, run.reopen(timelineBurstEnd)
		} else {
			reopen, err = run.settle(ctx, p)
		}
		switch {
		case err != nil:
			return timelineStop{abort: fmt.Sprintf("a new GPT-Live session could not be kept in %s: %v", run.dir, err)}
		case !reopen:
			return timelineStop{}
		}
		from, answered = p.next, p.answered
	}
}

// playTimelineSession runs one session of run on out: it opens GPT-Live, traced by the run's
// current recorder, and, as a wake does, unmutes it and releases its audio; with -product it
// opens it as the unit's loop does instead (timelineRoom.start), releases its audio and tells it
// that no earlier result is held. It plays the questions into it in real time from question from
// on, answered samples of answer audio measured before it, and closes it; with -product the
// conversation it saved joins the run's. With -burst it runs one exchange, whose question reaches
// GPT-Live in the session's way (openExchange); with -input-buffer each of its exchanges takes
// its way at its wake, its first at the open (beginExchange).
func playTimelineSession(ctx context.Context, o *timelineOptions, b timelineBackends, run *timelineRun, out *audio.Output, questions []timelineQuestionClip, interrupt []int16, from int, answered int64, stderr io.Writer) (*timelinePlay, timelineStop) {
	rec := run.current()
	v, err := b.voice(rec.trace)
	if err != nil {
		return nil, timelineStop{abort: fmt.Sprintf("GPT-Live: %v", err)}
	}
	in := make(chan audio.Frame, 16)
	start := &voice.Start{SessionID: "gptlive-timeline", Audio: in, Out: out}
	// clipDone holds a clip's end, so the feeder goes on with the room's audio while the asker
	// waits for no clip: the burst way's open, after its question began (openExchange).
	p := &timelinePlay{o: o, run: run, rec: rec, stderr: stderr, room: run.room, in: in, clips: make(chan []int16), clipDone: make(chan struct{}, 1), stop: make(chan struct{}), answered: answered, next: from, exchangeNo: -1}
	if o.inputBuffer > 0 {
		p.tap = voice.NewTapOn(o.clockOf())
		p.tap.SetRate(timelineQuestionRate)
		p.tapSamples = int(o.inputBuffer * timelineQuestionRate / time.Second)
	}
	if o.burst {
		p.unanswered = run.unanswered
	}
	p.feeding.Store(true)
	var wg sync.WaitGroup
	wg.Go(func() {
		select {
		case <-ctx.Done():
			p.end("")
		case <-p.stop:
		}
	})
	q := &questions[from%len(questions)]
	if o.burst && !p.openExchange(run, q, start, &wg) {
		p.end("")
		wg.Wait()
		return p, timelineStop{}
	}
	if o.product != nil {
		woken := q.text
		if o.burst {
			woken = ""
		}
		run.room.start(start, o.product, woken)
	}
	conv, err := v.Open(ctx, start)
	if err != nil {
		p.end("")
		wg.Wait()
		return nil, timelineStop{abort: fmt.Sprintf("GPT-Live did not open: %v", err)}
	}
	p.conv = conv
	if o.product != nil && rec == run.first() {
		if err := rec.setProduct(start.Functions, o.burst, int(o.inputBuffer/time.Millisecond)); err != nil {
			_ = conv.Close()
			p.end("")
			wg.Wait()
			return nil, timelineStop{abort: fmt.Sprintf("%s could not be kept: %v", timelineProductFile, err)}
		}
	}
	wg.Go(func() { p.events(ctx, conv, stderr) })
	if o.product != nil {
		conv.HoldAudio(false)
		p.tell(voice.HeldResultsContext(nil))
		p.exchange = true
		p.beginExchange()
	} else {
		if err := conv.Mute(false); err != nil {
			_ = conv.Close()
			p.end("")
			wg.Wait()
			return nil, timelineStop{abort: fmt.Sprintf("GPT-Live did not unmute: %v", err)}
		}
		conv.HoldAudio(false)
	}
	if p.way != wayBurst { // the burst way's feeder plays the question from before the open
		wg.Go(p.feeder(nil))
	}
	p.next = p.ask(questions, interrupt, from)
	p.end("")
	_ = conv.Close()
	if p.tap != nil {
		p.tap.CloseOut() // a forwarder of an exchange the session ended in waits on its stream
	}
	wg.Wait()
	p.forward.Wait()
	if run.room != nil {
		run.room.saved = voice.JoinSaved(run.room.saved, conv.Saved())
	}
	return p, timelineStop{}
}

// timelinePlay is one session's driving: the feeder plays clips into in, the asker waits for
// each answer on the recorder, and end stops every part. heard is whether a question of the
// session was answered; done, whether the asker ended it with the questions done; next is the
// question to ask first in the session after it; unanswered, how many questions in a row went
// unanswered, with -burst counted on from the sessions before. With -product, room is the run's
// room, the feeder sends the room's audio only while feeding (between a wake and its exchange's
// end), and exchange is whether an exchange is open. way is how the current exchange's question
// reaches GPT-Live (-burst, -input-buffer), and exchangeNo, with -input-buffer, the exchange's
// number in the run (run.exchanges; -1 before one). While tapped, the feeder writes the room's
// audio to tap tapSamples at a time; with -input-buffer, forward runs each buffered exchange's
// forwarder of the tap's frames to in. asked is the question the burst way began before the
// session opened.
type timelinePlay struct {
	o          *timelineOptions
	run        *timelineRun
	rec        *timelineRecorder
	conv       voice.Conversation
	stderr     io.Writer
	room       *timelineRoom
	in         chan<- audio.Frame
	tap        *voice.Tap
	tapped     atomic.Bool
	tapSamples int
	forward    sync.WaitGroup
	way        string
	exchangeNo int
	asked      *timelineAsked
	clips      chan []int16
	clipDone   chan struct{}
	stop       chan struct{}
	stopOnce   sync.Once
	feeding    atomic.Bool
	exchange   bool
	mu         sync.Mutex
	short      string // why the session ended short, the first reason given
	answered   int64  // samples of answer audio measured in the run
	heard      bool
	done       bool
	next       int
	unanswered int
}

// end stops the session's driving. why, when not "", is why the session ended short: the first
// one given is kept, whether or not the driving had already stopped (shortReason).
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

// shortReason is why the session ended short; "" when it did not.
func (p *timelinePlay) shortReason() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.short
}

// shortOf is why a session ended short, with how much answer audio the run measured.
func (p *timelinePlay) shortOf(why string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.o.once {
		return fmt.Sprintf("%s after %.1f s of answer audio", why, float64(p.answered)/timelineRate)
	}
	return fmt.Sprintf("%s after %.1f of the %.1f s of answer audio asked for", why, float64(p.answered)/timelineRate, p.o.minutes*60)
}

// timelineUnanswered is how many questions in a row may go unanswered before a session ends.
const timelineUnanswered = 3

func samplesOf(d time.Duration) int64 { return int64(d.Seconds() * timelineRate) }

// ask plays the questions in name order from question from, each once the answer before it has
// had quietAfter with no loud frame, or backAfter before a back question; with -once each once,
// and else from the first again after the last until enough answer audio is measured (done). A
// back question whose predecessor's answer went on after the question started
// (timelineRecorder.resumed) is recorded as barge. A barge question's answer gets interrupt, and
// a web question's answer waits for its search's (answer). It ends the session short when
// timelineUnanswered questions in a row go unanswered, the last ones of -once included, or when
// a web question's search times out, and stops at a stop. With -burst it ends the session once
// its exchange ends. It returns the question to ask first in a session after it: the first of the
// unanswered ones before the end, the one a stop cut short when its answer was loud, the one
// after a question whose search timed out, or, with -burst, the one after the exchange.
func (p *timelinePlay) ask(questions []timelineQuestionClip, interrupt []int16, from int) int {
	wanted := int64(math.Ceil(p.o.minutes * 60 * timelineRate))
	isDone := func(k int) bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.done = p.o.once && k == len(questions) || !p.o.once && p.answered >= wanted
		return p.done
	}
	for k := from; ; k++ {
		if p.unanswered == timelineUnanswered {
			p.end(fmt.Sprintf("%d questions in a row were not answered", p.unanswered))
			return k - p.unanswered
		}
		if p.asked == nil && isDone(k) {
			return k
		}
		q := questions[k%len(questions)]
		var i int
		var start int64
		if asked := p.asked; asked != nil {
			// The burst way began the question before the session opened (openExchange).
			p.asked, i, start = nil, asked.i, asked.start
			if !p.waitClip() {
				return k - p.unanswered
			}
		} else {
			if p.room != nil && !p.exchange {
				p.wake()
			}
			i, start = p.rec.questionStarted(q.name, q.kind)
			if p.way != "" {
				p.rec.recordWay(i, p.way, p.exchangeNo)
			}
			if !p.play(q.pcm) {
				return k - p.unanswered
			}
		}
		if p.room != nil {
			p.room.hear(q.text)
		}
		end := p.rec.count()
		quiet, cut := p.o.quietAfter, []int16(nil)
		next := (k + 1) % len(questions)
		followUp := (!p.o.once || k+1 < len(questions)) && questions[next].kind == kindBack
		switch {
		case q.kind == kindBarge:
			cut = interrupt
		case followUp:
			quiet = p.o.backAfter
		}
		// With -product an answer no back question follows ends its exchange, as the loop
		// ends one, once it has had ExchangeQuietWait with no loud frame.
		endsExchange := p.room != nil && !followUp
		if endsExchange {
			quiet = max(quiet, voice.ExchangeQuietWait)
		}
		heard, ok := p.answer(i, start, end, samplesOf(quiet), cut, q.kind == kindWeb)
		if ok && endsExchange {
			p.endExchange()
		}
		if q.kind == kindBack && p.rec.resumed(start, end) {
			p.rec.recordKind(i, kindBarge)
		}
		switch {
		case heard:
			p.unanswered, p.heard = 0, true
		case ok:
			p.unanswered++
		}
		if !ok && p.rec.timedOut(i) {
			// Its answer can still come: the session it would come in asks nothing more, and
			// the next asks from the question after it, which is not asked again.
			p.mu.Lock()
			p.done = p.o.once && k+1 == len(questions)
			p.mu.Unlock()
			return k + 1
		}
		if !ok {
			return k - p.unanswered
		}
		if p.o.burst && endsExchange {
			if p.unanswered == timelineUnanswered {
				p.end(fmt.Sprintf("%d questions in a row were not answered", p.unanswered))
				return k + 1 - p.unanswered
			}
			isDone(k + 1)
			return k + 1
		}
	}
}

// answer waits for question i's answer, the question having started at start: the stream's loud
// frames from end, where the question's audio ended. GPT-Live's reply to the question's wake
// word, which it speaks while the question plays ("Yep.", "Go ahead."), is not the answer: in the
// D23 run of 2026-12-15 one opened nearly every question, and an answer counted from the
// question's start made a back question play before the answer before it, and a barge answer's
// interrupt.wav play into that reply. It waits until the answer has had quiet with no loud
// frame, or, with none loud, answerTimeout. With cut, it plays cut once the answer's first loud
// frame is interruptAfter old, and then waits until quiet with no loud frame after cut began.
// With web, while a search GPT-Live began since the question started is unanswered (its
// delegation's response runs on, or no loud frame has ended after it ended), the answer is not
// over: D23's web answer is "one sec", then, once the search is done, the answer. When the search
// is still unanswered searchWait after the question's audio, it notes the timeout and ends the
// session short: the late answer could still come in the session, where it would be taken for
// the next question's (Sol's reproduction on PR #277). A primary stream that brings nothing for
// streamStall while the answer waits on it ends the session short too: every wait but
// answerTimeout counts the stream's samples. heard is whether the answer had a loud frame; ok is
// false at a stop.
func (p *timelinePlay) answer(i int, start, end, quiet int64, cut []int16, web bool) (heard, ok bool) {
	stall := cmp.Or(p.o.streamStall, p.o.answerTimeout)
	interruptAfter := samplesOf(p.o.interruptAfter)
	quietFrom := end
	asked := time.Now()
	searchEnd := end + samplesOf(p.o.searchWait)
	seen, seenAt := int64(-1), asked
	poll := time.NewTimer(0)
	defer poll.Stop()
	for {
		first, last, now, loud := p.rec.answerSince(end)
		if now != seen {
			seen, seenAt = now, time.Now()
		}
		searching := web && p.rec.searchUnanswered(start, last)
		if searching && now >= searchEnd {
			p.end(fmt.Sprintf("the search of %s did not answer within %v", p.rec.searchTimedOut(i), p.o.searchWait))
			return loud, false
		}
		switch {
		case loud && cut != nil && now-first >= interruptAfter:
			quietFrom = p.rec.interruptStarted(i)
			if !p.play(cut) {
				return true, false
			}
			if p.room != nil {
				p.room.hear(p.room.interrupt)
			}
			cut = nil
			continue
		case loud && cut == nil && !searching && now-max(last, quietFrom) >= quiet:
			p.mu.Lock()
			p.answered += last - first
			p.mu.Unlock()
			return true, true
		case !loud && !searching && time.Since(asked) > p.o.answerTimeout:
			return false, true
		case time.Since(seenAt) > stall:
			p.end(fmt.Sprintf("GPT-Live's primary stream stopped for %v", stall))
			return loud, false
		}
		poll.Reset(50 * time.Millisecond)
		select {
		case <-p.rec.changed:
		case <-poll.C:
		case <-p.stop:
			_, _, _, loud = p.rec.answerSince(end)
			return loud, false
		}
	}
}

// play has the feeder play pcm, and returns once it has, or false at a stop.
func (p *timelinePlay) play(pcm []int16) bool { return p.startClip(pcm) && p.waitClip() }

// feeder returns the feed: it sends the session the room's audio on the clock (clockOf: the wall
// clock, at playRate's pace in a test): first, from its first step, when not nil, else a clip's
// audio while one plays, else silence. Each step it takes the room's way now: while tapped
// (-burst, and -input-buffer's buffered exchanges) it writes the tap tapSamples once that much has
// played, as the unit's microphone writes its buffers, a clip's last buffer filled out with
// silence, and the tap delivers each as one frame; else it sends 20 ms into in every 20 ms, with
// -product while feeding only. A clip begins with the step after the one under way when it is
// given (startClip). The feed's steps count from the instant feeder is called, and its timer is
// armed then, so a goroutine that runs the feed late still plays from that instant.
func (p *timelinePlay) feeder(first []int16) func() {
	rate := time.Duration(cmp.Or(p.o.playRate, timelineQuestionRate))
	clock := p.o.clockOf()
	silence := make([]int16, timelineFeedFrame)
	buf := make([]byte, 2*p.tapSamples)
	clip, playing := first, first != nil
	timer := clock.NewTimer(0)
	next := clock.Now()
	wait := func(samples int) bool {
		next = next.Add(time.Second * time.Duration(samples) / rate)
		timer.Reset(next.Sub(clock.Now()))
		select {
		case <-timer.Chan():
			return true
		case <-p.stop:
			return false
		}
	}
	// played reports the clip's end once its last sample is out, and false at a stop.
	played := func() bool {
		if !playing || len(clip) > 0 {
			return true
		}
		playing = false
		select {
		case p.clipDone <- struct{}{}:
			return true
		case <-p.stop:
			return false
		}
	}
	return func() {
		defer timer.Stop()
		for {
			if !playing {
				select {
				case clip = <-p.clips:
					playing = true
				default:
				}
			}
			if p.tapped.Load() {
				n := 0
				if playing {
					n = min(p.tapSamples, len(clip))
				}
				clear(buf)
				for j := range n {
					binary.LittleEndian.PutUint16(buf[2*j:], uint16(clip[j]))
				}
				clip = clip[n:]
				if !wait(p.tapSamples) {
					return
				}
				_, _ = p.tap.Write(buf)
				if !played() {
					return
				}
				continue
			}
			frame := silence
			if playing {
				frame = clip[:min(timelineFeedFrame, len(clip))]
				clip = clip[len(frame):]
			}
			if playing || p.feeding.Load() {
				select {
				case p.in <- audio.Frame{PCM: frame, Rate: timelineQuestionRate, Channels: 1}:
				case <-p.stop:
					return
				}
			}
			if !played() || !wait(len(frame)) {
				return
			}
		}
	}
}

// events takes the conversation's events until they close: each SpeechEnded on the recorder,
// each error on stderr, with -product each call refused (refuse), and a close that neither the
// run nor ctx's end asked for as a short end, with the error that came right before it, the
// session's terminal one, such as how a lost connection closed (an earlier error the session
// lived past is not why it ended).
func (p *timelinePlay) events(ctx context.Context, conv voice.Conversation, stderr io.Writer) {
	var last error
	for event := range conv.Events() {
		if event.Kind != voice.Closed {
			last = nil
		}
		switch event.Kind {
		case voice.SpeechEnded:
			p.rec.speechEnded()
		case voice.Call:
			if p.room != nil {
				refuse(ctx, conv, &event.Call, stderr)
			}
		case voice.Err:
			last = event.Err
			_, _ = fmt.Fprintf(stderr, "measure gptlive-timeline: GPT-Live: %v\n", event.Err)
		case voice.Closed:
			select {
			case <-p.stop:
			default:
				if ctx.Err() != nil {
					break
				}
				why := "the session ended"
				if last != nil {
					why = fmt.Sprintf("the session ended (%v)", last)
				}
				p.end(why)
			}
		}
	}
}

// timelineDelta is one output audio delta: its first sample's index on the primary stream, its
// length, which of its 20 ms frames (from its start) are loud and which hold sound (any sample
// past timelineSilentPeak), and the offset of its first frame that holds a nonzero sample (-1 for
// none).
type timelineDelta struct {
	start   int64
	samples int
	loud    []bool
	sound   []bool
	voiced  int
}

// timelineDeltaOf is the delta whose PCM16 LE audio starts at start on the primary stream.
func timelineDeltaOf(start int64, pcm []byte) timelineDelta {
	d := timelineDelta{start: start, samples: len(pcm) / 2, voiced: -1}
	for off := 0; off < d.samples; off += timelineFrame {
		end := min(off+timelineFrame, d.samples)
		loud, sound := false, false
		for i := off; i < end; i++ {
			v := int16(binary.LittleEndian.Uint16(pcm[2*i:]))
			if v != 0 && d.voiced < 0 {
				d.voiced = off
			}
			loud = loud || v >= timelineLoudPeak || v <= -timelineLoudPeak
			sound = sound || v > timelineSilentPeak || v < -timelineSilentPeak
		}
		d.loud, d.sound = append(d.loud, loud), append(d.sound, sound)
	}
	return d
}

// timelineQuestion is one question asked: its name and kind (a back question recorded as
// barge), the primary stream's count when its audio began, when interrupt.wav began in its
// answer (-1 when it did not play), for web, where on the stream the run stopped waiting for its
// search's answer (searchWait; -1 when it did not), and, with -burst or -input-buffer, the way
// its exchange's question or room audio reached GPT-Live (wayBurst, wayRealTime;
// timelineBufferWay), with -input-buffer with its exchange's number in the run (-1 for none).
type timelineQuestion struct {
	name, kind    string
	start         int64
	interrupt     int64
	searchTimeout int64
	way           string
	exchange      int
}

// timelineQuestionLine is one line of questions.jsonl. SearchTimeout is where on the stream the
// run stopped waiting for a web question's search, searchWait after its audio, with the search
// unanswered.
type timelineQuestionLine struct {
	Name          string `json:"name"`
	Kind          string `json:"kind"`
	N             int64  `json:"n"`
	Interrupt     *int64 `json:"interrupt_n,omitempty"`
	SearchTimeout *int64 `json:"search_timeout,omitempty"`
	Way           string `json:"way,omitempty"`
	Exchange      *int   `json:"exchange,omitempty"`
}

// timelineTrace is one session as the analysis reads it: the primary stream's length and deltas,
// the transcript's fragments, the questions asked, each SpeechEnded's count, GPT-Live's other
// server events (events.jsonl), the first count of the adapter's that was not the instrument's,
// from the live run or its adapter-clock.json, and why the live run stopped before its questions
// were done ("" when it did not), from the live run or its run-end.json. dir holds primary.pcm.
// noQuestions is set for a kept run with no questions.jsonl, whose answers' starts are not known;
// clockUnchecked for one with no adapter-clock.json, whose adapter's count nothing checked;
// endUnchecked for one with no run-end.json, whose end nothing recorded; endUnfinished for one
// whose run-end.json is not final, whose live run stopped before it could record how it ended;
// deltasCut for one with no deltas.json, whose primary.pcm -score cut into 100 ms deltas, so its
// deltas' lengths are not known.
// The run's end, reopened, why each session the run went on from ended, and asked, how many
// questions each session asked (nil for a run kept before it), are the first session's: a later
// session has none of its own.
type timelineTrace struct {
	dir            string
	n              int64
	deltas         []timelineDelta
	fragments      []gptlive.Fragment
	questions      []timelineQuestion
	speechEnds     []int64
	events         timelineEvents
	clockFault     string
	stopped        string
	reopened       []string
	asked          []int
	noQuestions    bool
	clockUnchecked bool
	endUnchecked   bool
	endUnfinished  bool
	deltasCut      bool
	// product is whether the run opened its sessions as the unit does (-product, product.json),
	// functions the functions its first session declared, burst whether it alternated the ways
	// its exchanges' questions reached GPT-Live (-burst), and inputBufferMS the buffer -input-buffer
	// sent the room's audio in, in ms (0 for none): the first session's.
	product       bool
	functions     []string
	burst         bool
	inputBufferMS int
	// guards are the session's own G-b firings (guard.jsonl), and guardsKept whether the run
	// kept them: a run kept before guard.jsonl did not.
	guards     []gptlive.GuardFiring
	guardsKept bool
}

// timelineEvents is what one session's other server events say (events.jsonl): GPT-Live's own
// account of its session, which its audio and transcript deltas do not give. kept is false for a
// kept run from before events.jsonl.
type timelineEvents struct {
	kept        bool
	count       int
	types       map[string]int
	delegations map[string]*timelineDelegation
	// expiresAt is session.started's session.expires_at, Unix seconds; 0 when none came.
	expiresAt int64
	// closed is session.closed's reason, and closedAt when it came; "" when none came.
	closed   string
	closedAt int64
	// usage is the last session.usage.updated's usage.seconds; ratios are its
	// context_window.usage_ratio values, each with when it came.
	usage  float64
	ratios []timelineRatio
	// notes are each info and error event, as the report gives it.
	notes []string
}

// timelineRatio is one context-window usage ratio, and when it came.
type timelineRatio struct {
	at    int64
	ratio float64
}

// timelineDelegation is one Responses delegation: when it was created and when its response last
// ended, -1 while one runs, and how, "" for response.completed.
type timelineDelegation struct {
	created, ended int64
	failed         string
}

// timelineEventLine is one line of events.jsonl: a server event other than the output audio and
// transcript deltas, as it came, or, when it is not JSON, as text; and the primary stream's
// count when it came.
type timelineEventLine struct {
	N       int64           `json:"n"`
	Event   json.RawMessage `json:"event,omitempty"`
	Invalid string          `json:"invalid,omitempty"`
}

// add takes one server event that came at n.
func (ev *timelineEvents) add(n int64, raw []byte) {
	if ev.types == nil {
		ev.types, ev.delegations = map[string]int{}, map[string]*timelineDelegation{}
	}
	ev.count++
	var e struct {
		Type       string `json:"type"`
		Delegation struct {
			ID string `json:"id"`
		} `json:"delegation"`
		DelegationID string `json:"delegation_id"`
		Event        struct {
			Type string `json:"type"`
		} `json:"event"`
		Session struct {
			ExpiresAt int64 `json:"expires_at"`
		} `json:"session"`
		Reason string `json:"reason"`
		Usage  struct {
			Seconds float64 `json:"seconds"`
		} `json:"usage"`
		ContextWindow *struct {
			UsageRatio float64 `json:"usage_ratio"`
		} `json:"context_window"`
		Code    string `json:"code"`
		Message string `json:"message"`
		Error   struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &e) != nil {
		ev.types["(not JSON)"]++
		return
	}
	ev.types[e.Type]++
	at := float64(n) / timelineRate
	switch e.Type {
	case "session.started":
		ev.expiresAt = e.Session.ExpiresAt
	case "session.closed":
		ev.closed, ev.closedAt, ev.usage = cmp.Or(e.Reason, "none given"), n, e.Usage.Seconds
	case "session.usage.updated":
		ev.usage = e.Usage.Seconds
		if e.ContextWindow != nil {
			ev.ratios = append(ev.ratios, timelineRatio{at: n, ratio: e.ContextWindow.UsageRatio})
		}
	case "session.delegation.created":
		if _, seen := ev.delegations[e.Delegation.ID]; e.Delegation.ID != "" && !seen {
			ev.delegations[e.Delegation.ID] = &timelineDelegation{created: n, ended: -1}
		}
	case "response.event":
		d := ev.delegations[e.DelegationID]
		if d == nil {
			break
		}
		switch e.Event.Type {
		case "response.created":
			d.ended, d.failed = -1, ""
		case "response.completed":
			d.ended, d.failed = n, ""
		case "response.failed", "response.incomplete":
			d.ended, d.failed = n, strings.TrimPrefix(e.Event.Type, "response.")
		}
	case "info":
		ev.notes = append(ev.notes, fmt.Sprintf("info %q (%s) at %.1f s", e.Code, e.Message, at))
	case "error":
		ev.notes = append(ev.notes, fmt.Sprintf("error %q (%s) at %.1f s", e.Error.Code, e.Error.Message, at))
	}
}

// searchUnanswered says whether a search GPT-Live began at or after start is not yet answered: a
// delegation created then whose response runs on, or after whose response's end no loud frame
// has ended; last is the answer's last loud frame's end.
func (ev *timelineEvents) searchUnanswered(start, last int64) bool {
	for _, d := range ev.delegations {
		if d.created >= start && (d.ended < 0 || last <= d.ended) {
			return true
		}
	}
	return false
}

// timelineRecorder keeps what the session's Trace gives: the primary stream, counted by the
// instrument itself, in primary.pcm, the transcript deltas in transcript.jsonl, and GPT-Live's
// other server events in events.jsonl, under its directory; with when each question began and
// each SpeechEnded came on that count, which it writes to questions.jsonl when it closes. A
// run's first recorder keeps its end, run-end.json; endHeld leaves that provisional at close, for
// a run whose status reads go on after it (holdEnd, finishEnd). A later session's (later) keeps
// none.
type timelineRecorder struct {
	timelineTrace
	changed chan struct{} // signalled at each audio delta

	mu       sync.Mutex
	closed   bool
	endHeld  bool
	later    bool
	pcmFile  *os.File
	pcm      *bufio.Writer
	fragFile *os.File
	frag     *bufio.Writer
	evFile   *os.File
	ev       *bufio.Writer
	writeErr error
}

func newTimelineRecorder(dir string) (*timelineRecorder, error) {
	var files [3]*os.File
	for k, name := range []string{"primary.pcm", "transcript.jsonl", timelineEventsFile} {
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			for _, open := range files[:k] {
				_ = open.Close()
			}
			return nil, err
		}
		files[k] = f
	}
	return &timelineRecorder{
		timelineTrace: timelineTrace{dir: dir, events: timelineEvents{kept: true}, guardsKept: true}, changed: make(chan struct{}, 1),
		pcmFile: files[0], pcm: bufio.NewWriter(files[0]), fragFile: files[1], frag: bufio.NewWriter(files[1]),
		evFile: files[2], ev: bufio.NewWriter(files[2]),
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
		kind := "an audio delta"
		switch e.Kind {
		case gptlive.TraceTranscript:
			kind = "a transcript delta"
		case gptlive.TraceServer:
			kind = "a server event"
		case gptlive.TraceGuard:
			kind = "a G-b firing"
		}
		r.clockFault = fmt.Sprintf("at %s %.3f s into the stream the adapter's n is %d, the instrument's count %d", kind, float64(r.n)/timelineRate, e.N, r.n)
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
	case gptlive.TraceServer:
		r.events.add(e.N, e.Event)
		line := timelineEventLine{N: e.N, Event: e.Event}
		data, err := json.Marshal(line)
		if err != nil {
			data, err = json.Marshal(timelineEventLine{N: e.N, Invalid: string(e.Event)})
		}
		if err == nil {
			_, err = r.ev.Write(append(data, '\n'))
		}
		r.keep(0, err)
	case gptlive.TraceGuard:
		r.guards = append(r.guards, e.Guard)
	}
}

func (r *timelineRecorder) keep(_ int, err error) {
	if err != nil && r.writeErr == nil {
		r.writeErr = err
	}
}

// questionStarted notes that a question begins now, and returns its index and the stream's count.
func (r *timelineRecorder) questionStarted(name, kind string) (int, int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.questions = append(r.questions, timelineQuestion{name: name, kind: kind, start: r.n, interrupt: -1, searchTimeout: -1, exchange: -1})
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

// searchUnanswered says whether a search GPT-Live began at or after start is not yet answered
// (timelineEvents.searchUnanswered); last is the answer's last loud frame's end.
func (r *timelineRecorder) searchUnanswered(start, last int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.events.searchUnanswered(start, last)
}

// searchTimedOut notes that the run stopped waiting for question i's search's answer at the
// stream's count now, and returns the question's name.
func (r *timelineRecorder) searchTimedOut(i int) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.questions[i].searchTimeout = r.n
	return r.questions[i].name
}

// timedOut says whether the run stopped waiting for question i's search's answer.
func (r *timelineRecorder) timedOut(i int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.questions[i].searchTimeout >= 0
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

// noteStopped keeps why the run ended short, the first reason given.
func (r *timelineRecorder) noteStopped(why string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped == "" {
		r.stopped = why
	}
}

// noteReopened keeps why a session ended short, after which the run went on in a new one, and how
// many questions each session so far asked, and writes run-end.json with them, provisional while
// the run holds its end: a run killed in a later session leaves a record that names each session
// it kept.
func (r *timelineRecorder) noteReopened(why string, asked []int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reopened, r.asked = append(r.reopened, why), asked
	return writeTimelineEnd(r.dir, r.stopped, !r.endHeld, r.reopened, r.asked)
}

// writeEnd writes run-end.json as the run stands, with how many questions each session asked,
// provisional while the run holds its end.
func (r *timelineRecorder) writeEnd(asked []int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked = asked
	return writeTimelineEnd(r.dir, r.stopped, !r.endHeld, r.reopened, r.asked)
}

// setStopped keeps why the run stopped, in place of any short end noted before: a refusal of the
// recorder's status, an interrupt, or a session that would not open.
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
	return writeTimelineEnd(r.dir, why, true, r.reopened, r.asked)
}

// timelineRun is a live run's record: a recorder per GPT-Live session, the first in the run's
// directory, which keeps the run's end (run-end.json), and each later one in session-N under it.
type timelineRun struct {
	dir      string
	sessions []*timelineRecorder
	room     *timelineRoom // -product's room; nil without it
	// exchanges is how many exchanges -burst began, which picks each one's way (timelineWays);
	// unanswered, how many questions in a row went unanswered, across -burst's sessions.
	exchanges, unanswered int
}

func newTimelineRun(dir string) (*timelineRun, error) {
	rec, err := newTimelineRecorder(dir)
	if err != nil {
		return nil, err
	}
	return &timelineRun{dir: dir, sessions: []*timelineRecorder{rec}}, nil
}

// timelineSessionDir is where a run in dir keeps its nth session, from 2: the first is dir.
func timelineSessionDir(dir string, n int) string {
	return filepath.Join(dir, fmt.Sprintf("session-%d", n))
}

func (run *timelineRun) first() *timelineRecorder   { return run.sessions[0] }
func (run *timelineRun) current() *timelineRecorder { return run.sessions[len(run.sessions)-1] }

// settle decides what session p's end means for the run. When it ended short (shortReason) and
// ctx goes on, after it answered a question, the run keeps why in run-end.json and goes on in a
// new session (reopen true); having answered none, the run ended short, and run-end.json says
// why. A session that ended with its questions done, a close GPT-Live sent after them included,
// or ctx's end leaves the run as it is.
func (run *timelineRun) settle(ctx context.Context, p *timelinePlay) (reopen bool, err error) {
	why := p.shortReason()
	switch {
	case why == "" || p.done || ctx.Err() != nil:
		return false, nil
	case !p.heard:
		run.first().noteStopped(p.shortOf(why))
		return false, nil
	}
	return true, run.reopen(p.shortOf(why))
}

// reopen closes the current session's recorder, keeps why that session ended, and how many
// questions each session so far asked, in run-end.json, and starts the next session's recorder
// in session-N.
func (run *timelineRun) reopen(why string) error {
	if err := run.current().close(); err != nil {
		return err
	}
	if err := run.first().noteReopened(why, run.asked()); err != nil {
		return err
	}
	dir := timelineSessionDir(run.dir, len(run.sessions)+1)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	rec, err := newTimelineRecorder(dir)
	if err != nil {
		return err
	}
	rec.later = true
	run.sessions = append(run.sessions, rec)
	return nil
}

// close ends the recording of the run's last session, and writes run-end.json, provisional
// while the run holds its end (holdEnd).
func (run *timelineRun) close() error {
	err := run.current().close()
	if len(run.sessions) > 1 {
		err = errors.Join(err, run.first().writeEnd(run.asked()))
	}
	return err
}

// asked is how many questions each session asked, in order.
func (run *timelineRun) asked() []int {
	out := make([]int, len(run.sessions))
	for k, rec := range run.sessions {
		rec.mu.Lock()
		out[k] = len(rec.questions)
		rec.mu.Unlock()
	}
	return out
}

// traces is each session's trace, in order.
func (run *timelineRun) traces() []*timelineTrace {
	out := make([]*timelineTrace, len(run.sessions))
	for k, rec := range run.sessions {
		out[k] = &rec.timelineTrace
	}
	return out
}

// count is the stream's count now.
func (r *timelineRecorder) count() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.n
}

// resumed says whether the answer playing before a question went on after the question's clip
// started at start and ended at end (D23): a loud frame whose text falls in the predecessor's
// run, and which is the predecessor's: while the clip plays, text that came before start, or
// text with its start_ms and end_ms; after it, only text that came after start with its start_ms
// and end_ms. A loud frame's text is the last lettered fragment that arrived at or before its
// start (text leads its audio), and the predecessor's run is D18's run of the last lettered
// fragment that arrived before start: a run is one answer. A timed fragment's run follows from
// its own times, so it shows the answer went on; an untimed one stays in the run before it
// whoever's it is, so it shows nothing. Audio with no such text counts as the question's own,
// and the question stays back, whose unknown words are bounded: GPT-Live's reply to the
// question's wake word, which it speaks while the clip plays ("Yep."), and its answer each come
// on the wire 2 s or more after the answer before them (run 2: 9.8 s or more apart), so each
// starts a new run.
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
			text := textAt(at)
			if text < 0 || runOf(text) != predecessor {
				continue
			}
			timed := r.fragments[text].StartMS != nil && r.fragments[text].EndMS != nil
			if r.fragments[text].N < start && at < end || timed && r.fragments[text].N >= start {
				return true
			}
		}
	}
	return false
}

// close ends the recording: later Trace calls are dropped, and the files are written out,
// questions.jsonl, adapter-clock.json, deltas.json and, for a run's first recorder, run-end.json
// among them.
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
	r.keep(0, r.ev.Flush())
	r.keep(0, r.evFile.Close())
	r.keep(0, writeTimelineQuestions(r.dir, r.questions))
	r.keep(0, writeTimelineClock(r.dir, r.clockFault))
	r.keep(0, writeTimelineDeltas(r.dir, r.deltas))
	r.keep(0, writeTimelineGuards(r.dir, r.guards))
	if !r.later {
		if r.asked == nil {
			r.asked = []int{len(r.questions)}
		}
		r.keep(0, writeTimelineEnd(r.dir, r.stopped, !r.endHeld, r.reopened, r.asked))
	}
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

// timelineDeltasLine is deltas.json: how many samples each delta of the primary stream held, in
// order, as runs of [samples, count]: primary.pcm keeps the samples but not where each delta
// began, and D1 closes a speech at a delta's end. GPT-Live's primary connection sends 100 ms
// deltas, and at times one of another length: three in session 3 of the D23c run of 2026-12-16,
// of 80, 20 and 20 ms or each 100 ms more (that run kept no deltas.json, and its stamps give a
// delta's length only modulo 100 ms).
type timelineDeltasLine struct {
	Runs [][2]int64 `json:"runs"`
}

// writeTimelineDeltas writes deltas.json for deltas.
func writeTimelineDeltas(dir string, deltas []timelineDelta) error {
	line := timelineDeltasLine{Runs: [][2]int64{}}
	for _, d := range deltas {
		if n := len(line.Runs); n > 0 && line.Runs[n-1][0] == int64(d.samples) {
			line.Runs[n-1][1]++
		} else {
			line.Runs = append(line.Runs, [2]int64{int64(d.samples), 1})
		}
	}
	data, err := json.Marshal(line)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, timelineDeltasFile), append(data, '\n'), 0o600)
}

// timelineEndLine is run-end.json: why the live run stopped before its questions were done ("" when
// it did not): the recorder leaving pause, an interrupt, a session that would not open, or a short
// end (the session ending; timelineUnanswered questions in a row with no answer) of a session that
// answered no question. The kept files cannot show it: a run cut short looks like a shorter run.
// Final is set once nothing more can change how the run ended: its last status read and
// interrupt check are over. Reopened is why each session that ended short after it answered a
// question ended, in order: the run went on in a new session, session-N, after each. Asked is
// how many questions each session asked, in order, those of a session still open when the record
// was written left out: -score checks each questions.jsonl against it, so that a question whose
// line is lost cannot take its kind out of the verdict.
type timelineEndLine struct {
	Stopped  *string  `json:"stopped"`
	Final    bool     `json:"final"`
	Reopened []string `json:"reopened,omitempty"`
	Asked    []int    `json:"asked,omitempty"`
}

// writeTimelineEnd writes run-end.json with why the live run stopped early, "" for a normal end,
// final or provisional, why each session it went on from ended, and how many questions each
// session asked.
func writeTimelineEnd(dir, stopped string, final bool, reopened []string, asked []int) error {
	data, err := json.Marshal(timelineEndLine{Stopped: &stopped, Final: final, Reopened: reopened, Asked: asked})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, timelineEndFile), append(data, '\n'), 0o600)
}

// writeTimelineQuestions writes questions.jsonl: one line per question asked, in order.
func writeTimelineQuestions(dir string, questions []timelineQuestion) error {
	var buf bytes.Buffer
	for _, q := range questions {
		line := timelineQuestionLine{Name: q.name, Kind: q.kind, N: q.start, Way: q.way}
		if q.way != "" && q.exchange >= 0 {
			line.Exchange = &q.exchange
		}
		if q.searchTimeout >= 0 {
			line.SearchTimeout = &q.searchTimeout
		}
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

// loadTimelineTrace reads a kept session's directory for -score: primary.pcm, cut into the deltas
// deltas.json gives, or, with none (a run kept before it), into the 100 ms deltas GPT-Live's
// primary connection sends; transcript.jsonl; questions.jsonl, or, with none (a run kept before
// the kinds, as run 2), one list question from the stream's start; events.jsonl, GPT-Live's other
// server events, when the run kept them; adapter-clock.json, the live run's check of the
// adapter's count; and run-end.json, why the live run stopped early and why each session it went
// on from ended. Each SpeechEnded is placed where D1 closes its speech. A later session (later)
// may have asked no question. An unreadable directory or file is an error; files that disagree
// are a timelineKeptError.
func loadTimelineTrace(dir string, later bool) (*timelineTrace, error) {
	tr := &timelineTrace{dir: dir}
	pcm, err := os.Open(filepath.Join(dir, "primary.pcm"))
	if err != nil {
		return nil, err
	}
	defer func() { _ = pcm.Close() }()
	info, err := pcm.Stat()
	if err != nil {
		return nil, err
	}
	sizes, kept, err := loadTimelineDeltas(dir, info.Size())
	if err != nil {
		return nil, err
	}
	tr.deltasCut = !kept
	read := bufio.NewReaderSize(pcm, 1<<16)
	var buf []byte
	for _, samples := range sizes {
		buf = slices.Grow(buf[:0], int(2*samples))[:2*samples]
		if _, err := io.ReadFull(read, buf); err != nil {
			return nil, err
		}
		d := timelineDeltaOf(tr.n, buf)
		tr.deltas = append(tr.deltas, d)
		tr.n += samples
	}
	// A fragment arrives between two deltas: at a delta's start, or after the last one. With no
	// deltas.json the cut does not know where the deltas began, and only the 100 ms grid is
	// checked, as before deltas.json: a short last delta's end is not known to be a delta's start.
	var starts map[int64]bool
	if kept {
		starts = make(map[int64]bool, len(tr.deltas)+1)
		for _, d := range tr.deltas {
			starts[d.start] = true
		}
		starts[tr.n] = true
	}
	data, err := os.ReadFile(filepath.Join(dir, "transcript.jsonl"))
	if err != nil {
		return nil, err
	}
	for k, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		if len(line) == 0 { // GPT-Live said nothing in the session
			continue
		}
		var f gptlive.Fragment
		if err := json.Unmarshal(line, &f); err != nil {
			return nil, keptErrorf("transcript.jsonl line %d: %v", k+1, err)
		}
		switch {
		case f.N < 0 || f.N > tr.n:
			return nil, keptErrorf("transcript.jsonl line %d arrived at sample %d, outside primary.pcm's %d", k+1, f.N, tr.n)
		case kept && !starts[f.N]:
			return nil, keptErrorf("transcript.jsonl line %d arrived at sample %d, inside a delta %s gives", k+1, f.N, timelineDeltasFile)
		case !kept && f.N%timelineDeltaSamples != 0:
			return nil, keptErrorf("transcript.jsonl line %d arrived at sample %d, inside a 100 ms delta: the kept stream's deltas were not all 100 ms", k+1, f.N)
		case len(tr.fragments) > 0 && f.N < tr.fragments[len(tr.fragments)-1].N:
			return nil, keptErrorf("transcript.jsonl line %d arrived before the line above it", k+1)
		}
		tr.fragments = append(tr.fragments, f)
	}
	data, err = os.ReadFile(filepath.Join(dir, timelineQuestionsFile))
	switch {
	case errors.Is(err, fs.ErrNotExist) && later:
		return nil, keptErrorf("the session holds no %s: a later session's questions are always kept, and its kinds would leave the verdict", timelineQuestionsFile)
	case errors.Is(err, fs.ErrNotExist):
		tr.questions, tr.noQuestions = []timelineQuestion{{name: "the whole run", kind: kindList, interrupt: -1, searchTimeout: -1, exchange: -1}}, true
	case err != nil:
		return nil, err
	default:
		for k, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
			if len(line) == 0 { // a later session that asked nothing
				continue
			}
			var q timelineQuestionLine
			if err := json.Unmarshal(line, &q); err != nil {
				var old struct {
					SearchTimeout *bool `json:"search_timeout"`
				}
				if json.Unmarshal(line, &old) == nil && old.SearchTimeout != nil {
					return nil, keptErrorf("%s line %d: search_timeout %t is the format of d11c3210, which says the run stopped waiting for a search but not where on the stream, so the search's late answer cannot be told from a later question's", timelineQuestionsFile, k+1, *old.SearchTimeout)
				}
				return nil, keptErrorf("%s line %d: %v", timelineQuestionsFile, k+1, err)
			}
			if !slices.Contains(timelineKinds, q.Kind) || q.N < 0 || q.N > tr.n || len(tr.questions) > 0 && q.N < tr.questions[len(tr.questions)-1].start {
				return nil, keptErrorf("%s line %d: kind %q at sample %d is no question of this run", timelineQuestionsFile, k+1, q.Kind, q.N)
			}
			question := timelineQuestion{name: q.Name, kind: q.Kind, start: q.N, interrupt: -1, searchTimeout: -1, exchange: -1}
			if q.SearchTimeout != nil {
				if *q.SearchTimeout < q.N || *q.SearchTimeout > tr.n {
					return nil, keptErrorf("%s line %d: search_timeout at sample %d, outside the question's %d to the stream's %d", timelineQuestionsFile, k+1, *q.SearchTimeout, q.N, tr.n)
				}
				question.searchTimeout = *q.SearchTimeout
			}
			if q.Interrupt != nil {
				question.interrupt = *q.Interrupt
			}
			question.way = q.Way
			if q.Exchange != nil {
				if *q.Exchange < 0 {
					return nil, keptErrorf("%s line %d: exchange %d is no exchange number: they run from 0", timelineQuestionsFile, k+1, *q.Exchange)
				}
				question.exchange = *q.Exchange
			}
			tr.questions = append(tr.questions, question)
		}
		if len(tr.questions) == 0 && !later {
			return nil, keptErrorf("%s names no question", timelineQuestionsFile)
		}
	}
	data, err = os.ReadFile(filepath.Join(dir, timelineEventsFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		tr.events.kept = true
		for k, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
			if len(line) == 0 {
				continue
			}
			var e timelineEventLine
			if err := json.Unmarshal(line, &e); err != nil {
				return nil, keptErrorf("%s line %d: %v", timelineEventsFile, k+1, err)
			}
			if e.N < 0 || e.N > tr.n {
				return nil, keptErrorf("%s line %d came at sample %d, outside primary.pcm's %d", timelineEventsFile, k+1, e.N, tr.n)
			}
			raw := []byte(e.Event)
			if e.Event == nil {
				raw = []byte(e.Invalid)
			}
			tr.events.add(e.N, raw)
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
		tr.stopped, tr.endUnfinished, tr.reopened, tr.asked = *end.Stopped, !end.Final, end.Reopened, end.Asked
	}
	if !later {
		line, product, err := loadTimelineProduct(dir)
		if err != nil {
			return nil, err
		}
		tr.functions, tr.product, tr.burst, tr.inputBufferMS = line.Functions, product, line.Burst, line.InputBufferMS
	}
	if tr.guards, tr.guardsKept, err = loadTimelineGuards(dir, tr.n); err != nil {
		return nil, err
	}
	for _, sp := range timelineSpeeches(tr.deltas) {
		tr.speechEnds = append(tr.speechEnds, sp.out.end)
	}
	return tr, nil
}

// loadTimelineDeltas is each delta's samples in a kept primary.pcm of size bytes, and whether the
// run kept deltas.json: as it gives them, or, in a run kept with none, 100 ms each and a shorter
// last one, as before deltas.json. Every deltas.json that is not one object holding only the key
// "runs", once, of runs of two whole numbers above 0, [samples, count], that add up to
// primary.pcm's samples exactly, and a primary.pcm of an odd byte count beside it, is a
// timelineKeptError: no run is expanded, and no product taken, before it is known to fit in what
// primary.pcm holds.
func loadTimelineDeltas(dir string, size int64) (sizes []int64, kept bool, err error) {
	data, err := os.ReadFile(filepath.Join(dir, timelineDeltasFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		for left := size / 2; left > 0; left -= timelineDeltaSamples {
			sizes = append(sizes, min(left, timelineDeltaSamples))
		}
		return sizes, false, nil
	case err != nil:
		return nil, false, err
	}
	if size%2 != 0 {
		return nil, true, keptErrorf("primary.pcm holds %d bytes, not whole 16-bit samples, beside %s", size, timelineDeltasFile)
	}
	samples := size / 2
	runs, err := timelineDeltaRuns(data)
	if err != nil {
		return nil, true, err
	}
	var total int64
	for i, raw := range runs {
		shown := string(raw)
		if len(shown) > 64 {
			shown = shown[:64] + "..."
		}
		var pair []json.RawMessage
		if err := json.Unmarshal(raw, &pair); err != nil || len(pair) != 2 {
			return nil, true, keptErrorf("%s run %d is %s, not [samples, count]", timelineDeltasFile, i+1, shown)
		}
		d, errD := strconv.ParseInt(string(pair[0]), 10, 64)
		count, errC := strconv.ParseInt(string(pair[1]), 10, 64)
		if errD != nil || errC != nil || d <= 0 || count <= 0 {
			return nil, true, keptErrorf("%s run %d is %s, not two whole numbers above 0", timelineDeltasFile, i+1, shown)
		}
		// left is what primary.pcm holds past the runs before; d*count cannot overflow once
		// count <= left/d.
		if left := samples - total; d > left || count > left/d {
			return nil, true, keptErrorf("%s run %d, %d deltas of %d samples, runs past primary.pcm's %d samples", timelineDeltasFile, i+1, count, d, samples)
		}
		total += d * count
		for range count {
			sizes = append(sizes, d)
		}
	}
	if total != samples {
		return nil, true, keptErrorf("%s holds %d samples, and primary.pcm %d", timelineDeltasFile, total, samples)
	}
	return sizes, true, nil
}

// timelineDeltaRuns is deltas.json's runs, each as it is written, from data. encoding/json takes
// a key in any case and keeps the last of two, which would hide an earlier list; so data is
// walked: it must be one object whose one key is "runs", spelled so, given once, and a list.
func timelineDeltaRuns(data []byte) ([]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	token := func() (json.Token, error) {
		tok, err := dec.Token()
		if err != nil {
			return nil, deltasJSONError(err)
		}
		return tok, nil
	}
	tok, err := token()
	if err != nil {
		return nil, err
	}
	if tok != json.Delim('{') {
		return nil, keptErrorf("%s is not a JSON object", timelineDeltasFile)
	}
	var runs []json.RawMessage
	seen := false
	for dec.More() {
		if tok, err = token(); err != nil {
			return nil, err
		}
		switch key, _ := tok.(string); {
		case key != "runs":
			return nil, keptErrorf("%s holds the key %q; its one key is \"runs\"", timelineDeltasFile, key)
		case seen:
			return nil, keptErrorf("%s holds \"runs\" twice", timelineDeltasFile)
		}
		seen = true
		if err := dec.Decode(&runs); err != nil {
			return nil, deltasJSONError(err)
		}
	}
	if _, err := token(); err != nil { // the object's '}'
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, keptErrorf("%s holds more than one JSON value", timelineDeltasFile)
	}
	if runs == nil {
		return nil, keptErrorf("%s holds no runs", timelineDeltasFile)
	}
	return runs, nil
}

// deltasJSONError is the timelineKeptError for err, the decoder's on deltas.json, in the
// instrument's own words, as Go's versions word the decoder's errors differently: a file cut
// short is io.EOF, io.ErrUnexpectedEOF or a syntax error at the input's end, by version and by
// where it ends, and a syntax error's offset differs too. So a file that ends inside its object,
// or holds a syntax error, is "cut short or not valid JSON"; a "runs" that will not decode is not
// a list.
func deltasJSONError(err error) error {
	var syntax *json.SyntaxError
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &syntax) {
		return keptErrorf("%s is cut short or not valid JSON", timelineDeltasFile)
	}
	return keptErrorf("%s: its \"runs\" is not a list", timelineDeltasFile)
}

// timelineOddDeltas is the report's words for the stream's deltas that are not 100 ms, at most
// ten of them named, after how many deltas the stream holds; "" when every delta is 100 ms.
func timelineOddDeltas(deltas []timelineDelta) string {
	var odd []string
	count := 0
	for _, d := range deltas {
		if d.samples == timelineDeltaSamples {
			continue
		}
		if count++; count <= 10 {
			odd = append(odd, fmt.Sprintf("%d samples at %.1f s", d.samples, samplesMS(d.start)/1000))
		}
	}
	if count == 0 {
		return ""
	}
	if count > 10 {
		odd = append(odd, fmt.Sprintf("and %d more", count-10))
	}
	return fmt.Sprintf(" in %d deltas, %d of them not 100 ms: %s", len(deltas), count, strings.Join(odd, ", "))
}

// reportTimelineEvents reports what the session's GPT-Live server events say (events.jsonl): how
// many of each type came, when the session expires, its searches (delegations), its context
// window, each info and error, and its close; loud is the stream's loud frames.
func reportTimelineEvents(rep *timelineReport, tr *timelineTrace, loud []timelineSpan) {
	ev := &tr.events
	if !ev.kept {
		rep.printf("GPT-Live events: none kept (no %s)", timelineEventsFile)
		return
	}
	var types []string
	for _, t := range slices.Sorted(maps.Keys(ev.types)) {
		types = append(types, fmt.Sprintf("%s %d", t, ev.types[t]))
	}
	rep.printf("GPT-Live events: %d kept in %s (%s)", ev.count, timelineEventsFile, strings.Join(types, ", "))
	if ev.expiresAt != 0 {
		rep.printf("GPT-Live session: expires at %s (session.started's expires_at)", time.Unix(ev.expiresAt, 0).UTC().Format(time.RFC3339))
	}
	ended, failed := 0, 0
	for _, d := range ev.delegations {
		if d.ended >= 0 {
			ended++
		}
		if d.failed != "" {
			failed++
		}
	}
	rep.printf("GPT-Live searches: %d created, %d ended (%d failed or incomplete), %d never ended", len(ev.delegations), ended, failed, len(ev.delegations)-ended)
	if len(ev.ratios) == 0 {
		rep.printf("GPT-Live context window: no usage_ratio came; audio usage %.1f s", ev.usage)
	} else {
		top := 0
		for i, r := range ev.ratios {
			if r.ratio > ev.ratios[top].ratio {
				top = i
			}
		}
		last := ev.ratios[len(ev.ratios)-1]
		line := fmt.Sprintf("GPT-Live context window: usage_ratio last %.2f at %.1f s, highest %.2f at %.1f s; audio usage %.1f s",
			last.ratio, float64(last.at)/timelineRate, ev.ratios[top].ratio, float64(ev.ratios[top].at)/timelineRate, ev.usage)
		if after := ev.ratios[top+1:]; len(after) > 0 {
			low := slices.MinFunc(after, func(a, b timelineRatio) int { return cmp.Compare(a.ratio, b.ratio) })
			if low.ratio < ev.ratios[top].ratio {
				asked, answered := tr.answeredFrom(ev.ratios[top].at, loud)
				line += fmt.Sprintf("; after its highest it fell to %.2f at %.1f s (GPT-Live starts a replacement voice engine within the session past 0.90 of the window), and the session answered %d of the %d questions asked after its highest",
					low.ratio, float64(low.at)/timelineRate, answered, asked)
			}
		}
		rep.printf("%s", line)
	}
	for _, note := range ev.notes {
		rep.printf("GPT-Live %s", note)
	}
	if ev.closed == "" {
		rep.printf("GPT-Live session.closed: none came while the run recorded")
	} else {
		rep.printf("GPT-Live session.closed: reason %s at %.1f s", ev.closed, float64(ev.closedAt)/timelineRate)
	}
}

// answeredFrom is how many questions began at or after from, and how many of them were answered
// (a loud frame in their answer, as reportTimelineQuestions counts it).
func (tr *timelineTrace) answeredFrom(from int64, loud []timelineSpan) (asked, answered int) {
	for i, q := range tr.questions {
		if q.start < from {
			continue
		}
		asked++
		end := int64(math.MaxInt64)
		if i+1 < len(tr.questions) {
			end = tr.questions[i+1].start
		}
		if k := sort.Search(len(loud), func(k int) bool { return loud[k].start >= q.start }); k < len(loud) && loud[k].start < end {
			answered++
		}
	}
	return asked, answered
}

// reportTimelineWeb reports the web questions: how many, in how many answers GPT-Live began a
// search (a delegation created from the question's start to the next one's), and each whose
// answer the run stopped waiting for (searchWait).
func reportTimelineWeb(rep *timelineReport, tr *timelineTrace) {
	var created []int64 // when each delegation was created, in order
	for _, d := range tr.events.delegations {
		created = append(created, d.created)
	}
	slices.Sort(created)
	asked, searched := 0, 0
	var timedOut []string
	for i, q := range tr.questions {
		if q.kind != kindWeb {
			continue
		}
		asked++
		end := int64(math.MaxInt64)
		if i+1 < len(tr.questions) {
			end = tr.questions[i+1].start
		}
		if k, _ := slices.BinarySearch(created, q.start); k < len(created) && created[k] < end {
			searched++
		}
		if q.searchTimeout >= 0 {
			timedOut = append(timedOut, q.name)
		}
	}
	if asked == 0 {
		return
	}
	line := fmt.Sprintf("web: %d asked; GPT-Live began a search in %d of their answers", asked, searched)
	if !tr.events.kept {
		line = fmt.Sprintf("web: %d asked; with no %s their searches are not known", asked, timelineEventsFile)
	}
	if len(timedOut) > 0 {
		line += fmt.Sprintf("; the run stopped waiting for the search's answer of %d: %s", len(timedOut), strings.Join(timedOut, ", "))
	}
	rep.printf("%s", line)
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

// timelineSoundFrames is the primary stream's 20 ms frames that hold sound (timelineDelta.sound),
// in samples, in order.
func timelineSoundFrames(deltas []timelineDelta) []timelineSpan {
	var out []timelineSpan
	for _, d := range deltas {
		for f, sound := range d.sound {
			if sound {
				from := d.start + int64(f*timelineFrame)
				out = append(out, timelineSpan{from, min(from+timelineFrame, d.start+int64(d.samples))})
			}
		}
	}
	return out
}

// timelineTrimmed is Deepgram's span for a word, [startMS, endMS) in ms, less the silent frames at
// its ends: from the first frame that holds sound (sound, in samples, in order) inside it and
// inside [from, to), the audio Deepgram was given, to the last one's end, never past the span; ok
// is false when only silence lies there. Deepgram may pad a word over the silence beside it, even
// past the end of the audio it was given (the D23b rerun of 2026-12-15: "cup" ran 2.44 s past its
// last loud frame and 1.94 s past its region's end, "bandsaw" 1.94 s and 1.44 s, ending in exact
// zeros). Every frame that holds sound stays in the word, loud or not (timelineSilentPeak).
func timelineTrimmed(startMS, endMS float64, sound []timelineSpan, from, to int64) (start, end float64, ok bool) {
	first, last := timelineLoudInside(startMS, endMS, sound, from, to)
	if last < first {
		return 0, 0, false
	}
	return max(startMS, samplesMS(sound[first].start)), min(endMS, samplesMS(sound[last].end)), true
}

// timelineOnlyNeighbours says whether a word's trimmed audio, [startMS, endMS) in ms, lies within
// one frame of the span of the Deepgram word before it or after it (words, with i the word's
// index, their times from baseMS): then it may hold only the edge of a neighbour's audio, where
// Deepgram's span missed the word's own (Sol's probes on PR #288, round 1: a span that missed
// the word's late audio held the previous word's last frame, and the word was scored inside its
// window on it). The bounds are compared in samples, each rounded to the nearest once: a
// timestamp a microsecond off a frame's edge is that edge (round 2: 20.001 ms for 20). The rule
// only takes a word that would be covered (timelineRuled.score).
func timelineOnlyNeighbours(startMS, endMS float64, words []deepgramWord, i int, baseMS float64) bool {
	at := func(ms float64) int64 { return int64(math.Round(ms * timelinePerMS)) }
	start, end := at(startMS), at(endMS)
	for _, k := range []int{i - 1, i + 1} {
		if k < 0 || k >= len(words) {
			continue
		}
		if ns, ne := at(baseMS+words[k].Start*1000), at(baseMS+words[k].End*1000); start >= ns-timelineFrame && end <= ne+timelineFrame {
			return true
		}
	}
	return false
}

// timelineLoudInside is the first and last index of the loud frames (loud, in samples, in order)
// inside [startMS, endMS) in ms and inside [from, to): those that end after its start and begin
// before its end; last < first when there is none.
func timelineLoudInside(startMS, endMS float64, loud []timelineSpan, from, to int64) (first, last int) {
	s, e := startMS*timelinePerMS, endMS*timelinePerMS
	first = sort.Search(len(loud), func(i int) bool { return float64(loud[i].end) > s && loud[i].start >= from })
	last = first - 1
	for i := first; i < len(loud) && float64(loud[i].start) < e && loud[i].start < to; i++ {
		last = i
	}
	return first, last
}

// timelineLoudCentre is where the loud frames inside Deepgram's span for a word lie, the mean of
// their centres in ms (timelineLoudInside, over all of loud); ok is false when there is none. It
// moves only with the word's own loud audio: not with Deepgram padding the word over silence,
// and by a few ms when its boundary falls a frame into the next word.
func timelineLoudCentre(startMS, endMS float64, loud []timelineSpan) (centre float64, ok bool) {
	first, last := timelineLoudInside(startMS, endMS, loud, 0, math.MaxInt64)
	if last < first {
		return 0, false
	}
	var sum float64
	for _, f := range loud[first : last+1] {
		sum += float64(f.start+f.end) / 2
	}
	return samplesMS(int64(math.Round(sum / float64(last-first+1)))), true
}

// timelineLoudSpans is pcm's loud 20 ms frames, counted from its first sample, in samples.
func timelineLoudSpans(pcm []byte) []timelineSpan {
	var out []timelineSpan
	n := int64(len(pcm) / 2)
	for f := int64(0); f < n; f += timelineFrame {
		for i := f; i < min(f+timelineFrame, n); i++ {
			if v := int16(binary.LittleEndian.Uint16(pcm[2*i:])); v >= timelineLoudPeak || v <= -timelineLoudPeak {
				out = append(out, timelineSpan{f, min(f+timelineFrame, n)})
				break
			}
		}
	}
	return out
}

// timelineWord is one Deepgram word matched to the transcript word it is: that word's index
// among the transcript's words, its audio on the primary stream, in ms, its offsets from its
// transcript times, in ms, whether that audio is only the edge of a neighbouring word's
// (timelineOnlyNeighbours), the transcript words beside it that Deepgram left out
// (timelineAlignment.omittedBeside), and the wide clip a re-listen of it takes, in samples
// (timelineAlignment.wideClip).
type timelineWord struct {
	said                     int
	text                     string
	audioStartMS, audioEndMS float64
	endOff, startOff         int64
	neighbour                bool
	omitted                  []string
	wide                     [2]int64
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

// analyseTimeline reads a run of one session (analyseRun).
func analyseTimeline(ctx context.Context, tr *timelineTrace, dg *timelineDeepgram, o *timelineOptions) *timelineReport {
	return analyseRun(ctx, []*timelineTrace{tr}, dg, o)
}

// analyseRun reads a run's sessions, each on its own primary stream (analyseSession), and gives
// the run's verdict over all of them (timelineVerdict). A session that cannot be read, or whose
// adapter's clock was not the stream's, decides the run alone. With more than one session the
// report gives each session's lines after its number, why each session the run went on from
// ended, and the words of all of them per kind.
func analyseRun(ctx context.Context, trs []*timelineTrace, dg *timelineDeepgram, o *timelineOptions) *timelineReport {
	if len(trs) == 1 {
		rep, s := analyseSession(ctx, trs[0], dg, o, 1)
		reportTimelineProduct(rep, trs[0])
		if s != nil {
			reportTimelineWays(rep, trs[0].ways(), []*timelineSessionResult{s})
			rep.verdict = timelineVerdict(trs[0], []*timelineSessionResult{s})
		}
		return rep
	}
	rep := &timelineReport{}
	var stream int64
	for _, tr := range trs {
		stream += tr.n
	}
	rep.printf("gptlive-timeline: %d GPT-Live sessions, %.1f s of primary stream in all", len(trs), samplesMS(stream)/1000)
	reportTimelineProduct(rep, trs[0])
	for k, why := range trs[0].reopened {
		if why == timelineBurstEnd {
			rep.printf("session %d ended at %.1f s of its stream, its exchange done (%s); the run went on in session %d (%s)", k+1, samplesMS(trs[k].n)/1000, why, k+2, filepath.Base(trs[k+1].dir))
			continue
		}
		rep.printf("session %d ended short at %.1f s of its stream: %s; the run went on in session %d (%s)", k+1, samplesMS(trs[k].n)/1000, why, k+2, filepath.Base(trs[k+1].dir))
	}
	var sessions []*timelineSessionResult
	for k, tr := range trs {
		srep, s := analyseSession(ctx, tr, dg, o, k+1)
		for _, line := range srep.lines {
			rep.printf("session %d: %s", k+1, line)
		}
		rep.words, rep.regions, rep.scored = rep.words+srep.words, rep.regions+srep.regions, append(rep.scored, srep.scored...)
		if s == nil {
			head, rest, _ := strings.Cut(srep.verdict, ": ")
			rep.verdict = fmt.Sprintf("%s: session %d: %s", head, k+1, rest)
			return rep
		}
		sessions = append(sessions, s)
	}
	tallies, kinds := mergeTimelineTallies(sessions)
	for _, kind := range append([]string{"overall"}, kinds...) {
		all := &timelineReport{}
		reportTimelineTally(all, kind, tallies[kind])
		for _, line := range all.lines {
			rep.printf("all sessions: %s", line)
		}
	}
	ways := &timelineReport{}
	reportTimelineWays(ways, trs[0].ways(), sessions)
	for _, line := range ways.lines {
		rep.printf("all sessions: %s", line)
	}
	rep.verdict = timelineVerdict(trs[0], sessions)
	return rep
}

// timelineSessionResult is what the run's verdict takes of one session: its measured words as
// D18 decides them, their tallies per kind, control (a)'s and control (b)'s results, and the
// answers, speeches and positions with no measured word (sample).
type timelineSessionResult struct {
	tr                  *timelineTrace
	scored              []timelineScored
	tallies             map[string]*timelineTally
	controlA            string
	insertOK, insertRan bool
	sample              string
	pacing              []timelinePacing
}

// analyseSession reads one session, the run's session-th: the answers and their quiet runs; each
// speech's word times from Deepgram, matched to the transcript's words; each measured word's
// window and outcome by D18's rule; the report per kind of question, windows.jsonl and the
// controls. A session that cannot be read, or whose adapter's clock was not the stream's, gives
// the report's verdict and no result.
func analyseSession(ctx context.Context, tr *timelineTrace, dg *timelineDeepgram, o *timelineOptions, session int) (*timelineReport, *timelineSessionResult) {
	rep := &timelineReport{}
	// Deepgram hears every run, the scoring of a kept one included: control (b) asks it again.
	if dg.unready != nil {
		rep.verdict = fmt.Sprintf("UNKNOWN: deepgram: %v", dg.unready)
		return rep, nil
	}
	speeches := timelineSpeeches(tr.deltas)
	loud := timelineLoudFrames(tr.deltas, speeches)
	spans := make([]timelineSpan, len(loud))
	for i, f := range loud {
		spans[i] = timelineSpan{f.Start, f.End}
	}
	sound := timelineSoundFrames(tr.deltas)
	answers := timelineAnswers(tr, spans)
	rep.longestPauseMS = int64(math.Round(samplesMS(answers.longest)))
	for _, s := range answers.splits {
		rep.splits = append(rep.splits, s.quietMS)
	}
	pcm, err := os.Open(filepath.Join(tr.dir, "primary.pcm"))
	if err != nil {
		rep.verdict = fmt.Sprintf("UNKNOWN: the primary stream cannot be read: %v", err)
		return rep, nil
	}
	defer func() { _ = pcm.Close() }()
	regions, err := timelineRegions(ctx, tr, dg, speeches, pcm)
	if err != nil {
		rep.verdict = "UNKNOWN: " + err.Error()
		return rep, nil
	}
	// A word is measured only when its text occurs once in the session's whole transcript and
	// once in Deepgram's words for the session: then the two can be nothing but each other, whatever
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
	align := newTimelineAlignment(said, pairs, regions)
	var words []timelineWord
	var coverage []coverageWord
	matched := make([]int, len(regions))
	untimed, silent, next := 0, 0, 0
	for k, rg := range regions {
		baseMS := samplesMS(rg.Region[0])
		for i, hw := range rg.Words {
			h := next
			m, ok := match[h]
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
			// The word's audio is Deepgram's span less the silent frames at its ends, in the
			// audio Deepgram was given (timelineTrimmed); a span of silence holds no word of
			// GPT-Live's.
			start, end, sounded := timelineTrimmed(baseMS+hw.Start*1000, baseMS+hw.End*1000, sound, rg.Region[0], rg.Region[1])
			if !sounded {
				silent++
				continue
			}
			words = append(words, timelineWord{
				said: m, text: said[m].Norm, audioStartMS: start, audioEndMS: end,
				endOff:    int64(math.Round(end - float64(said[m].EndMS))),
				startOff:  int64(math.Round(start - float64(said[m].StartMS))),
				neighbour: timelineOnlyNeighbours(start, end, rg.Words, i, baseMS),
				omitted:   align.omittedBeside(m),
				wide:      align.wideClip(h, tr.n),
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
	if err := relistenOutside(ctx, tr, dg, scored, pcm, sound); err != nil {
		rep.verdict = "UNKNOWN: " + err.Error()
		return rep, nil
	}
	rep.scored, rep.words, rep.regions = scored, len(words), len(regions)

	if tr.noQuestions {
		rep.printf("gptlive-timeline: no %s, so the run is one list question; %d words measured in %d regions", timelineQuestionsFile, len(words), len(regions))
	} else {
		rep.printf("gptlive-timeline: %d questions, %.1f s of answer audio; %d words measured in %d regions", len(tr.questions), float64(answers.audio)/timelineRate, len(words), len(regions))
	}
	odd := "" // -score's 100 ms cut of a run with no deltas.json names no delta
	if !tr.deltasCut {
		odd = timelineOddDeltas(tr.deltas)
	}
	rep.printf("primary stream: %.1f s%s", samplesMS(tr.n)/1000, odd)
	if !tr.noQuestions {
		reportTimelineQuestions(rep, tr, spans)
		reportTimelineWeb(rep, tr)
	}
	reportTimelineEvents(rep, tr, spans)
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
	reportTimelineRelistens(rep, scored)
	pacing := timelineAnswerPacing(tr, scored, loud, ruled.arrivals, ruled.firings)
	reportTimelinePacing(rep, tr, pacing, kinds, session)
	if before := tallies[""]; before != nil && before.measured > 0 {
		rep.printf("NOTE: %d measured words came before the first question and are in no kind", before.measured)
	}
	uncovered := ""
	if tr.noQuestions {
		rep.printf("NOTE: with no %s, where each answer starts is not known: the positional coverage, the quiet runs inside an answer and its splits are not reported", timelineQuestionsFile)
	} else {
		uncovered = reportTimelineCoverage(rep, tr.questions, coverage, spans, speeches)
	}
	rep.printf("matching: %d transcript words and %d Deepgram words; %d occur once in each, %d of them dropped as out of order; %d with only digital silence inside Deepgram's span in its region, not measured; no other word is measured", len(said), len(heardNorms), len(pairs)+crossed, crossed, silent)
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
		return rep, nil
	}

	if tr.clockFault != "" {
		rep.verdict = "FAIL: the adapter's clock is not the primary stream's (" + tr.clockFault + ")"
		return rep, nil
	}
	// Control (a) and the verdict take the one decision, timelineOutside: a control that the
	// decision lets through means the decision that passes the run cannot fail.
	pastMS := int64(timelineShiftPast)
	if o.controlAPastMS != nil {
		pastMS = *o.controlAPastMS
	}
	s := &timelineSessionResult{tr: tr, scored: scored, tallies: tallies, controlA: controlTimelineCoverage(rep, scored, tr, pastMS), sample: uncovered, pacing: pacing}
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
		s.insertOK, s.insertRan = ok, true
		break
	}
	return rep, s
}

// mergeTimelineTallies is the sessions' tallies added up per kind, and the kinds asked in any of
// them, in the report's order.
func mergeTimelineTallies(sessions []*timelineSessionResult) (map[string]*timelineTally, []string) {
	tallies := map[string]*timelineTally{}
	asked := map[string]bool{}
	for _, s := range sessions {
		for _, kind := range s.tr.kinds() {
			asked[kind] = true
		}
		for kind, t := range s.tallies {
			all := tallies[kind]
			if all == nil {
				all = &timelineTally{reasons: map[string]int{}, gap: -1}
				tallies[kind] = all
			}
			all.measured, all.outside, all.unknown = all.measured+t.measured, all.outside+t.outside, all.unknown+t.unknown
			for reason, n := range t.reasons {
				all.reasons[reason] += n
			}
			all.delays, all.h2, all.gap = append(all.delays, t.delays...), append(all.h2, t.h2...), max(all.gap, t.gap)
		}
	}
	var kinds []string
	for _, kind := range timelineKinds {
		if asked[kind] {
			kinds = append(kinds, kind)
		}
	}
	return tallies, kinds
}

// timelineVerdict is a run's verdict (D22), per kind of question asked, once each session's
// controls ran, over every session's words; run is the first session's trace, which holds how
// the run ended. A word outside its window FAILs the run only on word times control (b) showed
// follow the audio, only once control (a) showed the check can fail, and only on arrival counts
// the live run checked; a kind short of words, or of known words, then makes it UNKNOWN.
func timelineVerdict(run *timelineTrace, sessions []*timelineSessionResult) string {
	tallies, kinds := mergeTimelineTallies(sessions)
	var short, unknown, counts []string
	for _, kind := range kinds {
		t := tallies[kind]
		counts = append(counts, fmt.Sprintf("%s %d measured, %d unknown", kind, t.measured, t.unknown))
		// A word whose audio is only a neighbour's edge, or that was re-heard inside its window
		// beside a word Deepgram left out, counts as unknown, not toward the minimum.
		if counted := t.measured - t.reasons[unknownNeighbour] - t.reasons[unknownReheard]; counted < timelineKindWords {
			short = append(short, fmt.Sprintf("%s %d", kind, counted))
		}
		if kind != kindBarge && t.unknown*100 > timelineUnknownPercent*t.measured {
			unknown = append(unknown, fmt.Sprintf("%s %d of %d", kind, t.unknown, t.measured))
		}
	}
	named := func(k int, s string) string {
		if len(sessions) > 1 {
			return fmt.Sprintf("session %d: %s", k+1, s)
		}
		return s
	}
	outside, total := map[string]int{}, 0
	var controlA, samples []string
	insertRan, insertFailed, windowed, clockUnchecked := false, false, false, false
	for k, s := range sessions {
		byKind, n := timelineOutsideCounts(s.scored, s.tr)
		for kind, m := range byKind {
			outside[kind] += m
		}
		total += n
		if s.controlA != "" {
			controlA = append(controlA, named(k, s.controlA))
		}
		insertRan, insertFailed = insertRan || s.insertRan, insertFailed || s.insertRan && !s.insertOK
		windowed = windowed || slices.ContainsFunc(s.scored, func(w timelineScored) bool { return w.windowed && !w.unattributed })
		clockUnchecked = clockUnchecked || s.tr.clockUnchecked
		if s.sample != "" {
			samples = append(samples, named(k, s.sample))
		}
	}
	switch outside := timelineOutsideText(outside, total); {
	case run.stopped != "":
		return "UNKNOWN: " + run.stopped
	case insertFailed:
		return "UNKNOWN: Deepgram's word times do not follow the audio"
	case len(controlA) > 0:
		return "UNKNOWN: the coverage check cannot fail (" + strings.Join(controlA, "; ") + ")"
	case clockUnchecked:
		return fmt.Sprintf("UNKNOWN: the kept run holds no %s, the live run's check that the adapter counted the primary stream as the instrument did; every window rests on those counts", timelineClockFile)
	case run.endUnchecked:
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
	case len(samples) > 0:
		return fmt.Sprintf("PASS (sample; %s): every measured word lies inside its window; %s", strings.Join(samples, "; "), strings.Join(counts, "; "))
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

// firstSearchTimeout is the question whose search the run first stopped waiting for in the
// session, and where on the stream; -1 and 0 when none timed out.
func (tr *timelineTrace) firstSearchTimeout() (question int, at int64) {
	question = -1
	for i, q := range tr.questions {
		if q.searchTimeout >= 0 && (question < 0 || q.searchTimeout < at) {
			question, at = i, q.searchTimeout
		}
	}
	return question, at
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
// is unknown for its anchor's reason. unknownSearchTimeout is not D18's: the word's audio comes
// after the run stopped waiting for a web question's search in its session, when its question is
// not known. Nor is unknownNeighbour: the word would be covered, but its trimmed audio may be
// only the edge of a neighbouring word's (timelineOnlyNeighbours); such a word keeps its window
// but has no coverage, and does not count toward a kind's minimum of measured words. Nor is
// unknownReheard: the word's audio lay outside its window, but beside a word Deepgram left out,
// and Deepgram, given a wide clip around it alone, heard the word there once, inside its window
// (relistenOutside); it too keeps its window, has no coverage and does not count toward the
// minimum.
const (
	unknownGuard         = "G-b"
	unknownTwoSpeeches   = "two speeches"
	unknownNoLoud        = "no loud frame"
	unknownUndecided     = "undecided at the stream's end"
	unknownSearchTimeout = "after a search timed out"
	unknownNeighbour     = "only a neighbouring word's audio"
	unknownReheard       = "re-heard inside its window"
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
// stream ended first), why it is unknown ("" when confirmed), its audio, in samples, whether the
// neighbour rule or a re-listen took it (unattributed): then it keeps its window but has no
// coverage or delays; and its re-listen, when its audio lay outside its window beside a word
// Deepgram left out, with its audio there, in samples, when the re-listen holds it once.
type timelineScored struct {
	word                 timelineWord
	question, run        int
	anchor               gptlive.Anchored
	window               gptlive.Span
	windowed             bool
	unattributed         bool
	owner                uint64
	ambiguous            bool
	decided              int64
	unknown              string
	audioStart, audioEnd float64
	relisten             *timelineRelisten
	retimed              *[2]int64
}

// outside says whether the word's audio lies outside its window. An unattributed word's audio
// is not known to be its own, so it lies in no window and outside none.
func (s *timelineScored) outside() bool {
	return s.windowed && !s.unattributed && (float64(s.window.Start) > s.audioStart || float64(s.window.End) < s.audioEnd)
}

// score decides each measured word as the session would: unknown when it holds a fragment at or
// after the session's timeline reset or one with no times or event_id (D15, D19), when its run
// has no anchor, when G-b fires between its first lettered text's arrival and its decision, when
// loud frames of two speeches lie in its window, or when no frame in its window is loud; else
// confirmed. The instrument holds and drops nothing it can see, so no word is held. A word
// unknown under D15 or D19 keeps its window, which the coverage check still reads. A word whose
// audio begins at or after the session's first search timeout is unknown too, and belongs to the
// question whose search timed out, never to a later one: the timed-out search's answer can still
// come, and nothing tells it from a later question's own (Sol's reproduction on PR #277: a late
// web answer made an unanswered list question PASS). Last, a word that would be covered, whose
// audio may be only the edge of a neighbouring word's (timelineWord.neighbour), is unknown
// (unknownNeighbour) and unattributed: it keeps its window and its question, timeout included,
// but has no coverage. The neighbour rule never takes a word whose own audio lies outside its
// window: that word FAILs, ambiguous or not, as a hidden FAIL is the unsafe direction (Sol's
// reproducer on PR #288, round 2: a neighbour padded over a late word's own audio made the run
// PASS).
func (r *timelineRuled) score(tr *timelineTrace, said []gptlive.Word, words []timelineWord, window timelineWindowFunc) []timelineScored {
	timedOut, timeoutAt := tr.firstSearchTimeout()
	afterTimeout := func(s *timelineScored) {
		if timedOut >= 0 && s.audioStart >= float64(timeoutAt) {
			s.question, s.unknown = timedOut, cmp.Or(s.unknown, unknownSearchTimeout)
		}
	}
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
			afterTimeout(&s)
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
		afterTimeout(&s)
		if w.neighbour && !s.outside() {
			s.unknown, s.unattributed = unknownNeighbour, true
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
			if s.windowed && !s.unattributed {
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
	if n := t.reasons[unknownSearchTimeout]; n > 0 {
		reasons = append(reasons, fmt.Sprintf("%s %d", unknownSearchTimeout, n))
	}
	if n := t.reasons[unknownNeighbour]; n > 0 {
		reasons = append(reasons, fmt.Sprintf("%s %d, not counted toward the minimum", unknownNeighbour, n))
	}
	if n := t.reasons[unknownReheard]; n > 0 {
		reasons = append(reasons, fmt.Sprintf("%s %d, not counted toward the minimum", unknownReheard, n))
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
	return timelineOutsideText(timelineOutsideCounts(scored, tr))
}

// timelineOutsideCounts is how many measured words lie outside their windows, by kind ("" for
// those before the first question), and in all.
func timelineOutsideCounts(scored []timelineScored, tr *timelineTrace) (byKind map[string]int, total int) {
	byKind = map[string]int{}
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
	return byKind, total
}

// timelineOutsideText is the coverage check's finding from its counts; "" when none lies outside.
func timelineOutsideText(byKind map[string]int, total int) string {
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
// window's start has its audio start moved pastMS ms (timelineShiftPast in a run) before that
// start, and, apart, the word with the least margin at its window's end has its audio end moved
// pastMS ms past that end. Each move must make the coverage check fail; it returns why the check
// cannot fail, "" when both did, or when no measured word has a window.
func controlTimelineCoverage(rep *timelineReport, scored []timelineScored, tr *timelineTrace, pastMS int64) string {
	byStart, byEnd := -1, -1
	for i := range scored {
		s := &scored[i]
		if !s.windowed || s.unattributed {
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
			s.audioStart = float64(s.window.Start - pastMS*timelinePerMS)
		}},
		{"end past its window's end", byEnd, func(s *timelineScored) { s.audioEnd = float64(s.window.End + pastMS*timelinePerMS) }},
	} {
		moved := slices.Clone(scored)
		move.set(&moved[move.i])
		why := timelineOutside(moved, tr)
		result := "FAIL: " + why
		if why == "" {
			result = "PASS"
			failed = append(failed, "a word's audio "+move.name)
		}
		rep.printf("control (a): %q with its audio %s by %d ms: %s", scored[move.i].word.text, move.name, pastMS, result)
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
	// Relisten is the word's re-listen (relistenOutside), OmittedBeside the transcript words beside
	// it that Deepgram left out, which a re-listen needs, and Retimed, in samples, the word's audio
	// in the re-listen when it holds the word exactly once.
	Relisten      *timelineRelisten `json:"relisten,omitempty"`
	OmittedBeside []string          `json:"omitted_beside,omitempty"`
	Retimed       *[2]int64         `json:"retimed,omitempty"`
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
		line.Relisten, line.Retimed = s.relisten, s.retimed
		if s.relisten != nil {
			line.OmittedBeside = s.word.omitted
		}
		line.Owner = s.owner
		if s.ambiguous {
			line.Owner = unknownTwoSpeeches
		}
		if s.windowed {
			start, end := s.window.Start, s.window.End
			line.WindowStart, line.WindowEnd = &start, &end
		}
		if s.windowed && !s.unattributed { // an unattributed word keeps its window, no coverage
			covered, delay := !s.outside(), (float64(s.window.End)-s.audioEnd)/timelinePerMS
			line.Covered, line.DelayMS = &covered, &delay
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
// insert, by 1,000 +- 120 ms after it. A word is where the loud frames inside its span lie
// (timelineLoudCentre), in the audio each transcription was given; a word with none, or one whose
// loud frames the zeros split in either transcription (around their place in the first, across
// them in the second), is not compared. Its trimmed edges are not compared: Deepgram's boundary
// that falls in the silence before the next word in one transcription and a frame into it in the
// other moves an edge by the whole silence between them (control (b) of the D23b rerun,
// 2026-12-15: "arabic", 1,320 ms), and a word padded over silence pads its span only.
func insertControl(ctx context.Context, dg *timelineDeepgram, audio []byte, before []deepgramWord) (string, bool) {
	// The zeros go in on a 20 ms frame's boundary, so that every loud frame of the copy is one of
	// the region's, moved or not: a word is where its loud frames lie.
	cut := int64(math.Round((before[2].End+before[3].Start)/2*timelineRate/timelineFrame)) * timelineFrame
	cut = max(0, min(cut, int64(len(audio)/2)/timelineFrame*timelineFrame))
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
	beforeLoud, afterLoud := timelineLoudSpans(audio), timelineLoudSpans(inserted)
	cutMS := samplesMS(cut)
	// split says whether the loud frames inside a span lie both before from and after to: in the
	// first transcription the zeros' place, in the second the zeros themselves.
	split := func(w deepgramWord, loud []timelineSpan, from, to float64) bool {
		first, last := timelineLoudInside(w.Start*1000, w.End*1000, loud, 0, math.MaxInt64)
		return first <= last && samplesMS(loud[first].start) < from && samplesMS(loud[last].end) > to
	}
	for _, p := range pairs {
		i, j := p.said, p.heard
		b, okBefore := timelineLoudCentre(before[i].Start*1000, before[i].End*1000, beforeLoud)
		a, okAfter := timelineLoudCentre(after[j].Start*1000, after[j].End*1000, afterLoud)
		if !okBefore || !okAfter || split(before[i], beforeLoud, cutMS, cutMS) || split(after[j], afterLoud, cutMS, cutMS+moved) {
			continue
		}
		if i <= 2 {
			nBefore++
			worstBefore = max(worstBefore, math.Abs(a-b))
			ok = ok && math.Abs(a-b) <= timelineInsertTolerance
		} else {
			nAfter++
			lowAfter, highAfter = min(lowAfter, a-b), max(highAfter, a-b)
			ok = ok && math.Abs(a-b-moved) <= timelineInsertTolerance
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
