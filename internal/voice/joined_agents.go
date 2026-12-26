package voice

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// The two messages an agent sends the unit's Envoy session to join a meeting
// and to leave it. The whole text must be one of them, in upper case: an
// answer whose one word happens to be "join" is a held result for the room,
// as every other message from an agent is.
const (
	joinText  = "JOIN"
	leaveText = "LEAVE"
)

// DefaultJoinPointerInterval is how often a joined agent may get a pointer
// when the settings name no other span (config, voice.join_pointer_interval).
const DefaultJoinPointerInterval = 60 * time.Second

// joinLookupWait bounds the registry read that names a joining agent. The
// join is recorded whether or not the read answers: a round fills the title
// later, and Envoy must not hold its delivery on the registry.
const joinLookupWait = 5 * time.Second

// envoyCallWait bounds one call a round makes to Envoy, a registry read or
// a send. A round holds the roster's lock, which a join, a leave and a
// meeting's end wait on, and the end is work the unit's stop waits for, so
// no call of a round may hang on the network.
const envoyCallWait = 10 * time.Second

// goneAfterLastSeen is how long after an Envoy session last registered Envoy
// reports it gone, so it is when an agent that went away stopped listening.
// A page would otherwise list it for a meeting it could not hear.
const goneAfterLastSeen = time.Hour

// JoinedStore is the unit's store as the roster uses it.
type JoinedStore interface {
	AddJoinedAgent(agent, title, sessionID string, at time.Time) (bool, error)
	LeaveJoinedAgent(agent string, at time.Time) (bool, error)
	OpenJoinedAgents() ([]storage.JoinedAgent, error)
	JoinedAgentsOwedAPointer() ([]storage.JoinedAgent, error)

	BindJoinedAgent(id int64, sessionID string) error
	SetJoinedAgentTitle(id int64, title string) error
	NoteJoinedAgentPointer(id int64, toMs int64) error
	EndJoinedAgent(id int64, at time.Time, reason string, owed *storage.OwedPointer) error
	ForgetOwedPointer(id int64) error
	GetSession(id string) (storage.Session, error)
	SegmentsInRange(sessionID string, sinceMs, untilMs int64) ([]transcribe.Segment, error)
}

// JoinedEnvoy is the unit's own Envoy session as the roster uses it:
// cmd/ghost-wispr's unitAgents is one.
type JoinedEnvoy interface {
	Lookup(ctx context.Context, id string) (envoy.SessionInfo, error)
	Send(ctx context.Context, request *envoy.SendRequest) (envoy.SendResult, error)
}

// JoinedAgentsConfig wires the roster.
type JoinedAgentsConfig struct {
	Store JoinedStore
	Envoy JoinedEnvoy
	// Recording is the recorder session an agent that joins now listens to:
	// "" while none records and while an end of one is under way
	// (session.Manager.EndingSession), so a join made then waits for the
	// next. The roster drops a test session itself, by Session.TestSession.
	Recording func() string
	// PublicURL is the unit's own address, where an agent reads the lines a
	// pointer names.
	PublicURL string
	// Interval is how often a round runs, measured from a round's own
	// start; 0 is DefaultJoinPointerInterval. An agent gets at most one
	// pointer in a round, so two of its pointers can be closer than this
	// by up to a round's length.
	Interval time.Duration
	// EnvoyOpen reports whether the unit's Envoy session is open, which the
	// envoyLifetime that owns that session answers (cmd/ghost-wispr). The
	// roster keeps no second answer: a round holds its sends while the
	// session is closed, and the round after it opens carries them. nil
	// sends whenever a round comes.
	EnvoyOpen func() bool
	// Clock is the roster's time and its timer; nil uses the wall clock.
	Clock LoopTime
	Logf  func(format string, args ...any)
}

// JoinedAgents keeps the agents that joined a meeting and sends each of them
// its pointers. A pointer holds no word of the meeting: Envoy keeps a stored
// message for up to 72 hours, where a deletion on the unit cannot reach it,
// so an agent reads the lines from the unit's API, which applies deletions as
// it serves them.
type JoinedAgents struct {
	cfg JoinedAgentsConfig
	// mu holds one round, join, leave or session end at a time, so two of
	// them never send one agent two pointers of the same range, and no read
	// of a join is written back over a change made meanwhile.
	mu sync.Mutex
}

