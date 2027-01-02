package voice

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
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

// joinLookupWait bounds the registry read that names a joining agent. The
// join is recorded whether or not the read answers, and the agent's next
// round or a page read fills the title later. Envoy hands the unit one frame
// at a time, so the read waits in front of every frame behind it: a JOIN that
// changes nothing makes none (Join).
const joinLookupWait = 5 * time.Second

// agentRoundWait is one agent's whole round of Envoy calls: its registry
// read, and then every send that round makes to it — the resend of a flight,
// the last pointer of a meeting that ended and the live pointer of the one
// recording. It is counted from that agent's own round start, and it is a
// bound for one agent and never a budget the agents share (B2): a round that
// waited for every read before it bound or sent anything let one hung read
// spend every agent's budget, for ever.
//
// One deadline for the agent's round, not one for each call, is what a check
// can read: a bound of 15 s for each call lets an agent owed two pointers
// take 45 s, so a line can reach it 105 s after it was stored and R3's 90 s
// does not hold. A bound of 15 s for the sends alone fails the
// same way for a reason of its own: a read that answers in 14 s would leave
// two sends a second between them, and a slow but working Envoy would lose
// the pointer to the next round. A send the deadline cuts keeps its flight,
// and the agent's next round sends it again under the same key, so a
// pointer the bound cuts is late and never lost.
//
// R3's 90 s is the interval (60 s by default) and this deadline: a line
// stored just after the start of an agent's round that sent a pointer waits
// at most one interval for the agent's next round, which then ends within
// this bound.
//
// The Envoy HTTP client the unit hands the roster has a bound of its own
// (cmd/ghost-wispr/dispatch_timing.go, envoyCallBound). It is longer than
// this one, so this deadline is what cuts a call of the roster's, and the
// client's bound only catches a caller that sets no deadline at all.
const agentRoundWait = 30 * time.Second

// registryReadWait is the most of an agent's round the registry read may
// take, and the most a page read's registry read of an agent takes
// (readListed). What it leaves is what that agent's sends have: a read that
// answers in a second leaves 29 s for them, and one that never answers
// leaves 15 s, which two stores of 14 s do not both fit in. The pointer the
// deadline cuts is resent under its own key by the agent's next round.
const registryReadWait = 15 * time.Second

// listedReadEvery is the least time between two registry reads of one agent
// that page reads make (Listed). A page read asks Envoy about each agent
// whose join on that page is open or whose binding there no answer has
// checked. One made less than this time after an earlier page read asked
// about an agent asks nothing about it: it waits for that read's answer
// while the read is out, and else lists what the read left. So the page
// reads ask Envoy about one agent at most once a minute, however many
// readers load however many pages. While Envoy answers, Envoy's part of what
// a page shows (a title, or the end of the join of an agent Envoy reports
// gone) comes from a read that began at most this long before the page was
// read; a read that failed counts as a read, and the page then shows what the
// last answer that came left. The table itself is read at each page read. A
// round's read of an agent (readAgent) is the round's own, as R3 needs, and
// is neither limited nor counted here.
const listedReadEvery = time.Minute

// listedRead is the page reads' registry read of one agent (listedReadsOf):
// when it began, by the roster's clock, and done, closed once it has ended
// and its answer, if one came, is applied.
type listedRead struct {
	at   time.Time
	done chan struct{}
}

// storeRetryWait is how long after its start a check of an agent (roundOf)
// that a failed read or write of the unit's own store cut short runs again,
// and how long a sweep and check of every agent (wakeJoined) whose read or
// write failed waits to run again. A store fault is the unit's own, not
// Envoy's, so its retry waits for no interval: one interval after a fault at
// the end of an agent's interval, a line that already waited for that end
// would be named up to two intervals after its store, past R3's 90 s. After
// this wait the check of a line the fault held comes at most storeRetryWait
// after the end of the line's own interval, well inside the round's deadline
// (agentRoundWait), or at the end of the round that failed when that round
// took longer. It is the store's own wait for a write lock (storage,
// busyTimeoutMillis), so a lock that made the fault has had as long again to
// clear.
//
// The load while the store keeps failing: each agent owed a pointer is
// checked once in each storeRetryWait, 12 checks a minute, and no event
// checks it sooner (roundOf); a sweep whose own read or write failed is made
// again once in each storeRetryWait too (retryWakeJoined). For a unit with
// one agent with one join, a check, with the sweep's retry where the sweep
// failed too, makes at most 28 store calls, all local, so at most 336 a
// minute, whichever of OpenJoinedAgents, JoinedAgentsOwedAPointer,
// SegmentsInRange, GetSession and StoreJoinedAgentFlight fails
// (TestAStoreThatKeepsFailingIsCheckedOnceEachRetryWait). A check that a
// failed read cuts short reads no registry (dueOf). Where the fault comes
// after the plan, at the write of a pointer's flight, each check is a round:
// it adds one registry read (Lookup) and sends nothing, so 12 registry reads
// of that agent a minute and no send, where a send that fails costs one of
// each in each interval.
const storeRetryWait = 5 * time.Second

// goneAfterLastSeen is how long after an Envoy session last registered Envoy
// reports it gone, so it is when an agent that went away stopped listening,
// and how long an agent that stopped keeps its join (goneAt). A page would
// otherwise list it for a meeting it could not hear.
const goneAfterLastSeen = time.Hour

