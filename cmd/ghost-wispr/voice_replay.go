package main

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/erase"
	"github.com/sjawhar/ghost-wispr/internal/logging"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

const voiceReplayUsage = "usage: ghost-wispr voice replay --session ID|FILE [--session ...] [--audio FILE] [--from TIME --to TIME] --corpus FILE\n" +
	"                         [--replies FILE] --engine gptlive|dgagent [--engine ...] [--backend-model MODEL ...]\n" +
	"                         [--think-model PROVIDER/MODEL ...] --dry-run-acts [--loopback CARD] [--judge PROVIDER/MODEL\n" +
	"                         [--judge-control FILE --control-max-useful N]] [--min-useful N] [--json] [--config FILE]\n" +
	"  Replays recorded meetings through the meeting voice as the unit runs it, dry, and reports whether each request\n" +
	"  of the corpus was useful. Each session's recording plays in real time into the ALSA loopback's device 1\n" +
	"  (snd-aloop; --loopback names its card, Loopback by default), and the replay captures the loopback's device 0\n" +
	"  through the unit's own capture code, live transcription, wake detector, tap and exchange loop, with the voice\n" +
	"  --engine names. Each --engine runs once for each model it compares: GPT-Live (gptlive) for each --backend-model,\n" +
	"  gpt-6-luna and gpt-6-sol when none is given; Deepgram's Voice Agent (dgagent) for each --think-model, the\n" +
	"  config's voice.dgagent.think_model when none is given. --session is a recorder session id, read from the unit's\n" +
	"  database without writing to it, with its recordings, or a JSON export of GET /api/sessions/<id> with its\n" +
	"  recording given by --audio; sessions replay one after the other. --from and --to (RFC 3339) keep only the\n" +
	"  segments stored between them. A request owns the segments of its session stored from its from to its to.\n" +
	"  --replies is a file of the agents' recorded replies, {\"replies\": [...]}, each delivered to the voice at its\n" +
	"  time, as Envoy delivered it. --judge adds a model judge, a provider/model as summarization.model names one, at\n" +
	"  temperature 0 where its provider takes one, of another maker than each default model of the voices run\n" +
	"  (voice.backend_model, voice.dgagent.think_model); a compared model of the judge's maker runs, and the report\n" +
	"  names the shared maker beside its score. --judge-control is the question log of the replayed day\n" +
	"  (ghost-wispr voice questions --json): before anything plays, the judge marks what Wispr said that day with\n" +
	"  each request; an export that holds no row of the replayed requests, or a judge that marks more than\n" +
	"  --control-max-useful useful, cannot show it tells a bad answer, and the replay prints UNKNOWN. Each run must\n" +
	"  meet its bars on its own: at least 9 in 10 of the requests whose words hold the wake word useful (a word that\n" +
	"  is the wake word or a sound-alike of it, as \"Whisper\"), every other request useful, and on Deepgram a\n" +
	"  late-answer count of 0, counted (UNKNOWN misses it); a run that misses them, holds a request the code check\n" +
	"  cannot mark (UNKNOWN), or has fewer useful requests than --min-useful, exits 1. The late-answer count is the\n" +
	"  voice's speeches that started inside an exchange and answer an earlier exchange's request it did not ask\n" +
	"  for: a conversation opened for one exchange (Deepgram) answers that exchange; a speech in a session's first\n" +
	"  exchange answers it; on a kept session (GPT-Live) the judge ties the others, and without one the count is\n" +
	"  UNKNOWN. The voice's functions read the live Dispatch, with GHOST_WISPR_DISPATCH_TOKEN, Envoy's registry and\n" +
	"  the unit's past meetings; they message no agent and write nothing to Dispatch: each act goes in the report.\n" +
	"  The replay's copies of recordings and its scratch ledger are erased (overwritten, then removed) as it ends."

// replayNeedsDry is why a replay needs --dry-run-acts: a past meeting's
// questions, sent from the unit's identity, would reach real agents stale.
const replayNeedsDry = "a replay never messages an agent or writes to Dispatch: its acts go in the report. Pass --dry-run-acts"

