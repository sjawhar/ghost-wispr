package main

import (
	"bytes"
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

	"github.com/sjawhar/ghost-wispr/internal/concierge"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/logging"
	"github.com/sjawhar/ghost-wispr/internal/server"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

const voiceReplayUsage = "usage: ghost-wispr voice replay --session ID|FILE [--session ...] [--from TIME --to TIME] --corpus FILE --dry-run-acts\n" +
	"                         [--audio FILE] [--max-gap DURATION] [--judge PROVIDER/MODEL] [--min-useful N] [--json] [--config FILE]\n" +
	"  Replays recorded meetings through the meeting voice's real Supervisor and Concierge, dry, and reports whether\n" +
	"  each request of the corpus was useful. --session is a recorder session id, read from the unit's database\n" +
	"  without writing to it, or a JSON export of GET /api/sessions/<id>; sessions replay one after the other.\n" +
	"  --from and --to (RFC 3339) keep only the segments stored between them. A request owns the segments of its\n" +
	"  session stored from its from to its to. The voice is the one voice.engine names: voice A over a silent\n" +
	"  text voice, or the real voice B (gptlive) or C (dgagent), which decide from the room's audio: each session\n" +
	"  then plays its own recording, read from audio_dir without writing to it (or, removed, from its Drive\n" +
	"  folder into the scratch folder), into the voice's room-audio tap in real time; --audio gives the recording\n" +
	"  (MP3 or WAV) of one --session, such as an export's, which names no cut: a cut recording plays early after\n" +
	"  it. No voice plays on a device. --max-gap, with voice A only, shortens every gap between results longer\n" +
	"  than it to it.\n" +
	"  --judge adds a model judge of another maker than the Concierge's model's. --min-useful exits 1 when fewer\n" +
	"  requests are useful. The Concierge reads the live Dispatch, with GHOST_WISPR_DISPATCH_TOKEN, and Envoy's\n" +
	"  registry; it messages no agent and writes nothing to Dispatch."

// replayNeedsDry is why a replay needs --dry-run-acts: a past meeting's
// questions, sent from the unit's identity, would reach real agents stale.
const replayNeedsDry = "a replay never messages an agent or writes to Dispatch: its acts go in the report. Pass --dry-run-acts"

// replayDeps is what a test adds to a replay; ghost-wispr passes nil.
type replayDeps struct {
	clock     replayClock         // nil: the wall clock
	generator concierge.Generator // nil: the Concierge's model from the config
	tail      time.Duration       // 0: replayTail
	// openDrive opens Drive for a recording the unit no longer keeps; nil:
	// the unit's own Drive, on its credentials.
	openDrive func(context.Context) (deletionRecordingSource, error)
}

// replayOptions are a replay's arguments.
type replayOptions struct {
	sessions   []string
	from, to   time.Time
	corpus     string
	audio      string
	maxGap     time.Duration
	judge      string
	minUseful  int // -1: none
	json       bool
	configPath string
}

// runVoiceReplay is ghost-wispr voice replay (voiceReplayUsage). It prints
// UNKNOWN and exits 1 when it read no request, a request has no outcome, a
// request owns no segment that plays, or no segment played; it exits 1 when
// the judge gave no verdict on a request, when fewer than --min-useful
// requests are useful, or when it cannot run; and 2 on wrong arguments,
// a corpus it refuses included. It prints no secret of the config's.
func runVoiceReplay(ctx context.Context, args []string, configPath string, deps *replayDeps, stdout, stderr io.Writer) int {
	if deps == nil {
		deps = &replayDeps{}
	}
	clock, tail := deps.clock, deps.tail
	if clock == nil {
		clock = wallClock{}
	}
	if tail <= 0 {
		tail = replayTail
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
	if err := checkReplayURLs(&cfg, opts.judge); err != nil {
		return fail(err)
	}
	dbPath, err := databasePath(cfg.DBPath)
	if err != nil {
		return fail(err)
	}
	// The scratch folder holds the replay's ledger and any recording read
	// from Drive, and goes with them at the end.
	scratch, err := os.MkdirTemp("", "ghost-wispr-replay-")
	if err != nil {
		return fail(err)
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	var sessions []*replaySession
	for _, arg := range opts.sessions {
		session, err := loadReplaySession(arg, dbPath)
		if err != nil {
			return fail(err)
		}
		session.window(opts.from, opts.to)
		sessions = append(sessions, session)
	}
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
	if problem, err := loadRoomAudios(ctx, &cfg, &opts, sessions, env); err != nil {
		return fail(err)
	} else if problem != "" {
		return usage(problem)
	}
	doc := newReplayDocument(&opts, &cfg, sessions, deps.generator != nil, tail)
	requests := selectRequests(corpus, sessions, opts.from, opts.to)
	if why := unknownBeforePlay(corpus, requests, sessions); why != "" {
		doc.Unknown = why
		return printReplay(out, doc, opts.json, opts.minUseful)
	}
	owned, unknown, err := ownSegments(requests, sessions)
	if err != nil {
		return usage("the corpus: " + err.Error())
	}
	if unknown != "" {
		doc.Unknown = unknown
		return printReplay(out, doc, opts.json, opts.minUseful)
	}
	var judge *replayJudge
	if opts.judge != "" {
		if judge, err = newReplayJudge(ctx, &cfg, opts.judge); err != nil {
			return usage("--judge: " + err.Error())
		}
	}
	log := &replayLog{}
	logger := slog.New(timingCapture{next: logging.New(stderr, slog.LevelWarn).Handler(), log: log})
	rig, err := newReplayRig(ctx, &cfg, scratch, deps, logger, stderr, log)
	if err != nil {
		return fail(err)
	}
	plans := map[string]*replayPlan{}
	played := 0
	for _, session := range sessions {
		plan := newReplayPlanOn(session.Segments, session.bases, repliesOf(corpus, session.ID), opts.maxGap, tail)
		plan.shifted = session.shifted
		plans[session.ID] = plan
		_, _ = fmt.Fprintf(stderr, "voice replay: session %s, %d segments, %s on the replay's clock\n", session.ID, len(session.Segments), plan.end().Round(time.Second))
		n, fed, err := rig.play(ctx, clock, session, plan)
		played += n
		doc.played(session, n, fed)
		if err != nil {
			doc.Header.Stopped = fmt.Sprintf("in session %s: %v; the report holds what played", session.ID, err)
			_, _ = fmt.Fprintf(stderr, "voice replay: stopped %s\n", doc.Header.Stopped)
			break
		}
	}
	rig.close()
	outcome, err := rig.readLedger(sessions)
	_ = rig.store.Close()
	if err != nil {
		return fail(err)
	}
	if played == 0 {
		doc.Unknown = "no segment played"
		return printReplay(out, doc, opts.json, opts.minUseful)
	}
	doc.fill(ctx, requests, owned, plans, log.snapshot(), outcome, judge)
	return printReplay(out, doc, opts.json, opts.minUseful)
}

// parseReplayArgs reads a replay's arguments, or says what is wrong with
// them.
func parseReplayArgs(args []string, configPath string) (replayOptions, string) {
	opts := replayOptions{minUseful: -1, configPath: configPath}
	flags := flag.NewFlagSet("voice replay", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Func("session", "", func(v string) error { opts.sessions = append(opts.sessions, v); return nil })
	from := flags.String("from", "", "")
	to := flags.String("to", "", "")
	flags.StringVar(&opts.corpus, "corpus", "", "")
	dry := flags.Bool("dry-run-acts", false, "")
	flags.StringVar(&opts.audio, "audio", "", "")
	flags.DurationVar(&opts.maxGap, "max-gap", 0, "")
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
	case opts.maxGap < 0:
		return opts, "--max-gap is negative"
	case opts.audio != "" && len(opts.sessions) != 1:
		return opts, "--audio is the recording of one --session: give one"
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
// was read from, its segments placed on the recording's clock (placed: each
// one's base, taken on the whole session before any window, and its owner,
// the recording session whose recording holds its audio), and the agents an
// export says joined it. The unit keeps no record of an ended meeting's
// joined agents (GET /api/sessions/<id>/joined-agents lists the live roster
// only), so a session read from its database has none given. Its start, when
// its recording's first sample was taken, and, read from the unit's
// database, its row, place its recordings (sessionRoomAudio), which audio
// holds once read; shifted marks the segments that moved with their
// recording past a merge overlap (followAudio), whose clock is uncertain.
type replaySession struct {
	ID           string
	Source       string
	Segments     []transcribe.Segment
	bases        []time.Time
	owners       []string
	shifted      []bool
	Joined       []server.JoinedAgent
	startedAt    time.Time
	fromDatabase bool
	row          storage.Session
	audio        *roomAudio
}

// loadReplaySession reads arg: a JSON export of GET /api/sessions/<id>, with
// an optional joined_agents array of GET /api/sessions/<id>/joined-agents's
// shape, or a recorder session id, read from the unit's database at dbPath
// through a read-only connection, as ghost-wispr voice questions reads it. A
// segment with no words is left out: no Deepgram final holds none.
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
			Joined   []server.JoinedAgent `json:"joined_agents"`
		}
		if err := json.Unmarshal(raw, &export); err != nil {
			return nil, fmt.Errorf("the session export %s: %w", arg, err)
		}
		if export.Session.ID == "" {
			return nil, fmt.Errorf("the session export %s names no session id", arg)
		}
		session = &replaySession{ID: export.Session.ID, Source: arg, Joined: export.Joined, startedAt: export.Session.StartedAt}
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
	session.shifted = make([]bool, len(p.segments))
	return session, nil
}

// window keeps the segments stored from from to to, with where they lie; a
// zero bound is none.
func (s *replaySession) window(from, to time.Time) {
	var segments []transcribe.Segment
	var bases []time.Time
	var owners []string
	var shifted []bool
	for i, seg := range s.Segments {
		if (from.IsZero() || !seg.Timestamp.Before(from)) && (to.IsZero() || !seg.Timestamp.After(to)) {
			segments, bases = append(segments, seg), append(bases, s.bases[i])
			owners, shifted = append(owners, s.owners[i]), append(shifted, s.shifted[i])
		}
	}
	s.Segments, s.bases, s.owners, s.shifted = segments, bases, owners, shifted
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

// repliesOf are the corpus's replies of session.
func repliesOf(corpus *replayCorpus, session string) []corpusReply {
	var replies []corpusReply
	for _, r := range corpus.Replies {
		if r.Session == session {
			replies = append(replies, r)
		}
	}
	return replies
}

// ledgerOutcome is what the scratch ledger held at the replay's end: each
// session's tasks, and the question log.
type ledgerOutcome struct {
	tasks     map[string][]storage.VoiceTask
	questions []storage.VoiceQuestion
}

func (r *replayRig) readLedger(sessions []*replaySession) (*ledgerOutcome, error) {
	out := &ledgerOutcome{tasks: map[string][]storage.VoiceTask{}}
	for _, s := range sessions {
		tasks, err := r.store.VoiceTasks(s.ID)
		if err != nil {
			return nil, err
		}
		out.tasks[s.ID] = tasks
	}
	questions, err := storage.ReadVoiceQuestions(r.store.DB(), time.Time{})
	if err != nil {
		return nil, err
	}
	out.questions = questions
	return out, nil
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

// replayConfigModel is the Concierge's model as the report names it.
func replayConfigModel(cfg *config.Config, scripted bool) string {
	if scripted {
		return cfg.Concierge.Model + " (replaced by a test's scripted model)"
	}
	return cfg.Concierge.Model
}
