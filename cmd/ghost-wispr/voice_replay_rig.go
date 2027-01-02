package main

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"
	"github.com/google/uuid"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/erase"
	"github.com/sjawhar/ghost-wispr/internal/meeting"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// replayRoomInput is the room's audio on the loopback's output.
const replayRoomInput = "room"

// replayRig is everything the Pi runs for a meeting's voice, built the way
// the unit builds it, in the replay's own process: the room's audio through
// the ALSA loopback into the unit's own capture code, the live
// transcription, the wake detector, the tap and the exchange loop, with the
// voice --engine names and the function set. Its reads are the real ones
// (Dispatch, Envoy's registry, the unit's past meetings, read only); its
// writes, sends, publishes and notices are dry recorders whose acts go in
// the report. The voice's speech plays on a device that plays nothing. The
// sessions it plays are rows of a scratch ledger, which also holds what the
// live transcription gave of them and their voice record.
type replayRig struct {
	store    *storage.SQLiteStore
	ledger   string // the store's file
	unitDB   *sql.DB
	log      *replayLog
	sessions replaySessions
	loop     *voice.Loop
	output   *audio.Output // the voice's speaker
	room     *audio.Output // the loopback's playback
	capture  *replayCapture
	loopback replayLoopback
	unwatch  func()
	// voice is the voice as the report's header names it.
	voice string
	// logf writes the rig's log lines to the replay's redacted output.
	logf func(string, ...any)
	// replyDue is replayDeps.replyDue.
	replyDue func(ctx context.Context, reply *corpusReply) error
}

// replayRigConfig is what a rig is built from. logger, live and logf write
// to the replay's redacted output: logger the warnings of the rig's clients,
// live the live transcription's callback and socket lines, open and close
// included, and logf the rig's own lines.
type replayRigConfig struct {
	store   interface{ Get() config.Config }
	engine  string
	card    string
	scratch string
	dbPath  string
	deps    *replayDeps
	logger  *slog.Logger
	live    *slog.Logger
	log     *replayLog
	logf    func(string, ...any)
}

// newReplayRig builds the rig. The loopback's playback opens at the first
// room audio, and its capture at once, so the live transcription connects
// before the first session plays.
func newReplayRig(ctx context.Context, rc *replayRigConfig) (_ *replayRig, err error) {
	cfg := rc.store.Get()
	ledger := filepath.Join(rc.scratch, "ledger.db")
	store, err := storage.NewSQLiteStore(ledger)
	if err != nil {
		return nil, fmt.Errorf("open a scratch ledger: %w", err)
	}
	r := &replayRig{store: store, ledger: ledger, log: rc.log, loopback: rc.deps.loopback, logf: rc.logf, replyDue: rc.deps.replyDue}
	defer func() {
		if err != nil {
			r.close()
			r.closeLedger()
		}
	}()
	// Each entry the log keeps names the recorder session that played then.
	rc.log.recording = r.sessions.playing
	functionStore := &replayStore{SQLiteStore: store}
	if db, err := openUnitDatabase(rc.dbPath); err != nil {
		functionStore.unitErr = err
	} else {
		r.unitDB = db
		unit := storage.NewReadOnly(db)
		functionStore.unit = &unit
	}
	var records tools.Records
	var projects []string
	if client := unitDispatch(&cfg, rc.logger); client != nil {
		recorded := recordedRecords{next: client, log: rc.log}
		records = recorded
		// The unit reads the project keys at its start, long before a meeting.
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		keys, err := recorded.Projects(readCtx)
		cancel()
		if err != nil {
			rc.logger.Warn("voice replay: Dispatch's project keys could not be read; the replayed transcript's keyterms hold none", "error", err)
		}
		projects = keys
	}
	r.output = audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return &pacedSilence{rate: replaySpeakerRate}, replaySpeakerRate, nil
	}})
	r.unwatch = watchSpeech(r.output, rc.log)
	gate := newCaptureGate(nil, nil, nil)
	functions, err := replayFunctions(&cfg, rc.log, records, functionStore, replayState{gate: gate, engine: rc.engine}, rc.logf)
	if err != nil {
		return nil, err
	}
	live, name, err := replayVoice(&cfg, rc.engine, rc.deps.voice)
	if err != nil {
		return nil, err
	}
	r.voice = name
	logged := newLoggedVoice(live, rc.log)
	// The tap paces the room's audio in 20 ms frames on the wall clock, as
	// the loop times its exchanges: the replay plays the room in real time
	// (wallClock), and captures it as the unit does, so both run at its pace.
	tap := voice.NewTap()
	r.loop = voice.NewLoop(&voice.LoopConfig{
		Voice:    func() (voice.Voice, error) { return logged, nil },
		Enabled:  func() bool { return true },
		Tools:    loggedTools{Tools: functions, log: rc.log},
		Recorder: store,
		Tap:      tap,
		Output:   r.output,
		Detector: transcript.New(cfg.Voice.WakePhrases),
		Red:      r.sessions.recording,
		Timing:   replayTiming(voiceTiming(rc.logger), rc.log),
		Notice:   dryNotice(rc.log),
		// The loop's lines go to the replay's redacted output.
		Logf: rc.logf,
	})
	// The sessions hand the loop each start and end, and each result the
	// transcript takes, in their order, as the session manager's stream does.
	r.sessions.tell(r.loop)
	r.room = audio.NewOutput(audio.OutputConfig{Device: rc.card, Open: r.loopback.Playback})
	keeper := &transcriptKeeper{store: store, log: rc.log, sessions: &r.sessions, logf: rc.logf}
	if r.capture, err = startReplayCapture(ctx, rc.store, gate, r.loopback, rc.card, tap, keeper, r.loop, projects, rc.scratch, rc.logf, rc.live); err != nil {
		return nil, err
	}
	return r, nil
}

