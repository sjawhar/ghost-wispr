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

	"github.com/sjawhar/ghost-wispr/internal/config"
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
// when the settings name no other span: the settings' own default, so the
// span is written once (config.DefaultJoinPointerInterval).
const DefaultJoinPointerInterval = config.DefaultJoinPointerInterval

// joinLookupWait bounds the registry read that names a joining agent. The
// join is recorded whether or not the read answers, and a round fills the
// title later. Envoy hands the unit one frame at a time, so the read waits
// in front of every frame behind it: a JOIN that changes nothing makes none
// (Join).
const joinLookupWait = 5 * time.Second

// envoyCallWait bounds one send. A send is made with no lock held, and the
// agents of a round are sent to together (sendItems), so a slow send delays
// only the pointers after it to the same agent; the bound keeps a send that
// hangs from holding the round for ever.
const envoyCallWait = 10 * time.Second

// goneCheckWait bounds a round's whole gone check. Its reads start together
// before the round plans, and the round waits for them before it binds a
// waiting join or sends anything (Round), so a registry that answers slowly
// costs a round at most this budget, not one read per agent: nine reads of
// nine seconds each would otherwise spend 81 s of the 75 s R3 gives a line.
const goneCheckWait = 10 * time.Second

// goneAfterLastSeen is how long after an Envoy session last registered Envoy
// reports it gone, so it is when an agent that went away stopped listening,
// and how long an agent that stopped keeps its join (goneAt). A page would
// otherwise list it for a meeting it could not hear.
const goneAfterLastSeen = time.Hour

// JoinedStore is the unit's store as the roster uses it.
type JoinedStore interface {
	AddJoinedAgent(agent, title, sessionID string, at time.Time, order storage.MessageOrder) (bool, error)
	LeaveJoinedAgent(agent string, at time.Time, order storage.MessageOrder) (bool, error)
	JoinOrderOf(agent string) (storage.MessageOrder, error)
	OpenJoinedAgents() ([]storage.JoinedAgent, error)
	JoinedAgentsOwedAPointer() ([]storage.JoinedAgent, error)

	BindJoinedAgent(id int64, sessionID string) (bool, error)
	SetJoinedAgentTitle(id int64, title string) error
	NoteJoinedAgentPointer(id int64, toMs int64) error
	EndJoinedAgent(id int64, at time.Time, reason string, owed *storage.OwedPointer) error
	ForgetOwedPointer(id int64) error
	ReplaceOwedPointer(id int64, was, now storage.OwedPointer) (bool, error)
	GetSession(id string) (storage.Session, error)
	FirstSessionNotEndedBy(at time.Time) (storage.Session, bool, error)
	UnbindJoinedAgent(id int64, sessionID string, at time.Time) (bool, error)
	UncheckedJoinedAgents() ([]storage.JoinedAgent, error)
	CheckJoinedAgent(id int64, sessionID string) error
	SegmentsInRange(sessionID string, sinceMs, untilMs int64) ([]transcribe.Segment, error)
}

// JoinedEnvoy is the unit's own Envoy session as the roster uses it:
// cmd/ghost-wispr's unitAgents is one.
type JoinedEnvoy interface {
	Lookup(ctx context.Context, id string) (envoy.SessionInfo, error)
	Send(ctx context.Context, request *envoy.SendRequest) (envoy.SendResult, error)
}

// JoinedAppends is the recorder's manager as the roster uses it:
// session.Manager is one.
type JoinedAppends interface {
	// EarliestPendingAppend is the stored time of the oldest line the
	// manager has stamped but not yet written, or the zero time when it has
	// none.
	EarliestPendingAppend() time.Time
}

// JoinedAgentsConfig wires the roster.
type JoinedAgentsConfig struct {
	Store JoinedStore
	Envoy JoinedEnvoy
	// Recording is the recorder session an agent that joins now listens to:
	// "" while none records, and from the moment an end of one begins until
	// it is written or the recording goes on after it failed
	// (session.Manager.EndingSession), so a join made then waits for the
	// next. The roster drops a test session itself, by Session.TestSession.
	Recording func() string
	// Appends is the recorder's manager, which says how far back a line it
	// has not written yet may land (rangeCap). nil ends a range below the
	// millisecond that runs, which holds only where nothing writes lines
	// behind the clock.
	Appends JoinedAppends
	// PublicURL is the unit's own address, where an agent reads the lines a
	// pointer names.
	PublicURL string
	// Interval is how often a round runs, measured from a round's own
	// start; 0 is DefaultJoinPointerInterval. An agent gets at most one live
	// pointer in a round, so two of its pointers can be closer than this by
	// up to a round's length.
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
	// mu orders the roster's own reads and writes of the joined table: a
	// round, a join, a leave and a meeting's end take it in turn, so no read
	// of a join is written back over a change made meanwhile. Two of them can
	// still send one last pointer twice, a round and the end hook, under one
	// idempotency key, so Envoy stores it once (pointerKey).
	//
	// Nothing holds it while it waits on Envoy. A round takes a work item for
	// each agent under it, releases it, sends, and takes it again to apply
	// the result to a row that is still the one the item came from
	// (sendItems). So a join, a leave and a meeting's end wait on a store
	// write, never on the network, and a slow send costs the unit's stop
	// nothing. A JOIN reads which meeting records under it (Join), which
	// takes the recorder's manager's own lock for a moment and waits on
	// nothing else.
	mu sync.Mutex
	// cursors is where a join's next range starts, by row id, for the joins
	// whose row does not hold it: a pointer Envoy stored whose write to the
	// row failed, or whose row could not be read at all (holdLandedLocked).
	// Every range of that join starts here until the write goes through, so
	// within one run of the unit a line a stored pointer named is never named
	// twice. The map is lost on restart, so a restart after a failed write
	// names those lines again; it loses none.
	cursors map[int64]int64
	// raises are the last pointers, by row id, that a live pointer Envoy
	// stored has moved on and whose write of that failed (raiseOwedLocked).
	// Each holds the range the row still holds and the one it is owed now.
	// Every read of what the joins are owed takes the second (owedLocked),
	// and each round writes it again (writeRaisesLocked), so within one run
	// of the unit the last pointer does not name a line that live pointer
	// named. The map is lost on restart, so a restart after a failed write
	// names those lines again; it loses none.
	raises map[int64]raise
	// landed are the live pointers Envoy stored, by row id, that no read
	// could be placed against: the read of the join's row failed, or the
	// read of the joins owed a last pointer did, so whether this pointer
	// moved an open join's cursor on, or a last pointer fixed before it
	// landed must begin where it ended, is not known. The first read that
	// finds the join owed raises that last pointer past it
	// (raiseLandedLocked), and one that finds the join open leaves the
	// cursor holding its later ranges. The map is lost on restart, so a
	// restart before that read names those lines again; it loses none.
	landed map[int64]pointer
	// sending are the joins, by row id, whose live pointer is on its way.
	// Their last pointer waits until it lands (sendable): the end fixed its
	// range from the cursor before that pointer moved it, so the landing
	// moves the range on first (raiseOwedLocked).
	sending map[int64]bool
	// leaving are the agents whose LEAVE was refused, each with the place of
	// its newest refused LEAVE. A failed write of the leave, or a failed read
	// of the agent's order or of what it was owed, or a failed write of the
	// drop, refuses it so that Envoy brings it again. Until then the agent
	// has asked to go all the same, so no pointer, live or last, is sent to
	// it (sendable). Only a JOIN or LEAVE sent at or after that LEAVE, or one
	// whose place cannot be compared with it (another stream, or none), ends
	// the hold (releaseLocked): one sent before it, which Envoy brings again
	// out of order, is not the agent's newest word. It is held in memory, so
	// a restart forgets it.
	leaving map[string]storage.MessageOrder
}

// raise is a last pointer moved on in memory: the range its row holds, and
// the one it is owed.
type raise struct {
	was, now storage.OwedPointer
}