// replayDeps is what a test adds to a replay; ghost-wispr passes nil.
type replayDeps struct {
	tail     time.Duration // 0: replayTail
	loopback replayLoopback
	// voice is the voice of a run of engine, whose config is cfg (the model
	// it compares set); nil: the voice engine names, built from cfg.
	voice     func(engine string, cfg *config.Config) voice.Voice
	openDrive func(context.Context) (deletionRecordingSource, error)
	// tempDir is where the replay makes its scratch folder; "": the
	// system's temporary folder (os.TempDir).
	tempDir string
}

// replayOptions are a replay's arguments.
type replayOptions struct {
	sessions      []string
	audio         string
	from, to      time.Time
	corpus        string
	replies       string
	engines       []string
	backendModels []string // --backend-model, in order
	thinkModels   []string // --think-model, in order
	card          string
	judge         string
	judgeControl  string // --judge-control: the question log of the replayed day
	controlMax    int    // --control-max-useful, -1: none
	minUseful     int    // -1: none
	json          bool
	configPath    string
}

// replayBackendModels are the backend models a GPT-Live run compares when
// --backend-model names none: voice.backend_model's default and gpt-6-sol
// (the spec's call 9).
var replayBackendModels = []string{"gpt-6-luna", "gpt-6-sol"}

// voiceRun is one run of a replay: the voice engine names, and the model the
// run compares (GPT-Live's backend model, Deepgram's think model), set in
// cfg, the config the run's rig is built from.
type voiceRun struct {
	engine string
	model  string
	cfg    config.Config
}

// voiceRuns are the replay's runs, one for each engine and model it
// compares, in the order the arguments give them: each --backend-model of
// GPT-Live, else replayBackendModels; each --think-model of Deepgram, else
// the config's voice.dgagent.think_model, or the voice's default when it
// names none.
func voiceRuns(opts *replayOptions, cfg *config.Config) []voiceRun {
	var runs []voiceRun
	for _, engine := range opts.engines {
		models := opts.backendModels
		if engine == config.VoiceEngineDGAgent {
			models = opts.thinkModels
		}
		if len(models) == 0 {
			models = replayBackendModels
			if engine == config.VoiceEngineDGAgent {
				models = []string{cmp.Or(cfg.Voice.DGAgent.ThinkModel, dgagent.DefaultThinkModel)}
			}
		}
		for _, model := range models {
			run := voiceRun{engine: engine, model: model, cfg: *cfg}
			if engine == config.VoiceEngineGPTLive {
				run.cfg.Voice.BackendModel = model
			} else {
				run.cfg.Voice.DGAgent.ThinkModel = model
			}
			runs = append(runs, run)
		}
	}
	return runs
}

