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
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/logging"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

const voiceReplayUsage = "usage: ghost-wispr voice replay --session ID|FILE [--session ...] [--audio FILE] [--from TIME --to TIME] --corpus FILE\n" +
	"                         [--replies FILE] --engine gptlive|dgagent --dry-run-acts [--loopback CARD] [--judge PROVIDER/MODEL]\n" +
	"                         [--min-useful N] [--json] [--config FILE]\n" +
	"  Replays recorded meetings through the meeting voice as the unit runs it, dry, and reports whether each request\n" +
	"  of the corpus was useful. Each session's recording plays in real time into the ALSA loopback's device 1\n" +
	"  (snd-aloop; --loopback names its card, Loopback by default), and the replay captures the loopback's device 0\n" +
	"  through the unit's own capture code, live transcription, wake detector, tap and exchange loop, with the voice\n" +
	"  --engine names. --session is a recorder session id, read from the unit's database without writing to it, with\n" +
	"  its recordings, or a JSON export of GET /api/sessions/<id> with its recording given by --audio; sessions\n" +
	"  replay one after the other. --from and --to (RFC 3339) keep only the segments stored between them. A request\n" +
	"  owns the segments of its session stored from its from to its to. --replies is a file of the agents' recorded\n" +
	"  replies, {\"replies\": [...]}, each delivered to the voice at its time, as Envoy delivered it. --judge adds a\n" +
	"  model judge of another maker than the Concierge's model's. --min-useful exits 1 when fewer requests are\n" +
	"  useful. The voice's functions read the live Dispatch, with GHOST_WISPR_DISPATCH_TOKEN, Envoy's registry and\n" +
	"  the unit's past meetings; they message no agent and write nothing to Dispatch: each act goes in the report."

// replayNeedsDry is why a replay needs --dry-run-acts: a past meeting's
// questions, sent from the unit's identity, would reach real agents stale.
const replayNeedsDry = "a replay never messages an agent or writes to Dispatch: its acts go in the report. Pass --dry-run-acts"

// replayDeps is what a test adds to a replay; ghost-wispr passes nil.
type replayDeps struct {
	tail      time.Duration // 0: replayTail
	loopback  replayLoopback
	voice     voice.Voice   // nil: the voice --engine names, from the config
	speak     tools.Speaker // nil: the read-back speaker over the config's speech
	openDrive func(context.Context) (deletionRecordingSource, error)
}

// replayOptions are a replay's arguments.
type replayOptions struct {
	sessions   []string
	audio      string
	from, to   time.Time
	corpus     string
	replies    string
	engine     string
	card       string
	judge      string
	minUseful  int // -1: none
	json       bool
	configPath string
}