// NewJoinedAgents is the roster cfg describes. It keeps a copy of cfg, so a
// change to cfg after this call reaches no round.
func NewJoinedAgents(cfg *JoinedAgentsConfig) *JoinedAgents {
	roster := &JoinedAgents{
		cfg:     *cfg,
		cursors: map[int64]int64{},
		raises:  map[int64]raise{},
		landed:  map[int64]pointer{},
		sending: map[int64]bool{},
		leaving: map[string]storage.MessageOrder{},
	}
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

// deliver takes a join or a leave from agent, at order in the Envoy stream.
// It is no held result: no sound plays, LED 2 does not flash, and the meeting
// record keeps no row of it.
//
// A sender id Envoy itself would refuse is logged and dropped, never
// refused back: a refusal would make Envoy deliver the message again for
// ever. A message that names no sender session never reaches here: the loop
// keeps it for the room as a held result (held.go), since a person's
// Dispatch message names no session (internal/envoy, dispatchText) and
// there would be no session to join or to send a pointer to.
func (r *JoinedAgents) deliver(ctx context.Context, command, agent string, order storage.MessageOrder) error {
	if r == nil {
		return fmt.Errorf("voice: no roster takes %s", command)
	}
	if err := envoy.ValidSessionID(agent); err != nil {
		r.cfg.Logf("voice: %s names no Envoy session to join the meeting with: %v", command, err)
		return nil
	}
	if command == leaveText {
		return r.Leave(agent, order)
	}
	return r.Join(ctx, agent, order)
}

// appliesLocked reports whether a JOIN or LEAVE at order is newer than the
// newest one applied for agent. A frame Envoy brings again after a refusal
// comes after frames sent later, so the order they arrive in is not the
// order the agent sent them in; on one stream the sequence is. A message on
// another stream, or one or both with no place, cannot be compared and
// applies. A message at the stored place was applied already: its place is
// written only with its change, and Envoy brings such a frame again only
// when its done answer was lost.
//
// A message that does not apply still ends a hold it is at or above
// (releaseLocked): the newest applied message is at or above it too, so the
// refused LEAVE is no longer the agent's newest word. That LEAVE coming
// again after a newer message applied is such a message, and nothing else
// would end its hold.
func (r *JoinedAgents) appliesLocked(command, agent string, order storage.MessageOrder) (bool, error) {
	if order.StreamID == "" {
		return true, nil
	}
	newest, err := r.cfg.Store.JoinOrderOf(agent)
	if err != nil {
		return false, err
	}
	if newest.StreamID != order.StreamID || order.Seq > newest.Seq {
		return true, nil
	}
	r.cfg.Logf("voice: %s from %s at %s %d is not newer than its %s %d, already applied, so it changes nothing", command, agent, order.StreamID, order.Seq, newest.StreamID, newest.Seq)
	r.releaseLocked(agent, order)
	return false, nil
}

// holdLocked holds every pointer to agent for its LEAVE at order, which was
// refused. A later refused LEAVE raises the held place; on one stream it
// never moves down. A place that cannot be compared with the held one
// replaces it, as appliesLocked takes such a message for the newer one.
func (r *JoinedAgents) holdLocked(agent string, order storage.MessageOrder) {
	if held, ok := r.leaving[agent]; ok && sentBefore(order, held) {
		return
	}
	r.leaving[agent] = order
}

// releaseLocked ends agent's hold for a JOIN or LEAVE at order that was
// applied, or found applied already, unless the agent sent it before its
// newest refused LEAVE: that LEAVE is still its newest word.
func (r *JoinedAgents) releaseLocked(agent string, order storage.MessageOrder) {
	held, ok := r.leaving[agent]
	if !ok {
		return
	}
	if sentBefore(order, held) {
		r.cfg.Logf("voice: %s sent its message at %s %d before its LEAVE at %d, which has not held yet, so its pointers stay held", agent, order.StreamID, order.Seq, held.Seq)
		return
	}
	delete(r.leaving, agent)
}

// sentBefore reports whether a was sent before b: both on one stream, a with
// the lower sequence. Places on two streams, or with no stream, cannot be
// compared, and neither was sent before the other.
func sentBefore(a, b storage.MessageOrder) bool {
	return a.StreamID != "" && a.StreamID == b.StreamID && a.Seq < b.Seq
}

// Join adds agent to the roster, unless it has a join that has not ended: two
// JOINs from one agent, or one that arrives while a delivery is mid-reply,
// leave one row. It listens to the recorder session that records now; where
// none does, it waits for the next meeting, which a round or the sealed hook
// binds it to (bindWaitingLocked). A JOIN older than the agent's newest
// applied JOIN or LEAVE changes nothing (appliesLocked).
//
// A JOIN binds the agent's own waiting row before it adds one
// (bindWaitingOfLocked), and is refused when that write fails. Such a row is
// the agent's one open join, and AddJoinedAgent adds none beside it, so the
// JOIN would otherwise report success, add nothing, and leave the agent
// hearing a meeting it no longer waits for, or none at all: the row waited
// for a meeting that has ended, which binding it ends, and the meeting the
// agent joins now is the one this JOIN writes.
//
// The order is read before the registry is asked for the agent's title:
// Envoy hands the unit one frame at a time, so a JOIN that changes nothing,
// as a copy whose done answer was lost is, must not hold the frames behind it
// for a read whose answer it would not use.
//
// The meeting is read under the roster's lock, which the sealed hook takes to
// fix each join's last range before the meeting's refinement can start
// (SessionSealed). A JOIN that read the meeting before its end and wrote its
// row after the hook ran would hold a join whose last range nobody fixed, and
// its last pointer would count the lines the refinement wrote.
//
// A JOIN sent at or after a refused LEAVE the roster holds applies that
// LEAVE first, as the agent sent them in that order. Every row the agent has
// then came from a JOIN sent before that LEAVE, since a message at or above
// it would have ended the hold, so the LEAVE ends them all: without it, the
// last pointer of the meeting the agent left would go out, and the old join
// would go on in place of a new one. A failure of that LEAVE refuses the
// JOIN and keeps the hold. Once the LEAVE is stored a failed write of the
// JOIN refuses only the JOIN, which comes again newer than the LEAVE.
func (r *JoinedAgents) Join(ctx context.Context, agent string, order storage.MessageOrder) error {
	if applies, err := r.joinApplies(agent, order); err != nil || !applies {
		return err
	}
	title := r.lookupTitle(ctx, agent)
	r.mu.Lock()
	defer r.mu.Unlock()
	sessionID := r.recording()
	// The agent's own waiting row is bound before the ends that are due are
	// written: bound to a meeting that has ended, it is one of them.
	if err := r.bindWaitingOfLocked(agent, sessionID); err != nil {
		return err
	}
	// The ends that are due are written before the row is counted. A join of
	// a meeting that has ended is still the one open row an agent may have,
	// and AddJoinedAgent adds none beside it: the JOIN would report success,
	// add nothing, and the agent would hear no meeting again. So the JOIN is
	// refused when the agent's own old join could not be ended, before its
	// place is written.
	if err := r.settleAgentLocked(agent); err != nil {
		return err
	}
	applies, err := r.appliesLocked(joinText, agent, order)
	if err != nil {
		return fmt.Errorf("voice: read the order of %s's joins: %w", agent, err)
	}
	if !applies {
		return nil
	}
	if held, ok := r.leaving[agent]; ok && !sentBefore(order, held) {
		// A held LEAVE whose own order read failed may be older than a
		// message already applied; then it changes nothing, and
		// appliesLocked ends its hold.
		leaveApplies, err := r.appliesLocked(leaveText, agent, held)
		if err != nil {
			return fmt.Errorf("voice: read the order of %s's joins: %w", agent, err)
		}
		if leaveApplies {
			if err := r.leaveLocked(agent, held); err != nil {
				return fmt.Errorf("voice: apply the LEAVE %s sent before this JOIN: %w", agent, err)
			}
		}
	}
	added, err := r.cfg.Store.AddJoinedAgent(agent, title, sessionID, r.now(), order)
	if err != nil {
		return fmt.Errorf("voice: record the join of %s: %w", agent, err)
	}
	if added {
		r.cfg.Logf("voice: %s joined the meeting %q", agent, sessionID)
	}
	return nil
}

// joinApplies reports whether a JOIN from agent at order would change
// anything (appliesLocked), before Join waits on the registry for it.
func (r *JoinedAgents) joinApplies(agent string, order storage.MessageOrder) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	applies, err := r.appliesLocked(joinText, agent, order)
	if err != nil {
		return false, fmt.Errorf("voice: read the order of %s's joins: %w", agent, err)
	}
	return applies, nil
}

// settleAgentLocked ends each join whose meeting has ended, and reports an
// error when agent's own could not be ended or the joins could not be read.
func (r *JoinedAgents) settleAgentLocked(agent string) error {
	unsettled, err := r.sweepEndedMeetingsLocked()
	if err != nil {
		return fmt.Errorf("voice: read the joins before the JOIN of %s: %w", agent, err)
	}
	for _, u := range unsettled {
		if u.agent == agent {
			return fmt.Errorf("voice: end the join of %s in the meeting %q before its JOIN: %w", agent, u.sessionID, u.err)
		}
	}
	return nil
}