// closeLedger closes the run's scratch ledger, which holds the meeting's
// words, and erases what SQLite removes itself as it closes: its write-ahead
// log and its shared memory, which SQLite unlinks plainly, are overwritten
// with zeros through descriptors opened before the close (erase.Zero). What
// stays in the scratch folder, the ledger itself among it, removeScratch
// erases.
func (r *replayRig) closeLedger() {
	var held []*os.File
	for _, name := range []string{r.ledger + "-wal", r.ledger + "-shm"} {
		if f, err := os.OpenFile(name, os.O_RDWR, 0); err == nil {
			held = append(held, f)
		}
	}
	if err := r.store.Close(); err != nil {
		r.logf("close the scratch ledger: %v", err)
	}
	for _, f := range held {
		if err := erase.Zero(f); err != nil {
			r.logf("erase the scratch ledger's %s: %v", filepath.Base(f.Name()), err)
		}
		_ = f.Close()
	}
}

// replayVoice is the voice engine names, built from cfg as the unit builds
// it, or the one override, a test's, gives for it; and the voice as the
// report names it, with its models.
func replayVoice(cfg *config.Config, engine string, override func(string, *config.Config) voice.Voice) (voice.Voice, string, error) {
	var name string
	switch engine {
	case config.VoiceEngineGPTLive:
		name = fmt.Sprintf("gptlive: GPT-Live %s, handing its turns to %s at reasoning effort %s, service tier %s", cfg.Voice.GPTLive.Model, cfg.Voice.BackendModel,
			cmp.Or(cfg.Voice.GPTLive.ReasoningEffort, gptlive.DefaultReasoningEffort), cmp.Or(cfg.Voice.GPTLive.ServiceTier, gptlive.DefaultServiceTier))
	case config.VoiceEngineDGAgent:
		name = fmt.Sprintf("dgagent: Deepgram's Voice Agent, thinking with %s", cmp.Or(cfg.Voice.DGAgent.ThinkModel, dgagent.DefaultThinkModel))
	default:
		return nil, "", fmt.Errorf("--engine %q is no voice the loop runs; give %s or %s", engine, config.VoiceEngineGPTLive, config.VoiceEngineDGAgent)
	}
	if override != nil {
		return override(engine, cfg), name + " (replaced by a test's voice)", nil
	}
	if engine == config.VoiceEngineGPTLive {
		v, err := newVoiceB(cfg)
		return v, name, err
	}
	v, err := newVoiceC(cfg)
	return v, name, err
}

// replayFunctions is the voice's function set in a replay, built as the
// unit builds it (voiceFunctions), its reads live and its acts dry: Dispatch
// writes through dryWriter, and Envoy through dryAgents, which reads the
// registry and sends nothing. With no Dispatch client it declares no
// Dispatch reads or writes, and with no voice.envoy_url no agents, as
// the unit does. A write's failure to update its record is logged through
// logf, the replay's redacted output (nil: as the unit logs).
func replayFunctions(cfg *config.Config, log *replayLog, records tools.Records, store tools.Store, state tools.StateReader, logf func(string, ...any)) (*tools.Set, error) {
	c := &tools.Config{Store: store, State: state, Logf: logf}
	if records != nil {
		c.Records, c.Writer = records, dryWriter{log: log}
	}
	if cfg.Voice.EnvoyURL != "" {
		agents, err := newDryAgents(cfg.Voice.EnvoyURL, log)
		if err != nil {
			return nil, err
		}
		c.Agents = agents
	}
	held := fixedConfig(*cfg)
	summaries := newSummarizers(summaryClients(&held), nil)
	summaries.apply(cfg)
	c.Summarize = summarizeWith(summaries)
	return tools.New(c), nil
}