// NewJoinedAgents is the roster cfg describes. It keeps a copy of cfg, so a
// change to cfg after this call reaches no round.
func NewJoinedAgents(cfg *JoinedAgentsConfig) *JoinedAgents {
	roster := &JoinedAgents{cfg: *cfg}
	if roster.cfg.Logf == nil {
		roster.cfg.Logf = log.Printf
	}
	if roster.cfg.Clock == nil {
		roster.cfg.Clock = WallClock{}
	}
	if roster.cfg.Interval <= 0 {
		roster.cfg.Interval = DefaultJoinPointerInterval
	}
	return roster
}

// joinCommand reads text as a join or a leave, and reports false for every
// other message.
func joinCommand(text string) (string, bool) {
	switch strings.TrimSpace(text) {
	case joinText:
		return joinText, true
	case leaveText:
		return leaveText, true
	}
	return "", false
}

// deliver takes a join or a leave from agent. It is no held result: no sound
// plays, LED 2 does not flash, and the meeting record keeps no row of it.
//
// A message that names no sender session is taken and dropped, never
// refused: a person's Dispatch message names none (internal/envoy,
// dispatchText), and there is no session to join or to send a pointer to.
// A refusal would make Envoy deliver it again for ever.
func (r *JoinedAgents) deliver(ctx context.Context, command, agent string) error {
	if r == nil {
		return fmt.Errorf("voice: no roster takes %s", command)
	}
	if err := envoy.ValidSessionID(agent); err != nil {
		r.cfg.Logf("voice: %s names no Envoy session to join the meeting with: %v", command, err)
		return nil
	}
	if command == leaveText {
		return r.Leave(agent)
	}
	return r.Join(ctx, agent)
}

// Join adds agent to the roster, unless it has a join that has not ended: two
// JOINs from one agent, or one that arrives while a delivery is mid-reply,
// leave one row. It listens to the recorder session that records now, and to
// the next one that is not a test session when none does.
func (r *JoinedAgents) Join(ctx context.Context, agent string) error {
	title := r.lookupTitle(ctx, agent)
	r.mu.Lock()
	defer r.mu.Unlock()
	sessionID := r.recording()
	added, err := r.cfg.Store.AddJoinedAgent(agent, title, sessionID, r.now())
	if err != nil {
		return fmt.Errorf("voice: record the join of %s: %w", agent, err)
	}
	if added {
		r.cfg.Logf("voice: %s joined the meeting %q", agent, sessionID)
	}
	return nil
}

// Leave ends agent's join. An agent that left gets no pointer, and no last
// pointer: it asked to go, so it needs no word of the lines it did not wait
// for.
func (r *JoinedAgents) Leave(agent string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	left, err := r.cfg.Store.LeaveJoinedAgent(agent, r.now())
	if err != nil {
		return fmt.Errorf("voice: record the leave of %s: %w", agent, err)
	}
	if left {
		r.cfg.Logf("voice: %s left the meeting", agent)
	}
	return nil
}

// SessionEnded ends each join of recorder session sessionID and sends its
// last pointer. The hook runs for a test recorder session too, whose words
// never leave the unit, and the end of one ends no join.
func (r *JoinedAgents) SessionEnded(ctx context.Context, sessionID string) {
	if r == nil || sessionID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.endMeetingLocked(sessionID)
	// The end's writes go whatever Envoy does; only the send waits for the
	// unit's Envoy session, and the round after it opens carries it.
	if r.envoyOpen() {
		r.sendOwedLocked(ctx)
	}
}

// Run sends the pointers until ctx ends: a round in each interval, measured
// from the round's own start, and at most one pointer to an agent in a
// round. Two pointers to one agent can therefore be closer than an interval
// by up to a round's length (INFRA-9984's plan, "Decisions that refine the
// approved design"). An agent gets a pointer only when lines arrived, so at
// the 60 s default it spends at most 60 turns in an hour of talk.
//
// Its first round sweeps before it sends: a join whose recorder session
// ended while the unit was down, which the start's recovery has just ended
// (storage.SQLiteStore.RecoverStaleSessions), gets its last pointer and no
// pointer of a later meeting.
//
// Measuring from the start, not the end, keeps a slow round from pushing a
// line past R3's window. A round that outlasts its own interval is already
// due when it returns; the unit then waits a whole interval rather than
// running rounds back to back, because a round holds the roster's lock,
// which a join, a leave and a meeting's end each wait on.
func (r *JoinedAgents) Run(ctx context.Context) {
	for {
		due, timer := r.armRound()
		r.Round(ctx)
		select {
		case <-due:
			r.cfg.Logf("voice: a pointer round took longer than %s, so the next one waits a whole interval", r.cfg.Interval)
			due, timer = r.armRound()
		default:
		}
		select {
		case <-due:
			if ctx.Err() != nil {
				return
			}
		case <-ctx.Done():
			timer.Stop()
			return
		}
	}
}

