package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	stdlog "log"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/concierge"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/logging"
	"github.com/sjawhar/ghost-wispr/internal/server"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	voicetts "github.com/sjawhar/ghost-wispr/internal/voice/tts"
)

// replayRouteWait bounds how long a recorded reply waits for the question it
// answers to be keyed by its event in the ledger (questionFor's pending): the
// Concierge rekeys a task just after its send returns.
const replayRouteWait = 5 * time.Second

// replayRig is everything the Pi runs for a meeting, built the way the unit
// builds it, apart from the microphone and Envoy sends: the real Supervisor
// through startVoice, with the voice the config names (replayVoiceOf) and
// the room-audio tap a session's recording plays into, the real speaker
// output over a device that plays nothing in real time, and the real
// Concierge on a scratch ledger, its Dispatch the real one with every call
// kept and its Envoy dry. The sessions it plays are rows of the scratch
// ledger, as the session manager keeps them.
type replayRig struct {
	store     *storage.SQLiteStore
	log       *replayLog
	logger    *slog.Logger
	conc      *concierge.Concierge
	lazy      *lazyConcierge
	link      voiceLink
	hooks     conciergeHooks
	sessions  replaySessions
	output    *audio.Output
	speaker   *taggingSpeaker
	tap       *voice.Tap
	stopWatch context.CancelFunc
	watching  chan struct{}
	// deliver is the Envoy session's Deliver as main builds it.
	deliver func(context.Context, *envoy.Message) error

	// current is the session that plays, its plan and its joined agents,
	// for the Concierge's joined hook (joinedNow).
	mu     sync.Mutex
	clock  replayClock
	plan   *replayPlan
	joined []server.JoinedAgent
}

// newReplayRig builds the rig on cfg, with its scratch ledger in scratch;
// deps.generator, when set, is the Concierge's model in place of the
// config's (a test's). With no concierge.envoy_url, the Concierge gets no
// agents, as the unit's gets none: asking an agent fails as it would there.
// The Supervisor's and the voice's diagnostics go to diagnostics, the
// command's redacted stderr, never the process's own log.
func newReplayRig(ctx context.Context, cfg *config.Config, scratch string, deps *replayDeps, logger *slog.Logger, diagnostics io.Writer, log *replayLog) (*replayRig, error) {
	store, err := storage.NewSQLiteStore(filepath.Join(scratch, "ledger.db"))
	if err != nil {
		return nil, fmt.Errorf("open a scratch ledger: %w", err)
	}
	r := &replayRig{store: store, log: log, logger: logger, clock: wallClock{}, tap: voice.NewTap()}
	// Each entry the log keeps names the recorder session that played then.
	log.recording = r.sessions.playing
	played, err := replayVoiceOf(ctx, cfg, log, logging.New(diagnostics, slog.LevelInfo))
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	conf, err := conciergeConfig(ctx, cfg, store, logger, nil, r.joinedNow)
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	if deps.generator != nil {
		conf.Generator = deps.generator
	}
	var projects projectKeys
	if conf.Records != nil {
		conf.Records = recordedRecords{next: conf.Records, log: log}
		// The unit reads the project keys at its start, long before a meeting.
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		keys, err := conf.Records.Projects(readCtx)
		cancel()
		if err != nil {
			logger.Warn("voice replay: Dispatch's project keys could not be read; spoken keys are not written as keys", "error", err)
		}
		projects.set(keys)
	}
	var agents *dryAgents
	if cfg.Concierge.EnvoyURL != "" {
		if agents, err = newDryAgents(cfg.Concierge.EnvoyURL, log); err != nil {
			_ = store.Close()
			return nil, err
		}
	}
	r.conc, err = concierge.New(conf)
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	if agents != nil {
		r.conc.SetAgents(agents)
	}
	r.deliver = deliverTo(nil, r.conc)
	r.lazy = newLazyConcierge(func() (*concierge.Concierge, func(context.Context), error) {
		return r.conc, func(ctx context.Context) { _ = r.conc.StopWithin(ctx) }, nil
	}, r.hooks.follow, logger)
	if _, err := r.lazy.start(); err != nil {
		r.conc.Stop()
		_ = store.Close()
		return nil, err
	}
	wireVoiceSessionHooks(&r.sessions, &r.hooks, &r.link)
	r.output = audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return pacedSilence{rate: replaySpeakerRate}, replaySpeakerRate, nil
	}})
	r.speaker = newTaggingSpeaker(r.output, log)
	watchCtx, stopWatch := context.WithCancel(context.Background())
	r.stopWatch, r.watching = stopWatch, make(chan struct{})
	go func() {
		defer close(r.watching)
		r.speaker.watch(watchCtx)
	}()
	if err := startVoice(withConciergeHooks(&voiceDeps{
		output:      r.output,
		speaker:     r.speaker,
		tap:         r.tap,
		concierge:   heardConcierge{Concierge: r.lazy, log: log},
		link:        &r.link,
		voices:      func() (voice.Voice, error) { return played, nil },
		enabled:     func() bool { return true },
		wakePhrases: cfg.Voice.WakePhrases,
		session:     r.sessions.settled,
		mark:        r.sessions.mark,
		ofStart:     r.sessions.ofStart,
		meeting:     r.sessions.meeting,
		red:         r.sessions.recording,
		logf:        stdlog.New(diagnostics, "", stdlog.LstdFlags).Printf,
	}, projects.Get, store, logger)); err != nil {
		r.close()
		return nil, err
	}
	return r, nil
}