// fixedConfig is the replay's config, which no settings change moves.
type fixedConfig config.Config

func (c *fixedConfig) Get() config.Config { return config.Config(*c) }

// replayState is wispr_state's reader in a replay: the replay's capture,
// the light it has none of, and the engine it runs.
type replayState struct {
	gate   *captureGate
	engine string
}

// capturingMic is the loopback's capture, which the capture loop holds open.
type capturingMic struct{}

func (capturingMic) IsOpen() bool { return true }

func (s replayState) State() tools.WisprState {
	return tools.WisprState{Capture: s.gate.captureState(capturingMic{}), Light: "unavailable", Engine: s.engine}
}

// close stops the capture, then the voice, then the outputs, and notes last
// what the speaker played. The ledger stays open for the report.
func (r *replayRig) close() {
	if r.capture != nil {
		r.capture.close()
	}
	if r.loop != nil {
		r.loop.Close()
	}
	for _, out := range []*audio.Output{r.room, r.output} {
		if out != nil {
			_ = out.Close()
		}
	}
	if r.output != nil {
		r.output.FlushSpeech()
	}
	if r.unwatch != nil {
		r.unwatch()
	}
	if r.unitDB != nil {
		_ = r.unitDB.Close()
	}
}

// roomWriter writes the room's audio, mono PCM16 at rate, to a playback of
// the loopback's output, waiting while its input is full.
type roomWriter struct {
	ctx  context.Context
	pb   *audio.Playback
	rate int
}

func (w roomWriter) Write(p []byte) (int, error) {
	if err := w.pb.WriteAll(w.ctx, p, audio.AudioFormat{SampleRate: w.rate, Channels: 1, Encoding: audio.EncodingPCM16}); err != nil {
		return 0, err
	}
	return len(p), nil
}

// play plays one session as its own recorder session: a row of the ledger,
// active while it plays, its start told to the loop before its audio plays,
// its replies delivered at their times, and its end, once its audio has
// played to the plan's end, told to the loop, as the session manager's
// stream tells them. It returns how long the room's audio played.
func (r *replayRig) play(ctx context.Context, clock replayClock, session *replaySession, plan *replayPlan, room *roomAudio, from time.Duration, replies []corpusReply) (time.Duration, error) {
	plan.start = clock.Now()
	started := session.startedAt
	if started.IsZero() {
		started = room.startedAt
	}
	if err := r.store.CreateSession(session.ID, plan.wall(started)); err != nil {
		return 0, err
	}
	r.sessions.begin(session.ID)
	var delivering sync.WaitGroup
	for i := range replies {
		reply := &replies[i]
		at := plan.wall(reply.At)
		switch {
		case at.Before(plan.start):
			r.log.replied(&replyEntry{Reply: *reply, Why: "not delivered: it arrived before the played stretch of its session began"})
			continue
		case !at.Before(plan.start.Add(plan.end())):
			r.log.replied(&replyEntry{Reply: *reply, Why: "not delivered: it arrived after its session's tail ended"})
			continue
		}
		delivering.Go(func() {
			if clock.Sleep(ctx, at.Sub(clock.Now())) != nil {
				r.log.replied(&replyEntry{Reply: *reply, Why: "not delivered: the replay stopped before it arrived"})
				return
			}
			if r.replyDue != nil && r.replyDue(ctx, reply) != nil {
				r.log.replied(&replyEntry{Reply: *reply, Why: "not delivered: the replay stopped before it arrived"})
				return
			}
			r.deliverReply(ctx, reply, clock.Now())
		})
	}
	pb := r.room.Begin(replayRoomInput, nil)
	played, err := room.feed(ctx, clock, roomWriter{ctx: ctx, pb: pb, rate: room.rate}, from, plan.end(), plan.start)
	if err == nil {
		_ = pb.Drain(ctx)
	}
	delivering.Wait()
	plan.stopped(played)
	r.sessions.end(session.ID, func() {
		if err := r.store.EndSession(session.ID, time.Now(), "", ""); err != nil {
			r.logf("the scratch ledger did not end session %s: %v", session.ID, err)
		}
	})
	if err == nil {
		err = ctx.Err()
	}
	return played, err
}