// armRound starts the wait for the next round and gives back what ends it.
func (r *JoinedAgents) armRound() (chan struct{}, interface{ Stop() bool }) {
	due := make(chan struct{})
	return due, r.cfg.Clock.AfterFunc(r.cfg.Interval, func() { close(due) })
}

// Round is one pointer round: it ends each join whose meeting has ended or
// whose agent Envoy reports gone, binds each join that waited for a meeting,
// sends a pointer to each agent whose meeting stored lines since its last,
// and sends again each last pointer Envoy has not stored.
func (r *JoinedAgents) Round(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// The sweep writes the store alone, so it runs whether or not the unit's
	// Envoy session is open: a join whose meeting is over ends at once, and
	// its last pointer waits in the store for the session to open.
	r.sweepEndedMeetingsLocked()
	if !r.envoyOpen() {
		return
	}
	r.readAgentsLocked(ctx)
	r.bindWaitingLocked()
	r.sendPointersLocked(ctx)
	r.sendOwedLocked(ctx)
}

// sweepEndedMeetingsLocked ends each open join whose recorder session has
// ended: the end hook missed it because the unit was down, because the end
// came after the unit began to stop, or because a crash left the session open
// and the start's recovery ended it.
func (r *JoinedAgents) sweepEndedMeetingsLocked() {
	open, err := r.open()
	if err != nil {
		return
	}
	for i := range open {
		a := &open[i]
		if a.SessionID == "" {
			continue
		}
		session, err := r.cfg.Store.GetSession(a.SessionID)
		if errors.Is(err, sql.ErrNoRows) {
			// The meeting was deleted. Nothing else would ever end this
			// join, and while it stays open the agent's every later JOIN is
			// a silent success that adds no row, so it would hear nothing
			// again. It is owed no last pointer: the address would name a
			// meeting the unit no longer has. Its leave time is the clock,
			// not the meeting's end, which went with the row; no page can
			// show it either, for the same reason.
			if err := r.cfg.Store.EndJoinedAgent(a.ID, r.now(), storage.LeaveMeetingEnded, nil); err != nil {
				r.cfg.Logf("voice: end the join of %s in the deleted meeting %q: %v", a.Agent, a.SessionID, err)
				continue
			}
			r.cfg.Logf("voice: the join of %s ended: the meeting %q was deleted", a.Agent, a.SessionID)
			continue
		}
		if err != nil {
			r.cfg.Logf("voice: read the meeting %q of the joined %s: %v", a.SessionID, a.Agent, err)
			continue
		}
		if session.TestSession || session.EndedAt == nil {
			continue
		}
		r.endJoinLocked(a, session.EndedAt.UTC(), storage.LeaveMeetingEnded)
	}
}

// endMeetingLocked ends each open join of recorder session sessionID, unless
// it is a test session.
func (r *JoinedAgents) endMeetingLocked(sessionID string) {
	session, err := r.cfg.Store.GetSession(sessionID)
	if err != nil {
		r.cfg.Logf("voice: read the meeting %q that ended: %v", sessionID, err)
		return
	}
	if session.TestSession {
		return
	}
	endedAt := r.now()
	if session.EndedAt != nil {
		endedAt = session.EndedAt.UTC()
	}
	open, err := r.open()
	if err != nil {
		return
	}
	for i := range open {
		if a := &open[i]; a.SessionID == sessionID {
			r.endJoinLocked(a, endedAt, storage.LeaveMeetingEnded)
		}
	}
}

// endJoinLocked ends one join. A join that ends with its meeting is owed a
// last pointer, also when no line followed the pointer before it: the agent
// has no later pointer to tell it that it left. Its range is fixed here, so
// the refinement that replaces the meeting's lines and their times later
// cannot move it.
func (r *JoinedAgents) endJoinLocked(a *storage.JoinedAgent, at time.Time, reason string) {
	var owed *storage.OwedPointer
	if reason == storage.LeaveMeetingEnded && a.SessionID != "" {
		owed = r.lastRange(a)
	}
	if err := r.cfg.Store.EndJoinedAgent(a.ID, at, reason, owed); err != nil {
		r.cfg.Logf("voice: end the join of %s: %v", a.Agent, err)
		return
	}
	r.cfg.Logf("voice: the join of %s in the meeting %q ended: %s", a.Agent, a.SessionID, reason)
}