// Leave ends agent's join. An agent that left gets no pointer, and no last
// pointer: it asked to go, so it needs no word of the lines it did not wait
// for. A last pointer a meeting's end left owed it is dropped here for the
// same reason. A LEAVE older than the agent's newest applied JOIN or LEAVE
// changes nothing (appliesLocked).
//
// A failure refuses the LEAVE so Envoy brings it again, and holds every
// pointer to the agent until a message sent at or after it ends the hold
// (holdLocked, releaseLocked).
func (r *JoinedAgents) Leave(agent string, order storage.MessageOrder) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	applies, err := r.appliesLocked(leaveText, agent, order)
	if err != nil {
		r.holdLocked(agent, order)
		return fmt.Errorf("voice: read the order of %s's joins: %w", agent, err)
	}
	if !applies {
		return nil
	}
	if err := r.leaveLocked(agent, order); err != nil {
		r.holdLocked(agent, order)
		return err
	}
	return nil
}

// leaveLocked applies agent's LEAVE at order: it drops what the agent is
// owed, ends its open join, writes order, and ends a hold at or below order.
// The drop runs before the leave's write, which also writes the LEAVE's
// place: once that place is written the LEAVE is applied and a copy of it
// changes nothing, so the drop must already be done. Reported as delivered
// with a pointer still owed, the next round would send that pointer to an
// agent that left.
func (r *JoinedAgents) leaveLocked(agent string, order storage.MessageOrder) error {
	if err := r.dropOwedOfLocked(agent); err != nil {
		return fmt.Errorf("voice: drop the last pointer owed to %s, who left: %w", agent, err)
	}
	left, err := r.cfg.Store.LeaveJoinedAgent(agent, r.now(), order)
	if err != nil {
		return fmt.Errorf("voice: record the leave of %s: %w", agent, err)
	}
	if left {
		r.cfg.Logf("voice: %s left the meeting", agent)
	}
	r.releaseLocked(agent, order)
	return nil
}

// dropOwedOfLocked forgets each last pointer agent is owed, and returns the
// first failure after trying every one, so one failed write does not leave the
// others owed.
func (r *JoinedAgents) dropOwedOfLocked(agent string) error {
	owed, err := r.owedLocked()
	if err != nil {
		return err
	}
	var first error
	for i := range owed {
		a := &owed[i]
		if a.Agent != agent || a.Owed == nil {
			continue
		}
		if err := r.forgetOwedLocked(a); err != nil {
			if first == nil {
				first = err
			}
			continue
		}
		r.cfg.Logf("voice: the last pointer of the meeting %q is not sent to %s: it left", a.SessionID, a.Agent)
	}
	return first
}

// forgetOwedLocked forgets the last pointer the join a is owed, and what is
// held here for it (forgetHeldLocked).
func (r *JoinedAgents) forgetOwedLocked(a *storage.JoinedAgent) error {
	if err := r.cfg.Store.ForgetOwedPointer(a.ID); err != nil {
		r.cfg.Logf("voice: forget the last pointer of %s: %v", a.Agent, err)
		return err
	}
	r.forgetHeldLocked(a.ID)
	return nil
}

// forgetHeldLocked drops what is held here for the join id, whose last
// pointer it is no longer owed: its cursor, its raise and a pointer that
// landed while no read could be placed against its row.
func (r *JoinedAgents) forgetHeldLocked(id int64) {
	delete(r.cursors, id)
	delete(r.raises, id)
	delete(r.landed, id)
}

// sealAttempts is how many times the sealed hook tries to fix the last
// ranges of a meeting's joins before it reports that it could not. The
// manager then holds the meeting's refinement and calls the hook again until
// it reports them fixed (session.Manager.SetSessionSealedHook).
const sealAttempts = 3

// SessionSealed fixes the last range of every join of the meeting that has
// ended, and reports an error while any of them is not fixed: it binds each
// join that waited for this meeting and ends it with it (bindWaitingLocked),
// and ends each join bound to it (sweepEndedMeetingsLocked). It writes the
// store and touches no network, and it must not: the recorder's manager runs
// it on its own end path (session.Manager.SetSessionSealedHook), where the
// end is work the unit's stop waits for, so a send here would hold a
// meeting's end for as long as Envoy takes.
//
// It runs where it does because the ranges must be fixed before anything
// can replace the lines they count: the end has committed the end row and
// drained every flush that took words for the meeting, and the manager
// starts the batch refinement that rewrites those lines and their times only
// once this reports nil. A failed read or write is tried again here, a few
// times; an error after that holds the refinement, and the manager calls this
// again until the ranges are fixed. The pointers themselves go later, from
// SessionEnded and from the rounds.
func (r *JoinedAgents) SessionSealed(sessionID string) error {
	if r == nil || sessionID == "" {
		return nil
	}
	var err error
	for try := 1; try <= sealAttempts; try++ {
		if err = r.sealMeeting(sessionID); err == nil {
			return nil
		}
		r.cfg.Logf("voice: fix the last pointers of the meeting %q (try %d of %d): %v", sessionID, try, sealAttempts, err)
	}
	return fmt.Errorf("voice: fix the last pointers of the meeting %q: %w", sessionID, err)
}

// sealMeeting is one try of SessionSealed: it reports an error while a join
// of the meeting is still open, or still waits when it should listen to it.
func (r *JoinedAgents) sealMeeting(sessionID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	// The hook binds a waiting join only to a meeting that has ended: one
	// that records is the rounds' to bind, and its range is not fixed here.
	// It reads no registry and has no answer to bind by, so it binds every
	// waiting join whose meeting has ended; the round that next reads the
	// agents checks each binding, and unbinds a join whose agent went away
	// before its meeting began (checkBindingsLocked).
	r.bindWaitingLocked("", nil)
	unsettled, err := r.sweepEndedMeetingsLocked()
	if err != nil {
		return err
	}
	for _, u := range unsettled {
		if u.sessionID == sessionID {
			return fmt.Errorf("end the join of %s: %w", u.agent, u.err)
		}
	}
	open, err := r.open()
	if err != nil {
		return err
	}
	for i := range open {
		a := &open[i]
		if a.SessionID == sessionID {
			return fmt.Errorf("the join of %s is still open", a.Agent)
		}
		if a.SessionID != "" {
			continue
		}
		meeting, err := r.meetingForLocked(a, "", nil)
		if err != nil {
			return err
		}
		if meeting.ID == sessionID {
			return fmt.Errorf("the join of %s still waits for it", a.Agent)
		}
	}
	return nil
}

// SessionEnded sends the last pointers the ends that have been written owe,
// and ends any join whose end the sealed hook missed. It waits on Envoy, so
// it runs where waiting is allowed: the manager's own end hook, which it
// runs as background work (session.Manager.SetSessionEndedHook), and never
// the sealed hook. It runs for a test recorder session too, whose words
// never leave the unit, and the end of one ends no join.
func (r *JoinedAgents) SessionEnded(ctx context.Context, sessionID string) {
	if r == nil || sessionID == "" {
		return
	}
	items := r.endMeeting()
	// The end's writes go whatever Envoy does; only the send waits for the
	// unit's Envoy session, and the round after it opens carries it.
	if r.envoyOpen() {
		r.sendItems(ctx, items)
	}
}

// endMeeting ends each join whose meeting has ended and is the last pointers
// to send for them, each agent's in the order its meetings ran.
func (r *JoinedAgents) endMeeting() []work {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, _ = r.sweepEndedMeetingsLocked()
	owed, err := r.owedLocked()
	if err != nil {
		return nil
	}
	return owedQueue(owed)
}

// Run sends the pointers until ctx ends: a round in each interval. One round
// runs at a time, and the next round is due one interval after this one
// STARTED, not after it ended, so a slow round does not push the rounds after
// it later. Two pointers to one agent can therefore be closer than an
// interval by up to a round's length. An agent gets a live pointer only when
// lines arrived, and at most one in a round, so at the 60 s default it spends
// at most 60 turns in an hour of talk; a round also brings it the last
// pointers it is owed, before that live one.
//
// Its first round sweeps before it sends: a join whose recorder session
// ended while the unit was down, which the start's recovery has just ended
// (storage.SQLiteStore.RecoverStaleSessions), gets its last pointer and no
// pointer of a later meeting.
//
// Measuring from the start, not the end, keeps a slow round from pushing a
// line past R3's window. A round that outlasts its own interval is already
// due when it returns; the unit then waits a whole interval rather than
// running rounds back to back.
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