// runVoiceReplay is ghost-wispr voice replay (voiceReplayUsage). It prints
// UNKNOWN and exits 1 when it read no request, a request has no outcome, a
// request owns no segment that plays, or no segment played; it exits 1 when
// the judge gave no verdict on a request, when fewer than --min-useful
// requests are useful, or when it cannot run; and 2 on wrong arguments, a
// corpus it refuses and a session whose recording it cannot play included.
// It prints no secret of the config's, and leaves nothing behind: the
// recordings it read from Drive and its scratch ledger are erased with its
// scratch folder (removeScratch), on every way out.
func runVoiceReplay(ctx context.Context, args []string, configPath string, deps *replayDeps, stdout, stderr io.Writer) int {
	if deps == nil {
		deps = &replayDeps{}
	}
	tail := deps.tail
	if tail <= 0 {
		tail = replayTail
	}
	if deps.loopback == nil {
		deps.loopback = &alsaLoopback{}
	}
	// Nothing printed holds a URL's user information, from the first line: a
	// config that does not load can quote a URL whole. Once the config has
	// loaded, nothing printed holds a secret of its either.
	secrets := &redactor{}
	out := &replayOutput{json: stdout, secrets: secrets}
	stdout, stderr = redactingWriter{w: stdout, r: secrets}, redactingWriter{w: stderr, r: secrets}
	out.text, out.stderr = stdout, stderr
	usage := func(problem string) int {
		_, _ = fmt.Fprintf(stderr, "voice replay: %s\n%s\n", problem, voiceReplayUsage)
		return 2
	}
	opts, problem := parseReplayArgs(args, configPath)
	if problem != "" {
		return usage(problem)
	}
	corpus, err := readCorpus(opts.corpus)
	if err != nil {
		return usage("the corpus: " + err.Error())
	}
	var replies []corpusReply
	if opts.replies != "" {
		if replies, err = readReplies(opts.replies); err != nil {
			return usage("--replies: " + err.Error())
		}
	}
	cfgStore, _, err := loadRuntimeConfig(opts.configPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "voice replay: config: %v\n", err)
		return 1
	}
	cfg := cfgStore.Get()
	*secrets = *newRedactor(&cfg)
	fail := func(err error) int {
		_, _ = fmt.Fprintf(stderr, "voice replay: %v\n", err)
		return 1
	}
	// No client gets a URL whose refusal would quote it whole.
	if err := checkReplayURLs(&cfg, opts.engines, opts.judge); err != nil {
		return fail(err)
	}
	dbPath, err := databasePath(cfg.DBPath)
	if err != nil {
		return fail(err)
	}
	var sessions []*replaySession
	for _, arg := range opts.sessions {
		session, err := loadReplaySession(arg, dbPath)
		if err != nil {
			return fail(err)
		}
		session.window(opts.from, opts.to)
		sessions = append(sessions, session)
	}
	doc := newReplayDocument(&opts, &cfg, sessions, tail)
	// What the replay refuses comes first: a corpus whose requests share a
	// span, a judge of the voice's maker, a session whose recording does not
	// play. Only then is a run that can mark nothing UNKNOWN.
	requests := selectRequests(corpus, sessions, opts.from, opts.to)
	detector := transcript.New(cfg.Voice.WakePhrases)
	for _, req := range requests {
		req.wake = holdsWakeWord(detector, req.Said)
	}
	owned, unknown, err := ownSegments(requests, sessions)
	if err != nil {
		return usage("the corpus: " + err.Error())
	}
	var judge *replayJudge
	if opts.judge != "" {
		if judge, err = newReplayJudge(&cfg, opts.judge, opts.engines); err != nil {
			return usage("--judge: " + err.Error())
		}
		doc.Header.Judge = fmt.Sprintf("%s, of the maker %s, %s: a request is useful when the code check and the judge both say so", opts.judge, judge.maker, judge.temperature)
	}
	var controlRowsRead []questionRow
	if opts.judgeControl != "" {
		if controlRowsRead, err = readQuestionRows(opts.judgeControl); err != nil {
			return usage("--judge-control: " + err.Error())
		}
	}
	scratch, err := os.MkdirTemp(deps.tempDir, "ghost-wispr-replay-")
	if err != nil {
		return fail(err)
	}
	defer removeScratch(scratch, stderr)
	// The recordings read from Drive go into a folder of the scratch's own,
	// which goes with it.
	env := &roomEnv{dbPath: dbPath, audioDir: cfg.AudioDir, scratch: filepath.Join(scratch, "recordings"), openDrive: deps.openDrive}
	if err := os.Mkdir(env.scratch, 0o700); err != nil {
		return fail(err)
	}
	if env.openDrive == nil {
		env.openDrive = func(ctx context.Context) (deletionRecordingSource, error) {
			if cfg.GDriveFolderID == "" {
				return nil, errors.New("google Drive root folder is not configured")
			}
			return newDriveSyncer(ctx, &cfg, logging.New(stderr, slog.LevelWarn))
		}
	}
	audios, problem, err := loadRoomAudios(ctx, sessions, opts.audio, env)
	if err != nil {
		return fail(err)
	}
	if problem != "" {
		return usage(problem)
	}
	if why := cmp.Or(unknownBeforePlay(corpus, requests, sessions), unknown); why != "" {
		doc.Unknown = why
		return printReplay(out, doc, opts.json, opts.minUseful)
	}
	runs := voiceRuns(&opts, &cfg)
	// Every run's voice builds before the first plays: a run that cannot
	// start never ends a replay whose earlier runs played for an hour.
	for i := range runs {
		if _, _, err := replayVoice(&runs[i].cfg, runs[i].engine, deps.voice); err != nil {
			return fail(fmt.Errorf("--engine %s with %s: %w", runs[i].engine, runs[i].model, err))
		}
	}
	// The judge's control comes before anything plays: a judge that cannot
	// tell a bad answer makes every run's judgment UNKNOWN.
	if judge != nil && opts.judgeControl != "" {
		control, why := runControl(ctx, judge, opts.judgeControl, opts.controlMax, requests, sessions, controlRowsRead)
		doc.Header.JudgeControl = control
		if why != "" {
			doc.Unknown = why
			return printReplay(out, doc, opts.json, opts.minUseful)
		}
	}
	logf := func(format string, args ...any) { _, _ = fmt.Fprintf(stderr, "voice replay: "+format+"\n", args...) }
	// A run that stops (an interrupt, a playback that fails, a rig that does
	// not start) stops the runs after it; the report holds what played.
	stopped := ""
	for i := range runs {
		run := doc.newRun(&runs[i], len(sessions))
		if judge != nil {
			run.SharedMaker = judge.sharedMaker(runs[i].model)
		}
		if err := ctx.Err(); err != nil && stopped == "" {
			stopped = err.Error()
		}
		if stopped != "" {
			run.Stopped = "not run: the replay stopped before it (" + stopped + ")"
			continue
		}
		_, _ = fmt.Fprintf(stderr, "voice replay: run %d of %d: %s with %s\n", i+1, len(runs), runs[i].engine, runs[i].model)
		dir := filepath.Join(scratch, fmt.Sprintf("run-%d", i+1))
		played := &playedRun{sessions: sessions, audios: audios, replies: replies, windowed: !opts.from.IsZero(), tail: tail}
		err := os.Mkdir(dir, 0o700)
		if err == nil {
			err = played.play(ctx, &replayRigConfig{store: (*fixedConfig)(&runs[i].cfg), engine: runs[i].engine, card: opts.card, scratch: dir, dbPath: dbPath, deps: deps, logf: logf}, run, stderr)
		}
		if err != nil {
			run.Stopped = "it did not run: " + err.Error()
			_, _ = fmt.Fprintf(stderr, "voice replay: run %d %s\n", i+1, run.Stopped)
		}
		if run.Stopped != "" {
			stopped = fmt.Sprintf("run %d stopped", i+1)
		}
		if err != nil {
			continue
		}
		if played.count == 0 {
			run.Unknown = "no segment played"
			continue
		}
		run.fill(ctx, requests, owned, played.plans, played.log, played.record, judge)
	}
	return printReplay(out, doc, opts.json, opts.minUseful)
}