// heardConcierge is the Concierge as the replay's Supervisor reaches it: it
// keeps each held answer the Supervisor reports heard (Spoken), the one its
// speech played to its end, before the Concierge records it.
type heardConcierge struct {
	voice.Concierge
	log *replayLog
}

func (c heardConcierge) Spoken(ctx context.Context, taskID string) error {
	c.log.heardHeldAnswer(heardHeld{At: time.Now(), Task: taskID})
	return c.Concierge.Spoken(ctx, taskID)
}

// replayVoiceOf is the voice a replay plays through: the one voice.engine
// names. Voice B or C is the real one, built as the unit builds it
// (voiceSource) and signed in as its provider signs in, its sessions kept
// (drivenVoice); voice A is the real voice over the replay's silent engine,
// which calls no text-to-speech provider. Voice B or C writes its
// diagnostics to logger.
func replayVoiceOf(ctx context.Context, cfg *config.Config, log *replayLog, logger *slog.Logger) (voice.Voice, error) {
	if cfg.Voice.Engine == config.VoiceEngineTTS {
		return replayVoice{Voice: voicetts.New(&silentEngine{log: log}), log: log}, nil
	}
	source := voiceSource{logger: logger}
	source.apply(ctx, cfg)
	built, err := source.Voice()
	if err != nil {
		return nil, err
	}
	return drivenVoice{Voice: built, log: log}, nil
}

// close stops the voice, then the Concierge, waiting for its work, then the
// speaker output, and notes last what the speaker played. The ledger stays
// open for the report.
func (r *replayRig) close() {
	r.link.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r.lazy.Stop(ctx)
	_ = r.output.Close()
	r.stopWatch()
	<-r.watching
}

// joinedNow is the Concierge's joined hook: the agents of the session that
// plays whose join time, on the recording's clock, has passed on the
// playback's.
func (r *replayRig) joinedNow() []concierge.JoinedAgent {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.plan == nil {
		return nil
	}
	return joinedAt(r.plan, r.joined, r.clock.Now())
}

// joinedAt is the agents of joined whose join time, mapped through plan, is
// at or before now: each joins at its time and stays to the session's end,
// as the unit's roster keeps no record of a leave an export could give.
func joinedAt(plan *replayPlan, joined []server.JoinedAgent, now time.Time) []concierge.JoinedAgent {
	var agents []concierge.JoinedAgent
	for _, a := range joined {
		if !now.Before(plan.wall(a.JoinedAt)) {
			agents = append(agents, concierge.JoinedAgent{SessionID: a.Agent, Title: a.Title, IssueKey: a.IssueKey})
		}
	}
	return agents
}