// JoinedStore is the unit's store as the roster uses it.
type JoinedStore interface {
	AddJoinedAgent(agent, title, sessionID string, at time.Time, order storage.MessageOrder) (bool, error)
	// AddJoinedAgentBeside adds a waiting join beside the agent's open join
	// of a meeting the agent can hear no more of past its own end (Join).
	AddJoinedAgentBeside(agent, title, beside string, at time.Time, order storage.MessageOrder) (bool, error)
	LeaveJoinedAgent(agent string, at time.Time, order storage.MessageOrder) (bool, error)
	JoinOrderOf(agent string) (storage.MessageOrder, error)
	OpenJoinedAgents() ([]storage.JoinedAgent, error)
	JoinedAgentsOwedAPointer() ([]storage.JoinedAgent, error)
	// JoinedAgentsOf are the joins a meeting's page lists (Listed).
	JoinedAgentsOf(sessionID string) ([]storage.JoinedAgent, error)

	BindJoinedAgent(id int64, sessionID string) (bool, error)
	SetJoinedAgentTitle(id int64, title string) error
	// The three writes of a flight: the pointer whose send is out is
	// written on the join's row before the send, landed by the answer that
	// proves Envoy holds it, and cleared where nobody is listening for it
	// any more. The row is the only record of a flight.
	StoreJoinedAgentFlight(id int64, sessionID string, flight storage.PointerFlight) (bool, error)
	LandJoinedAgentPointer(id int64, sessionID string, sinceMs, toMs int64) (bool, error)
	ClearJoinedAgentFlight(id int64) error
	EndJoinedAgent(id int64, at time.Time, reason string, owed *storage.OwedPointer) error
	ForgetOwedPointer(id int64) error
	GetSession(id string) (storage.Session, error)
	FirstSessionNotEndedBy(at time.Time, live string) (storage.Session, bool, error)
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

// MeetingPhase is where the recorder's current meeting is in its life, as
// the roster reads it: session.Phase, which this package cannot import
// (session's own tests build a roster, so the import would be a cycle), and
// which the unit's wiring carries across one phase for one
// (cmd/ghost-wispr, meetingPhaseOf). Every reader of it is a switch that
// names every phase and takes no default
// (TestEveryPhaseSwitchNamesEveryPhase), so a phase added later is
// read by no reader as an old one by accident: each must decide what it
// means.
type MeetingPhase int

const (
	// PhaseNone: no recorder session is current.
	PhaseNone MeetingPhase = iota
	// PhaseStarting: a start is under way, and the manager names no session
	// yet: the id it claimed may still move.
	PhaseStarting
	// PhaseRecording: the session records and stores the lines heard.
	PhaseRecording
	// PhaseEnding: an end of the session is under way, from its claim, at
	// whose time it ends the session, until the session is cleared. Its
	// close time is stored a moment after the claim, so for that moment the
	// store holds none.
	PhaseEnding
	// PhaseEndFailedRecording: an end failed after it stored when the
	// recording closed. The recording goes on and the session still stores
	// the lines heard, until the end's retry ends it at that close time.
	PhaseEndFailedRecording
	// PhaseEndFailedSealed: an end failed after capture resumed onto the
	// session, which stays sealed until an end of it is done: it stores no
	// line more, and the lines it stored before are still its own.
	PhaseEndFailedSealed
)

// meetingPhases is every MeetingPhase, in order.
var meetingPhases = []MeetingPhase{PhaseNone, PhaseStarting, PhaseRecording, PhaseEnding, PhaseEndFailedRecording, PhaseEndFailedSealed}

func (p MeetingPhase) String() string {
	switch p {
	case PhaseNone:
		return "none"
	case PhaseStarting:
		return "starting"
	case PhaseRecording:
		return "recording"
	case PhaseEnding:
		return "ending"
	case PhaseEndFailedRecording:
		return "end_failed_recording"
	case PhaseEndFailedSealed:
		return "end_failed_sealed"
	}
	return fmt.Sprintf("MeetingPhase(%d)", int(p))
}

// joinTarget is the meeting a JOIN made in phase listens to from its first
// pointer: the session that records, and none in every other phase, where
// the join waits for a meeting (bindRowLocked).
//
// A JOIN made while an end runs, or after an end that failed once it stored
// when the recording closed, came after the time at which that end, or its
// retry, ends the meeting: listening to it, the join would be over at once,
// with a leave time before its join (N2). A session that stays sealed after
// a failed end stores no line more. A start under way names no session.
func joinTarget(sessionID string, phase MeetingPhase) string {
	switch phase {
	case PhaseRecording:
		return sessionID
	case PhaseNone, PhaseStarting, PhaseEnding, PhaseEndFailedRecording, PhaseEndFailedSealed:
		return ""
	}
	panic(fmt.Sprintf("voice: joinTarget has no answer for %s", phase))
}

// liveMeeting is the meeting whose new lines the rounds name in live
// pointers in phase, and the one recorder session still active that a
// waiting join may be bound to (meetingForLocked), which the store grants
// only to a join made before the session's stored close time, when it has
// one (storage.SQLiteStore.FirstSessionNotEndedBy, B5(a)).
//
// An end that failed after it stored when the recording closed leaves the
// recording going on and its lines stored in the same session (R-B1): the
// agents that listen to it are owed them within R3's bound, and a join that
// waited from before that close time listens to it, as it would by the end
// the retry writes at that close time. A session that stays sealed after a
// failed end stores nothing more, but the lines it stored are owed all the
// same, and the end of it that is still to come is no earlier than any join
// made before it: one whose close time is stored keeps it, and one whose
// close time is not stored ends at its retry's own claim.
//
// An end under way is none. It fixes each join's last range at its seal,
// binds each join that waited from before it (SessionSealed), and its hook
// sends the last pointers. And for a moment after its claim the store holds
// no close time to refuse a join made after that claim, which the end then
// ends at the claim's time, before the join (N2).
func liveMeeting(sessionID string, phase MeetingPhase) string {
	switch phase {
	case PhaseRecording, PhaseEndFailedRecording, PhaseEndFailedSealed:
		return sessionID
	case PhaseNone, PhaseStarting, PhaseEnding:
		return ""
	}
	panic(fmt.Sprintf("voice: liveMeeting has no answer for %s", phase))
}

// JoinedAgentsConfig wires the roster.
type JoinedAgentsConfig struct {
	Store JoinedStore
	Envoy JoinedEnvoy
	// Meeting is the recorder's current session and its phase, read in one
	// hold of the manager's lock (session.Manager.MeetingPhase, which the
	// unit's wiring carries across one phase for one: cmd/ghost-wispr,
	// meetingPhaseOf). The roster asks it two questions — which meeting a
	// JOIN made now listens to (joinTarget) and which meeting's lines go
	// out live (liveMeeting) — whose answers differ after an end that
	// failed. nil is PhaseNone. The roster drops a test session itself, by
	// Session.TestSession, and a session the store no longer holds as
	// active. endsAt is, in PhaseEnding, the time the end under way ends
	// the session at, and zero in every other phase: a JOIN made during
	// that end binds the agent's join that waited from before it to the
	// ending meeting, as the end's seal would (bindWaitingThroughEndLocked).
	Meeting func() (sessionID string, phase MeetingPhase, endsAt time.Time)
	// Appends is the recorder's manager, which says how far back a line it
	// has not written yet may land (rangeCap). nil ends a range below the
	// millisecond that runs, which holds only where nothing writes lines
	// behind the clock.
	Appends JoinedAppends
	// PublicURL is the unit's own address, where an agent reads the lines a
	// pointer names.
	PublicURL string
	// Interval limits one agent's rounds for new lines: an agent gets at
	// most one such round in each interval, which runs from the start of
	// its previous round that sent a pointer, a round that sent only a last
	// pointer included (spec v29, Design). Events start each round, and no
	// timer runs rounds at intervals (spec, #pointer-on-event): a line
	// stored inside the interval waits until it ends, and one round then
	// names all such lines. A send whose answer did not show that Envoy
	// stored the pointer goes again in the agent's next round, at most one
	// interval after the start of the round that sent it. The first send of
	// a last pointer waits for no interval. 0 is the settings' own default
	// (config.DefaultJoinPointerInterval), so the span is written once.
	Interval time.Duration
	// EnvoyOpen reports whether the unit's Envoy session is open, which the
	// envoyLifetime that owns that session answers (cmd/ghost-wispr). The
	// roster keeps no second answer: it runs no round while the session is
	// closed, and the session's open (EnvoyOpened) starts the rounds it
	// held. nil runs a round whenever one is due.
	EnvoyOpen func() bool
	// Self is the unit's own Envoy session id (envoy.SessionConfig's
	// SessionID), "" while it has none. A JOIN that names it is logged and
	// dropped (deliver): the unit would join itself, and if Envoy delivered
	// its own sends back to it, each of its pointers would come back as a
	// held result, with a chime, LED 2 and a row of the meeting record. nil
	// drops none.
	Self func() string
	// Clock is the roster's time and its timers; nil uses the wall clock.
	Clock LoopTime
	// Timing writes the voice timing log's lines, as the loop's hook of the
	// same name does (Loop.Timing, cmd/ghost-wispr voiceTiming): the roster
	// writes pointer_round, one line for each round of each agent. nil
	// writes nothing, and the spans no line carries are not measured.
	Timing func(event, sessionID string, at monoclock.Stamp, kv ...any)
	Logf   func(format string, args ...any)
}

// JoinedAgents keeps the agents that joined a meeting and sends each of them
// its pointers. A pointer holds no word of the meeting: Envoy keeps a stored
// message for up to 72 hours, where a deletion on the unit cannot reach it,
// so an agent reads the lines from the unit's API, which applies deletions as
// it serves them.
type JoinedAgents struct {
	cfg JoinedAgentsConfig
	// mu orders the roster's own reads and writes of the joined table: a
	// round, a join, a leave, a meeting's end and a page read take it in
	// turn, so no read of a join is written back over a change made
	// meanwhile.
	//
	// Nothing holds it while it waits on Envoy. An agent's registry read,
	// its bind and its sends are three steps of its own (roundOf), and only
	// the two writes of a flight take this lock, each for a moment
	// (beginFlight, landFlight). So a join, a leave and a meeting's end wait
	// on a store write, never on the network, and a slow send costs the
	// unit's stop nothing. A JOIN and each agent's bind read the meeting's
	// phase under it (Join, planAgent), which takes the recorder's
	// manager's own lock for a moment and waits on nothing else.
	//
	// The lock rule, with the send locks and wmu below: the send lock is
	// taken only for sends, never for a registry read; a bind and a gone
	// check take this lock alone; nobody takes a send lock while holding
	// this one; and wmu is taken last, under this lock or under none, and
	// nothing else is taken under it.
	mu sync.Mutex
	// senders are the send locks, one for each agent that has a sender,
	// each taken around the sends of that agent alone (sendAgent). One
	// agent's rounds run one at a time (wake), and the lock keeps it so for
	// any caller: the row's flight is the one record of the pointer whose
	// send is out, so two senders of one agent would write one flight over
	// the other and lose a pointer. A lock lives while a sender holds it or
	// waits for it, and goes with the last of them (releaseSender), so the
	// map keeps no lock of an agent that has no sender. The map and the
	// counts are read and written under mu; the locks in it are never taken
	// under mu.
	senders map[string]*agentSender
	// leaving are the agents whose LEAVE was refused, each with the place of
	// its newest refused LEAVE. A failed write of the leave, or a failed read
	// of the agent's order or of what it was owed, or a failed write of the
	// drop, refuses it so that Envoy brings it again. Until then the agent
	// has asked to go all the same, so no pointer, live or last, is sent to
	// it (beginFlight). Only a JOIN or LEAVE sent at or after that LEAVE, or one
	// whose place cannot be compared with it (another stream, or none), ends
	// the hold (releaseLocked): one sent before it, which Envoy brings again
	// out of order, is not the agent's newest word. It is held in memory, so
	// a restart forgets it.
	leaving map[string]storage.MessageOrder
	// gone are the agents an answer read gone whose writes did not all go
	// through: the end of an open join, the drop of a flight or the forget
	// of a last pointer failed (applyAnswerLocked), so the store still holds
	// a pointer owed to the agent. Each holds the leave time that answer gave
	// (goneAt). The agent stopped listening then whatever the store did, so
	// no pointer, live or last, is sent to it (beginFlight); a round that
	// planned its pointers before the answer came would otherwise send them
	// from the row the failed write left. Those writes are made again, at
	// that leave time, at each later answer applied for the agent whatever it
	// says, at each round of it that reads none, and before its next JOIN
	// counts its rows (settleGoneLocked), and the mark goes once every one
	// goes through. It is held in memory, so a restart forgets it, and the
	// agent's next round reads Envoy again.
	gone map[string]time.Time

	// wmu guards the round state of each agent, the count of the roster's
	// own goroutines and whether it has shut down. It is the last lock
	// taken (the lock rule at mu).
	wmu sync.Mutex
	// wakes is each agent's round state: whether a round runs, whether an
	// event came while it ran, the one timer that ends its interval while
	// it is owed a pointer, and when its last round that sent a pointer
	// started. An agent's state goes once it holds nothing, at the latest
	// when its interval ends (tidyLocked), so an agent that joined once
	// costs no memory for the life of the process. It is state no store
	// write backs, and needs none: a start forgets it, and the end of the
	// start's own sweep and the Envoy session's open check each agent that
	// is owed anything (Serve, EnvoyOpened). What a start loses is the
	// interval of the round before it, so the first round for new lines
	// after a start can come sooner than one interval after the last one
	// before it.
	wakes map[string]*agentWake
	// listed is, for each agent a page read asked Envoy about in the last
	// listedReadEvery, that read (listedReadsOf). An entry goes at the first
	// page read after that time has passed and its read has ended: after
	// each page read the map holds no agent whose read began a minute or
	// more before it and has ended, whatever number of agents once joined.
	listed map[string]*listedRead
	// listedWaiting counts the page reads that wait for a registry read of
	// listed (waitListed). Nothing decides on it; a test reads it to know
	// that each of its readers waits.
	listedWaiting int
	// sweepRetry is the one armed retry of a sweep and check whose read or
	// write failed (retryWakeJoined).
	sweepRetry interface{ Stop() bool }
	// pending counts the roster's goroutines that run or are about to:
	// rounds, the handling of new lines and the page reads' registry reads.
	// closed is set when the roster shuts down, after which it starts none.
	pending int
	closed  bool
	work    sync.WaitGroup
	// life is the roster's own lifetime: each round and each page read's
	// registry read runs under it, and shutdown ends it.
	life context.Context
	stop context.CancelFunc
}

// NewJoinedAgents is the roster cfg describes. It keeps a copy of cfg, so a
// change to cfg after this call reaches no round.
func NewJoinedAgents(cfg *JoinedAgentsConfig) *JoinedAgents {
	roster := &JoinedAgents{
		cfg:     *cfg,
		senders: map[string]*agentSender{},
		leaving: map[string]storage.MessageOrder{},
		gone:    map[string]time.Time{},
		wakes:   map[string]*agentWake{},
		listed:  map[string]*listedRead{},
	}
	roster.life, roster.stop = context.WithCancel(context.Background())
	if roster.cfg.Logf == nil {
		roster.cfg.Logf = log.Printf
	}
	if roster.cfg.Clock == nil {
		roster.cfg.Clock = WallClock{}
	}
	if roster.cfg.Interval <= 0 {
		roster.cfg.Interval = config.DefaultJoinPointerInterval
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
// ever. So is a JOIN from the unit's own Envoy session (Self): the unit
// would join itself. A message that names no sender session never reaches
// here: the loop keeps it for the room as a held result (held.go), since a
// person's Dispatch message names no session (internal/envoy,
// dispatchText) and there would be no session to join or to send a pointer
// to.
func (r *JoinedAgents) deliver(ctx context.Context, command, agent string, order storage.MessageOrder) error {
	if r == nil {
		return fmt.Errorf("voice: no roster takes %s", command)
	}
	if err := envoy.ValidSessionID(agent); err != nil {
		r.cfg.Logf("voice: %s names no Envoy session to join the meeting with: %v", command, err)
		return nil
	}
	if command == joinText && r.cfg.Self != nil && agent == r.cfg.Self() {
		r.cfg.Logf("voice: a %s names the unit's own Envoy session %s, which cannot join the meeting it records; it is dropped", command, agent)
		return nil
	}
	if command == leaveText {
		return r.Leave(agent, order)
	}
	if err := r.Join(ctx, agent, order); err != nil {
		return err
	}
	// A join is an event of its own: the meeting it listens to may already
	// hold lines, which its first pointer names from the meeting's start,
	// and a waiting join it bound may be owed a last pointer. The agent's
	// sender decides what is due, and does nothing when nothing is (wake).
	r.wake(agent)
	return nil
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
// newest refused LEAVE: that LEAVE is still its newest word. The end of a
// hold is an event: the pointers it held are due again, so the agent's
// sender runs.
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
	r.wake(agent)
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
//
// A JOIN from an agent marked gone (gone) first writes the end of its old
// join, at the leave time the gone answer gave, and is refused while that
// write does not go through: the JOIN would otherwise be absorbed into the
// old open join, which the next written end closes, and the agent, come
// back, would hear nothing after it joined.
func (r *JoinedAgents) Join(ctx context.Context, agent string, order storage.MessageOrder) error {
	if applies, err := r.joinApplies(agent, order); err != nil || !applies {
		return err
	}
	title := r.lookupTitle(ctx, agent)
	r.mu.Lock()
	defer r.mu.Unlock()
	id, phase, endsAt := r.recorderLocked()
	target, live, err := r.meetingOfLocked(id, phase)
	if err != nil {
		// Read as no meeting, the JOIN would wait for the next meeting while
		// this one records; refused, it comes again from Envoy.
		return fmt.Errorf("voice: the %s of %s: %w", joinText, agent, err)
	}
	if err := r.settleGoneLocked(agent); err != nil {
		return err
	}
	// The agent's own waiting row is bound before the ends that are due are
	// written: bound to a meeting that has ended, it is one of them. While an
	// end runs, the row that waited from before that end was claimed is
	// bound to it here, as the end's seal would bind it (SessionSealed): the
	// JOIN then adds its waiting join beside it (pastItsEnd), where two
	// waiting joins of one agent cannot be held.
	if err := r.bindWaitingOfLocked(agent, live, joinText); err != nil {
		return err
	}
	if phase == PhaseEnding {
		if err := r.bindWaitingThroughEndLocked(agent, id, endsAt); err != nil {
			return err
		}
	}
	// The ends that are due are written before the row is counted. A join of
	// a meeting that has ended is an open row no JOIN adds a join beside:
	// the JOIN would report success, add nothing, and the agent would hear
	// no meeting again. So the JOIN is refused when the agent's own old join
	// could not be ended, before its place is written.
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
	// A JOIN made once the end of the meeting the agent listens to began, or
	// failed, is the agent's word that it wants to hear the next meeting: it
	// adds a waiting join beside the open one, which keeps hearing that
	// meeting's lines and is owed its last pointer as it would be with no
	// second JOIN (pastItsEnd). Absorbed instead, the agent would be on no
	// later page and would hear nothing again, though it joined after that
	// end.
	beside := ""
	if pastItsEnd(phase) {
		if beside, err = r.openMeetingOfLocked(agent); err != nil {
			return err
		}
	}
	var added bool
	if beside != "" {
		added, err = r.cfg.Store.AddJoinedAgentBeside(agent, title, beside, r.now(), order)
	} else {
		added, err = r.cfg.Store.AddJoinedAgent(agent, title, target, r.now(), order)
	}
	if err != nil {
		return fmt.Errorf("voice: record the join of %s: %w", agent, err)
	}
	switch {
	case !added:
	case beside != "":
		r.cfg.Logf("voice: %s joined again past the end of the meeting %q, and waits for the next meeting", agent, beside)
	default:
		r.cfg.Logf("voice: %s joined the meeting %q", agent, target)
	}
	return nil
}

// pastItsEnd reports whether a JOIN made in phase comes after the end of the
// meeting the recorder holds began, or failed: the JOIN listens to no
// meeting now (joinTarget names none in each of these phases), and the one
// the recorder holds is past an end of its own, which the agent's open join
// may still be bound to.
//
// The meeting that records is the one a JOIN joins, and is past no end. The
// phases that name no target and are past no end leave the agent's join
// where it is: none is current in PhaseNone, and a start under way
// (PhaseStarting) names a session the next start may move away from, which
// the join would then wait for in any case.
func pastItsEnd(phase MeetingPhase) bool {
	switch phase {
	case PhaseEnding, PhaseEndFailedRecording, PhaseEndFailedSealed:
		return true
	case PhaseNone, PhaseStarting, PhaseRecording:
		return false
	}
	panic(fmt.Sprintf("voice: pastItsEnd has no answer for %s", phase))
}

// openMeetingOfLocked is the meeting the agent's one open join is bound to:
// "" where it has no open join, and where its open join still waits for a
// meeting, which a JOIN made now would change nothing of.
func (r *JoinedAgents) openMeetingOfLocked(agent string) (string, error) {
	open, err := r.open()
	if err != nil {
		return "", fmt.Errorf("voice: read the joins before the %s of %s: %w", joinText, agent, err)
	}
	for i := range open {
		if open[i].Agent == agent && open[i].SessionID != "" {
			return open[i].SessionID, nil
		}
	}
	return "", nil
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

// leaveLocked applies agent's LEAVE at order: it binds the agent's own
// waiting join, drops what the agent is owed, ends its open join, writes
// order, and ends a hold at or below order.
//
// The bind comes first, as a JOIN's does (Join, bindWaitingOfLocked): the
// LEAVE is the agent's own word that it was there, so a meeting that ran
// while its join waited is one it listened to, and that meeting's page must
// list it (R1). Nothing else may have bound the row by now: an end the
// unit's stop cut off runs no sealed hook, and after the restart the LEAVE
// can come before the first round. Bound to a meeting that has ended, the
// join ends with it there, and the drop below forgets the last pointer it
// is then owed. A failed bind refuses the LEAVE, which is held and applied
// again, since the row would otherwise end unbound and the page would never
// list the agent.
//
// The drop runs before the leave's write, which also writes the LEAVE's
// place: once that place is written the LEAVE is applied and a copy of it
// changes nothing, so the drop must already be done. Reported as delivered
// with a pointer still owed, the next round would send that pointer to an
// agent that left.
func (r *JoinedAgents) leaveLocked(agent string, order storage.MessageOrder) error {
	_, live, err := r.meetingNowLocked()
	if err != nil {
		// Read as no meeting, the agent's waiting join would end unbound
		// where the meeting that records should list it.
		return fmt.Errorf("voice: the %s of %s: %w", leaveText, agent, err)
	}
	if err := r.bindWaitingOfLocked(agent, live, leaveText); err != nil {
		return err
	}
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
		if a.Agent != agent {
			continue
		}
		// The join has already ended, so the leave's own write does not
		// reach its flight: a pointer of it would go to an agent that left
		// (R5), and the flight would stay on the row for ever.
		if err := r.clearFlightLocked(a); err != nil && first == nil {
			first = err
		}
		if a.Owed == nil {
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

// forgetOwedLocked forgets the last pointer the join a is owed.
func (r *JoinedAgents) forgetOwedLocked(a *storage.JoinedAgent) error {
	if err := r.cfg.Store.ForgetOwedPointer(a.ID); err != nil {
		r.cfg.Logf("voice: forget the last pointer of %s: %v", a.Agent, err)
		return err
	}
	return nil
}

// clearFlightLocked drops the flight of a join whose end is already
// written, which that end's own write could not reach: a LEAVE, an unbind
// and an agent Envoy reports gone leave nobody listening, so the pointer
// whose send is out goes nowhere now
// (storage.SQLiteStore.ClearJoinedAgentFlight). A join with no flight is
// not written at all.
func (r *JoinedAgents) clearFlightLocked(a *storage.JoinedAgent) error {
	if a.Flight == nil {
		return nil
	}
	if err := r.cfg.Store.ClearJoinedAgentFlight(a.ID); err != nil {
		r.cfg.Logf("voice: drop the pointer of %s whose send was out: %v", a.Agent, err)
		return err
	}
	a.Flight = nil
	return nil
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
//
// Two attempts at a meeting's refinement can call it at once
// (session.Manager.SetSessionSealedHook says the hook must be safe for
// that). Each try holds r.mu for all its reads and writes, and each write is
// one the store makes only once: BindJoinedAgent binds only a join that is
// open and bound to no meeting, and EndJoinedAgent ends only a join that is
// open. So a try repeats nothing a try before it did, and a second call
// finds the ranges fixed and reports nil.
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

// SessionEnded is the event of a meeting's end, from the manager's end hook
// (session.Manager.SetSessionEndedHook). It ends any join whose end the
// sealed hook missed and checks each agent the roster acts on, so each agent
// owed a last pointer gets a round of its own, which sends it (wakeJoined):
// the hook waits on no Envoy call, and no agent's round waits for another
// agent's. It runs for a test recorder session too, whose words never leave
// the unit, and the end of one ends no join.
func (r *JoinedAgents) SessionEnded(sessionID string) {
	if r == nil || sessionID == "" {
		return
	}
	r.wakeJoined()
}

// SessionsDeleted is the event of a delete of recorder sessions: the API's,
// and the store's cleanup. The delete took each meeting's end with its row,
// so nothing else would end a join still open on it: the sweep ends each one
// with an empty last pointer (sweepEndedMeetingsLocked), and the agent's
// round sends it (#delete-ends-join).
func (r *JoinedAgents) SessionsDeleted(sessionIDs []string) {
	if r == nil || len(sessionIDs) == 0 {
		return
	}
	r.wakeJoined()
}

// LinesStored is the event of new lines: the recorder's manager calls it
// once a flush has stored lines of the meeting sessionID, and also once a
// flush's line the store refused is no longer pending, since a line stored
// behind it waits for that (rangeCap; session.Manager.SetLinesStoredHook).
// Each agent of that meeting then gets a round when its interval has passed
// since the start of its last round that sent a pointer, and otherwise a
// round at the end of that interval, whose pointer names every line stored
// meanwhile (Interval). It returns at once: the flush that calls it is work a
// meeting's end waits for.
func (r *JoinedAgents) LinesStored(sessionID string) {
	if r == nil || sessionID == "" {
		return
	}
	r.wmu.Lock()
	defer r.wmu.Unlock()
	r.spawnLocked(r.wakeJoined)
}

// EnvoyOpened is the event of the unit's Envoy session opening
// (cmd/ghost-wispr, envoyLifetime.whenOpened). The roster runs no round while
// the session is closed, so this starts each round it held: the last
// pointers the start's sweep left owed, and the pointers due while the
// session was closed. A send that failed while it was closed waits for no
// retry: its wait is dropped, since the session it failed on is back.
func (r *JoinedAgents) EnvoyOpened() {
	if r == nil {
		return
	}
	r.wmu.Lock()
	for agent, w := range r.wakes {
		if w.retryAt.IsZero() {
			continue
		}
		w.retryAt = time.Time{}
		if w.timer != nil {
			w.timer.Stop()
			w.timer, w.due = nil, time.Time{}
		}
		r.tidyLocked(agent, w)
	}
	r.spawnLocked(r.wakeJoined)
	r.wmu.Unlock()
}

// Serve runs the roster until ctx ends. No timer runs its rounds: a round
// runs on an event, and a timer runs only at the end of an agent's interval
// while that agent is owed a pointer (arm). It first sweeps the joins whose
// meeting is over (the start's sweep), and the end of that sweep checks each
// agent, before any other round: a join whose recorder session ended while
// the unit was down, which the start's recovery has just ended
// (storage.SQLiteStore.RecoverStaleSessions), gets its last pointer and no
// pointer of a later meeting. The sweep writes the store alone, so it runs
// whether or not the unit's Envoy session is open; the last pointers it
// leaves owed go once the session opens (EnvoyOpened).
//
// When ctx ends it stops every timer and waits for each round in flight,
// whose calls end with ctx: the unit's stop waits for it
// (session.Manager.Go).
func (r *JoinedAgents) Serve(ctx context.Context) {
	if r == nil {
		return
	}
	r.wakeJoined()
	<-ctx.Done()
	r.shutdown()
}

// shutdown stops the roster's timers, ends its lifetime, so each Envoy call
// in flight ends, and waits for its goroutines. It starts none after.
func (r *JoinedAgents) shutdown() {
	r.wmu.Lock()
	r.closed = true
	for _, w := range r.wakes {
		if w.timer != nil {
			w.timer.Stop()
			w.timer = nil
		}
		if w.forget != nil {
			w.forget.Stop()
			w.forget = nil
		}
	}
	if r.sweepRetry != nil {
		r.sweepRetry.Stop()
		r.sweepRetry = nil
	}
	r.wmu.Unlock()
	r.stop()
	r.work.Wait()
}

// wakeJoined ends each join whose meeting is over (sweepEndedMeetingsLocked)
// and checks each agent the roster still acts on: one with an open join,
// one owed a last pointer, and one whose pointer is still out. An agent owed
// a pointer gets a round; one owed nothing gets none, and costs no registry
// read and no send (roundOf).
//
// A read or a write that fails here would lose the check, and a last pointer
// would wait for an event that may never come, so the whole of it is tried
// again storeRetryWait later (retryWakeJoined).
func (r *JoinedAgents) wakeJoined() {
	agents, err := r.sweptAgents()
	r.wmu.Lock()
	for _, agent := range agents {
		r.wakeLocked(agent)
	}
	r.wmu.Unlock()
	if err != nil {
		r.cfg.Logf("voice: the joins could not all be read or ended, so they are read again in %s: %v", storeRetryWait, err)
		r.retryWakeJoined()
	}
}

// sweptAgents ends each join whose meeting is over and is the agents of the
// joins the roster still acts on. It reports an error when a join could not
// be ended or the joins could not be read.
func (r *JoinedAgents) sweptAgents() ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	unsettled, err := r.sweepEndedMeetingsLocked()
	if err == nil && len(unsettled) > 0 {
		err = fmt.Errorf("end the join of %s in the meeting %q: %w", unsettled[0].agent, unsettled[0].sessionID, unsettled[0].err)
	}
	rows, readErr := r.joinedRowsLocked()
	if err == nil {
		err = readErr
	}
	return agentsOf(rows), err
}

// retryWakeJoined runs wakeJoined again storeRetryWait from now, unless a
// retry is already armed.
func (r *JoinedAgents) retryWakeJoined() {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	if r.closed || r.sweepRetry != nil {
		return
	}
	r.sweepRetry = r.cfg.Clock.AfterFunc(storeRetryWait, func() {
		r.wmu.Lock()
		defer r.wmu.Unlock()
		r.sweepRetry = nil
		r.spawnLocked(r.wakeJoined)
	})
}

// agentsOf are the agents of rows, each once, in the order of rows.
func agentsOf(rows []storage.JoinedAgent) []string {
	var agents []string
	for i := range rows {
		if !slices.Contains(agents, rows[i].Agent) {
			agents = append(agents, rows[i].Agent)
		}
	}
	return agents
}

// obligationsOf are the pointers one join owes now, oldest first: the
// pointer whose send is out, which goes again with the fields it was sent
// with and so under its own key, and then the last pointer the join is
// owed, whose range the end fixed from that flight's end.
//
// A flight of the join's own last pointer is that last pointer, not a second
// one: the end owes it, and a send of it wrote the flight. Naming it twice
// would send it, land it, and then meet a row that owes it no more, which
// stops every pointer behind it in that round.
func obligationsOf(a *storage.JoinedAgent) []pointer {
	var items []pointer
	if f := a.Flight; f != nil {
		items = append(items, pointer{join: a.ID, agent: a.Agent, sessionID: a.SessionID, since: f.SinceMs, to: f.ToMs, lines: f.Lines, ended: f.Ended})
	}
	if o := a.Owed; o != nil {
		last := pointer{join: a.ID, agent: a.Agent, sessionID: a.SessionID, since: o.SinceMs, to: o.ToMs, lines: o.Lines, ended: true}
		if len(items) == 0 || items[0] != last {
			items = append(items, last)
		}
	}
	return items
}

// Listed are the joins the page of the meeting sessionID lists, read when a
// page or the roster's list is read (server.ControlHooks.JoinedAgents).
// Envoy sends no event when an agent's Envoy session ends, so the read is
// one of the two times the roster asks Envoy whether an agent is still
// there; the other is each round of it (roundOf). Before it reads the list it
// ends each join whose meeting is over, has the Envoy session of each agent
// whose join on that page is still open or whose binding there no answer has
// checked read (listedReadsOf), and waits for each answer to be applied: an
// agent Envoy reports gone leaves, at its last registration plus an hour
// (goneAt), and a binding no answer checked is checked
// (checkBindingsLocked), so the page lists no agent for a meeting that began
// after it went away. An agent whose leave the store does not take is marked
// gone (gone), so a round of it that planned before this read sends it
// nothing. The reads run at once, each for at most registryReadWait, so a
// page waits for the slowest read and no longer. A read that does not answer
// changes nothing, and the page lists the join as the table holds it.
//
// Page reads ask Envoy about one agent at most once in listedReadEvery: a
// page read within that time after the last read of an agent waits for that
// read while it is out, and else reads only the table. The reads are every
// page read's, so they run under the roster's lifetime, not under ctx, and
// a reader who leaves (ctx ends) ends only its own wait.
//
// It reads no join that waits for a meeting: no page lists one, and its
// agent's first round in the next meeting reads it (planAgent).
//
// A list it cannot read is an error, never an empty list.
func (r *JoinedAgents) Listed(ctx context.Context, sessionID string) ([]storage.JoinedAgent, error) {
	for _, done := range r.listedReadsOf(r.listedAgents(sessionID)) {
		r.waitListed(ctx, done)
	}
	// A join the sweep ended is owed its last pointer, which is the end's
	// own send: the agent's round sends it, and an agent owed nothing gets no
	// round.
	r.wakeJoined()
	return r.cfg.Store.JoinedAgentsOf(sessionID)
}

// waitListed waits for done, the end of a page read's registry read, or for
// ctx to end, and counts itself in listedWaiting while it waits.
func (r *JoinedAgents) waitListed(ctx context.Context, done <-chan struct{}) {
	r.wmu.Lock()
	r.listedWaiting++
	r.wmu.Unlock()
	defer func() {
		r.wmu.Lock()
		r.listedWaiting--
		r.wmu.Unlock()
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// listedAgents ends each join whose meeting is over and is the agents a read
// of the page of sessionID asks Envoy about (Listed).
func (r *JoinedAgents) listedAgents(sessionID string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, _ = r.sweepEndedMeetingsLocked()
	var rows []storage.JoinedAgent
	if open, err := r.open(); err == nil {
		for i := range open {
			if open[i].SessionID == sessionID {
				rows = append(rows, open[i])
			}
		}
	}
	if unchecked, err := r.cfg.Store.UncheckedJoinedAgents(); err != nil {
		r.cfg.Logf("voice: read the joins no answer has checked: %v", err)
	} else {
		for i := range unchecked {
			if unchecked[i].SessionID == sessionID {
				rows = append(rows, unchecked[i])
			}
		}
	}
	return agentsOf(rows)
}

// listedReadsOf starts a registry read (readListed) of each of agents that
// no page read asked Envoy about in the last listedReadEvery, and is the
// done of the read each agent has: the one it started, or the one an earlier
// page read started, which may still be out. It first forgets each read
// that began listedReadEvery ago or more and has ended. Once the roster has
// shut down it starts none, and the page lists the table as it is.
func (r *JoinedAgents) listedReadsOf(agents []string) []<-chan struct{} {
	now := r.cfg.Clock.Now()
	r.wmu.Lock()
	defer r.wmu.Unlock()
	for agent, read := range r.listed {
		if !now.Before(read.at.Add(listedReadEvery)) && closedChan(read.done) {
			delete(r.listed, agent)
		}
	}
	dones := make([]<-chan struct{}, 0, len(agents))
	for _, agent := range agents {
		read, ok := r.listed[agent]
		if !ok || !now.Before(read.at.Add(listedReadEvery)) {
			read = &listedRead{at: now, done: make(chan struct{})}
			if !r.spawnLocked(func() {
				defer close(read.done)
				r.readListed(agent)
			}) {
				continue
			}
			r.listed[agent] = read
		}
		dones = append(dones, read.done)
	}
	return dones
}

// readListed is the page reads' registry read of agent (listedReadsOf): it
// asks Envoy for at most registryReadWait, under the roster's lifetime, and
// applies the answer (applyAnswerLocked). A read that does not answer
// changes nothing.
func (r *JoinedAgents) readListed(agent string) {
	read, cancel := context.WithTimeout(r.life, registryReadWait)
	defer cancel()
	info, err := r.cfg.Envoy.Lookup(read, agent)
	if err != nil {
		r.cfg.Logf("voice: read the Envoy session of the joined %s for a page: %v", agent, err)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.applyAnswerLocked(agent, map[string]envoy.SessionInfo{agent: info})
}

// closedChan reports whether done is closed.
func closedChan(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// agentWake is one agent's round state (JoinedAgents.wakes).
type agentWake struct {
	// running: a round of the agent runs; again: an event came while it
	// ran, so the agent is checked once more when it ends. One round runs at
	// a time, and a burst of events costs one check more, not one each.
	running bool
	again   bool
	// timer is the one check armed for the agent, due at due: the end of
	// its interval while it is owed a pointer, or of its retry wait. gen
	// names the newest, so a timer that a newer one replaced does nothing
	// when it fires.
	timer interface{ Stop() bool }
	due   time.Time
	gen   uint64
	// lastSent is the start of the agent's last round that sent a pointer,
	// live or last, that Envoy stored or whose answer was lost; its next
	// round for new lines starts no sooner than one interval after (spec
	// v29, Design).
	lastSent time.Time
	// retryAt is when the agent's next round runs after one that failed:
	// one interval after the start of a round that sent a pointer whose
	// answer did not show that Envoy stored it, and storeRetryWait after the
	// start of a check that a read or a write of the store cut short. Until
	// then the agent gets no round, as a resend goes before any newer
	// pointer (spec v17, #pointer-resend).
	retryAt time.Time
	// rechecked: the agent's last round left a pointer owed with nothing
	// failed, and the agent was checked again at once (arm). A second such
	// round in a row waits one interval, as a failed one does, so a plan the
	// rows keep refusing costs one round in each interval, not a loop.
	rechecked bool
	// forget is the timer that drops the agent's state at the end of its
	// interval or retry wait when nothing else would (tidyLocked). It runs
	// no check: it reads no store and no registry, and sends nothing.
	forget interface{ Stop() bool }
}

// wake checks agent now (roundOf): once more, when a round already runs.
func (r *JoinedAgents) wake(agent string) {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	r.wakeLocked(agent)
}

// wakeLocked is wake with wmu held.
func (r *JoinedAgents) wakeLocked(agent string) {
	w := r.wakeOfLocked(agent)
	if w.running {
		w.again = true
		return
	}
	if r.spawnLocked(func() { r.runRounds(agent) }) {
		w.running = true
	}
}

// wakeOfLocked is agent's round state, made when it has none.
func (r *JoinedAgents) wakeOfLocked(agent string) *agentWake {
	w, ok := r.wakes[agent]
	if !ok {
		w = &agentWake{}
		r.wakes[agent] = w
	}
	return w
}

// tidyLocked drops agent's round state once it holds nothing: no round
// runs, no check is armed, and no interval or retry wait is still to end.
// Where only that wait keeps it, it arms the agent's forget timer for the
// wait's end, when it is dropped: an agent owed nothing meets no event that
// would tidy it, and each id a JOIN named would otherwise keep its state
// for the life of the process. A check armed meanwhile holds it, and the
// end of that check's round tidies it again (runRounds).
func (r *JoinedAgents) tidyLocked(agent string, w *agentWake) {
	if w.running || w.timer != nil {
		return
	}
	now := r.cfg.Clock.Now()
	end := w.retryAt
	if !w.lastSent.IsZero() {
		if free := w.lastSent.Add(r.cfg.Interval); free.After(end) {
			end = free
		}
	}
	if now.Before(end) {
		if w.forget == nil && !r.closed {
			w.forget = r.cfg.Clock.AfterFunc(end.Sub(now), func() { r.forgetWake(agent, w) })
		}
		return
	}
	if w.forget != nil {
		w.forget.Stop()
	}
	delete(r.wakes, agent)
}

// forgetWake is the end of the wait that kept agent's round state w
// (tidyLocked): it drops the state unless a round or a check holds it now,
// or the agent's state is a newer one.
func (r *JoinedAgents) forgetWake(agent string, w *agentWake) {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	if r.closed || r.wakes[agent] != w {
		return
	}
	w.forget = nil
	r.tidyLocked(agent, w)
}

// spawnLocked runs f on a goroutine of the roster's own, which shutdown
// waits for, and reports false, running nothing, once the roster has shut
// down.
func (r *JoinedAgents) spawnLocked(f func()) bool {
	if r.closed {
		return false
	}
	r.pending++
	r.work.Add(1)
	go func() {
		defer func() {
			r.wmu.Lock()
			r.pending--
			r.wmu.Unlock()
			r.work.Done()
		}()
		f()
	}()
	return true
}

// idle reports whether no goroutine of the roster's runs or is about to: a
// test reads it, once the events it made have been handled.
func (r *JoinedAgents) idle() bool {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	return r.pending == 0
}

// runRounds checks agent until no event came during the last check.
func (r *JoinedAgents) runRounds(agent string) {
	for {
		r.roundOf(agent)
		r.wmu.Lock()
		w := r.wakeOfLocked(agent)
		if w.again && !r.closed {
			w.again = false
			r.wmu.Unlock()
			continue
		}
		w.running, w.again = false, false
		r.tidyLocked(agent, w)
		r.wmu.Unlock()
		return
	}
}

// dueWork is what one agent is owed, read from the store alone (dueOf).
type dueWork struct {
	// now: a round now would send a pointer: a flight to send again, a
	// last pointer, or a pointer to new lines whose interval has passed.
	now bool
	// retry: a read or a write of the store failed, so what it would have
	// found is checked again storeRetryWait after this check began (arm).
	retry bool
	// interval: new lines wait for the end of the interval since the start
	// of the agent's last round that sent a pointer. nextMs: new lines are
	// in a millisecond the range may not end in yet (rangeCap), and can be
	// named once it has passed.
	interval bool
	nextMs   bool
}

// roundFailure is what failed in an agent's round or check (arm): nothing, a
// read or a write of the unit's own store, or a send whose answer did not
// show that Envoy stored the pointer. Each goes again after a wait of its
// own, and a failed send's wait, one interval, is the longer: it outranks a
// store fault in the same round.
type roundFailure int

const (
	failedNothing roundFailure = iota
	failedStore
	failedSend
)

// roundOf checks agent, and runs its round when it is owed a pointer. Every
// event and timer of the agent comes to this. First, from the store alone,
// it reads what the agent is owed (dueOf): an agent owed nothing gets no
// round, which reads no registry and sends nothing. Then the round, under
// ONE deadline of the agent's own (agentRoundWait): the agent's registry
// read, its bind and gone check by that answer, and its sends, oldest
// obligation first (planAgent, sendAgent). Last, from the store again, it
// arms the agent's next check: one interval after the round's start for a
// send whose answer did not show that Envoy stored it, storeRetryWait after
// it for a read or a write of the store that failed, or at the end of the
// agent's interval for new lines that wait for it (arm).
//
// The round's three steps keep the order R5 fixes. An agent Envoy reports
// gone stopped listening an hour ago: a send that came first would hand it a
// pointer it cannot read and end its join at once, and a bind that came
// first would list it for a meeting that began after it went away.
//
// It runs no round while the unit's Envoy session is closed, and arms
// nothing: the session's open checks the agent (EnvoyOpened). While a failed
// send waits for its retry, the agent's next round is that retry: the resend
// goes before any newer pointer, the first send of a last pointer included,
// so an agent hears its pointers in order, and an Envoy that fails gets one
// round for each agent in each interval, not one for each event. A store
// fault's retry holds the agent the same way, for storeRetryWait, so a store
// that keeps failing costs one check of each agent in each storeRetryWait.
//
// Its pointer_round line is written where the round ends, a gone agent's
// included, and names the round's meeting (roundMeeting).
func (r *JoinedAgents) roundOf(agent string) {
	if r.life.Err() != nil || !r.envoyOpen() {
		return
	}
	began := r.cfg.Clock.Now()
	lastSent, retryAt := r.roundTimes(agent)
	if began.Before(retryAt) {
		r.armRetry(agent, retryAt)
		return
	}
	liveDue := r.liveDue(lastSent, began)
	// The clock, then the manager, then the lines: rangeCap holds only in
	// that order.
	upTo, byClock := r.rangeCap()
	due := r.dueOf(agent, upTo, byClock, liveDue)
	if !due.now {
		r.arm(agent, due, upTo, lastSent, began, failedNothing)
		return
	}
	r.disarm(agent)
	round, cancel := context.WithTimeout(r.life, agentRoundWait)
	defer cancel()
	timing := r.startPointerRound()
	answered := r.readAgent(round, agent, timing)
	items, live, gone, planFault := r.planAgent(agent, upTo, liveDue, answered)
	sent, failed := false, failedNothing
	if planFault {
		failed = failedStore
	}
	if !gone {
		var sendFailed roundFailure
		sent, sendFailed = r.sendAgent(round, agent, items, timing)
		failed = max(failed, sendFailed)
	}
	r.writePointerRound(timing, roundMeeting(items, live), agent)
	if sent {
		r.sentPointer(agent, began)
	}
	// What the agent is still owed once the round is over is what it could
	// not send, or what an event gave it meanwhile. A pointer that failed
	// goes again in the agent's next round, under the same key. A gone
	// agent still owed a pointer is one whose end the store did not take.
	now := r.cfg.Clock.Now()
	lastSent, _ = r.roundTimes(agent)
	upTo, byClock = r.rangeCap()
	after := r.dueOf(agent, upTo, byClock, r.liveDue(lastSent, now))
	if gone && after.now {
		failed = max(failed, failedStore)
	}
	r.arm(agent, after, upTo, lastSent, began, failed)
}

// roundTimes are the start of agent's last round that sent a pointer, and
// when its failed send goes again; each zero when none.
func (r *JoinedAgents) roundTimes(agent string) (lastSent, retryAt time.Time) {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	if w, ok := r.wakes[agent]; ok {
		return w.lastSent, w.retryAt
	}
	return time.Time{}, time.Time{}
}

// liveDue reports whether a round at now may send a pointer to new lines:
// no round that started in the interval before it sent a pointer, live or
// last.
func (r *JoinedAgents) liveDue(lastSent, now time.Time) bool {
	return lastSent.IsZero() || !now.Before(lastSent.Add(r.cfg.Interval))
}

// sentPointer records that the round that started at began sent agent a
// pointer, live or last, which starts the agent's interval: spec v29's
// Design counts one interval "since the start of the agent's previous
// round", and excepts only the first send of a last pointer, which waits
// for none. So a round that sent only a last pointer holds back the next
// meeting's first pointer for one interval from its start, and that line
// still waits at most one interval and one round's deadline, R3's 90 s.
func (r *JoinedAgents) sentPointer(agent string, began time.Time) {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	r.wakeOfLocked(agent).lastSent = began
}

// disarm stops agent's armed check: the round that runs now sends what it
// was armed for, and arms afresh what it leaves.
func (r *JoinedAgents) disarm(agent string) {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	w := r.wakeOfLocked(agent)
	if w.timer != nil {
		w.timer.Stop()
		w.timer, w.due = nil, time.Time{}
	}
	w.retryAt = time.Time{}
}

// arm arms agent's next check by what it is owed (due) after its round, or
// after a check that ran no round; began is when that round or check
// started. A pointer whose send failed (failedSend, sendAgent) goes again in
// the agent's next round, one interval after began. What a failed read or
// write of the store cut short (failedStore, due.retry) is checked again
// storeRetryWait after began. Every newer pointer waits behind either. A
// round that failed in nothing and left a pointer owed was planned from a
// row that changed under it, or an event gave the agent a new pointer while
// it ran, as a meeting's end does: the agent is checked again at once, and
// after a second such round in a row it waits one interval, as a failed send
// does. New lines alone check the agent when they can go: at the end of the
// interval since lastSent, and no sooner than the millisecond after upTo
// when the newest of them is in a millisecond the range could not take yet
// (rangeCap). A cap set by a line the manager has stamped and not yet stored
// arms nothing: the end of that line's store, whether the store took it or
// refused it, is an event (LinesStored).
//
// A check due by now is no timer: the agent is checked once more (again).
func (r *JoinedAgents) arm(agent string, due dueWork, upTo int64, lastSent, began time.Time, failed roundFailure) {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	if r.closed {
		return
	}
	w := r.wakeOfLocked(agent)
	now := r.cfg.Clock.Now()
	rechecked := w.rechecked
	w.rechecked = false
	switch {
	case failed == failedSend:
		w.retryAt = began.Add(r.cfg.Interval)
		r.armAtLocked(agent, w, w.retryAt, now)
	case failed == failedStore || due.retry:
		w.retryAt = began.Add(storeRetryWait)
		r.armAtLocked(agent, w, w.retryAt, now)
	case due.now && rechecked:
		w.retryAt = began.Add(r.cfg.Interval)
		r.armAtLocked(agent, w, w.retryAt, now)
	case due.now:
		w.rechecked, w.again = true, true
	case due.interval || due.nextMs:
		if w.again {
			// An event came while this round ran: the agent is checked
			// once more and arms what that check leaves.
			return
		}
		var at time.Time
		if due.interval {
			at = lastSent.Add(r.cfg.Interval)
		}
		if next := time.UnixMilli(upTo + 2); due.nextMs && next.After(at) {
			at = next
		}
		r.armAtLocked(agent, w, at, now)
	}
}

// armRetry makes sure a check of agent is armed for at, when what failed
// goes again: a check that finds the agent waiting for its retry runs no
// round (roundOf), so the retry must have its timer.
func (r *JoinedAgents) armRetry(agent string, at time.Time) {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	if r.closed {
		return
	}
	r.armAtLocked(agent, r.wakeOfLocked(agent), at, r.cfg.Clock.Now())
}

// armAtLocked arms one check of agent at at, with wmu held. A check due by
// now is no timer: the agent is checked once more (again). A check earlier
// than the one armed replaces it; a later one leaves it.
func (r *JoinedAgents) armAtLocked(agent string, w *agentWake, at, now time.Time) {
	if !at.After(now) {
		w.again = true
		return
	}
	if w.timer != nil {
		if !w.due.After(at) {
			return
		}
		w.timer.Stop()
	}
	w.gen++
	gen := w.gen
	w.due = at
	w.timer = r.cfg.Clock.AfterFunc(at.Sub(now), func() { r.fired(agent, gen) })
}

// fired is agent's armed check falling due: the agent is checked, unless a
// newer check replaced this one.
func (r *JoinedAgents) fired(agent string, gen uint64) {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	w, ok := r.wakes[agent]
	if !ok || w.gen != gen || w.timer == nil {
		return
	}
	w.timer, w.due = nil, time.Time{}
	r.wakeLocked(agent)
}

// dueOf is what agent is owed now, read from the store alone, under r.mu: it
// reads no registry and sends nothing. It first ends each join whose
// meeting is over, as every round does, so a round its timer started acts
// on no join whose meeting ended unseen. An agent whose LEAVE the roster
// holds is owed nothing yet: the hold's end checks it (releaseLocked).
//
// It writes a journal line when upTo, the newest time a pointer may name
// now, is below where a join of the meeting recording begins its next range
// (sinceOf): the clock was set back past the to_ms of that join's last
// pointer, so a line stored now is stamped at or below it, and no pointer
// names it, the last pointer included, since each range begins where the
// one before it ended. The store cannot tell such a line from one a pointer
// named, as both are below that to_ms, so the roster reads the clock
// instead: a flush's event checks each agent right after its lines are
// stamped, so the line is written for each line stored while the clock is
// behind, unless the agent's check comes only once the clock has passed
// that to_ms again. It is written at every check while the clock is
// behind, a check no line started included.
func (r *JoinedAgents) dueOf(agent string, upTo int64, byClock, liveDue bool) dueWork {
	r.mu.Lock()
	defer r.mu.Unlock()
	var due dueWork
	if _, held := r.leaving[agent]; held {
		return due
	}
	unsettled, err := r.sweepEndedMeetingsLocked()
	if err != nil || slices.ContainsFunc(unsettled, func(u unsettledJoin) bool { return u.agent == agent }) {
		due.retry = true
	}
	// A meeting that could not be read is no meeting that stores no lines:
	// the check is made again, and no live pointer is planned meanwhile.
	_, live, err := r.meetingNowLocked()
	if err != nil {
		due.retry = true
	}
	work, err := r.agentWorkLocked(agent, live, upTo, byClock, liveDue)
	if err != nil {
		due.retry = true
	}
	due.now, due.interval, due.nextMs = len(work.items) > 0, work.interval, work.nextMs
	// A join that waits for a meeting is owed what its bind would make it
	// owed: the last pointer of a meeting that has ended, or the lines of
	// the meeting recording. The round binds it by the agent's answer
	// (planAgent); this reads only whether there is anything to bind to.
	open, err := r.open()
	if err != nil {
		due.retry = true
		return due
	}
	for i := range open {
		a := &open[i]
		if a.Agent != agent {
			continue
		}
		if a.SessionID != "" {
			if since := sinceOf(a); a.SessionID == live && upTo < since {
				r.cfg.Logf("voice: the clock was set back past the last pointer to %s in the meeting %q: a line stored now is stamped at or below its to_ms %d, where the next range begins, so no pointer names it (a range may end at %d now)", agent, live, since, upTo)
			}
			continue
		}
		meeting, err := r.meetingForLocked(a, live, nil)
		if err != nil {
			due.retry = true
			continue
		}
		switch {
		case meeting.ID == "":
		case meeting.EndedAt != nil:
			due.now = true
		default:
			lines, err := r.cfg.Store.SegmentsInRange(meeting.ID, 0, upTo)
			switch {
			case err != nil:
				due.retry = true
			case len(lines) > 0 && liveDue:
				due.now = true
			case len(lines) > 0:
				due.interval = true
			case byClock:
				later, err := r.cfg.Store.SegmentsInRange(meeting.ID, upTo, math.MaxInt64)
				due.retry = due.retry || err != nil
				due.nextMs = due.nextMs || (err == nil && len(later) > 0)
			}
		}
	}
	return due
}

// pointerRound is what one agent's round spent and sent, for the
// pointer_round line it writes where it ends (roundOf). registry and sends
// are each only a wait on Envoy, the registry read and the sends' calls, so
// their sum is all the time Envoy held that round; the store's writes and
// the wait for the agent's send lock count in the whole round alone.
// pointers counts the sends Envoy took. The line is plain logging (spec
// v17): R3's one bound, 90 s, has no exception, and the 15 s cap bounds the
// registry read alone (registryReadWait). nil while the roster has no
// Timing hook, which reads no clock for it.
type pointerRound struct {
	started  time.Time
	registry time.Duration
	sends    time.Duration
	pointers int
}

// startPointerRound starts the line of one agent's round, nil when no
// Timing hook writes it.
func (r *JoinedAgents) startPointerRound() *pointerRound {
	if r.cfg.Timing == nil {
		return nil
	}
	return &pointerRound{started: r.cfg.Clock.Now()}
}

// begin is when a wait on Envoy begins, by the roster's clock.
func (t *pointerRound) begin(r *JoinedAgents) time.Time {
	if t == nil {
		return time.Time{}
	}
	return r.cfg.Clock.Now()
}

// read counts the registry read that began at began.
func (t *pointerRound) read(r *JoinedAgents, began time.Time) {
	if t != nil {
		t.registry += r.cfg.Clock.Now().Sub(began)
	}
}

// sent counts the send that began at began, and its pointer when it went.
func (t *pointerRound) sent(r *JoinedAgents, began time.Time, went bool) {
	if t == nil {
		return
	}
	t.sends += r.cfg.Clock.Now().Sub(began)
	if went {
		t.pointers++
	}
}

// roundMeeting is the meeting a round's pointer_round line names: that of
// the newest pointer the round planned, so the round that sends a meeting's
// last pointer names that meeting, which no longer records; with none
// planned, live, the meeting the round read as recording, "" while none did.
func roundMeeting(items []pointer, live string) string {
	if n := len(items); n > 0 {
		return items[n-1].sessionID
	}
	return live
}

// writePointerRound writes the pointer_round line of one agent's round,
// stamped now, where that round ends. sessionID is the round's meeting
// (roundMeeting). It carries ids and counts alone, nothing of a meeting's
// words.
func (r *JoinedAgents) writePointerRound(t *pointerRound, sessionID, agent string) {
	if t == nil {
		return
	}
	round := r.cfg.Clock.Now().Sub(t.started)
	r.cfg.Timing("pointer_round", sessionID, monoclock.Now(),
		"agent", agent,
		"registry_ms", t.registry.Milliseconds(),
		"sends_ms", t.sends.Milliseconds(),
		"round_ms", round.Milliseconds(),
		"pointers", t.pointers)
}

// planAgent binds the agent's waiting join by the answer this round read for
// it, applies that answer to its rows and plans its pointers. It takes r.mu
// and no send lock, and holds r.mu for no network call.
//
// It reads the meeting and its phase here, under r.mu and at the bind
// (B5(b)): a round that read it before it took the lock would bind a join to
// a meeting whose end had been written meanwhile, and send a live pointer of
// a meeting that had stopped recording. The read takes the recorder's
// manager's own lock for a moment and waits on nothing else, as a JOIN's
// does (Join, and the lock rule at mu). It returns that meeting, live, ""
// while none records, or while it could not be read.
//
// It reports the agent gone, which sends it nothing, also when the write
// that ends its join failed: the agent stopped listening an hour ago either
// way. An agent marked gone (gone) is gone whatever this round's answer
// says, and its binds were decided by the answer that marked it, so this
// one binds none of its waiting joins.
//
// fault reports a read of the store that failed: the meeting, or the rows
// the plan is made from. The pointers it could plan go all the same, and
// the agent is checked again storeRetryWait after the round began (arm).
func (r *JoinedAgents) planAgent(agent string, upTo int64, liveDue bool, answered map[string]envoy.SessionInfo) (items []pointer, live string, gone, fault bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, live, meetingErr := r.meetingNowLocked()
	if _, marked := r.gone[agent]; !marked {
		r.bindWaitingOfRoundLocked(agent, live, answered)
	}
	if r.applyAnswerLocked(agent, answered) {
		return nil, live, true, false
	}
	work, err := r.agentWorkLocked(agent, live, upTo, false, liveDue)
	return work.items, live, false, meetingErr != nil || err != nil
}

// agentWork is what agentWorkLocked plans for one agent: the pointers it
// may send now, and whether new lines wait for the end of its interval or
// for the next millisecond (dueWork).
type agentWork struct {
	items    []pointer
	interval bool
	nextMs   bool
}

// agentWorkLocked is what one agent may be sent now, oldest obligation
// first: for each of its joins, in the order they were made, the pointer
// whose send is out and then the pointer the join owes behind it — the last
// pointer of a meeting that ended, or the live pointer of live, the meeting
// whose lines are stored now (liveMeeting), when liveDue says the agent's
// interval since its last round that sent a pointer has passed. An agent
// hears the end of the meeting it listened to before the first pointer of
// the next one, and in the same round: a last pointer that was owed must not
// push a stored line of the next meeting past the 90 s R3 gives it.
//
// New lines that may not go yet are reported, not planned: interval when
// liveDue holds them back, nextMs when byClock (rangeCap's cap is the clock's)
// and the only lines stored are past upTo, in the millisecond that runs.
// Both are read only where nothing is planned (arm): a pointer planned is
// itself the agent's next check, so no read past upTo is made for it.
//
// A live range begins where the flight ends (sinceOf), so the pointers of a
// join tile its meeting's lines whatever an answer did: a line is named
// once, and none is left for nobody to name.
//
// It reports the first read that failed, with the pointers it could plan
// all the same: a failed read of the joins owed a last pointer plans
// nothing, since a newer pointer must not go before an owed one.
func (r *JoinedAgents) agentWorkLocked(agent, live string, upTo int64, byClock, liveDue bool) (agentWork, error) {
	var work agentWork
	owed, err := r.owedLocked()
	if err != nil {
		return work, err
	}
	open, err := r.open()
	if err != nil {
		return work, err
	}
	for i := range owed {
		a := &owed[i]
		if a.Agent == agent {
			work.items = append(work.items, obligationsOf(a)...)
		}
	}
	var first error
	for i := range open {
		a := &open[i]
		if a.Agent != agent {
			continue
		}
		work.items = append(work.items, obligationsOf(a)...)
		// Fast path; the write of the flight decides. A join bound to
		// another meeting would be planned with the live meeting's id
		// (below), and StoreJoinedAgentFlight writes no flight on a row that
		// names a different meeting, so that pointer is not sent.
		if live == "" || a.SessionID != live {
			continue
		}
		since := sinceOf(a)
		lines, err := r.cfg.Store.SegmentsInRange(live, since, upTo)
		if err != nil {
			r.cfg.Logf("voice: count the new lines of the meeting %q for %s: %v", live, a.Agent, err)
			first = cmp.Or(first, err)
			continue
		}
		if len(lines) == 0 {
			if byClock {
				later, err := r.cfg.Store.SegmentsInRange(live, max(since, upTo), math.MaxInt64)
				first = cmp.Or(first, err)
				work.nextMs = work.nextMs || (err == nil && len(later) > 0)
			}
			continue
		}
		if !liveDue {
			work.interval = true
			continue
		}
		work.items = append(work.items, pointer{
			join:      a.ID,
			agent:     a.Agent,
			sessionID: live,
			since:     since,
			to:        lines[len(lines)-1].Timestamp.UnixMilli(),
			lines:     len(lines),
		})
	}
	return work, first
}

// sendAgent sends one agent's pointers, in the order planned, and stops at
// the first that does not reach Envoy: the ones behind it wait for the
// agent's next round, where they come after it again, so an agent hears the
// end of one meeting before the first pointer of the next. It reports
// whether a pointer went out, live or last, that Envoy stored or whose
// answer was lost, whose round's start the agent's interval then runs from
// (sentPointer), and what failed: a send whose
// answer did not show that Envoy stored it (failedSend), which goes again in
// the agent's next round one interval after this one started, or a read or a
// write of the store that kept a pointer from going (failedStore), which
// goes again storeRetryWait after it started.
//
// The lock rule: it takes the agent's send lock around its sends and around
// nothing else — no registry read, no bind, no gone check — and r.mu is
// taken inside the two writes below, each for a moment, never the other way
// round. One sender for one agent at a time is what makes the row's flight
// the one record of the pointer whose send is out.
func (r *JoinedAgents) sendAgent(ctx context.Context, agent string, items []pointer, timing *pointerRound) (sent bool, failed roundFailure) {
	if len(items) == 0 {
		return false, failedNothing
	}
	lock := r.senderOf(agent)
	defer r.releaseSender(agent, lock)
	lock.Lock()
	defer lock.Unlock()
	for _, p := range items {
		out := r.flyPointer(ctx, p, timing)
		sent = sent || out == flightLanded || out == flightLost
		switch out {
		case flightLanded:
			continue
		case flightLost:
			return sent, failedSend
		case flightFault:
			return sent, failedStore
		case flightHeld, flightStale:
			return sent, failedNothing
		}
		panic(fmt.Sprintf("voice: no rule for the flight outcome %d", out))
	}
	return sent, failedNothing
}

// flightOutcome is what became of one pointer a round planned (flyPointer).
type flightOutcome int

const (
	// flightGo: the flight is written, and the pointer may go (beginFlight).
	flightGo flightOutcome = iota
	// flightLanded: sent, and the answer shows that Envoy stored it.
	flightLanded
	// flightLost: sent, and the answer does not show that Envoy stored it.
	// Its flight stays on the row, and it goes again under the same key.
	flightLost
	// flightFault: not sent, as a read or a write of the store failed. It
	// goes again in the agent's next round, storeRetryWait after this one
	// began (arm).
	flightFault
	// flightHeld: not sent, as the agent's LEAVE is held (leaving).
	flightHeld
	// flightStale: not sent, as the row no longer owes it as the round
	// planned it: a JOIN, a LEAVE, a meeting's end, a sweep or an answer
	// that the agent is gone ran meanwhile, or its meeting no longer stores
	// lines (owesPointerLocked), or the agent is marked gone (gone). The
	// agent is checked again at once, and planned from the row as it is now.
	flightStale
)

// agentSender is the send lock of one agent and the count of its senders
// that hold it or wait for it, which is read and written under r.mu.
type agentSender struct {
	sync.Mutex
	senders int
}

// senderOf is the send lock of agent, made when it has none, with this
// sender counted on it. It takes r.mu to read the map and gives the lock
// back unheld, since a send lock is never taken while r.mu is held. The
// sender gives its count back with releaseSender once it has unlocked.
func (r *JoinedAgents) senderOf(agent string) *agentSender {
	r.mu.Lock()
	defer r.mu.Unlock()
	lock, made := r.senders[agent]
	if !made {
		lock = &agentSender{}
		r.senders[agent] = lock
	}
	lock.senders++
	return lock
}

// releaseSender uncounts one sender of agent from lock, and drops the lock
// from the map once no sender holds it or waits for it. A lock dropped
// while a second sender still waited for it would let a third make a lock
// of its own and send beside the second, which the count rules out.
func (r *JoinedAgents) releaseSender(agent string, lock *agentSender) {
	r.mu.Lock()
	defer r.mu.Unlock()
	lock.senders--
	if lock.senders == 0 && r.senders[agent] == lock {
		delete(r.senders, agent)
	}
}

// flyPointer sends one pointer: it writes the flight on the join's row, it
// sends, and it lands the flight when the answer proves Envoy holds the
// message. It reports what became of the pointer: the pointers behind it
// go on only after flightLanded.
//
// The flight is written before the send and is the only record of it. A
// restart, a lost answer, or a crash between the send and the landing write
// leaves it on the row, and the agent's next round carries it again first, with the fields it was sent with and so under the same key
// (pointerKey), so Envoy stores one copy and the agent is told of each line
// once. A write that fails, or that reports the row no longer listening to
// that meeting, sends nothing.
func (r *JoinedAgents) flyPointer(ctx context.Context, p pointer, timing *pointerRound) flightOutcome {
	if p.ended {
		// A last pointer whose meeting the unit no longer has says so, in
		// place of where to see the meeting's refinement. It changes the
		// text and not the key, so it is no part of the flight. It is read
		// before the flight is written. A flight written before a LEAVE is
		// on its way, and the LEAVE cannot call it back, so nothing that can
		// wait may stand between the write and the send: a store read can
		// wait, on the unit up to the store's busy timeout.
		p.deleted = r.meetingDeleted(p.sessionID)
	}
	if out := r.beginFlight(p); out != flightGo {
		// Every refusal holds the pointers behind it, so an agent hears
		// the end of one meeting before the next one.
		return out
	}
	if err := r.send(ctx, p, timing); err != nil {
		if p.ended {
			r.cfg.Logf("voice: tell %s that the meeting %q ended: %v", p.agent, p.sessionID, err)
		} else {
			r.cfg.Logf("voice: tell %s of %d new lines: %v", p.agent, p.lines, err)
		}
		return flightLost
	}
	r.landFlight(p)
	return flightLanded
}

// beginFlight writes on the join's row the pointer whose send is about to
// go, and reports flightGo when it may go, or why it may not (flightOutcome).
// Nothing is sent when the write fails — the unit could then tell neither
// that the pointer went nor that it did not — and nothing when the rows
// cannot be read, or the row has moved on from the pointer
// (owesPointerLocked), or no longer listens to that meeting, which is what
// the store reports false for, or the agent is marked gone (gone): an answer
// read it gone after the round planned, and the store did not take that
// answer's end, so the row still owes the pointer.
func (r *JoinedAgents) beginFlight(p pointer) flightOutcome {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, held := r.leaving[p.agent]; held {
		r.cfg.Logf("voice: %s asked to leave and its LEAVE has not held yet, so its pointer is not sent", p.agent)
		return flightHeld
	}
	if _, gone := r.gone[p.agent]; gone {
		r.cfg.Logf("voice: Envoy reported %s gone and the end of its join is not written yet, so its pointer is not sent", p.agent)
		return flightStale
	}
	if out := r.owesPointerLocked(p); out != flightGo {
		return out
	}
	stored, err := r.cfg.Store.StoreJoinedAgentFlight(p.join, p.sessionID, storage.PointerFlight{SinceMs: p.since, ToMs: p.to, Lines: p.lines, Ended: p.ended})
	if err != nil {
		r.cfg.Logf("voice: write the pointer of %s before its send: %v", p.agent, err)
		return flightFault
	}
	if !stored {
		r.cfg.Logf("voice: the join of %s no longer listens to the meeting %q, so its pointer is not sent", p.agent, p.sessionID)
		return flightStale
	}
	return flightGo
}

// owesPointerLocked reads the row the pointer was planned from, in the
// moment before its send, and reports whether the row still owes exactly
// this pointer, flightGo, or why not. A round plans with no lock held and
// sends with none, so a JOIN, a LEAVE, a meeting's end or a sweep runs in
// that time, and an agent that left gets no pointer, live or last (R5),
// while a round sends nothing of a meeting that has ended.
//
// Three rows owe a pointer, and no other does: one whose flight is this
// pointer, which is the resend of a send whose answer proved nothing; an
// open join of the meeting the pointer names whose next range begins where
// it begins, while that meeting is still the one whose lines are stored now
// (meetingNowLocked); and a join owed exactly this last range. A LEAVE, an
// unbind and an agent Envoy reports gone clear the flight and what the join
// was owed, so none of the three holds for them; where the writes of a gone
// answer failed, the gone mark stops the pointer first (beginFlight). The
// store's own write cannot decide this: it writes a flight on a row that
// has ended, which the last pointer of a meeting needs.
//
// The first send of a live pointer goes only while its meeting stores lines:
// the unit sends no pointer for a new line after the end (spec, "The
// pointer"), and the lines it would name are the last pointer's. An end
// whose count of the lines failed leaves the join open until a later call
// of the sealed hook or a sweep fixes its last range, so the open row alone
// does not tell the end. The resend of a live flight still goes after the
// end: its send is out already, and the last pointer begins where it ends.
//
// Every refusal holds the pointers behind it, so an agent hears the end of
// one meeting before the next one: a row that owes the pointer no more is
// flightStale, and the agent is planned again from the row as it is now.
// Stopping there holds back nothing the agent is still owed: a LEAVE, an
// unbind and an answer that the agent is gone forget each pointer it is
// owed and end its open join, and one round of an agent runs at a time, so
// no other send lands a pointer between this round's plan and its send.
//
// A read of the rows that fails is flightFault: a row the read did not
// return is no row that owes nothing, and taken for one it let the next
// meeting's pointer go before the resend of a last pointer (spec v17: the
// resend goes before any newer pointer to that agent). So is a read of the
// meeting that fails: read as no meeting, it would drop a live pointer as one
// whose meeting stores no lines. The agent's next round reads them again and
// sends the pointers in order.
func (r *JoinedAgents) owesPointerLocked(p pointer) flightOutcome {
	rows, err := r.joinedRowsLocked()
	if err != nil {
		r.cfg.Logf("voice: the joins could not be read before the pointer of %s for the meeting %q, so it and the pointers behind it wait for the agent's next round", p.agent, p.sessionID)
		return flightFault
	}
	for i := range rows {
		a := &rows[i]
		if a.ID != p.join || a.SessionID != p.sessionID {
			continue
		}
		if f := a.Flight; f != nil && f.SinceMs == p.since && f.ToMs == p.to && f.Ended == p.ended {
			return flightGo
		}
		if p.ended {
			if a.Owed != nil && *a.Owed == (storage.OwedPointer{SinceMs: p.since, ToMs: p.to, Lines: p.lines}) {
				return flightGo
			}
			r.cfg.Logf("voice: %s is no longer owed the last pointer of the meeting %q, so it is not sent", p.agent, p.sessionID)
			return flightStale
		}
		if a.LeftAt.IsZero() && sinceOf(a) == p.since {
			_, live, err := r.meetingNowLocked()
			if err != nil {
				r.cfg.Logf("voice: the meeting %q could not be read before the pointer of %s, so it and the pointers behind it wait for the agent's next round", p.sessionID, p.agent)
				return flightFault
			}
			if live != p.sessionID {
				r.cfg.Logf("voice: the meeting %q no longer stores its lines now, so the new lines of %s go in its last pointer", p.sessionID, p.agent)
				return flightStale
			}
			return flightGo
		}
		r.cfg.Logf("voice: the join of %s changed before its pointer was sent, so it is not sent", p.agent)
		return flightStale
	}
	if p.ended {
		r.cfg.Logf("voice: %s is no longer owed the last pointer of the meeting %q, so it is not sent", p.agent, p.sessionID)
		return flightStale
	}
	r.cfg.Logf("voice: the join of %s is gone, so its pointer of the meeting %q is not sent", p.agent, p.sessionID)
	return flightStale
}

// landFlight records the pointer Envoy holds: in one statement the join's
// cursor moves to where the range ends and the flight goes
// (storage.SQLiteStore.LandJoinedAgentPointer). It matches the flight and
// not an open join (ruling V1), so a join that ended while its send was out
// lands its pointer too and keeps no flight for ever. A last pointer that
// landed is owed no more.
//
// A write that fails, and an answer that matches no flight, leave the row as
// it is: the agent's next round finds the flight and sends it again under
// its own key, which Envoy answers as the duplicate it is.
func (r *JoinedAgents) landFlight(p pointer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	landed, err := r.cfg.Store.LandJoinedAgentPointer(p.join, p.sessionID, p.since, p.to)
	if err != nil {
		r.cfg.Logf("voice: record the pointer Envoy holds for %s: %v", p.agent, err)
		return
	}
	if !landed {
		r.cfg.Logf("voice: the join of %s changed while its pointer was sent, so the pointer is not recorded", p.agent)
		return
	}
	if !p.ended {
		return
	}
	if err := r.cfg.Store.ForgetOwedPointer(p.join); err != nil {
		r.cfg.Logf("voice: forget the last pointer of %s: %v", p.agent, err)
	}
}

// sinceOf is where a join's next range starts: the end of the pointer whose
// send is out, when one is, and the row's cursor otherwise.
//
// A flight names lines the agent reads from Envoy's copy, whether the unit
// read the answer or not: its pointer is resent under the same key until an
// answer proves the copy is there. So the range after it begins at its end,
// and no line is named twice. The last range a meeting's end fixes begins
// there too (B3), which is why the seal waits for no send and for no Envoy.
func sinceOf(a *storage.JoinedAgent) int64 {
	if a.Flight != nil && a.Flight.ToMs > a.SinceMs {
		return a.Flight.ToMs
	}
	return a.SinceMs
}

// rangeCap is the newest stored time a send's pointer may name, read before
// the lines are and in this order: the clock, then the recorder's manager.
// byClock reports that the clock set the cap, not a line the manager has
// stamped and not yet written: a line stored past the cap then waits only for
// its millisecond to pass, and the agent is checked for it then (arm). A cap the
// manager set needs no wake: the end of that line's store is itself an event
// (LinesStored), whether the store took the line or refused it
// (session.Manager.flushBuffer), so a line held behind a refused one is
// checked as soon as the refused one is no longer pending.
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
// send hands an agent, and the next range begins where this one ended.
func (r *JoinedAgents) rangeCap() (upTo int64, byClock bool) {
	upTo = r.now().UnixMilli() - 1
	if r.cfg.Appends == nil {
		return upTo, true
	}
	pending := r.cfg.Appends.EarliestPendingAppend()
	if pending.IsZero() {
		return upTo, true
	}
	if below := pending.UTC().UnixMilli() - 1; below < upTo {
		return below, false
	}
	return upTo, true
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
			since := sinceOf(a)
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
	since := sinceOf(a)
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

// readAgent asks Envoy about one agent, with no lock held: the send lock is
// taken only for sends and never here, and r.mu is never held across the
// network. ctx carries that agent's one send deadline (agentRoundWait), and
// the read takes at most registryReadWait of it, so a registry that never
// answers leaves the agent's sends the rest. An answer that does not come
// leaves the map empty, which binds and checks nothing for this agent and
// sends it its pointers all the same.
//
// The span it waits for that answer, whether or not one comes, is the
// send's registry_ms.
func (r *JoinedAgents) readAgent(ctx context.Context, agent string, timing *pointerRound) map[string]envoy.SessionInfo {
	read, cancel := context.WithTimeout(ctx, registryReadWait)
	defer cancel()
	began := timing.begin(r)
	info, err := r.cfg.Envoy.Lookup(read, agent)
	timing.read(r, began)
	if err != nil {
		r.cfg.Logf("voice: read the Envoy session of the joined %s: %v", agent, err)
		return nil
	}
	return map[string]envoy.SessionInfo{agent: info}
}

// applyAnswerLocked applies the registry's answer for one agent to that
// agent's rows: it ends the join of an agent Envoy reports gone, drops the
// last pointer that join was owed and the flight of one whose end is already
// written, since no send can reach it, and it writes the Envoy session title
// of an agent still there, which a meeting's page lists. It checks each
// binding of the agent no answer has checked yet (checkBindingsLocked).
//
// An agent an earlier answer read gone whose writes did not all go through
// (gone) is gone here whatever this answer says, and also with no answer at
// all: its join ended at the leave time that answer gave, and the writes are
// made again at that time. The mark is set when a write fails, or when the
// rows could not all be read, and goes once every write goes through.
//
// It reports the agent gone, which sends it nothing, whether or not those
// writes went through: it stopped listening an hour ago (goneAt).
func (r *JoinedAgents) applyAnswerLocked(agent string, answered map[string]envoy.SessionInfo) bool {
	info, read := answered[agent]
	at, gone := r.gone[agent]
	if !gone && read {
		at, gone = r.goneAt(info)
	}
	if !read && !gone {
		return false
	}
	// A failed read is logged (open, owedLocked); the rows it returned are
	// still answered, and the next round reads them all again.
	rows, err := r.joinedRowsLocked()
	failed := err != nil
	for i := range rows {
		a := &rows[i]
		if a.Agent != agent {
			continue
		}
		if !gone {
			if info.Title != "" && info.Title != a.Title {
				if err := r.cfg.Store.SetJoinedAgentTitle(a.ID, info.Title); err != nil {
					r.cfg.Logf("voice: name the joined %s: %v", a.Agent, err)
				}
			}
			continue
		}
		if a.LeftAt.IsZero() {
			// The end's own write drops the flight of a join it ends for
			// this reason; one whose end is already written keeps it until
			// here.
			failed = r.endJoinLocked(a, at, storage.LeaveSessionGone) != nil || failed
		} else {
			failed = r.clearFlightLocked(a) != nil || failed
		}
		if a.Owed != nil {
			failed = r.forgetOwedLocked(a) != nil || failed
		}
	}
	if gone && failed {
		r.gone[agent] = at
	} else {
		delete(r.gone, agent)
	}
	if read {
		r.checkBindingsLocked(agent, info)
	}
	return gone
}

// settleGoneLocked makes again the writes of agent's gone mark (gone,
// applyAnswerLocked), and reports an error while they do not all go
// through.
func (r *JoinedAgents) settleGoneLocked(agent string) error {
	if _, marked := r.gone[agent]; !marked {
		return nil
	}
	r.applyAnswerLocked(agent, nil)
	if _, marked := r.gone[agent]; marked {
		return fmt.Errorf("voice: end the join of %s, whom Envoy reported gone, before its %s", agent, joinText)
	}
	return nil
}

// bindWaitingOfRoundLocked binds the waiting joins of one agent, and of no
// other, by the answer this round read for that agent (R5, bindRowLocked),
// to live, the meeting its caller read under r.mu (planAgent), or to one
// that has ended. Read there, the meeting is the one at the bind, so a JOIN
// made after a meeting's end began is not bound to it (B5(b)).
func (r *JoinedAgents) bindWaitingOfRoundLocked(agent, live string, answered map[string]envoy.SessionInfo) {
	open, err := r.open()
	if err != nil {
		return
	}
	for i := range open {
		if open[i].Agent != agent {
			continue
		}
		if err := r.bindRowLocked(&open[i], live, answered); err != nil {
			r.cfg.Logf("voice: %v", err)
		}
	}
}

// checkBindingsLocked checks each binding of agent no answer has checked
// (the store's unchecked rows: a row is one from its bind until a check is
// done) against info, the answer a round or a page read for the agent, and
// unbinds the join when the agent went away before the meeting began, so no
// page lists it there. The sealed hook binds with no answer at all, a round
// binds an agent whose read failed, and a JOIN binds to the meeting
// recording; the join may then end, and its last pointer be stored, before
// a round reads the agent, and a restart may come between. The agent's last
// registration says when it went away: an answer with none cannot place
// that before the meeting, and the join keeps its meeting. A check is done
// once its answer is decided: the join keeps its meeting (checkedLocked),
// its meeting is gone, as a deleted one is, or the unbind is written, which
// takes the row out of the unchecked ones. One whose meeting cannot be
// read, or whose unbind or mark is not written, is checked again at the
// next answer.
func (r *JoinedAgents) checkBindingsLocked(agent string, info envoy.SessionInfo) {
	rows, err := r.cfg.Store.UncheckedJoinedAgents()
	if err != nil {
		r.cfg.Logf("voice: read the joins no answer has checked: %v", err)
		return
	}
	at, isGone := r.goneAt(info)
	for i := range rows {
		a := &rows[i]
		if a.Agent != agent {
			continue
		}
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
		r.cfg.Logf("voice: the join of %s is no longer listed for the meeting %q: Envoy last saw it before that meeting began", a.Agent, a.SessionID)
	}
}

// joinedRowsLocked are the joins the roster still acts on: those open and
// those owed a last pointer. A join owed one has ended, so no row is in both
// sets. A read that fails, which open and owedLocked log, is reported with
// the rows read before it: a caller that decides by a row's absence, as
// owesPointerLocked does, must not decide on rows a failed read left out.
func (r *JoinedAgents) joinedRowsLocked() ([]storage.JoinedAgent, error) {
	rows, err := r.open()
	if err != nil {
		return nil, err
	}
	owed, err := r.owedLocked()
	if err != nil {
		return rows, err
	}
	return append(rows, owed...), nil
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
// hook reads no registry and passes none (goneBeforeLocked). live is the
// active session a join may be bound to (liveMeeting); the sealed hook
// passes none, and binds to a meeting that has ended alone.
func (r *JoinedAgents) bindWaitingLocked(live string, answered map[string]envoy.SessionInfo) {
	open, err := r.open()
	if err != nil {
		return
	}
	for i := range open {
		if err := r.bindRowLocked(&open[i], live, answered); err != nil {
			r.cfg.Logf("voice: %v", err)
		}
	}
}

// bindWaitingOfLocked binds the waiting join of agent, and of no other
// agent, before the agent's word applies: a JOIN or a LEAVE is the agent's
// own word that it is there, so each binds its own row first (Join,
// leaveLocked), while another agent's waiting row is the round's to bind,
// by the registry answer that round reads for it. A word that bound every
// waiting row would bind them with no answer at all, and a page would list
// an agent for a meeting that began after it went away.
//
// It reports the failure that leaves the agent's own row waiting, which
// refuses the word: for a JOIN the row would hold the agent's only open
// join, the JOIN would add none beside it, and the agent would hear nothing
// of the meeting it joined; for a LEAVE the row would end unbound, and the
// meeting it waited through would never list it.
func (r *JoinedAgents) bindWaitingOfLocked(agent, live, word string) error {
	open, err := r.open()
	if err != nil {
		return fmt.Errorf("voice: read the joins before the %s of %s: %w", word, agent, err)
	}
	for i := range open {
		if open[i].Agent != agent {
			continue
		}
		if err := r.bindRowLocked(&open[i], live, nil); err != nil {
			return fmt.Errorf("voice: bind the waiting join of %s before its %s: %w", agent, word, err)
		}
	}
	return nil
}

// bindWaitingThroughEndLocked binds agent's waiting join that waited from
// before the end under way was claimed to the meeting ending, as the end's
// seal would bind it (SessionSealed), for a JOIN made while the end runs
// (Join). endsAt is the time that end ends the meeting at, its claim's
// (MeetingPhase). The store decides the meeting (bindRowLocked), as it does
// at the seal, where it grants a join made before the meeting's ended_at,
// which is endsAt.
//
// A join made at or after endsAt is the next meeting's and stays waiting:
// for a moment after the claim the store holds no close time to refuse it
// (liveMeeting), and bound here it would end at the claim's time, before its
// join (N2). One made after the meeting's start and before the claim is the
// ending meeting's, as the start's preroll and a JOIN while the start was
// under way both make: left waiting, it would take the JOIN in, as the
// agent's one waiting join, and the seal would bind it to the ending meeting
// and end it, so the agent's JOIN made after the end began would listen to
// no later meeting. A read that names no endsAt binds nothing here, and
// leaves each waiting join to the seal.
//
// A failure refuses the JOIN, as bindWaitingOfLocked's does: the row would
// stay waiting, the JOIN would add no join beside it, and the seal would
// then bind it to the meeting that is ending.
func (r *JoinedAgents) bindWaitingThroughEndLocked(agent, ending string, endsAt time.Time) error {
	if ending == "" {
		return nil
	}
	open, err := r.open()
	if err != nil {
		return fmt.Errorf("voice: read the joins before the %s of %s: %w", joinText, agent, err)
	}
	i := slices.IndexFunc(open, func(a storage.JoinedAgent) bool { return a.Agent == agent && a.SessionID == "" })
	if i < 0 || !open[i].JoinedAt.Before(endsAt) {
		return nil
	}
	if err := r.bindRowLocked(&open[i], ending, nil); err != nil {
		return fmt.Errorf("voice: bind the waiting join of %s to the meeting %q whose end runs, before its %s: %w", agent, ending, joinText, err)
	}
	return nil
}

// bindRowLocked binds the one waiting join a, and ends it with its meeting
// when that meeting has already ended. It reports the read or the write that
// left the row waiting; a row that is already bound, and one whose meeting
// has not begun, are no failure and report none.
func (r *JoinedAgents) bindRowLocked(a *storage.JoinedAgent, live string, answered map[string]envoy.SessionInfo) error {
	// Fast path; the store's answer decides. BindJoinedAgent binds only a
	// row whose session is empty, and memory follows what it reports.
	if a.SessionID != "" {
		return nil
	}
	meeting, err := r.meetingForLocked(a, live, answered)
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
// session, has ended or is live, and had not ended when the join was made
// (storage.SQLiteStore.FirstSessionNotEndedBy).
//
// The binding goes by the meeting's end and not by its start: a session's
// started_at is dated back by the recorder's preroll (5 s, and up to 300 s
// while a hold keeps the first words; session.Manager.recordingStart), so a
// meeting the unit claimed after the JOIN can have begun before it. A JOIN
// made during an end still waits for the next meeting, since that end's
// ended_at precedes it.
//
// A session the store holds as active is taken only when it is live, the
// one liveMeeting names (the store's own rule: it returns no other active
// row), and only for a join made before its stored close time, when it has
// one: an end that failed after it stored that time is retried with it, so
// a join made after it waits for the next meeting, and one made before it
// listens to the meeting it was made in (B5(a)). An end under way leaves its
// session active in the store until it writes the end, and is no live
// meeting, so a JOIN made then waits. A meeting that began after the agent
// went away, by the answer answered holds for it, is none either: a page
// never lists an agent for a meeting it could not hear (goneBeforeLocked).
func (r *JoinedAgents) meetingForLocked(a *storage.JoinedAgent, live string, answered map[string]envoy.SessionInfo) (storage.Session, error) {
	session, found, err := r.cfg.Store.FirstSessionNotEndedBy(a.JoinedAt, live)
	if err != nil {
		return storage.Session{}, fmt.Errorf("read the meeting the join of %s made at %s listens to: %w", a.Agent, a.JoinedAt.Format(time.RFC3339Nano), err)
	}
	if !found || r.goneBeforeLocked(answered, a.Agent, session.StartedAt) {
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

// send places one pointer and reports whether Envoy holds it under its key.
//
// What proves Envoy holds the pointer under its idempotency key (hub at
// 41754000717800408eac2b4b048c50c9b65262ea; packages/envoy/cmd/listener):
//
//	answer                              proves?  why
//	200, duplicate=false, any state      yes     the store runs at api.go:851, the answer at :875
//	200, duplicate=true                  yes     the stream holds the copy; the listener read it
//	                                             back (stored_copy.go:78-91)
//	200, recipient_state=gone, state=""  yes     handed to a Legion daemon, stored on its subject
//	                                             (legion_handoff.go:133-139, :185-193)
//	4xx                                  no      nothing stored: refused before or by the bus
//	503 (any wording)                    no      the store failed or was not confirmed
//	no answer, timeout, transport error  no      the unit cannot tell
//
// A 200 that says state "stopped" or "no_receiver" is still a store: the
// state is decided at api.go:812-817, before the store (api.go:851). An
// answer read as "not stored" when it was costs one more send, which Envoy
// answers duplicate=true. An answer read as "stored" when it was not loses
// the pointer, so every doubtful answer keeps the flight owed.
//
// So the unit's own client draws the line: it gives back an error for every
// row above that proves nothing, including a 200 it cannot read
// (internal/envoy/session.go:228-230, 954-955), and no error for every row
// that proves the store. The roster reads nothing out of the SendResult: a
// recipient_state of "gone" in a stored answer is the hand-off row, not a
// gone check, and the registry read stays the only gone check there is
// (goneAt).
//
// It sets no bound of its own: ctx carries the one deadline of the agent's
// send (agentRoundWait), so every pointer of that send takes what the ones
// before it left. The span it waits on Envoy, and no other, is this send's
// sends_ms; a send that went counts in its pointers.
func (r *JoinedAgents) send(ctx context.Context, p pointer, timing *pointerRound) error {
	request := &envoy.SendRequest{
		Target:         p.agent,
		Message:        r.pointerText(p),
		Reply:          envoy.ReplyNone,
		IdempotencyKey: pointerKey(p),
	}
	began := timing.begin(r)
	_, err := r.cfg.Envoy.Send(ctx, request)
	timing.sent(r, began, err == nil)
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

// meetingNowLocked is the meeting a JOIN made now listens to and the meeting
// whose lines are stored now, from one read of the recorder's phase
// (joinTarget, liveMeeting). Each is "" where the phase names none, and
// where the store no longer holds that session as one to listen to: a test
// session, whose words never leave the unit, and a session the store has
// ended, as it holds one for the moment between an end's write and the
// manager clearing it, or no longer holds at all, as after a delete.
//
// err is a read of that session that failed. Its caller must not read it as
// no meeting: a round would then plan no live pointer and arm nothing, and
// the lines stored meanwhile would wait for the next event, which may be the
// meeting's end (dueOf sets retry; Join and leaveLocked refuse the word).
//
// It is called with r.mu held and reads the recorder's manager, which takes
// that manager's own lock for a moment and waits on nothing else (the lock
// rule at mu).
func (r *JoinedAgents) meetingNowLocked() (target, live string, err error) {
	id, phase, _ := r.recorderLocked()
	return r.meetingOfLocked(id, phase)
}

// recorderLocked is the recorder's session, its phase and, in PhaseEnding,
// the time the end under way ends it at, in one read
// (JoinedAgentsConfig.Meeting); none while nothing names one.
func (r *JoinedAgents) recorderLocked() (string, MeetingPhase, time.Time) {
	if r.cfg.Meeting == nil {
		return "", PhaseNone, time.Time{}
	}
	return r.cfg.Meeting()
}

// meetingOfLocked is meetingNowLocked's answer for one read of the
// recorder, which a JOIN takes itself, since it asks a third question of
// that same read (pastItsEnd).
func (r *JoinedAgents) meetingOfLocked(id string, phase MeetingPhase) (target, live string, err error) {
	target, live = joinTarget(id, phase), liveMeeting(id, phase)
	if target == "" && live == "" {
		return "", "", nil
	}
	session, err := r.cfg.Store.GetSession(id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		r.cfg.Logf("voice: read the meeting %q the recorder holds, %s: %v", id, phase, err)
		return "", "", fmt.Errorf("read the meeting %q the recorder holds: %w", id, err)
	}
	if session.TestSession || session.Status != storage.SessionActive {
		return "", "", nil
	}
	return target, live, nil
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
// each with the range it is owed and the flight its row holds. The row is
// the only record of both; the roster keeps none in memory.
func (r *JoinedAgents) owedLocked() ([]storage.JoinedAgent, error) {
	owed, err := r.cfg.Store.JoinedAgentsOwedAPointer()
	if err != nil {
		r.cfg.Logf("voice: read the joins owed a last pointer: %v", err)
	}
	return owed, err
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