// removeScratch erases each file of the replay's scratch folder, the
// recordings it read from Drive and its runs' ledgers, each a copy the
// replay made of a meeting's audio or words, as the unit erases a recording
// it removes (erase.Remove: overwritten with zeros and flushed, then
// removed), and then removes the folder. Nothing outside it is touched: the
// unit's own recordings play from its audio folder. A file it cannot erase
// is named on errw, and removed with the folder all the same.
func removeScratch(scratch string, errw io.Writer) {
	_ = filepath.WalkDir(scratch, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if err := erase.Remove(path); err != nil {
				_, _ = fmt.Fprintf(errw, "voice replay: erase %s: %v\n", path, err)
			}
		}
		return nil
	})
	if err := os.RemoveAll(scratch); err != nil {
		_, _ = fmt.Fprintf(errw, "voice replay: remove the scratch folder: %v\n", err)
	}
}

// playedRun is one run's playback of the sessions, one after the other,
// through a rig of its own: what it planned and played, and what the rig
// kept.
type playedRun struct {
	sessions []*replaySession
	audios   map[string]*roomAudio
	replies  []corpusReply
	windowed bool // --from was given: each session plays from replayLead before its first segment
	tail     time.Duration

	plans  map[string]*replayPlan
	count  int // the segments that played
	log    *replayLog
	record *replayRecord
}