// lastRange is the range of a join's last pointer: the lines its meeting
// stored after the pointer before it, and the stored time of the newest of
// them. With none, the range is empty at the previous pointer's to_ms, and
// the pointer still goes.
//
// It reads to the end of the meeting's lines, with no bound of its own, and
// must: no round follows to name a line it left out, since the range is
// fixed here and sent again unchanged. The meeting can store no more lines:
// its end sealed it before the hook runs (session.Manager.endSession). A
// round's pointers leave the millisecond that runs; this one does not.
func (r *JoinedAgents) lastRange(a *storage.JoinedAgent) *storage.OwedPointer {
	owed := &storage.OwedPointer{SinceMs: a.SinceMs, ToMs: a.SinceMs}
	lines, err := r.cfg.Store.SegmentsInRange(a.SessionID, a.SinceMs, math.MaxInt64)
	if err != nil {
		r.cfg.Logf("voice: count the last lines of the meeting %q for %s: %v", a.SessionID, a.Agent, err)
		return owed
	}
	if len(lines) > 0 {
		owed.ToMs = lines[len(lines)-1].Timestamp.UnixMilli()
		owed.Lines = len(lines)
	}
	return owed
}

// readAgentsLocked asks Envoy about each joined agent: it ends the join of
// one Envoy reports gone and drops the last pointer it is owed, since no
// send can place that any more, and it writes the Envoy session title of
// each one still there, which a meeting's page lists. Envoy reports a
// session gone an hour after it last registered, which is when the agent
// stopped listening.
func (r *JoinedAgents) readAgentsLocked(ctx context.Context) {
	rows, err := r.open()
	if err != nil {
		return
	}
	owed, err := r.cfg.Store.JoinedAgentsOwedAPointer()
	if err != nil {
		r.cfg.Logf("voice: read the joins owed a last pointer: %v", err)
	}
	// A join owed a last pointer has ended, so the two sets never hold one
	// row twice: Envoy is asked about each agent once.
	for _, set := range [][]storage.JoinedAgent{rows, owed} {
		for i := range set {
			a := &set[i]
			info, err := r.lookup(ctx, a.Agent)
			if err != nil {
				r.cfg.Logf("voice: read the Envoy session of the joined %s: %v", a.Agent, err)
				continue
			}
			if info.State == envoy.StateGone {
				if a.LeftAt.IsZero() {
					r.endJoinLocked(a, r.goneAt(info), storage.LeaveSessionGone)
				}
				if a.Owed != nil {
					if err := r.cfg.Store.ForgetOwedPointer(a.ID); err != nil {
						r.cfg.Logf("voice: forget the last pointer of %s: %v", a.Agent, err)
					}
				}
				continue
			}
			if info.Title != "" && info.Title != a.Title {
				if err := r.cfg.Store.SetJoinedAgentTitle(a.ID, info.Title); err != nil {
					r.cfg.Logf("voice: name the joined %s: %v", a.Agent, err)
				}
			}
		}
	}
}

// goneAt is when an agent Envoy reports gone stopped listening.
func (r *JoinedAgents) goneAt(info envoy.SessionInfo) time.Time {
	if info.LastSeen.IsZero() {
		return r.now()
	}
	return info.LastSeen.UTC().Add(goneAfterLastSeen)
}

// bindWaitingLocked binds each join that waited for a meeting to the one
// recording now, whose lines it hears from its first pointer.
func (r *JoinedAgents) bindWaitingLocked() {
	sessionID := r.recording()
	if sessionID == "" {
		return
	}
	open, err := r.open()
	if err != nil {
		return
	}
	for i := range open {
		a := &open[i]
		if a.SessionID != "" {
			continue
		}
		if err := r.cfg.Store.BindJoinedAgent(a.ID, sessionID); err != nil {
			r.cfg.Logf("voice: bind the join of %s to the meeting %q: %v", a.Agent, sessionID, err)
			continue
		}
		r.cfg.Logf("voice: %s listens to the meeting %q", a.Agent, sessionID)
	}
}