// Round is one pointer round: it ends each join whose meeting has ended,
// reads which agents Envoy still has, binds each join that waited for a
// meeting, and sends each agent the last pointers it is owed and then the
// live pointer of the meeting that records.
func (r *JoinedAgents) Round(ctx context.Context) {
	// The sweep writes the store alone, so it runs whether or not the unit's
	// Envoy session is open: a join whose meeting is over ends at once, and
	// its last pointer waits in the store for the session to open.
	r.settle()
	if !r.envoyOpen() {
		return
	}
	// The registry reads of this round start here, together and under one
	// budget: a registry that answers slowly, or not at all, must not push a
	// pointer past the 75 s R3 gives a stored line, which one read for each
	// agent, made one after another, did. They are waited for before the
	// round binds a waiting join or sends anything. An agent Envoy reports
	// gone stopped listening an hour ago: a round that sent first would hand
	// it a pointer it cannot read and end its join in the same round (R5,
	// TestALeftOrGoneAgentGetsNoPointer), and one that bound first would list
	// it for a meeting that began after it went away
	// (TestAWaitingJoinOfAnAgentGoneBeforeTheMeetingIsNeverBoundToIt). A
	// send-first loop is no simplification of this: it breaks both rules.
	reading := r.readAgents(ctx)
	// The clock, then the manager, then the lines: rangeCap holds only in
	// that order.
	recording := r.recording()
	upTo := r.rangeCap()
	answered := reading()
	items := r.planRound(recording, upTo, answered)
	r.sendItems(ctx, r.applyGone(items, answered))
}

// settle ends each join whose meeting has ended.
func (r *JoinedAgents) settle() {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, _ = r.sweepEndedMeetingsLocked()
}

// work is one pointer a round may send to one agent, with the join it was
// taken from. A round sends with no lock held, so the row can change while
// the send is under way: the result is applied only to a row that is still
// the one the item names (sendable, applyStoredLocked).
type work struct {
	owed bool
	p    pointer
}

// planRound is the pointers one round may send: for each agent, the last
// pointers it is owed, in the order its meetings ran, and then the live
// pointer of the meeting that records. An agent hears the end of the meeting
// it listened to before the first pointer of the next one, and in the same
// round: a last pointer that was owed must not push a stored line of the
// next meeting past the 75 s R3 gives it.
//
// It binds each waiting join by answered, the answers this round read from
// the registry, and by no other (bindWaitingLocked).
func (r *JoinedAgents) planRound(recording string, upTo int64, answered map[string]envoy.SessionInfo) []work {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bindWaitingLocked(recording, answered)
	owed, err := r.owedLocked()
	if err != nil {
		return nil
	}
	open, err := r.open()
	if err != nil {
		return nil
	}
	r.keepHeldLocked(owed, open)
	r.writeRaisesLocked(owed)
	items := owedQueue(owed)
	for i := range open {
		a := &open[i]
		r.writeCursorLocked(a)
		// Fast path; the pre-send re-read in rowLocked decides. A join bound to
		// another meeting would be planned with the recording's id (below), and
		// rowLocked drops an item whose row names a different meeting. That
		// holds while the item carries the recording's id rather than the
		// row's, while binding happens only inside this round's lock hold, and
		// while one round runs at a time; break any of those and this check
		// decides again.
		if recording == "" || a.SessionID != recording {
			continue
		}
		lines, err := r.cfg.Store.SegmentsInRange(recording, a.SinceMs, upTo)
		if err != nil {
			r.cfg.Logf("voice: count the new lines of the meeting %q for %s: %v", recording, a.Agent, err)
			continue
		}
		if len(lines) == 0 {
			continue
		}
		items = append(items, work{p: pointer{
			join:      a.ID,
			agent:     a.Agent,
			sessionID: recording,
			since:     a.SinceMs,
			to:        lines[len(lines)-1].Timestamp.UnixMilli(),
			lines:     len(lines),
		}})
	}
	return items
}

// owedQueue is the last pointers the agents are owed, each agent's in the
// order its joins were made, which is the order the store gives them and the
// order the meetings ran.
func owedQueue(owed []storage.JoinedAgent) []work {
	var items []work
	for i := range owed {
		a := &owed[i]
		if a.Owed == nil {
			continue
		}
		items = append(items, work{owed: true, p: pointer{
			join:      a.ID,
			agent:     a.Agent,
			sessionID: a.SessionID,
			since:     a.Owed.SinceMs,
			to:        a.Owed.ToMs,
			lines:     a.Owed.Lines,
			ended:     true,
		}})
	}
	return items
}

// sendItems sends a round's pointers with no lock held, and records each one
// Envoy stored.
//
// The agents are sent to together, each send under its own bound
// (envoyCallWait): R3 gives Envoy 15 s to store a pointer, and sends made one
// after another would share those 15 s among every agent of the round, so
// nine sends Envoy took nine seconds each to store would put the ninth
// agent's pointer 81 s after its line. One agent's pointers go in the order
// planned, one after another, and the next goes only once Envoy stored the
// one before: an agent must not hear the next meeting before the end of the
// one it listened to.
//
// A round decides its pointers before it sends them, and lets go of the
// roster to send: a join, a leave and a meeting's end run in that time. So
// each item is read again, under the lock, in the moment before its send,
// and an item whose row has moved on is dropped unsent — an agent that left
// gets no pointer, live or last (R5), and a round sends nothing of a meeting
// that has ended. The send already on its way when that happens cannot be
// called back; the ones behind it do not start, unless the item dropped is a
// last pointer its join is no longer owed (sendable).
func (r *JoinedAgents) sendItems(ctx context.Context, items []work) {
	var agents []string
	queues := map[string][]*work{}
	for i := range items {
		agent := items[i].p.agent
		if _, queued := queues[agent]; !queued {
			agents = append(agents, agent)
		}
		queues[agent] = append(queues[agent], &items[i])
	}
	var sends sync.WaitGroup
	for _, agent := range agents {
		queue := queues[agent]
		sends.Go(func() { r.sendQueue(ctx, queue) })
	}
	sends.Wait()
}

// sendQueue sends one agent's pointers of a round in order, and stops at the
// first that does not reach Envoy, or that sendable holds: the ones behind it
// wait for the next round, where they come after it again. A last pointer
// its join is no longer owed holds nothing, and the ones behind it go on.
func (r *JoinedAgents) sendQueue(ctx context.Context, queue []*work) {
	for _, item := range queue {
		send, skip := r.sendable(item)
		if skip {
			continue
		}
		if !send {
			return
		}
		p := item.p
		if item.owed {
			// A last pointer whose meeting the unit no longer has says so,
			// in place of where to see the meeting's refinement.
			p.deleted = r.meetingDeleted(p.sessionID)
		}
		err := r.send(ctx, p)
		if err != nil {
			if item.owed {
				r.cfg.Logf("voice: tell %s that the meeting %q ended: %v", item.p.agent, item.p.sessionID, err)
			} else {
				r.cfg.Logf("voice: tell %s of %d new lines: %v", item.p.agent, item.p.lines, err)
			}
		}
		r.finishSend(item, err)
		if err != nil {
			return
		}
	}
}