// play builds the run's rig on rc, with the run's log, and plays each
// session through it, noting in run what played. An interrupt or a
// playback error stops the run (run.Stopped) and the sessions after it; an
// error that leaves nothing to report is returned.
func (p *playedRun) play(ctx context.Context, rc *replayRigConfig, run *replayRun, stderr io.Writer) error {
	log := &replayLog{}
	rc.log = log
	rc.logger, rc.live = logging.New(stderr, slog.LevelWarn), logging.New(stderr, slog.LevelInfo)
	rig, err := newReplayRig(ctx, rc)
	if err != nil {
		return err
	}
	defer rig.closeLedger()
	run.Voice = rig.voice
	p.plans = map[string]*replayPlan{}
	for i, session := range p.sessions {
		if i > 0 && startsMeeting(p.sessions[i-1], session) {
			rig.endMeeting(ctx)
		}
		room := p.audios[session.ID]
		from := playFrom(session, room, p.windowed)
		plan := newReplayPlan(session.Segments, session.bases, room.startedAt.Add(from), p.tail)
		p.plans[session.ID] = plan
		_, _ = fmt.Fprintf(stderr, "voice replay: session %s, %d segments, %s of its room's audio from %s\n", session.ID, len(session.Segments), plan.end().Round(time.Second), from.Round(time.Millisecond))
		heard, err := rig.play(ctx, wallClock{}, session, plan, room, from, sessionReplies(p.replies, session.ID))
		p.count += plan.played
		run.played(session.ID, plan.played, room.describe(from, heard))
		if err != nil {
			run.Stopped = fmt.Sprintf("in session %s: %v; the report holds what played", session.ID, err)
			_, _ = fmt.Fprintf(stderr, "voice replay: stopped %s\n", run.Stopped)
			break
		}
	}
	rig.close()
	if p.record, err = rig.readRecord(p.sessions); err != nil {
		return err
	}
	p.log = log.snapshot()
	return nil
}

// playFrom is where in session's room audio its playback begins: with a
// window, replayLead before its first segment's audio, else at the
// recording's first sample.
func playFrom(s *replaySession, room *roomAudio, windowed bool) time.Duration {
	if !windowed || len(s.Segments) == 0 {
		return 0
	}
	at := s.bases[0].Add(seconds(s.Segments[0].StartTime)).Sub(room.startedAt) - replayLead
	return max(0, at)
}