// sendPointersLocked sends one pointer to each agent whose meeting stored
// lines after its last pointer. An agent that waits for a meeting gets none,
// so a join costs it no turn until the room speaks.
func (r *JoinedAgents) sendPointersLocked(ctx context.Context) {
	sessionID := r.recording()
	if sessionID == "" {
		return
	}
	open, err := r.open()
	if err != nil {
		return
	}
	for i := range open {
		a := &open[i]
		if a.SessionID != sessionID {
			continue
		}
		// A pointer counts no line stored in the millisecond that runs now.
		// A flush appends its segments one by one, each stamped as it is
		// written (session.Manager.flushBuffer), so two can share a
		// millisecond; to_ms is the newest line counted and the next range
		// starts above it, so a sibling written into that millisecond just
		// after the read would fall in no range at all. A millisecond that
		// has passed can gain no line, and one skipped here is named at the
		// next round, inside R3's window.
		lines, err := r.cfg.Store.SegmentsInRange(sessionID, a.SinceMs, r.now().UnixMilli()-1)
		if err != nil {
			r.cfg.Logf("voice: count the new lines of the meeting %q for %s: %v", sessionID, a.Agent, err)
			continue
		}
		if len(lines) == 0 {
			continue
		}
		p := pointer{
			agent:     a.Agent,
			sessionID: sessionID,
			since:     a.SinceMs,
			to:        lines[len(lines)-1].Timestamp.UnixMilli(),
			lines:     len(lines),
		}
		if err := r.send(ctx, p); err != nil {
			r.cfg.Logf("voice: tell %s of %d new lines: %v", a.Agent, p.lines, err)
			continue
		}
		if err := r.cfg.Store.NoteJoinedAgentPointer(a.ID, p.to); err != nil {
			r.cfg.Logf("voice: record the pointer of %s: %v", a.Agent, err)
		}
	}
}

// sendOwedLocked sends each last pointer Envoy has not stored, under the key
// it had, until Envoy stores it or reports the agent gone
// (readAgentsLocked).
// Every other pointer has one send: a later one covers a lost one, and a
// joined agent that misses one reads from its own cursor.
func (r *JoinedAgents) sendOwedLocked(ctx context.Context) {
	owed, err := r.cfg.Store.JoinedAgentsOwedAPointer()
	if err != nil {
		r.cfg.Logf("voice: read the joins owed a last pointer: %v", err)
		return
	}
	for i := range owed {
		a := &owed[i]
		if a.Owed == nil {
			continue
		}
		p := pointer{
			agent:     a.Agent,
			sessionID: a.SessionID,
			since:     a.Owed.SinceMs,
			to:        a.Owed.ToMs,
			lines:     a.Owed.Lines,
			ended:     true,
		}
		if err := r.send(ctx, p); err != nil {
			r.cfg.Logf("voice: tell %s that the meeting %q ended: %v", a.Agent, a.SessionID, err)
			continue
		}
		if err := r.cfg.Store.ForgetOwedPointer(a.ID); err != nil {
			r.cfg.Logf("voice: forget the last pointer of %s: %v", a.Agent, err)
		}
	}
}

// pointer is one message to one joined agent: a range of its meeting's lines,
// and no word of them.
type pointer struct {
	agent     string
	sessionID string
	since     int64
	to        int64
	lines     int
	ended     bool
}

// send places one pointer. Envoy stores one message for each idempotency
// key, so a pointer sent again is stored once. An answer that reports the
// agent stopped or without a receiver still stored it: the agent reads it
// from its cursor when it runs again.
func (r *JoinedAgents) send(ctx context.Context, p pointer) error {
	send, cancel := context.WithTimeout(ctx, envoyCallWait)
	defer cancel()
	_, err := r.cfg.Envoy.Send(send, &envoy.SendRequest{
		Target:         p.agent,
		Message:        r.pointerText(p),
		Reply:          envoy.ReplyNone,
		IdempotencyKey: pointerKey(p),
	})
	return err
}

// pointerNamespace scopes the idempotency keys of the pointers, as the
// notices of the messages the room never heard have one of their own
// (storage, unheard_notices.go).
var pointerNamespace = uuid.NewSHA1(uuid.NameSpaceURL, []byte("https://github.com/sjawhar/ghost-wispr#join-pointer"))

// pointerKey names one pointer's send: a last pointer that names no new line
// carries a key of its own, so Envoy does not take it for the pointer before
// it, and a send repeated after a failure or a restart is stored once.
func pointerKey(p pointer) string {
	return uuid.NewSHA1(pointerNamespace, fmt.Appendf(nil, "%s\x00%s\x00%d\x00%t", p.agent, p.sessionID, p.to, p.ended)).String()
}