// sendable reports whether a planned pointer may still go: its row must hold
// what the round read, a live pointer's meeting must still record, and a
// last pointer must not overtake a live pointer of the same join that is
// still on its way, whose lines it would name again. A live pointer it lets
// go is on its way until finishSend.
//
// skip reports a last pointer that may not go and holds nothing behind it:
// its join is owed no last pointer any more, as when the end hook's own send
// placed it, or a leave dropped it, after the round planned it. One whose
// join is still owed another, raised, range holds the pointers behind it, as
// does every other refusal, so the agent hears the end of one meeting before
// the next one.
func (r *JoinedAgents) sendable(item *work) (send, skip bool) {
	if !item.owed && r.recording() != item.p.sessionID {
		// The meeting's state is read again before each send: the sends
		// before this one took as long as they took, and a pause or an end
		// in that time means this agent hears the meeting's last pointer
		// instead of one more live pointer of it.
		r.cfg.Logf("voice: the meeting %q no longer records, so %s gets no live pointer of it", item.p.sessionID, item.p.agent)
		return false, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, held := r.leaving[item.p.agent]; held {
		r.cfg.Logf("voice: %s asked to leave and its LEAVE has not held yet, so its pointer is not sent", item.p.agent)
		return false, false
	}
	_, state := r.rowLocked(item)
	if item.owed && state == rowGone {
		r.cfg.Logf("voice: %s is no longer owed the last pointer of the meeting %q, so its pointers behind it go on", item.p.agent, item.p.sessionID)
		return false, true
	}
	if state != rowUnchanged {
		r.cfg.Logf("voice: the join of %s changed before its pointer was sent, so it is not sent", item.p.agent)
		return false, false
	}
	if item.owed && r.sending[item.p.join] {
		r.cfg.Logf("voice: a pointer to %s is still on its way, so its last pointer waits for the next round", item.p.agent)
		return false, false
	}
	if !item.owed {
		r.sending[item.p.join] = true
	}
	return true, false
}

// finishSend ends a send: a live pointer is no longer on its way, and one
// Envoy stored is recorded.
func (r *JoinedAgents) finishSend(item *work, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !item.owed {
		delete(r.sending, item.p.join)
	}
	if err == nil {
		r.applyStoredLocked(item)
	}
}

// applyStoredLocked records the pointer Envoy stored, unless the row it was
// taken from changed while the send was under way. A leave, an end or a
// sweep makes the item stale, and writing it back then would move a cursor
// past lines nobody was told of, or clear a last pointer that is now another
// one. A live pointer no read could be placed against is kept until one can
// (holdLandedLocked): a read that failed says nothing about the join, and
// the lines the pointer named must not be named a second time.
func (r *JoinedAgents) applyStoredLocked(item *work) {
	row, state := r.rowLocked(item)
	if state == rowUnchanged {
		if item.owed {
			_ = r.forgetOwedLocked(&row)
			return
		}
		r.noteCursorLocked(row.ID, item.p.to)
		return
	}
	if item.owed {
		// A last pointer its join is still owed is sent again by the next
		// round, under the key this send had, so Envoy stores it once
		// (pointerKey).
		r.cfg.Logf("voice: the join of %s changed while its last pointer was sent, so the send is not recorded", item.p.agent)
		return
	}
	raised, read := r.raiseOwedLocked(item.p)
	if raised {
		return
	}
	if state == rowUnread || !read {
		r.holdLandedLocked(item.p)
		return
	}
	r.cfg.Logf("voice: the join of %s changed while its pointer was sent, so the send is not recorded", item.p.agent)
}

// raiseOwedLocked takes a live pointer Envoy stored into the last pointer a
// meeting's end fixed while that send was on its way. The end read the
// join's cursor before this pointer moved it, so the last pointer would
// begin where this one began and name its lines a second time; it begins at
// this pointer's to_ms instead, as every last pointer begins at the to_ms of
// the one before it.
//
// raised reports the raise written, or kept here to be written again
// (writeRaisesLocked). read reports that the joins owed a last pointer were
// read at all: a read that failed says nothing about this join, and its
// caller keeps the pointer until a read does (holdLandedLocked).
func (r *JoinedAgents) raiseOwedLocked(p pointer) (raised, read bool) {
	owed, err := r.owedLocked()
	if err != nil {
		return false, false
	}
	for i := range owed {
		a := &owed[i]
		if a.ID != p.join {
			continue
		}
		was, now, ok := r.raisedLocked(a, p)
		if !ok {
			return false, true
		}
		replaced, err := r.cfg.Store.ReplaceOwedPointer(a.ID, was, now)
		if err != nil {
			// The live pointer has named those lines all the same, so the
			// raise is kept here and written again (writeRaisesLocked).
			r.cfg.Logf("voice: raise the last pointer of %s: %v", a.Agent, err)
			r.raises[a.ID] = raise{was: was, now: now}
			return true, true
		}
		delete(r.raises, a.ID)
		if replaced {
			delete(r.cursors, a.ID)
			r.cfg.Logf("voice: the last pointer of %s begins at the pointer that reached it while the meeting %q ended", a.Agent, a.SessionID)
		}
		return true, true
	}
	return false, true
}

// raisedLocked is the range the last pointer the join a is owed takes once
// the live pointer p Envoy stored is counted into it, and the range a's row
// still holds, which the write of it compares against
// (storage.SQLiteStore.ReplaceOwedPointer). ok is false when a is owed no
// range that begins where p began: its end read the join's cursor after this
// pointer moved it, so it names none of this pointer's lines.
//
// Its count is the end's count less this pointer's, not a new read of the
// meeting: the end counted the lines as the room spoke them, and the
// refinement that replaces them may have begun since. No line can have
// landed at or below this pointer's to_ms after its round read them
// (rangeCap), so the two counts are of the same lines.
func (r *JoinedAgents) raisedLocked(a *storage.JoinedAgent, p pointer) (was, now storage.OwedPointer, ok bool) {
	if a.Owed == nil || a.Owed.SinceMs != p.since || a.Owed.ToMs < p.to {
		return storage.OwedPointer{}, storage.OwedPointer{}, false
	}
	lines := a.Owed.Lines - p.lines
	if lines < 0 {
		lines = 0
	}
	// A raise held here is in a.Owed and not yet in the row, which still
	// holds the range it was raised from.
	was = *a.Owed
	if pending, held := r.raises[a.ID]; held && was == pending.now {
		was = pending.was
	}
	return was, storage.OwedPointer{SinceMs: p.to, ToMs: a.Owed.ToMs, Lines: lines}, true
}

// holdLandedLocked keeps a live pointer Envoy stored that no read could be
// placed against. Its cursor is written at once, which holds every later
// range of a join that is still open, and the pointer is kept until a read
// finds the join owed a last pointer fixed before it landed, which that read
// raises past it (raiseLandedLocked).
func (r *JoinedAgents) holdLandedLocked(p pointer) {
	r.cfg.Logf("voice: the join of %s could not be read while its pointer was sent, so the pointer is kept until one can read it", p.agent)
	r.noteCursorLocked(p.join, p.to)
	r.landed[p.join] = p
}

// raiseLandedLocked raises the last pointer the join a is owed past a live
// pointer Envoy stored while no read could say what the join held (landed).
// The raise is kept here and written by the next round (writeRaisesLocked),
// as one whose write failed is, and every read of what the joins are owed
// takes it meanwhile (owedLocked). The pointer is dropped once a read finds
// the row: one owed a range that begins elsewhere was fixed after the
// pointer landed, from the cursor it moved on, and names none of its lines.
func (r *JoinedAgents) raiseLandedLocked(a *storage.JoinedAgent) {
	p, held := r.landed[a.ID]
	if !held {
		return
	}
	delete(r.landed, a.ID)
	was, now, ok := r.raisedLocked(a, p)
	if !ok {
		return
	}
	r.raises[a.ID] = raise{was: was, now: now}
	r.cfg.Logf("voice: the last pointer of %s begins at the pointer that reached it while the meeting %q ended", a.Agent, a.SessionID)
}

// rowState is what a re-read of the row a work item was taken from found.
type rowState int

const (
	// rowUnread is a store that could not be read: it says nothing of the row.
	rowUnread rowState = iota
	// rowGone is a store the read found holding no such row: the join is owed
	// no last pointer, for an owed item, or has ended, for a live one.
	rowGone
	// rowChanged is a row that no longer holds what the item names.
	rowChanged
	// rowUnchanged is a row that still holds what the item names.
	rowUnchanged
)

// rowLocked is the row a work item was taken from, and what a read of it
// found.
func (r *JoinedAgents) rowLocked(item *work) (storage.JoinedAgent, rowState) {
	var rows []storage.JoinedAgent
	var err error
	if item.owed {
		rows, err = r.owedLocked()
	} else {
		rows, err = r.open()
	}
	if err != nil {
		return storage.JoinedAgent{}, rowUnread
	}
	for i := range rows {
		a := &rows[i]
		if a.ID != item.p.join {
			continue
		}
		if item.owed {
			if a.Owed != nil && (*a.Owed == storage.OwedPointer{SinceMs: item.p.since, ToMs: item.p.to, Lines: item.p.lines}) {
				return *a, rowUnchanged
			}
			return *a, rowChanged
		}
		if a.SessionID == item.p.sessionID && r.sinceLocked(a) == item.p.since {
			return *a, rowUnchanged
		}
		return *a, rowChanged
	}
	return storage.JoinedAgent{}, rowGone
}

// noteCursorLocked records where the join's next range starts. A write that
// fails leaves it here, which every later range of that join reads, and the
// next round writes it again (writeCursorLocked): the pointer Envoy stored
// has named those lines, and no later one may name them again.
func (r *JoinedAgents) noteCursorLocked(id, to int64) {
	if err := r.cfg.Store.NoteJoinedAgentPointer(id, to); err != nil {
		r.cfg.Logf("voice: record the pointer of the join %d: %v", id, err)
		r.cursors[id] = to
		return
	}
	delete(r.cursors, id)
}

// writeCursorLocked writes a cursor a failed write left here, and takes it
// into the row the caller reads on: a round that sent from this cursor must
// not read the row's older one for its next range.
func (r *JoinedAgents) writeCursorLocked(a *storage.JoinedAgent) {
	to, held := r.cursors[a.ID]
	if !held || to <= a.SinceMs {
		return
	}
	a.SinceMs = to
	if err := r.cfg.Store.NoteJoinedAgentPointer(a.ID, to); err != nil {
		r.cfg.Logf("voice: record the pointer of %s again: %v", a.Agent, err)
		return
	}
	delete(r.cursors, a.ID)
}

// keepHeldLocked drops what is held for a row that is gone: a join that has
// ended and is owed no last pointer needs neither a cursor nor a pointer
// that landed while its row could not be read.
func (r *JoinedAgents) keepHeldLocked(sets ...[]storage.JoinedAgent) {
	if len(r.cursors) == 0 && len(r.landed) == 0 {
		return
	}
	rows := map[int64]bool{}
	for _, set := range sets {
		for i := range set {
			rows[set[i].ID] = true
		}
	}
	for id := range r.cursors {
		if !rows[id] {
			delete(r.cursors, id)
		}
	}
	for id := range r.landed {
		if !rows[id] {
			delete(r.landed, id)
		}
	}
}

// sinceLocked is where a join's next range starts: the row's cursor, or the
// one held here when a write of it failed.
func (r *JoinedAgents) sinceLocked(a *storage.JoinedAgent) int64 {
	if to, held := r.cursors[a.ID]; held && to > a.SinceMs {
		return to
	}
	return a.SinceMs
}

// rangeCap is the newest stored time a round's pointer may name, read before
// the lines are and in this order: the clock, then the recorder's manager.
//
// A flush stamps each line with the clock and writes it after
// (session.Manager.flushBuffer), so the store can gain a line older than one
// it already holds, and a millisecond that has passed can still gain one.
// The cap holds against that, line by line: one stamped but not yet written
// when the manager is asked is at or after the stamp it reports, which the
// cap is below; one stamped after the manager was asked was stamped after
// the clock was read, so it is in the millisecond that was running or a
// later one, which the cap is also below; and every other line of the
// meeting is in the store before the range is read. So the store can still
// gain a line under the newest it holds, but never under the cursor this
// round hands an agent, and the next range begins where this one ended.
func (r *JoinedAgents) rangeCap() int64 {
	upTo := r.now().UnixMilli() - 1
	if r.cfg.Appends == nil {
		return upTo
	}
	pending := r.cfg.Appends.EarliestPendingAppend()
	if pending.IsZero() {
		return upTo
	}
	if below := pending.UTC().UnixMilli() - 1; below < upTo {
		return below
	}
	return upTo
}

// unsettledJoin is an open join of an ended meeting that the sweep could
// not end, and why: the meeting, its lines or the end's write could not be
// read or written.
type unsettledJoin struct {
	agent     string
	sessionID string
	err       error
}

// sweepEndedMeetingsLocked ends each open join whose recorder session has
// ended: the end hook missed it because the unit was down, because the end
// came after the unit began to stop, or because a crash left the session open
// and the start's recovery ended it. It gives back the joins it could not
// end, and an error when the open joins could not be read at all.
func (r *JoinedAgents) sweepEndedMeetingsLocked() ([]unsettledJoin, error) {
	open, err := r.open()
	if err != nil {
		return nil, err
	}
	var unsettled []unsettledJoin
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
			// again. It is still owed a last pointer (R3), which is what
			// tells the agent its join is over: an empty range at the join's
			// cursor, since the lines went with the meeting and none may be
			// read for it. The address is built as for any pointer, and the
			// route answers 404 for a meeting the unit no longer has; the
			// text says the session was deleted (meetingDeleted). Its leave
			// time is the clock, not the meeting's end, which went with the
			// row; no page can show it either, for the same reason.
			since := r.sinceLocked(a)
			owed := &storage.OwedPointer{SinceMs: since, ToMs: since}
			if err := r.cfg.Store.EndJoinedAgent(a.ID, r.now(), storage.LeaveMeetingEnded, owed); err != nil {
				r.cfg.Logf("voice: end the join of %s in the deleted meeting %q: %v", a.Agent, a.SessionID, err)
				unsettled = append(unsettled, unsettledJoin{agent: a.Agent, sessionID: a.SessionID, err: err})
				continue
			}
			r.cfg.Logf("voice: the join of %s ended: the meeting %q was deleted", a.Agent, a.SessionID)
			continue
		}
		if err != nil {
			r.cfg.Logf("voice: read the meeting %q of the joined %s: %v", a.SessionID, a.Agent, err)
			unsettled = append(unsettled, unsettledJoin{agent: a.Agent, sessionID: a.SessionID, err: err})
			continue
		}
		if session.EndedAt == nil {
			continue
		}
		if err := r.endJoinLocked(a, session.EndedAt.UTC(), storage.LeaveMeetingEnded); err != nil {
			unsettled = append(unsettled, unsettledJoin{agent: a.Agent, sessionID: a.SessionID, err: err})
		}
	}
	return unsettled, nil
}