// play plays one session as its own recorder session: a row of the ledger,
// active while it plays, its start told to the voice before the first
// segment, and its end, after the tail and the replies it delivers, to the
// Concierge and the voice, as the session manager's hooks do. Its recording,
// when it has one, plays into the tap while its segments play, the tap's
// ring emptied first: no audio of another session is the voice's. It
// returns how many segments played, and the stretch of the recording that
// played.
func (r *replayRig) play(ctx context.Context, clock replayClock, session *replaySession, plan *replayPlan) (int, [2]time.Duration, error) {
	startedAt := clock.Now()
	if len(session.Segments) > 0 {
		// The recording began as long before the first segment as on the day.
		startedAt = startedAt.Add(-seconds(session.Segments[0].StartTime))
	}
	if err := r.store.CreateSession(session.ID, startedAt); err != nil {
		return 0, [2]time.Duration{}, err
	}
	r.mu.Lock()
	r.clock, r.plan, r.joined = clock, plan, session.Joined
	r.mu.Unlock()
	if session.audio != nil {
		r.tap.SetRate(session.audio.rate)
	}
	r.tap.Reset()
	r.sessions.begin(session.ID)
	stage := &rigStage{ctx: ctx, rig: r, session: session.ID, audio: session.audio, plan: plan, clock: clock}
	err := plan.play(ctx, clock, stage)
	stage.stopFeed()
	if err == nil && stage.feedErr != nil {
		err = fmt.Errorf("its recording stopped playing: %w", stage.feedErr)
	}
	stage.replies.Wait()
	r.sessions.end(session.ID, func() {
		if err := r.store.EndSession(session.ID, time.Now(), "", ""); err != nil {
			r.logger.Warn("voice replay: the scratch ledger did not end a session", "session", session.ID, "error", err)
		}
	})
	r.mu.Lock()
	r.plan, r.joined = nil, nil
	r.mu.Unlock()
	return stage.played, stage.fed, err
}

// rigStage is the rig as one session's playback drives it.
type rigStage struct {
	ctx     context.Context
	rig     *replayRig
	session string
	played  int
	replies sync.WaitGroup

	// audio is the session's recording, which plays into the tap on clock
	// from the playback's start (started) until stopFeed; fed is the
	// stretch of it that played, and feedErr why it stopped early.
	audio   *roomAudio
	plan    *replayPlan
	clock   replayClock
	cancel  context.CancelFunc
	feeding chan struct{}
	fed     [2]time.Duration
	feedErr error
}