// pointerText is what a joined agent reads: the meeting, the range, how many
// lines it holds, where to read them, and whether the join is over. It holds
// no word of the meeting.
func (r *JoinedAgents) pointerText(p pointer) string {
	var b strings.Builder
	if p.ended {
		fmt.Fprintf(&b, "Ghost Wispr: the meeting %s has ended, and your join with it. It stored %s since your last pointer. Read them; to hear a later meeting, join again.\n", p.sessionID, lineCount(p.lines))
	} else {
		fmt.Fprintf(&b, "Ghost Wispr: the meeting %s stored %s. Read them, then keep to_ms as your cursor.\n", p.sessionID, lineCount(p.lines))
	}
	fmt.Fprintf(&b, "session: %s\n", p.sessionID)
	fmt.Fprintf(&b, "since: %d\n", p.since)
	fmt.Fprintf(&b, "to_ms: %d\n", p.to)
	fmt.Fprintf(&b, "lines: %d\n", p.lines)
	fmt.Fprintf(&b, "ended: %t\n", p.ended)
	fmt.Fprintf(&b, "read: %s\n", r.address(p))
	if p.ended {
		fmt.Fprintf(&b, "The meeting's refinement replaces these lines and their times once. GET /api/sessions/%s reports refinement_status.\n", p.sessionID)
	}
	return b.String()
}

// address is where the agent reads the lines a pointer names. A line is in
// the range when its stored time, rounded down to the millisecond, is after
// since and not after until. reader names the agent for the unit's log; it
// grants nothing and changes no range.
//
// The parameters are written in the range's own order, not url.Values's
// sorted one, so an agent and the acceptance step read the address they
// expect (TestAPointerNamesTheRangeInTheAddress). The reader is escaped
// because envoy.ValidSessionID allows & and =, which a raw id would carry
// into the query as a second parameter.
func (r *JoinedAgents) address(p pointer) string {
	return fmt.Sprintf("%s/api/sessions/%s/segments?since=%d&until=%d&reader=%s",
		strings.TrimSuffix(r.cfg.PublicURL, "/"), p.sessionID, p.since, p.to, url.QueryEscape(p.agent))
}

// lookup reads one agent's Envoy session for a round, bounded so that a
// registry that does not answer cannot hold the roster's lock.
func (r *JoinedAgents) lookup(ctx context.Context, agent string) (envoy.SessionInfo, error) {
	read, cancel := context.WithTimeout(ctx, envoyCallWait)
	defer cancel()
	return r.cfg.Envoy.Lookup(read, agent)
}

// lineCount writes how many lines a pointer names.
func lineCount(n int) string {
	if n == 1 {
		return "1 new line"
	}
	return fmt.Sprintf("%d new lines", n)
}

// recording is the meeting whose lines the joined agents hear now: "" while
// none records, while an end of one is under way, and while what records is
// a test session, whose words never leave the unit.
func (r *JoinedAgents) recording() string {
	if r.cfg.Recording == nil {
		return ""
	}
	id := r.cfg.Recording()
	if id == "" {
		return ""
	}
	session, err := r.cfg.Store.GetSession(id)
	if err != nil {
		r.cfg.Logf("voice: read the meeting %q that records: %v", id, err)
		return ""
	}
	if session.TestSession || session.Status != storage.SessionActive {
		return ""
	}
	return id
}

// open are the joins that have not ended.
func (r *JoinedAgents) open() ([]storage.JoinedAgent, error) {
	open, err := r.cfg.Store.OpenJoinedAgents()
	if err != nil {
		r.cfg.Logf("voice: read the joined agents: %v", err)
	}
	return open, err
}

// lookupTitle is the Envoy session title of a joining agent, "" when the
// registry does not answer in joinLookupWait.
func (r *JoinedAgents) lookupTitle(ctx context.Context, agent string) string {
	lookup, cancel := context.WithTimeout(ctx, joinLookupWait)
	defer cancel()
	info, err := r.cfg.Envoy.Lookup(lookup, agent)
	if err != nil {
		r.cfg.Logf("voice: read the Envoy session of the joining %s: %v", agent, err)
		return ""
	}
	return info.Title
}

func (r *JoinedAgents) envoyOpen() bool {
	return r.cfg.EnvoyOpen == nil || r.cfg.EnvoyOpen()
}

func (r *JoinedAgents) now() time.Time {
	return r.cfg.Clock.Now().UTC()
}