// endJoinLocked ends one join. A join that ends with its meeting is owed a
// last pointer, also when no line followed the pointer before it: the agent
// has no later pointer to tell it that it left. Its range is fixed here, so
// the refinement that replaces the meeting's lines and their times later
// cannot move it.
//
// A join whose last lines cannot be counted stays open, and the error says
// so: an end written with the empty range of a failed read would clear the
// obligation, and the lines the meeting stored would reach the agent in no
// pointer at all.
func (r *JoinedAgents) endJoinLocked(a *storage.JoinedAgent, at time.Time, reason string) error {
	var owed *storage.OwedPointer
	if reason == storage.LeaveMeetingEnded && a.SessionID != "" {
		last, err := r.lastRange(a)
		if err != nil {
			return err
		}
		owed = last
	}
	if err := r.cfg.Store.EndJoinedAgent(a.ID, at, reason, owed); err != nil {
		r.cfg.Logf("voice: end the join of %s: %v", a.Agent, err)
		return err
	}
	r.cfg.Logf("voice: the join of %s in the meeting %q ended: %s", a.Agent, a.SessionID, reason)
	return nil
}

// lastRange is the range of a join's last pointer: the lines its meeting
// stored after the pointer before it, and the stored time of the newest of
// them. With none, the range is empty at the previous pointer's to_ms, and
// the pointer still goes. It reports an error when the lines could not be
// counted, and names no range at all then.
//
// It reads to the end of the meeting's lines, with no cap of its own, and
// must: no round follows to name a line it left out, since the range is
// fixed here and sent again unchanged. What holds that up is where the end
// calls this. Before it writes the end row, the end seals the session, so
// no flush takes words for it, and waits for every flush that already took
// some to store them (session.Manager.endSession, flushBuffer); the manager
// then calls the sealed hook, and starts the batch refinement that replaces
// those lines and their times only once the hook reports every range of the
// meeting fixed (SessionSealed). So the meeting can gain no line while this
// counts, and can lose none to a refinement before the count is written
// down. A round's pointers stop below the millisecond that runs and below the
// lines the manager has stamped and not yet stored; this one needs neither
// bound.
func (r *JoinedAgents) lastRange(a *storage.JoinedAgent) (*storage.OwedPointer, error) {
	since := r.sinceLocked(a)
	lines, err := r.cfg.Store.SegmentsInRange(a.SessionID, since, math.MaxInt64)
	if err != nil {
		r.cfg.Logf("voice: count the last lines of the meeting %q for %s: %v", a.SessionID, a.Agent, err)
		return nil, fmt.Errorf("count the last lines of the meeting %q: %w", a.SessionID, err)
	}
	owed := &storage.OwedPointer{SinceMs: since, ToMs: since}
	if len(lines) > 0 {
		owed.ToMs = lines[len(lines)-1].Timestamp.UnixMilli()
		owed.Lines = len(lines)
	}
	return owed, nil
}

// readAgents asks Envoy about each joined agent and gives back what waits
// for the answers. The reads go out together, with no lock held and under
// one budget for the whole round, so the round's cost is the slowest read
// and not the sum of them: nine reads of nine seconds spent 81 s of R3's
// 75 s window before the first send when a round made them one at a time.
func (r *JoinedAgents) readAgents(ctx context.Context) func() map[string]envoy.SessionInfo {
	r.mu.Lock()
	agents := r.joinedAgentsLocked()
	r.mu.Unlock()
	if len(agents) == 0 {
		return func() map[string]envoy.SessionInfo { return nil }
	}
	budget, cancel := context.WithTimeout(ctx, goneCheckWait)
	read := make([]envoy.SessionInfo, len(agents))
	failed := make([]error, len(agents))
	var reading sync.WaitGroup
	for i, agent := range agents {
		reading.Go(func() { read[i], failed[i] = r.cfg.Envoy.Lookup(budget, agent) })
	}
	return func() map[string]envoy.SessionInfo {
		defer cancel()
		reading.Wait()
		answered := make(map[string]envoy.SessionInfo, len(agents))
		for i, agent := range agents {
			if failed[i] != nil {
				r.cfg.Logf("voice: read the Envoy session of the joined %s: %v", agent, failed[i])
				continue
			}
			answered[agent] = read[i]
		}
		return answered
	}
}