// started plays the session's recording into the tap, in step with the
// segments, from the playback's start, as the microphone writes it. It
// returns once the recording's buffers from before the first result are in
// the tap's ring, as a running unit's are when its first result comes: the
// playback gives that result only then, so a wake in it opens the tap on a
// full ring and takes only its wake lead of it, never those buffers as live
// audio.
func (s *rigStage) started(start time.Time) {
	first, ok := s.plan.first()
	if s.audio == nil || !ok {
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.cancel, s.feeding = cancel, make(chan struct{})
	filled := make(chan struct{})
	go func() {
		defer close(s.feeding)
		from, to, err := s.audio.feed(ctx, s.clock, s.rig.tap, first, start, s.plan.end(), func() { close(filled) })
		s.fed, s.feedErr = [2]time.Duration{from, to}, err
	}()
	<-filled
}

// stopFeed stops the recording's playback, and waits for it to stop.
func (s *rigStage) stopFeed() {
	if s.cancel == nil {
		return
	}
	s.cancel()
	<-s.feeding
}

// hear hands a result to the voice, as the transcript reader does. A final
// is first written to the ledger, as the session manager keeps it, so a
// later read of the transcript sees what was said so far and nothing later;
// an interim is kept nowhere.
func (s *rigStage) hear(seg *transcribe.Segment, t *voice.Transcript) {
	if t.IsFinal {
		if err := s.rig.store.AppendSegment(s.session, transcribe.Segment{Speaker: seg.Speaker, Text: seg.Text, StartTime: seg.StartTime, EndTime: seg.EndTime, Timestamp: t.At}); err != nil {
			s.rig.logger.Warn("voice replay: the scratch ledger did not keep a segment", "error", err)
		}
		s.rig.log.heard(&playedSegment{At: t.At, Session: s.session, Speaker: seg.Speaker, Text: seg.Text})
		s.played++
	}
	s.rig.link.OnTranscript(t)
}

// reply delivers a recorded reply apart from the playback, as Envoy delivers
// one apart from the room's words, so a wait for its question or a redelivery
// holds no segment back.
func (s *rigStage) reply(r *corpusReply) {
	arrived := time.Now()
	s.replies.Add(1)
	go func() {
		defer s.replies.Done()
		s.rig.deliverReply(s.ctx, s.session, r, arrived)
	}()
}

// deliverReply hands a recorded reply that arrived at arrived to the
// Concierge, as Envoy delivers one, in reply to the replayed question it
// answers (routeReply). A reply the Concierge answers nak, because its
// question is still being sent, comes again a second later, as Envoy
// redelivers it.
func (r *replayRig) deliverReply(ctx context.Context, session string, reply *corpusReply, arrived time.Time) {
	entry := replyEntry{Reply: *reply, At: arrived}
	route := r.routeReply(ctx, session, reply, arrived)
	if route.how == "" {
		entry.Why = "not delivered: " + route.why
		r.log.replied(&entry)
		return
	}
	entry.Task, entry.AsFrom, entry.How = route.send.EventID, route.send.Target, route.how
	message := &envoy.Message{EventID: "replay-reply-" + uuid.NewString(), SourceSession: route.send.Target, InReplyTo: route.send.EventID, Text: reply.Text, IssuedAt: arrived}
	var err error
	for range 5 {
		if err = r.deliver(ctx, message); err == nil || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
	entry.Delivered = err == nil
	if err != nil {
		entry.Why = "the Concierge refused it: " + err.Error()
	}
	r.log.replied(&entry)
}

// replyRoute is the replayed question a recorded reply answers: its dry send
// and how it was found; or, with no how, why there is none. pending says a
// question sent before the reply still waits for its task to be keyed by its
// event, so no route is chosen yet.
type replyRoute struct {
	send     envoySend
	how, why string
	pending  bool
}

// routeReply finds the question reply answers, as of at, once every question
// of the session sent before it is keyed in the ledger by its event: the dry
// send is logged before the Concierge rekeys its task, and an older question
// to the same sender must not take a newer one's reply in that window. It
// waits up to replayRouteWait; a question still unkeyed then leaves the reply
// with no route.
func (r *replayRig) routeReply(ctx context.Context, session string, reply *corpusReply, at time.Time) replyRoute {
	deadline := time.Now().Add(replayRouteWait)
	for {
		route := r.questionFor(session, reply, at)
		if !route.pending {
			return route
		}
		if !time.Now().Before(deadline) {
			route.why = fmt.Sprintf("a question sent before it was not keyed in the ledger by its Envoy event within %v, so which question it answers is unknown", replayRouteWait)
			return route
		}
		select {
		case <-ctx.Done():
			route.why = "the replay stopped while a question sent before it waited to be keyed by its Envoy event"
			return route
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// questionFor is the replayed question a recorded reply answers, of the dry
// questions (sends that ask a reply; a notice is none) asked before at whose
// event keys a task of the session in the ledger: the newest that went to
// the reply's sender and whose task names the reply's issue; else, when
// exactly one went to its sender, that one; else the newest whose task names
// the reply's issue, when all such went to one session. Two or more of the
// second rank, or of the third to two sessions, are ambiguous: the reply
// goes nowhere. A question matched by its issue alone is delivered as from
// the session it went to: the Concierge drops a reply from a session its
// question did not go to. While a question sent before at is not keyed yet,
// no route is chosen (pending): it may be the one the reply answers. One that
// another recorder session sent cannot be, as its task is that session's. A
// request to reply again (in reply to an agent's message) is keyed by no task
// of its own.
func (r *replayRig) questionFor(session string, reply *corpusReply, at time.Time) replyRoute {
	type asked struct {
		send envoySend
		task storage.VoiceTask
	}
	var questions []*asked
	sends := r.log.sendsBefore(at)
	for i := range sends {
		send := &sends[i]
		if send.Reply == envoy.ReplyNone {
			continue
		}
		task, err := r.store.VoiceTask(send.EventID)
		if errors.Is(err, sql.ErrNoRows) {
			if send.InReplyTo == "" && (send.Recording == session || send.Recording == "") {
				return replyRoute{pending: true}
			}
			continue
		}
		if err != nil || task.SessionID != session {
			continue
		}
		questions = append(questions, &asked{*send, task})
	}
	issue := strings.ToUpper(strings.TrimSpace(reply.Issue))
	var toSender, aboutIssue []*asked
	for _, q := range questions {
		if q.send.Target == reply.From {
			toSender = append(toSender, q)
		}
		if issue != "" && q.task.IssueKey == issue {
			aboutIssue = append(aboutIssue, q)
		}
	}
	for i := len(toSender) - 1; i >= 0; i-- {
		if issue != "" && toSender[i].task.IssueKey == issue {
			return replyRoute{send: toSender[i].send, how: "sender and issue"}
		}
	}
	switch len(toSender) {
	case 0:
	case 1:
		return replyRoute{send: toSender[0].send, how: "sender"}
	default:
		return replyRoute{why: fmt.Sprintf("ambiguous: %d replayed questions went to %s, none about %s", len(toSender), reply.From, reply.Issue)}
	}
	if len(aboutIssue) > 0 {
		newest := aboutIssue[len(aboutIssue)-1]
		for _, q := range aboutIssue {
			if q.send.Target != newest.send.Target {
				return replyRoute{why: fmt.Sprintf("ambiguous: replayed questions about %s went to %s and %s", reply.Issue, q.send.Target, newest.send.Target)}
			}
		}
		return replyRoute{send: newest.send, how: "issue"}
	}
	return replyRoute{why: fmt.Sprintf("no replayed question went to %s or asked about %s before it arrived", reply.From, reply.Issue)}
}

// replaySessions are the recorder sessions a replay plays, as the session
// manager reports them to the voice and the Concierge.
type replaySessions struct {
	mu      sync.Mutex
	current string
	// last is the session that plays, or that played last: the Concierge's
	// work after a session's end, its notices included, belongs to it.
	last    string
	meetCtx context.Context
	cancel  context.CancelFunc
	starts  uint64
	ids     map[uint64]string
	started func(sessionID string, seq uint64)
	ended   func(sessionID string)
}

func (s *replaySessions) SetSessionStartedHook(hook func(string, uint64)) { s.started = hook }
func (s *replaySessions) SetSessionEndedHook(hook func(string))           { s.ended = hook }

// begin makes id the session that records, and tells the voice it started.
func (s *replaySessions) begin(id string) {
	s.mu.Lock()
	s.current, s.last = id, id
	s.meetCtx, s.cancel = context.WithCancel(context.Background())
	s.starts++
	if s.ids == nil {
		s.ids = map[uint64]string{}
	}
	s.ids[s.starts] = id
	seq := s.starts
	s.mu.Unlock()
	if s.started != nil {
		s.started(id, seq)
	}
}

// end ends id's meeting, then saves its end (save), then tells the Concierge
// and the voice, in that order, as the session manager does.
func (s *replaySessions) end(id string, save func()) {
	s.mu.Lock()
	if s.cancel != nil {
		s.cancel()
	}
	s.current, s.meetCtx, s.cancel = "", nil, nil
	s.mu.Unlock()
	save()
	if s.ended != nil {
		s.ended(id)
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

func (s *replaySessions) mark() (string, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current, s.starts
}

func (s *replaySessions) ofStart(seq uint64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ids[seq]
}

func (s *replaySessions) recording() bool { return s.settled() != "" }

// endedMeetingContext is the meeting of a session that does not record.
var endedMeetingContext = func() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}()

// meeting is the meeting context of session id: live while it records, and
// done once it ended, and for any other id.
func (s *replaySessions) meeting(id string) context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == "" || id != s.current || s.meetCtx == nil {
		return endedMeetingContext
	}
	return s.meetCtx
}