// runVoiceReplay is ghost-wispr voice replay (voiceReplayUsage). It prints
// UNKNOWN and exits 1 when it read no request, a request has no outcome, a
// request owns no segment that plays, or no segment played; it exits 1 when
// the judge gave no verdict on a request, when fewer than --min-useful
// requests are useful, or when it cannot run; and 2 on wrong arguments, a
// corpus it refuses and a session whose recording it cannot play included.
// It prints no secret of the config's, and leaves nothing behind: the
// recordings it read from Drive and its scratch ledger go with its scratch
// folder.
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
	if err := checkReplayURLs(&cfg, opts.engine, opts.judge); err != nil {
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
	owned, unknown, err := ownSegments(requests, sessions)
	if err != nil {
		return usage("the corpus: " + err.Error())
	}
	var judge *replayJudge
	if opts.judge != "" {
		if judge, err = newReplayJudge(&cfg, opts.judge); err != nil {
			return usage("--judge: " + err.Error())
		}
	}
	scratch, err := os.MkdirTemp("", "ghost-wispr-replay-")
	if err != nil {
		return fail(err)
	}
	defer func() { _ = os.RemoveAll(scratch) }()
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
	log := &replayLog{}
	logger := slog.New(timingCapture{next: logging.New(stderr, slog.LevelWarn).Handler(), log: log})
	logf := func(format string, args ...any) { _, _ = fmt.Fprintf(stderr, "voice replay: "+format+"\n", args...) }
	rig, err := newReplayRig(ctx, &replayRigConfig{store: cfgStore, engine: opts.engine, card: opts.card, scratch: scratch, dbPath: dbPath, deps: deps, logger: logger, log: log, logf: logf})
	if err != nil {
		return fail(err)
	}
	defer func() { _ = rig.store.Close() }()
	doc.Header.Voice = rig.voice
	plans := map[string]*replayPlan{}
	played := 0
	for _, session := range sessions {
		room := audios[session.ID]
		from := playFrom(session, room, !opts.from.IsZero())
		plan := newReplayPlan(session.Segments, session.bases, room.startedAt.Add(from), tail)
		plans[session.ID] = plan
		_, _ = fmt.Fprintf(stderr, "voice replay: session %s, %d segments, %s of its room's audio from %s\n", session.ID, len(session.Segments), plan.end().Round(time.Second), from.Round(time.Millisecond))
		heard, err := rig.play(ctx, wallClock{}, session, plan, room, from, sessionReplies(replies, session.ID))
		played += plan.played
		doc.played(session.ID, plan.played, room.describe(from, heard))
		if err != nil {
			doc.Header.Stopped = fmt.Sprintf("in session %s: %v; the report holds what played", session.ID, err)
			_, _ = fmt.Fprintf(stderr, "voice replay: stopped %s\n", doc.Header.Stopped)
			break
		}
	}
	rig.close()
	record, err := rig.readRecord(sessions)
	if err != nil {
		return fail(err)
	}
	if played == 0 {
		doc.Unknown = "no segment played"
		return printReplay(out, doc, opts.json, opts.minUseful)
	}
	doc.fill(ctx, requests, owned, plans, log.snapshot(), record, judge)
	return printReplay(out, doc, opts.json, opts.minUseful)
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
	opts := replayOptions{minUseful: -1, configPath: configPath}
	flags := flag.NewFlagSet("voice replay", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Func("session", "", func(v string) error { opts.sessions = append(opts.sessions, v); return nil })
	flags.StringVar(&opts.audio, "audio", "", "")
	from := flags.String("from", "", "")
	to := flags.String("to", "", "")
	flags.StringVar(&opts.corpus, "corpus", "", "")
	flags.StringVar(&opts.replies, "replies", "", "")
	engines := 0
	flags.Func("engine", "", func(v string) error { engines++; opts.engine = v; return nil })
	flags.StringVar(&opts.card, "loopback", replayLoopbackCard, "")
	dry := flags.Bool("dry-run-acts", false, "")
	flags.StringVar(&opts.judge, "judge", "", "")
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
	case engines != 1 || (opts.engine != config.VoiceEngineGPTLive && opts.engine != config.VoiceEngineDGAgent):
		return opts, fmt.Sprintf("give one --engine, %s or %s: the voice the replay drives", config.VoiceEngineGPTLive, config.VoiceEngineDGAgent)
	case strings.TrimSpace(opts.card) == "":
		return opts, "--loopback names no card"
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
	seen := map[string]bool{}
	for _, s := range opts.sessions {
		if seen[s] {
			return opts, fmt.Sprintf("--session %s is given twice", s)
		}
		seen[s] = true
	}
	return opts, ""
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
		for _, seg := range export.Segments {
			if strings.TrimSpace(seg.Text) != "" {
				kept = append(kept, seg)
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
	}
	session.Segments, session.bases, session.owners = p.segments, p.bases, p.owners
	return session, nil
}

// window keeps the segments stored from from to to, with where they lie; a
// zero bound is none.
func (s *replaySession) window(from, to time.Time) {
	var segments []transcribe.Segment
	var bases []time.Time
	var owners []string
	for i, seg := range s.Segments {
		if (from.IsZero() || !seg.Timestamp.Before(from)) && (to.IsZero() || !seg.Timestamp.After(to)) {
			segments, bases, owners = append(segments, seg), append(bases, s.bases[i]), append(owners, s.owners[i])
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