// parseReplayArgs reads a replay's arguments, or says what is wrong with
// them.
func parseReplayArgs(args []string, configPath string) (replayOptions, string) {
	opts := replayOptions{minUseful: -1, controlMax: -1, configPath: configPath}
	flags := flag.NewFlagSet("voice replay", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Func("session", "", func(v string) error { opts.sessions = append(opts.sessions, v); return nil })
	flags.StringVar(&opts.audio, "audio", "", "")
	from := flags.String("from", "", "")
	to := flags.String("to", "", "")
	flags.StringVar(&opts.corpus, "corpus", "", "")
	flags.StringVar(&opts.replies, "replies", "", "")
	flags.Func("engine", "", func(v string) error { opts.engines = append(opts.engines, v); return nil })
	flags.Func("backend-model", "", func(v string) error { opts.backendModels = append(opts.backendModels, v); return nil })
	flags.Func("think-model", "", func(v string) error { opts.thinkModels = append(opts.thinkModels, v); return nil })
	flags.StringVar(&opts.card, "loopback", replayLoopbackCard, "")
	dry := flags.Bool("dry-run-acts", false, "")
	flags.StringVar(&opts.judge, "judge", "", "")
	flags.StringVar(&opts.judgeControl, "judge-control", "", "")
	flags.IntVar(&opts.controlMax, "control-max-useful", -1, "")
	flags.IntVar(&opts.minUseful, "min-useful", -1, "")
	flags.BoolVar(&opts.json, "json", false, "")
	flags.StringVar(&opts.configPath, "config", configPath, "")
	if err := flags.Parse(args); err != nil {
		return opts, err.Error()
	}
	switch {
	case flags.NArg() > 0:
		return opts, fmt.Sprintf("unexpected arguments %q", flags.Args())
	case !*dry:
		return opts, replayNeedsDry
	case len(opts.sessions) == 0:
		return opts, "no --session"
	case opts.corpus == "":
		return opts, "no --corpus"
	case len(opts.engines) == 0:
		return opts, fmt.Sprintf("give --engine %s, --engine %s or both: the voices the replay drives", config.VoiceEngineGPTLive, config.VoiceEngineDGAgent)
	case strings.TrimSpace(opts.card) == "":
		return opts, "--loopback names no card"
	case opts.judgeControl != "" && opts.judge == "":
		return opts, "--judge-control is the judge's control: give --judge"
	case (opts.judgeControl != "") != (opts.controlMax >= 0):
		return opts, "--judge-control and --control-max-useful N (0 or more) go together: the control's file, and how many of its requests the judge may mark useful"
	}
	if problem := checkVoiceArgs(&opts); problem != "" {
		return opts, problem
	}
	for _, t := range []struct {
		name, text string
		into       *time.Time
	}{{"--from", *from, &opts.from}, {"--to", *to, &opts.to}} {
		if t.text == "" {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, t.text)
		if err != nil {
			return opts, fmt.Sprintf("%s %q is no RFC 3339 time", t.name, t.text)
		}
		*t.into = at
	}
	if !opts.from.IsZero() && !opts.to.IsZero() && opts.to.Before(opts.from) {
		return opts, "--to is before --from"
	}
	if name := twice(opts.sessions); name != "" {
		return opts, fmt.Sprintf("--session %s is given twice", name)
	}
	return opts, ""
}

// checkVoiceArgs says what is wrong with the voices and models a replay is
// given: an engine the loop does not run, or one given twice; a backend
// model with no GPT-Live run, a think model with no Deepgram run, a model
// given twice, and a model name voice.backend_model or
// voice.dgagent.think_model would not take.
func checkVoiceArgs(opts *replayOptions) string {
	for _, engine := range opts.engines {
		if engine != config.VoiceEngineGPTLive && engine != config.VoiceEngineDGAgent {
			return fmt.Sprintf("--engine %q is no voice the loop runs; give %s or %s", engine, config.VoiceEngineGPTLive, config.VoiceEngineDGAgent)
		}
	}
	if name := twice(opts.engines); name != "" {
		return fmt.Sprintf("--engine %s is given twice: each engine runs once for each model it compares", name)
	}
	switch {
	case len(opts.backendModels) > 0 && !slices.Contains(opts.engines, config.VoiceEngineGPTLive):
		return "--backend-model names GPT-Live's backend model: give --engine " + config.VoiceEngineGPTLive
	case len(opts.thinkModels) > 0 && !slices.Contains(opts.engines, config.VoiceEngineDGAgent):
		return "--think-model names Deepgram's think model: give --engine " + config.VoiceEngineDGAgent
	}
	for _, model := range opts.backendModels {
		if strings.TrimSpace(model) == "" || strings.ContainsFunc(model, unicode.IsSpace) {
			return fmt.Sprintf("--backend-model %q is no model name", model)
		}
	}
	for _, model := range opts.thinkModels {
		if _, _, err := config.ParseThinkModel(model); err != nil || model != strings.TrimSpace(model) {
			return fmt.Sprintf("--think-model %q is no think model: give Deepgram's provider/model, as voice.dgagent.think_model takes it", model)
		}
	}
	if name := cmp.Or(twice(opts.backendModels), twice(opts.thinkModels)); name != "" {
		return fmt.Sprintf("the model %s is given twice", name)
	}
	return ""
}

// twice is the first of names given before, "" when none is.
func twice(names []string) string {
	seen := map[string]bool{}
	for _, name := range names {
		if seen[name] {
			return name
		}
		seen[name] = true
	}
	return ""
}

// replaySession is a recorded session as a replay plays it: its id, where it
// was read from, and its segments placed on the recording's clock (placed:
// each one's base, taken on the whole session before any window, and its
// owner, the recording session whose recording holds its audio). Its start,
// when its recording's first sample was taken, and, read from the unit's
// database, its row, place its recordings (sessionRoomAudio).
type replaySession struct {
	ID           string
	Source       string
	Segments     []transcribe.Segment
	bases        []time.Time
	owners       []string
	startedAt    time.Time
	fromDatabase bool
	row          storage.Session
	// meeting is the meeting the unit's database holds the session in, ""
	// for none; meetingKnown is false where nothing says (an export, a
	// database from before meetings). lastSpeech is when its last segment
	// was stored, before any window.
	meeting      string
	meetingKnown bool
	lastSpeech   time.Time
}

// startsMeeting reports whether next, played after prev, was recorded in
// another meeting, so it plays into a meeting of its own: as the unit's
// database holds them, or, where it cannot say for one of them, as the
// meeting runner ends a meeting session.MeetingSilence after its last
// speech.
func startsMeeting(prev, next *replaySession) bool {
	if prev.meetingKnown && next.meetingKnown {
		return prev.meeting == "" || prev.meeting != next.meeting
	}
	last := prev.lastSpeech
	if last.IsZero() {
		last = prev.startedAt
	}
	return next.startedAt.Sub(last) >= session.MeetingSilence
}

// loadReplaySession reads arg: a JSON export of GET /api/sessions/<id>, or a
// recorder session id, read from the unit's database at dbPath through a
// read-only connection (storage.ReadOnly), as ghost-wispr voice questions
// reads it. A segment with no words is left out: no Deepgram final holds
// none.
func loadReplaySession(arg, dbPath string) (*replaySession, error) {
	var session *replaySession
	var p *placed
	if info, err := os.Stat(arg); err == nil && info.Mode().IsRegular() {
		raw, err := os.ReadFile(arg)
		if err != nil {
			return nil, err
		}
		var export struct {
			Session  storage.Session      `json:"session"`
			Segments []transcribe.Segment `json:"segments"`
		}
		if err := json.Unmarshal(raw, &export); err != nil {
			return nil, fmt.Errorf("the session export %s: %w", arg, err)
		}
		if export.Session.ID == "" {
			return nil, fmt.Errorf("the session export %s names no session id", arg)
		}
		session = &replaySession{ID: export.Session.ID, Source: arg, startedAt: export.Session.StartedAt}
		var kept []transcribe.Segment
		for i := range export.Segments {
			if strings.TrimSpace(export.Segments[i].Text) != "" {
				kept = append(kept, export.Segments[i])
			}
		}
		p = placeExport(session.ID, session.startedAt, kept)
	} else {
		if strings.ContainsRune(arg, os.PathSeparator) || strings.HasSuffix(arg, ".json") {
			return nil, fmt.Errorf("no session export at %s", arg)
		}
		db, err := openUnitDatabase(dbPath)
		if err != nil {
			return nil, err
		}
		defer func() { _ = db.Close() }()
		unit := storage.NewReadOnly(db)
		row, err := unit.GetSession(arg)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("the unit's database at %s holds no session %s", dbPath, arg)
		}
		if err != nil {
			return nil, err
		}
		stored, err := unit.StoredSegments(arg)
		if err != nil {
			return nil, err
		}
		kept := stored[:0]
		for i := range stored {
			if strings.TrimSpace(stored[i].Text) != "" {
				kept = append(kept, stored[i])
			}
		}
		session = &replaySession{ID: arg, Source: "the unit's database", startedAt: row.StartedAt, fromDatabase: true, row: row}
		if p, err = placeStored(unit, &row, kept); err != nil {
			return nil, err
		}
		if session.meeting, session.meetingKnown, err = unit.MeetingOfSession(arg); err != nil {
			return nil, err
		}
	}
	session.Segments, session.bases, session.owners = p.segments, p.bases, p.owners
	for i := range session.Segments {
		if at := session.Segments[i].Timestamp; at.After(session.lastSpeech) {
			session.lastSpeech = at
		}
	}
	return session, nil
}