// applyGone ends the join of each agent Envoy reports gone and drops the
// last pointer it is owed, since no send can place that any more, and
// writes the Envoy session title of each one still there, which a meeting's
// page lists, and checks each binding no answer has checked yet
// (checkBindingsLocked). It gives back the round's pointers without those of
// an agent that is gone: it stopped listening an hour ago (goneAt).
//
// It takes the answers to the rows as they are now, which the reads did not
// hold the lock to wait for.
func (r *JoinedAgents) applyGone(items []work, answered map[string]envoy.SessionInfo) []work {
	if len(answered) == 0 {
		return items
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	rows := r.joinedRowsLocked()
	gone := map[string]bool{}
	for i := range rows {
		a := &rows[i]
		info, read := answered[a.Agent]
		if !read {
			continue
		}
		at, isGone := r.goneAt(info)
		if !isGone {
			if info.Title != "" && info.Title != a.Title {
				if err := r.cfg.Store.SetJoinedAgentTitle(a.ID, info.Title); err != nil {
					r.cfg.Logf("voice: name the joined %s: %v", a.Agent, err)
				}
			}
			continue
		}
		gone[a.Agent] = true
		if a.LeftAt.IsZero() {
			_ = r.endJoinLocked(a, at, storage.LeaveSessionGone)
		}
		if a.Owed != nil {
			_ = r.forgetOwedLocked(a)
		}
	}
	r.checkBindingsLocked(answered)
	if len(gone) == 0 {
		return items
	}
	kept := items[:0]
	for i := range items {
		if !gone[items[i].p.agent] {
			kept = append(kept, items[i])
		}
	}
	return kept
}

// checkBindingsLocked checks each binding no answer has checked (the store's
// unchecked rows: a row is one from its bind until a check is done) against
// its agent's answer, when this round read one, and unbinds the join when its
// agent went away before the meeting began, so no page lists it there. The
// sealed hook binds with no answer at all, a round binds an agent whose read
// failed, and a JOIN binds to the meeting recording; the join may then end,
// and its last pointer be stored, before a round reads the agent, and a
// restart may come between. The agent's last registration says when it went
// away: an answer with none cannot place that before the meeting, and the
// join keeps its meeting. A check is done once its answer is decided: the
// join keeps its meeting (checkedLocked), its meeting is gone, as a deleted
// one is, or the unbind is written, which takes the row out of the unchecked
// ones. One whose meeting cannot be read, or whose unbind or mark is not
// written, is checked again at the next answer.
func (r *JoinedAgents) checkBindingsLocked(answered map[string]envoy.SessionInfo) {
	rows, err := r.cfg.Store.UncheckedJoinedAgents()
	if err != nil {
		r.cfg.Logf("voice: read the joins no answer has checked: %v", err)
		return
	}
	for i := range rows {
		a := &rows[i]
		info, read := answered[a.Agent]
		if !read {
			continue
		}
		at, isGone := r.goneAt(info)
		if !isGone || info.LastSeen.IsZero() {
			r.checkedLocked(a)
			continue
		}
		session, err := r.cfg.Store.GetSession(a.SessionID)
		if errors.Is(err, sql.ErrNoRows) {
			r.checkedLocked(a)
			continue
		}
		if err != nil {
			r.cfg.Logf("voice: read the meeting %q to check the join of %s: %v", a.SessionID, a.Agent, err)
			continue
		}
		if session.StartedAt.Before(at) {
			r.checkedLocked(a)
			continue
		}
		r.unbindLocked(a, at)
	}
}

// checkedLocked marks a join's binding checked, so no round reads its agent
// for it again.
func (r *JoinedAgents) checkedLocked(a *storage.JoinedAgent) {
	if err := r.cfg.Store.CheckJoinedAgent(a.ID, a.SessionID); err != nil {
		r.cfg.Logf("voice: mark the join of %s to the meeting %q checked: %v", a.Agent, a.SessionID, err)
	}
}

// unbindLocked ends a join as one that heard no meeting, at at, so no page
// lists its agent for a meeting that began after it went away, and drops the
// last pointer it was owed.
func (r *JoinedAgents) unbindLocked(a *storage.JoinedAgent, at time.Time) {
	unbound, err := r.cfg.Store.UnbindJoinedAgent(a.ID, a.SessionID, at)
	if err != nil {
		r.cfg.Logf("voice: unbind the join of %s from the meeting %q, which began after it went away: %v", a.Agent, a.SessionID, err)
		return
	}
	if unbound {
		r.forgetHeldLocked(a.ID)
		r.cfg.Logf("voice: the join of %s is no longer listed for the meeting %q: Envoy last saw it before that meeting began", a.Agent, a.SessionID)
	}
}

// joinedRowsLocked are the joins the roster still acts on: those open and
// those owed a last pointer. A join owed one has ended, so no row is in both
// sets.
func (r *JoinedAgents) joinedRowsLocked() []storage.JoinedAgent {
	rows, err := r.open()
	if err != nil {
		return nil
	}
	owed, err := r.owedLocked()
	if err != nil {
		return rows
	}
	return append(rows, owed...)
}

// joinedAgentsLocked are the agents of those rows, and of each binding no
// answer has checked (checkBindingsLocked), each once: an agent owed the end
// of one meeting and joined to the next is one Envoy read, not two.
func (r *JoinedAgents) joinedAgentsLocked() []string {
	rows := r.joinedRowsLocked()
	var agents []string
	seen := map[string]bool{}
	add := func(agent string) {
		if !seen[agent] {
			seen[agent] = true
			agents = append(agents, agent)
		}
	}
	for i := range rows {
		add(rows[i].Agent)
	}
	unchecked, err := r.cfg.Store.UncheckedJoinedAgents()
	if err != nil {
		r.cfg.Logf("voice: read the joins no answer has checked: %v", err)
	}
	for i := range unchecked {
		add(unchecked[i].Agent)
	}
	return agents
}

// goneAt is when an agent with no live Envoy session stopped listening, and
// false while it may come back. Envoy answers a session that deregistered,
// as an agent does when it stops cleanly, as it answers one it reports gone:
// no live session, and when it last registered. The Design gives an agent
// the hour after that registration (goneAfterLastSeen), so a stopped agent
// keeps its join until then, and its pointers go as before for it to read
// when it runs again, unless a registration comes back first. With no last
// registration in the answer, the agent is gone now, and the clock is its
// leave time.
func (r *JoinedAgents) goneAt(info envoy.SessionInfo) (time.Time, bool) {
	if info.State != envoy.StateGone {
		return time.Time{}, false
	}
	if info.LastSeen.IsZero() {
		return r.now(), true
	}
	at := info.LastSeen.UTC().Add(goneAfterLastSeen)
	if r.now().Before(at) {
		return time.Time{}, false
	}
	return at, true
}

// goneBeforeLocked reports whether Envoy's answer for agent in answered says
// the agent went away before at, or went away at a time Envoy did not give:
// a meeting that began then is one it could not hear.
//
// The answers are the ones the caller read for this bind, and no others: an
// answer kept past the round that read it refused the bind of an agent that
// had gone away, come back, and joined again (R-B2).
func (r *JoinedAgents) goneBeforeLocked(answered map[string]envoy.SessionInfo, agent string, at time.Time) bool {
	info, read := answered[agent]
	if !read {
		return false
	}
	goneAt, gone := r.goneAt(info)
	return gone && (info.LastSeen.IsZero() || !goneAt.After(at))
}

// bindWaitingLocked binds each join that waited for a meeting to the one it
// listens to (meetingForLocked), whose lines it hears from its first
// pointer.
//
// It binds to a meeting that has already ended too, and ends the join with
// it: a meeting shorter than one interval, or one that ran while the unit's
// Envoy session was closed, would otherwise pass the agent unheard and
// unnamed, and the agent would hear the meeting after it instead, which it
// never joined.
//
// It binds by answered, the answers of the round that calls it; the sealed
// hook reads no registry and passes none (goneBeforeLocked).
func (r *JoinedAgents) bindWaitingLocked(recording string, answered map[string]envoy.SessionInfo) {
	open, err := r.open()
	if err != nil {
		return
	}
	for i := range open {
		if err := r.bindRowLocked(&open[i], recording, answered); err != nil {
			r.cfg.Logf("voice: %v", err)
		}
	}
}

// bindWaitingOfLocked binds the waiting join of agent, and of no other
// agent: a JOIN is the agent's own word that it is there, so it binds its
// own row before it adds one (Join), while another agent's waiting row is
// the round's to bind, by the registry answer that round reads for it. A
// JOIN that bound every waiting row would bind them with no answer at all,
// and a page would list an agent for a meeting that began after it went
// away.
//
// It reports the failure that leaves the agent's own row waiting, which
// refuses the JOIN: the row would hold the agent's only open join, the JOIN
// would add none beside it, and the agent would hear nothing of the meeting
// it joined.
func (r *JoinedAgents) bindWaitingOfLocked(agent, recording string) error {
	open, err := r.open()
	if err != nil {
		return fmt.Errorf("voice: read the joins before the JOIN of %s: %w", agent, err)
	}
	for i := range open {
		if open[i].Agent != agent {
			continue
		}
		if err := r.bindRowLocked(&open[i], recording, nil); err != nil {
			return fmt.Errorf("voice: bind the waiting join of %s before its JOIN: %w", agent, err)
		}
	}
	return nil
}

// bindRowLocked binds the one waiting join a, and ends it with its meeting
// when that meeting has already ended. It reports the read or the write that
// left the row waiting; a row that is already bound, and one whose meeting
// has not begun, are no failure and report none.
func (r *JoinedAgents) bindRowLocked(a *storage.JoinedAgent, recording string, answered map[string]envoy.SessionInfo) error {
	// Fast path; the store's answer decides. BindJoinedAgent binds only a
	// row whose session is empty, and memory follows what it reports.
	if a.SessionID != "" {
		return nil
	}
	meeting, err := r.meetingForLocked(a, recording, answered)
	if err != nil {
		return err
	}
	if meeting.ID == "" {
		return nil
	}
	bound, err := r.cfg.Store.BindJoinedAgent(a.ID, meeting.ID)
	if err != nil {
		return fmt.Errorf("bind the join of %s to the meeting %q: %w", a.Agent, meeting.ID, err)
	}
	if !bound {
		// The store decides, and memory follows its answer. With the check
		// above in place every row that reaches here is waiting, so the
		// store binds it and this branch is not taken. It matters when that
		// check is removed: the store then refuses a row that is already
		// bound, and writing the binding here anyway would set the cursor
		// below to 0, so the end that follows would owe a last pointer
		// naming the meeting's lines from the start — lines the agent has
		// been told of — or the lines of a later meeting it never heard.
		r.cfg.Logf("voice: the join of %s was not bound to the meeting %q: its row changed", a.Agent, meeting.ID)
		return nil
	}
	a.SessionID, a.SinceMs = meeting.ID, 0
	r.cfg.Logf("voice: %s listens to the meeting %q", a.Agent, meeting.ID)
	if meeting.EndedAt != nil {
		return r.endJoinLocked(a, meeting.EndedAt.UTC(), storage.LeaveMeetingEnded)
	}
	return nil
}

// meetingForLocked is the meeting a waiting join listens to now, or the zero
// Session while it must wait: the oldest recorder session that is not a test
// session, is recording or has ended, and had not ended when the join was
// made (storage.SQLiteStore.FirstSessionNotEndedBy).
//
// The binding goes by the meeting's end and not by its start: a session's
// started_at is dated back by the recorder's preroll (5 s, and up to 300 s
// while a hold keeps the first words; session.Manager.recordingStart), so a
// meeting the unit claimed after the JOIN can have begun before it. A JOIN
// made during an end still waits for the next meeting, since that end's
// ended_at precedes it.
//
// A meeting the store holds as recording is taken only when it is the one
// recording now (recording): an end under way leaves its session so in the
// store until it writes the end, and a JOIN made then waits for the next
// meeting. A meeting that began after the agent went away, by the answer
// answered holds for it, is none either: a page never lists an agent for a
// meeting it could not hear (goneBeforeLocked).
func (r *JoinedAgents) meetingForLocked(a *storage.JoinedAgent, recording string, answered map[string]envoy.SessionInfo) (storage.Session, error) {
	session, found, err := r.cfg.Store.FirstSessionNotEndedBy(a.JoinedAt)
	if err != nil {
		return storage.Session{}, fmt.Errorf("read the meeting the join of %s made at %s listens to: %w", a.Agent, a.JoinedAt.Format(time.RFC3339Nano), err)
	}
	if !found || (session.EndedAt == nil && session.ID != recording) || r.goneBeforeLocked(answered, a.Agent, session.StartedAt) {
		return storage.Session{}, nil
	}
	return session, nil
}

// pointer is one message to one joined agent: a range of its meeting's lines,
// and no word of them.
type pointer struct {
	join      int64
	agent     string
	sessionID string
	since     int64
	to        int64
	lines     int
	ended     bool
	// deleted marks a last pointer whose recorder session the unit no
	// longer has. It changes the text and not the key: the pointer is the
	// same one, whenever the meeting was deleted.
	deleted bool
}

// meetingDeleted reports whether the unit no longer has the recorder session
// id: its row is gone. A read that fails otherwise says nothing, and the
// pointer goes as for a meeting that is still there.
func (r *JoinedAgents) meetingDeleted(id string) bool {
	_, err := r.cfg.Store.GetSession(id)
	return errors.Is(err, sql.ErrNoRows)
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

// pointerKey names one pointer's send. It holds the join the pointer belongs
// to and where its range begins, beside the agent, the meeting, where the
// range ends and whether the join is over: an agent that leaves a meeting
// and joins it again before a line arrives is owed a pointer of the same
// meeting ending at the same line, and Envoy would store one of the two and
// drop the other under a key that named neither the join nor the range's
// start. A send repeated after a failure or a restart keeps its key, since
// every part of it is fixed when the pointer is.
func pointerKey(p pointer) string {
	return uuid.NewSHA1(pointerNamespace, fmt.Appendf(nil, "%s\x00%s\x00%d\x00%d\x00%d\x00%t", p.agent, p.sessionID, p.join, p.since, p.to, p.ended)).String()
}

// pointerText is what a joined agent reads: the meeting, the range, how many
// lines it holds, where to read them, and whether the join is over. It holds
// no word of the meeting. The last pointer of a meeting the unit no longer
// has says that the lines went with it, and does not tell the agent to read
// them.
func (r *JoinedAgents) pointerText(p pointer) string {
	var b strings.Builder
	switch {
	case p.ended && p.deleted:
		fmt.Fprintf(&b, "Ghost Wispr: the meeting %s has ended, and your join with it. To hear a later meeting, join again.\n", p.sessionID)
	case p.ended:
		fmt.Fprintf(&b, "Ghost Wispr: the meeting %s has ended, and your join with it. It stored %s since your last pointer. Read them; to hear a later meeting, join again.\n", p.sessionID, lineCount(p.lines))
	default:
		fmt.Fprintf(&b, "Ghost Wispr: the meeting %s stored %s. Read them, then keep to_ms as your cursor.\n", p.sessionID, lineCount(p.lines))
	}
	fmt.Fprintf(&b, "session: %s\n", p.sessionID)
	fmt.Fprintf(&b, "since: %d\n", p.since)
	fmt.Fprintf(&b, "to_ms: %d\n", p.to)
	fmt.Fprintf(&b, "lines: %d\n", p.lines)
	fmt.Fprintf(&b, "ended: %t\n", p.ended)
	fmt.Fprintf(&b, "read: %s\n", r.address(p))
	switch {
	case p.ended && p.deleted:
		fmt.Fprintf(&b, "The recorder session %s was deleted, so it has no lines to read.\n", p.sessionID)
	case p.ended:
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

// owedLocked are the joins owed a last pointer, in the order they were made,
// each with the range it is owed now: a raise whose write failed is taken
// from memory (raises), and a live pointer Envoy stored that no read could
// be placed against becomes such a raise here (raiseLandedLocked). It writes
// nothing; the round writes a raise it holds (writeRaisesLocked).
func (r *JoinedAgents) owedLocked() ([]storage.JoinedAgent, error) {
	owed, err := r.cfg.Store.JoinedAgentsOwedAPointer()
	if err != nil {
		r.cfg.Logf("voice: read the joins owed a last pointer: %v", err)
		return owed, err
	}
	for i := range owed {
		a := &owed[i]
		r.raiseLandedLocked(a)
		if pending, raised := r.raises[a.ID]; raised && a.Owed != nil && *a.Owed == pending.was {
			now := pending.now
			a.Owed = &now
		}
	}
	return owed, nil
}

// writeRaisesLocked writes each raise a failed write left here into its row,
// as writeCursorLocked does a cursor: a round calls it once, with what it
// read the joins are owed (owedLocked), which holds each raise, so every
// other read of them only reads and a failed write is tried again a round
// later. A raise is dropped once it is written, and once its row holds any
// other range than the one it was raised from: the last pointer was sent or
// dropped meanwhile.
func (r *JoinedAgents) writeRaisesLocked(owed []storage.JoinedAgent) {
	if len(r.raises) == 0 {
		return
	}
	held := map[int64]bool{}
	for i := range owed {
		a := &owed[i]
		pending, raised := r.raises[a.ID]
		if !raised || a.Owed == nil || *a.Owed != pending.now {
			continue
		}
		replaced, err := r.cfg.Store.ReplaceOwedPointer(a.ID, pending.was, pending.now)
		if err != nil {
			r.cfg.Logf("voice: raise the last pointer of %s again: %v", a.Agent, err)
			held[a.ID] = true
			continue
		}
		if replaced {
			delete(r.cursors, a.ID)
		}
	}
	for id := range r.raises {
		if !held[id] {
			delete(r.raises, id)
		}
	}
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