// deliverReply hands a recorded reply that arrived at arrived to the loop,
// as Envoy delivers a message to the Pi's session: from its sender, with no
// in_reply_to, so the loop holds it as any message during an active
// recorder session. A reply the loop refuses comes again a second later, as
// Envoy redelivers it.
func (r *replayRig) deliverReply(ctx context.Context, reply *corpusReply, arrived time.Time) {
	entry := replyEntry{Reply: *reply, At: arrived, EventID: "replay-reply-" + uuid.NewString()}
	message := &envoy.Message{EventID: entry.EventID, SourceSession: reply.From, Text: reply.Text, IssuedAt: arrived}
	var err error
	for range 5 {
		if err = r.loop.Deliver(ctx, message); err == nil || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
	entry.Delivered = err == nil
	if err != nil {
		entry.Why = "the loop refused it: " + err.Error()
	} else if item, found, err := r.store.VoiceReplyByEvent(entry.EventID); err == nil && found {
		// Held as the voice record calls a result held, for the seed,
		// wispr_state and the page alike.
		entry.Held = storage.HeldResult(&item)
	}
	r.log.replied(&entry)
}

// replayRecord is what the ledger's voice record held at the replay's end:
// every write row, whose function names a dry write, and every heard row,
// what the room said in each exchange, as the loop wrote it at the
// exchange's end.
type replayRecord struct {
	writes []storage.VoiceItem
	heard  []storage.VoiceItem
}

func (r *replayRig) readRecord(sessions []*replaySession) (*replayRecord, error) {
	record := &replayRecord{}
	for _, s := range sessions {
		items, err := r.store.VoiceItems(s.ID)
		if err != nil {
			return nil, err
		}
		for i := range items {
			switch items[i].Kind {
			case "write":
				record.writes = append(record.writes, items[i])
			case "heard":
				record.heard = append(record.heard, items[i])
			}
		}
	}
	return record, nil
}

// heardIn is what the room said in exchange n of session, as the voice
// record holds it; "" when it holds none (a wake with no word after it).
func (r *replayRecord) heardIn(session string, n int) string {
	var parts []string
	for i := range r.heard {
		if h := &r.heard[i]; h.SessionID == session && h.Exchange == n {
			parts = append(parts, h.Text)
		}
	}
	return strings.Join(parts, " / ")
}

// replaySessions are the recorder sessions a replay plays, told to the loop
// as the session manager's stream of meeting facts tells it: each start and
// end (Apply), and each result the replay's transcript takes, placed in the
// session that plays then (heard), in the order they happen.
type replaySessions struct {
	// order holds each hand-off to the loop in the order the sessions and
	// the results come; the loop may read the sessions (recording) while it
	// takes one, so mu is never held across it.
	order   sync.Mutex
	mu      sync.Mutex
	current string
	// last is the session that plays, or that played last: the voice's
	// work after a session's end belongs to it.
	last   string
	starts uint64
	loop   meetingVoice
}

// meetingVoice is the loop as the session manager's stream reaches it.
type meetingVoice interface {
	Heard(t *voice.Transcript)
	Apply(f any)
}

// tell makes loop the voice the sessions and results are told to.
func (s *replaySessions) tell(loop meetingVoice) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loop = loop
}

// begin makes id the session that records, and tells the loop it started,
// on the wall clock the loop reads.
func (s *replaySessions) begin(id string) {
	s.order.Lock()
	defer s.order.Unlock()
	s.mu.Lock()
	s.current, s.last = id, id
	s.starts++
	started := meeting.Started{Session: id, Seq: s.starts, SettledAt: time.Now()}
	loop := s.loop
	s.mu.Unlock()
	if loop != nil {
		loop.Apply(started)
	}
}

// end ends id's meeting, then saves its end (save), then tells the loop it
// ended and that no word goes to it any more, in that order, as the session
// manager does.
func (s *replaySessions) end(id string, save func()) {
	s.order.Lock()
	defer s.order.Unlock()
	s.mu.Lock()
	s.current = ""
	loop := s.loop
	s.mu.Unlock()
	save()
	if loop != nil {
		loop.Apply(meeting.Ended{Session: id})
		loop.Apply(meeting.Closed{Session: id})
	}
}

// heard takes a result of the live transcription: keep keeps it in the
// session that plays ("" between sessions, where no session keeps it), and
// the loop hears it with every word placed there, with the carry the
// transcript callback gave it. Between sessions no meeting stores its words,
// and the loop keeps none of them.
func (s *replaySessions) heard(mr *api.MessageResponse, carry any, keep func(id string)) {
	s.order.Lock()
	defer s.order.Unlock()
	s.mu.Lock()
	id, loop := s.current, s.loop
	s.mu.Unlock()
	keep(id)
	if loop == nil {
		return
	}
	owner := meeting.Owner{Kind: meeting.Decided, Session: id}
	if t := heardTranscript(mr, &meeting.Placement{Meeting: owner, Before: owner, After: owner}, carry); t != nil {
		loop.Heard(t)
	}
}

// playing is the recorder session that plays, or that played last; "" before
// any played.
func (s *replaySessions) playing() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

func (s *replaySessions) settled() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current
}

func (s *replaySessions) recording() bool { return s.settled() != "" }