// window keeps the segments stored from from to to, with where they lie; a
// zero bound is none.
func (s *replaySession) window(from, to time.Time) {
	var segments []transcribe.Segment
	var bases []time.Time
	var owners []string
	for i := range s.Segments {
		seg := &s.Segments[i]
		if (from.IsZero() || !seg.Timestamp.Before(from)) && (to.IsZero() || !seg.Timestamp.After(to)) {
			segments, bases, owners = append(segments, *seg), append(bases, s.bases[i]), append(owners, s.owners[i])
		}
	}
	s.Segments, s.bases, s.owners = segments, bases, owners
}

// selectRequests are the corpus's requests of the replayed sessions that
// overlap the window, by session and then as said.
func selectRequests(corpus *replayCorpus, sessions []*replaySession, from, to time.Time) []*corpusRequest {
	var requests []*corpusRequest
	for _, session := range sessions {
		for i := range corpus.Requests {
			req := &corpus.Requests[i]
			if req.Session == session.ID && (from.IsZero() || !req.To.Before(from)) && (to.IsZero() || !req.From.After(to)) {
				requests = append(requests, req)
			}
		}
	}
	return requests
}

// unknownBeforePlay is why the replay cannot mark a request useful or not
// before it plays anything: no request, a request with no outcome, or no
// segment to play; "" when it can.
func unknownBeforePlay(corpus *replayCorpus, requests []*corpusRequest, sessions []*replaySession) string {
	switch {
	case len(corpus.Requests) == 0:
		return "the corpus holds no request"
	case len(requests) == 0:
		return "the corpus holds no request of the replayed sessions in the window"
	}
	for _, req := range requests {
		if len(req.Outcomes) == 0 {
			return fmt.Sprintf("request %s accepts no outcome", req.ID)
		}
	}
	for _, s := range sessions {
		if len(s.Segments) > 0 {
			return ""
		}
	}
	return "no segment played: the sessions hold none in the window"
}

// sessionReplies are the recorded replies of session.
func sessionReplies(replies []corpusReply, session string) []corpusReply {
	var of []corpusReply
	for _, r := range replies {
		if r.Session == session {
			of = append(of, r)
		}
	}
	return of
}

// replayOutput is where a replay prints: the text report and every message
// through the redactor's writers (text, stderr), and the --json document to
// the raw stdout (json), its string values redacted one by one, so that a
// secret never breaks its syntax or renames a key (redactJSONStrings).
type replayOutput struct {
	json, text, stderr io.Writer
	secrets            *redactor
}

// printReplay prints doc, as text or one JSON document, and returns its exit
// status (replayDocument.exitCode).
func printReplay(out *replayOutput, doc *replayDocument, asJSON bool, minUseful int) int {
	var err error
	if asJSON {
		err = out.printJSON(doc)
	} else {
		err = doc.print(out.text)
	}
	if err != nil {
		_, _ = fmt.Fprintf(out.stderr, "voice replay: print the report: %v\n", err)
		return 1
	}
	return doc.exitCode(minUseful)
}

// printJSON writes doc as one indented JSON document, its string values
// redacted.
func (out *replayOutput) printJSON(doc *replayDocument) error {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(doc); err != nil {
		return err
	}
	redacted, err := redactJSONStrings(encoded.Bytes(), out.secrets.redact)
	if err != nil {
		return err
	}
	var indented bytes.Buffer
	if err := json.Indent(&indented, redacted, "", "  "); err != nil {
		return err
	}
	indented.WriteByte('\n')
	_, err = out.json.Write(indented.Bytes())
	return err
}
