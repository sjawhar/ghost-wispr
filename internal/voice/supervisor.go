package voice

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// LoopConfig wires the exchange loop.
type LoopConfig struct {
	// Voice is read at each wake: the engine voice.engine names now.
	Voice func() (Voice, error)
	// Enabled is voice.enabled, read at each transcript and on
	// EnabledChanged; nil is always on. Off closes the session, cancels the
	// Output and hears no wake.
	Enabled  func() bool
	Tools    Tools
	Recorder Recorder
	Tap      *Tap
	Output   *audio.Output
	Detector *transcript.Detector
	// Session is the recorder session now ("" while a start is under way).
	Session func() string
	// SessionMark and SessionOfStart bind an exchange that opened with no
	// settled session: the session a start's sequence settles on.
	SessionMark    func() (string, uint64)
	SessionOfStart func(uint64) (id string, forgotten bool)
	// SessionOfFiling is the session that takes the words the session
	// manager filed for the next session, by the count of its filing events
	// then (Transcript.FiledAfter): "" with forgotten false while that
	// session is not known yet, and "" with forgotten true once the record
	// has dropped that event and no session can be named for the words.
	SessionOfFiling func(uint64) (id string, forgotten bool)
	Waiting         WaitingLight
	// Red reads the recording light and capture gate for answer sounds.
	// A nil check fails closed.
	Red func() bool
	// Timing writes the voice timing log's lines (K4).
	Timing func(event, sessionID string, at monoclock.Stamp, kv ...any)
	// Notify sends the /ws voice events (K4).
	Notify func(kind, sessionID string)
	Notice func(context.Context, string, string, string) error
	// Unheard sends the queued notices of the held messages the room never
	// heard, at each session's end, and soon after Deliver stores a message
	// that arrived as its meeting ended (NewUnheardNotices); nil sends none.
	Unheard *Outbox
	// Answer answers, in Dispatch, a message Dispatch delivered. It returns
	// an error only where Envoy should deliver the message again.
	Answer func(context.Context, *envoy.DispatchDelivery, string) error
	// Clock supplies the time and timers; nil uses the wall clock (WallClock).
	Clock LoopTime
	// Logf is where the loop logs its lines (a replay's redacted output);
	// nil logs them through the log package, as the unit does.
	Logf func(format string, args ...any)
}

// LoopTime supplies the time and cancellable timers used by an exchange loop.
type LoopTime interface {
	Now() time.Time
	AfterFunc(time.Duration, func()) interface{ Stop() bool }
}

// WallClock is the time package's clock: a LoopTime outside a test.
type WallClock struct{}

func (WallClock) Now() time.Time { return time.Now() }

func (WallClock) AfterFunc(d time.Duration, f func()) interface{ Stop() bool } {
	return time.AfterFunc(d, f)
}

// Tools is the function-set surface the loop uses.
type Tools interface {
	Functions() []tools.Function
	Run(context.Context, tools.Call) tools.Result
	Sending() bool
	Cancel(string)
}

// The loop's waits (R5, R16).
const (
	// loopNoWordWait ends an exchange whose wake no word followed.
	loopNoWordWait = 4 * time.Second
	// ExchangeQuietWait ends an exchange once it passed with no room speech
	// after the voice's last word: its input then mutes, its voice's audio is
	// held. ghost-wispr measure gptlive-timeline -product ends its exchanges
	// so. The loop starts it only once its voice's work is done (quietWaited).
	ExchangeQuietWait = 10 * time.Second
	// loopWorkWait ends an exchange whose voice still works this long after
	// the last speech in it, the room's or the voice's: a stuck backend does
	// not hold the room's input open for good.
	loopWorkWait = time.Minute
	// loopIdleClose closes a kept session muted this long with nothing
	// pending or playing.
	loopIdleClose = 2 * time.Minute
	// loopExchangeCap closes a session an exchange this long after its
	// exchange ended, whatever it still has pending.
	loopExchangeCap = 2 * time.Minute
	// loopCheckEvery is how often a session that waits on its voice's
	// pending work, or the function set's act, is checked again.
	loopCheckEvery = time.Second
	// loopVoiceWait bounds a call to the voice: a context, an answer.
	loopVoiceWait = 10 * time.Second
	// loopRefuseWait bounds the refusals a deleted session's conversation is
	// answered with before it closes.
	loopRefuseWait = 300 * time.Millisecond
	// loopCloseWait bounds Close's wait for the loop's goroutines.
	loopCloseWait = 2 * time.Second
	// loopAudioQueue is how many frames of room audio wait for the voice, as
	// the tap queues them: 10 s of 20 ms frames, and the replay's.
	loopAudioQueue = tapQueue
	// loopSaveWait bounds how long a new conversation waits for the
	// conversations closing as it opens to save their turns for its seed.
	loopSaveWait = time.Second
	// loopSaidSettle is how long an ended exchange's late transcript waits
	// for its next fragment before it is written: a held answer's burst of
	// fragments is one write, and one voice_record_updated.
	loopSaidSettle = 250 * time.Millisecond
)

// HeldResultsContext is what the loop tells a voice that keeps its session at each wake, and at
// its open: the held results of its recorder session, which the room has not heard, or that none
// is held, so that the voice says on "Wispr, go ahead" only what the room has not heard.
// ghost-wispr measure gptlive-timeline -product tells its sessions the same, with none held.
func HeldResultsContext(held []string) string {
	if len(held) == 0 {
		return "No result of an earlier request is held: the room has heard everything you said. Do not say any of it again unless someone asks for it."
	}
	var b strings.Builder
	b.WriteString("The room has not heard these results of earlier requests. Say them only when someone asks for them, as with \"Wispr, go ahead\", and then say only them: the room has heard everything else you said.")
	for _, text := range held {
		b.WriteString("\n- ")
		b.WriteString(text)
	}
	return b.String()
}

// What the loop tells a voice, and why it refuses a call.
const (
	heldAnswerContext = "The room has not heard this answer; say it only when someone asks for it."
	refusedPaused     = "paused"
	refusedUnbound    = "the recording session never started"
	refusedDeleted    = "its meeting was deleted"
	refusedErased     = "words of its meeting were deleted"
	refusedDuplicate  = "a function call with this ID is already running"
)

// A call row's status beyond the function's own (tools.Status).
const (
	rowRunning = "running"
	rowDropped = "dropped"
)

// loopTimer is a timer the loop started (time.AfterFunc's in production).
type loopTimer = interface{ Stop() bool }

// loopOptions are what a test changes of the loop: its timers, its log, where
// it hears the Output's audible events (Output.OnAudible, which only a device
// that reports its play position sends), and whether its journal writes on
// its caller. NewLoop sets none of them.
type loopOptions struct {
	after     func(time.Duration, func()) loopTimer
	logf      func(string, ...any)
	onAudible func(func(audio.AudibleEvent)) (remove func())
	// syncJournal makes the loop's log and timing lines on the call that
	// writes them, as a nil journal does, not on the process's journal
	// worker: a test that runs the loop in a testing/synctest bubble sets it,
	// since that worker lives as long as the process and a bubble must end
	// with every goroutine it started.
	syncJournal bool
}

// outputAudible subscribes fn to out's audible events: the loop NewLoop
// builds hears its Output through it. No device a test binary may open sends
// audible events (the null PCM never runs), so a test of that wiring
// (TestNewLoopHearsItsOutputsAudibleEvents) watches this call.
var outputAudible = (*audio.Output).OnAudible

// loopTiming is a timing line an exchange holds until it has its session.
type loopTiming struct {
	event string
	at    monoclock.Stamp
	kv    []any
}

// Loop is the meeting voice's exchange loop (K3). A wake opens an exchange:
// the voice's session opens, or a kept one unmutes, and the room's audio
// reaches it until the room and the voice are quiet. Function calls run on
// the function set and are answered; their record and timing lines name the
// exchange's recorder session. Every consent event closes the voice at once.
//
// Its methods never wait on a voice, the function set, the record or the
// journal: those run on goroutines of their own, so the capture gate and the
// transcript reader are never held.
type Loop struct {
	cfg     LoopConfig
	after   func(time.Duration, func()) loopTimer
	logf    func(string, ...any) // queues on journal; with loopOptions.syncJournal, writes on the caller
	journal *journal             // writes logf's lines and the timing lines; nil with loopOptions.syncJournal
	ctx     context.Context
	cancel  context.CancelFunc
	effects *loopQueue // record rows and /ws events, in order
	gs      loopGoroutines

	unlisten []func()

	mu             sync.Mutex
	heldMu         sync.Mutex // serializes delivery with clearing a finished meeting
	heldTimer      loopTimer
	heldGeneration uint64
	heldEpoch      uint64
	heldLit        bool
	heldFor        string
	heldAt         time.Time
	later          []func() // run once mu is released (unlock)
	closed         bool
	off            bool
	closings       int
	ex             *loopExchange // the open exchange; at most one is
	floor          chan struct{} // closed once no exchange is open
	talks          []*talk       // the voice's conversations, open or closing
	numbers        map[string]int
	recent         []roomTurn // the room's finals of the last recentKept (keepRecentLocked)
	saved          []SeedTurn // the saved conversation of savedFor
	savedFor       string
	nextOwn        uint64
	own            []ownWords
	ended          time.Time                // when the voice last stopped speaking
	speeches       map[uint64]*loopExchange // the Output's voice speeches, by number
	sounds         map[*loopSound]struct{}  // sounds playing on the chime input

	pendingAnnouncements map[int64]pendingReplyAnnouncement // protected by mu

	// midAnswerGaps counts the voice's MidAnswerGap events since the loop
	// started (MidAnswerGaps).
	midAnswerGaps atomic.Int64
}

// talk is one conversation of the voice.
type talk struct {
	conv      Conversation // nil while it opens
	source    Voice        // the exact configuration that opened conv
	keeps     bool
	openSeq   uint64 // SessionMark's count at its open
	sessionID string // its recorder session, "" until one binds
	ops       *loopQueue
	exchanges []*loopExchange
	// lostDeliveries counts its delivery writes that could not be stored:
	// the inserts of its said and heard rows, their delivery decisions (the
	// final owner's move and the fallback to unknown included), abandoned
	// rows' decisions and said rows' transcript updates. Only the effects
	// queue changes it, under the loop's lock. delivery_settled says
	// complete only with none.
	lostDeliveries int
	functions      []tools.Function     // declarations given to this conversation
	calls          map[string]*loopCall // its calls not yet settled
	keptBack       []*loopCall          // answers kept back while a newer exchange is open
	toldHeld       map[uint64]bool      // speeches it was told the room has not heard
	fragments      map[string]*loopFragment
	speechExchange map[uint64]*loopExchange
	announced      map[uint64]bool // used only by the effects queue
	timer          loopTimer
	idleSince      time.Time // when its last exchange ended

	audio     chan audio.Frame // Start.Audio
	audioMu   sync.Mutex
	audioShut bool

	inExchange   bool
	held         bool
	muted        bool
	speaking     bool
	speechID     uint64               // the speech it speaks now
	audible      map[uint64]bool      // its speeches some audio of which played: only their ends open the echo window
	startedAt    map[uint64]time.Time // when each speech's SpeechStarted arrived, until its SpeechEnded
	closing      bool
	closeAtEnd   string        // a delete's refusal: close it once its exchange ends, as it holds deleted words
	noRows       bool          // it holds deleted words: nothing it says is recorded or saved
	ended        bool          // its recorder session ended: it joins no saved conversation
	paused       bool          // a consent event closed it: a later call reads refused (paused)
	refusal      string        // a later call is refused with this, with no row
	gone         chan struct{} // closed once it closed and its turns are saved
	eventsDone   chan struct{} // closed once delivery events have been handled
	isGone       bool
	finish       func()             // closes its conversation, once (closeTalkLocked)
	refuseCancel context.CancelFunc // interrupts deletion refusals independently of finish
	discard      bool               // its turns are not saved
	// openCtx is the context its Open runs under, cancelled when it closes:
	// a close during the open stops it, and no session opens after.
	openCtx    context.Context
	openCancel context.CancelFunc
	stopped    chan struct{} // closed as it begins to close
}

// loopExchange is one exchange: from a wake to the quiet that ends it.
type loopExchange struct {
	talk      *talk
	n         int    // its number in its recorder session, once bound
	sessionID string // its recorder session, "" until bound
	openSeq   uint64
	bound     bool // its session is settled: sessionID, or none for good
	ended     bool
	deleted   bool // its session was deleted
	openedAt  time.Time
	endedAt   time.Time

	// What the room said in it (K2's Call.Heard).
	finals             []string
	interim            string
	heardFrom, heardTo time.Time
	said               []*loopSaid // transcript fragments, grouped by speech owner
	// Once it ended: when its late transcript will have had no fragment for
	// loopSaidSettle, and the timer that writes it then.
	saidQuiet time.Time
	saidTimer loopTimer

	// The quiet that ends it.
	wordAfterWake bool
	// The wake word that opened it: its capture time (zero untimed) and its
	// start on the socket, which an interim and its final share; wakeWords
	// says its result had words at all.
	wakeSaid   time.Time
	wakeStart  float64
	wakeWords  bool
	lastRoom   time.Time
	voiceLast  time.Time
	voiceSpoke bool
	// working says its quiet last found its voice's work in flight;
	// workedAt is when work was last seen, or when it was first seen ended:
	// the 10 s quiet counts from there.
	working  bool
	workedAt time.Time
	timer    loopTimer
	// tapDrops is the tap's count of dropped frames when its room audio
	// opened (Tap.Dropped): what the tap drops past it is this exchange's.
	tapDrops uint64

	firstAudio bool
	erred      bool
	notified   map[string]bool
	unsent     []loopTiming
	unsentNote []string
	unsentRows []loopRowItem
	waiting    []*loopCall // calls that wait for its session
	refused    int         // calls refused as its session never started
}

// loopCall is one function call of the voice.
type loopCall struct {
	call      tools.Call
	talk      *talk
	ex        *loopExchange
	row       *loopRow
	cancel    context.CancelFunc
	settled   bool // delivered, withdrawn, refused or dropped: nothing more
	queued    bool // accepted by the operation queue, still withdrawable
	cancelled bool
	result    tools.Result
}

// loopRow is a record row's id, which the effects queue sets once it added
// the row: only that queue reads or writes it.
type loopRow struct {
	id             int64
	announceTalk   *talk
	originSpeech   uint64
	originExchange int
	originFrom     time.Time
	originTo       time.Time
}

// loopRowItem is a record row an exchange holds until it has its session.
type loopRowItem struct {
	item storage.VoiceItem
	row  *loopRow
}

// loopSaid is one run of a speech's fragments with the same delivery status.
type loopSaid struct {
	speech          uint64
	at              time.Time
	fragments       []*loopFragment
	row             *loopRow
	status          string
	publishedStatus string
	publishedText   string // the text its row last carried
	dirty           bool
	// origin is the row this run's words left when a split took them out of
	// it. The flush that shortens that row writes this run's own row in the
	// same write: between two writes these words are in no row at all. A
	// later split hands origin on, and a run that moves to another exchange
	// keeps it, so the flush finds it wherever it is by then.
	origin *loopRow
}

type loopFragment struct {
	key     string
	text    string
	at      time.Time
	ownID   uint64
	speech  uint64
	outcome Outcome
	ex      *loopExchange
	row     *loopSaid
}

// loopSound is a sound the loop plays.
type loopSound struct {
	cancel    context.CancelFunc
	sessionID string
	answer    bool // a held result's answer sound, which a wake cuts
}

// NewLoop starts a loop; Close stops it.
func NewLoop(c *LoopConfig) *Loop {
	return newLoop(c, loopOptions{})
}

func newLoop(c *LoopConfig, o loopOptions) *Loop {
	cfg := *c
	if cfg.Clock == nil {
		cfg.Clock = WallClock{}
	}
	if cfg.Tap == nil {
		cfg.Tap = NewTap()
	}
	if o.after == nil {
		o.after = cfg.Clock.AfterFunc
	}
	if o.logf == nil {
		o.logf = cfg.Logf
	}
	if o.logf == nil {
		o.logf = log.Printf
	}
	ctx, cancel := context.WithCancel(context.Background())
	floor := make(chan struct{})
	close(floor)
	var j *journal
	logf := o.logf
	if !o.syncJournal {
		j = newJournal(o.logf)
		logf = j.printf
	}
	l := &Loop{
		cfg: cfg, after: o.after, logf: logf, journal: j, ctx: ctx, cancel: cancel, effects: newLoopQueue(),
		floor: floor, numbers: map[string]int{}, speeches: map[uint64]*loopExchange{}, sounds: map[*loopSound]struct{}{},
	}
	l.gs.idle = make(chan struct{})
	l.gs.spawn(l.effects.run)
	if out := cfg.Output; out != nil {
		l.unlisten = append(l.unlisten, out.OnSpeech(func(e audio.SpeechEvent) { l.onSpeech(&e) }))
		if o.onAudible == nil {
			o.onAudible = func(fn func(audio.AudibleEvent)) func() { return outputAudible(out, fn) }
		}
	}
	if o.onAudible != nil {
		l.unlisten = append(l.unlisten, o.onAudible(func(e audio.AudibleEvent) { l.onAudible(&e) }))
	}
	return l
}

// unlock releases mu, then runs what the locked code left for after it: the
// calls of the function set and the voice that must not run under mu.
func (l *Loop) unlock() {
	later := l.later
	l.later = nil
	l.mu.Unlock()
	for _, f := range later {
		f()
	}
}

func (l *Loop) now() time.Time { return l.cfg.Clock.Now() }

// --- the session hooks ---

// SessionStarted is the session manager's word that the start with sequence
// seq settled: the exchange that waits for it takes it at once, by the rule
// every binding follows (bindLocked), and writes what it held.
func (l *Loop) SessionStarted(sessionID string, seq uint64) {
	l.mu.Lock()
	defer l.unlock()
	// The room's finals heard with no recorder session current opened this
	// one, or came after the last one ended: they are this meeting's. A
	// final the session manager filed for the next session goes where its
	// filing event says, which this start may not be.
	l.fileWaitingLocked()
	for i := range l.recent {
		if l.recent[i].session == "" && !l.recent[i].waiting {
			l.recent[i].session = sessionID
		}
	}
	if ex := l.ex; ex != nil && !ex.bound && seq == ex.openSeq+1 {
		if id, _ := l.sessionOfStart(seq); id != "" {
			sessionID = id
		}
		if sessionID != "" {
			l.settleLocked(ex, sessionID)
		}
	}
}

// MidAnswerGaps is how many times the voice reported, since the loop
// started, that its audio resumed after a quiet of 2 s or more in the
// middle of an answer whose text had all come (MidAnswerGap): each one
// can record words as heard before they played.
func (l *Loop) MidAnswerGaps() int64 {
	return l.midAnswerGaps.Load()
}

// SessionEnded drops what the loop holds of the meeting that ended: its
// saved conversation and the room's words heard in it, so the next meeting
// gets none of this one's words. It leaves the next meeting's, as its end
// can come after the next meeting started. Its kept session closes with its
// conversation discarded; a session an exchange of it runs on until its work
// is done and joins nothing. The end's write queued a notice for each held
// message the room never heard (storage.SQLiteStore.EndSession), and the
// senders get them once the loop has let go of the meeting. It runs as work
// the stop waits for (session.Manager.SetSessionEndedHook), so a send may
// hold it.
// It calls Send with a context the loop's own close does not cancel, since
// a caller whose context is done runs no round (Outbox.Send): at shutdown
// the recorder session ends after the voice has closed, while the unit's
// Envoy session is still open.
func (l *Loop) SessionEnded(sessionID string) {
	l.dropEndedSession(sessionID)
	l.cfg.Unheard.Send(context.WithoutCancel(l.ctx))
}

// sessionEndFlushWait bounds how long a meeting's end waits for the loop's
// queued record writes (BeforeSessionEnd).
const sessionEndFlushWait = 5 * time.Second

// BeforeSessionEnd writes the words the voice said so far in the session's
// exchanges that have not ended (writeOpenSaidLocked), then waits until the
// record writes the loop queued before the call have run, so the end's
// write, which queues a notice for each held message the voice never said
// (storage.SQLiteStore.EndSession), finds each message the room heard
// already cleared (endHeardResults) and the words of each the voice said
// but did not confirm in the record. The session manager calls it before the
// end's clearing write, after the session's capture has stopped
// (session.Manager.SetBeforeSessionEndHook). It waits sessionEndFlushWait at
// most, on the loop's clock: past that the end goes on, with a warning that
// names the session, and a message whose words or clear have not been
// written gets its notice. It does not wait once the loop has closed, as at
// a stop, which closes the voice before it ends the meeting: the loop's
// close writes every exchange's words and runs the record writes it queued
// (Close).
func (l *Loop) BeforeSessionEnd(sessionID string) {
	l.mu.Lock()
	l.writeOpenSaidLocked(sessionID)
	l.unlock()
	flushed, expired := make(chan struct{}), make(chan struct{})
	timer := l.after(sessionEndFlushWait, func() { close(expired) })
	defer timer.Stop()
	l.effects.push(func() { close(flushed) })
	select {
	case <-flushed:
	case <-expired:
		l.logf("voice: warning: the end of session %s went on after %v, before the loop's queued record writes ran", sessionID, sessionEndFlushWait)
	case <-l.ctx.Done():
		l.logf("voice: warning: the end of session %s did not wait for the loop: the loop has closed, and its close runs the record writes it queued", sessionID)
	}
}

// writeOpenSaidLocked writes, as they stand, the runs of each exchange of
// sessionID that has not ended (flushSaidLocked): an exchange writes its
// runs as it ends, and a meeting that ends with the capture gate open ends
// its exchange only after the end's write (SessionEnded). Words not yet
// decided are written pending, and their decision updates the same rows. An
// exchange whose end would write no runs (no heard span, no rows, deleted)
// writes none, and keeps them. A closed loop wrote them as it closed.
//
// A talk whose audio is held or shut writes none: its words may not have
// played, and the end's write would count a held message they hold as said.
// The loop leaves no exchange open in such a talk: a wake opens an exchange
// only when none is open and releases its talk's hold in the same step
// (OnTranscript, wakeLocked), an exchange ends before its talk's hold
// (endExchangeLocked), and a talk that closes ends its open exchange first
// (closeTalkLocked). The guard keeps that true for this write whatever
// those steps become.
func (l *Loop) writeOpenSaidLocked(sessionID string) {
	if l.closed {
		return
	}
	for _, tk := range l.talks {
		if tk.held || tk.closing || tk.noRows {
			continue
		}
		for _, ex := range tk.exchanges {
			if ex.ended || !ex.bound || ex.sessionID != sessionID || ex.deleted || ex.heardFrom.IsZero() || ex.heardTo.IsZero() {
				continue
			}
			l.flushSaidLocked(ex)
		}
	}
}

func (l *Loop) dropEndedSession(sessionID string) {
	l.mu.Lock()
	defer l.unlock()
	l.heldEpoch++
	l.cancelHeldSessionLocked(sessionID)
	l.clearPendingAnnouncementsLocked(sessionID)
	if rec := l.cfg.Recorder; rec != nil && sessionID != "" {
		l.effects.push(func() {
			l.heldMu.Lock()
			defer l.heldMu.Unlock()
			if err := rec.ClearHeld(sessionID); err != nil {
				l.logf("voice: clear held results for session %s: %v", sessionID, err)
				return
			}
			if l.cfg.Notify != nil {
				l.cfg.Notify(EventRecordUpdated, sessionID)
			}
		})
	}
	// Only the ended meeting's: the session manager runs its end hook after it
	// let go of its lock, so the next meeting can have started and been heard.
	l.fileWaitingLocked()
	l.recent = slices.DeleteFunc(l.recent, func(t roomTurn) bool { return t.session == sessionID })
	if l.savedFor == sessionID {
		l.saved, l.savedFor = nil, ""
	}
	for _, tk := range slices.Clone(l.talks) {
		if l.sessionOfTalkLocked(tk) != sessionID {
			continue
		}
		tk.ended = true
		if tk.keeps {
			l.closeTalkLocked(tk, closeHow{reason: "its recording session ended", pending: rowDropped})
		}
	}
	if ex := l.ex; ex != nil && ex.bound && ex.sessionID == sessionID {
		l.endExchangeLocked(ex, "its recording session ended")
	}
}

// SegmentsDeleted drops every word the loop holds of sessionID's meeting: the
// saved conversation, the recent text and each exchange's heard text. A
// conversation that holds them closes with its conversation discarded: a kept
// one at the end of its exchange, any other at once.
func (l *Loop) SegmentsDeleted(sessionID string) {
	l.mu.Lock()
	defer l.unlock()
	l.recent = nil
	if l.savedFor == sessionID {
		l.saved, l.savedFor = nil, ""
	}
	for _, tk := range l.talks {
		for _, ex := range tk.exchanges {
			l.abandonSaidLocked(ex)
			ex.dropHeard()
		}
	}
	l.deleteTalksLocked(sessionID, refusedErased)
}

// SessionsDeleted forgets deleted sessions: what SegmentsDeleted drops of
// each, and the exchanges bound to them, whose later calls are refused with
// no row.
func (l *Loop) SessionsDeleted(sessionIDs []string) {
	l.mu.Lock()
	l.heldEpoch++
	defer l.unlock()
	l.recent = nil
	if slices.Contains(sessionIDs, l.savedFor) {
		l.saved, l.savedFor = nil, ""
	}
	for _, tk := range l.talks {
		for _, ex := range tk.exchanges {
			if ex.bound && slices.Contains(sessionIDs, ex.sessionID) {
				ex.deleted = true
				l.abandonSaidLocked(ex)
				ex.dropHeard()
			}
		}
	}
	for _, id := range sessionIDs {
		l.cancelHeldSessionLocked(id)
		l.clearPendingAnnouncementsLocked(id)
		l.deleteTalksLocked(id, refusedDeleted)
	}
}

// deleteTalksLocked closes every conversation that holds words of sessionID:
// a kept one at the end of its exchange, any other at once, its pending calls
// answered refused. None of them is saved, and nothing they say is recorded.
func (l *Loop) deleteTalksLocked(sessionID, refusal string) {
	for _, tk := range slices.Clone(l.talks) {
		if l.sessionOfTalkLocked(tk) != sessionID {
			continue
		}
		tk.noRows = true
		if tk.closing {
			l.closeNowLocked(tk, true, string(tools.StatusRefused))
			continue
		}
		// Only a kept session already open finishes its exchange: one still
		// opening has said nothing, and its Open is cancelled now.
		if tk.keeps && tk.inExchange && tk.conv != nil {
			tk.closeAtEnd = refusal
			continue
		}
		tk.refusal = refusal
		l.closeTalkLocked(tk, closeHow{reason: "its meeting's words were deleted", refusal: refusal, now: true})
	}
}

// --- the consent events ---

// GateClosed closes the voice because the capture gate closed, for a pause
// or a light hold; closings is the gate's closings count after it. A result
// from before it opens nothing.
func (l *Loop) GateClosed(closings int) {
	l.cfg.Tap.Reset()
	l.mu.Lock()
	defer l.unlock()
	l.closings = max(l.closings, closings)
	l.recent = nil // a delete may follow, and a pause ends the session
	l.consentLocked("capture gate closed", false)
}

// Stop closes the voice, as the Jabra button does.
func (l *Loop) Stop(reason string) {
	l.cfg.Tap.Reset()
	l.mu.Lock()
	defer l.unlock()
	l.consentLocked(reason, true)
}

// Close closes the voice, as shutdown does, and the loop with it. It waits,
// up to loopCloseWait in all, for every goroutine it started and then for its
// journal to write what it holds.
func (l *Loop) Close() {
	l.cfg.Tap.Reset()
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.consentLocked("shutdown", false)
	for _, tk := range l.talks {
		l.finishDeliveryLocked(tk)
	}
	l.clearHeldLightLocked()
	l.closed = true
	l.unlock()
	for _, remove := range l.unlisten {
		remove()
	}
	l.cancel()
	l.effects.close()
	deadline := time.Now().Add(loopCloseWait)
	if !l.gs.wait(loopCloseWait) {
		// Posted, not written: Close calls no log, and waits for nothing more.
		// (A loop with loopOptions.syncJournal, a test's, has no journal: the
		// line is logged on Close's caller.)
		l.journal.post("voice: a goroutine of the loop did not return within %v of shutdown", loopCloseWait)
	}
	l.journal.close(time.Until(deadline))
}

// consentLocked closes every conversation at once (R3), cancels the speaker
// and the room audio, and leaves every later call refused. keep says a
// conversation's turns may still be saved: its recorder session goes on.
func (l *Loop) consentLocked(reason string, keep bool) {
	sessionID := l.sessionNow()
	if ex := l.ex; ex != nil && ex.bound && ex.sessionID != "" {
		sessionID = ex.sessionID
	}
	l.timingLocked("stop", sessionID, monoclock.Now(), "reason", reason)
	for _, tk := range slices.Clone(l.talks) {
		tk.paused = true
		if tk.closing {
			l.closeNowLocked(tk, !keep, string(tools.StatusRefused))
			continue
		}
		l.closeTalkLocked(tk, closeHow{reason: reason, keep: keep, pending: string(tools.StatusRefused), now: true})
	}
	if ex := l.ex; ex != nil {
		l.endExchangeLocked(ex, reason)
	}
	l.silenceLocked()
}

// silenceLocked cuts what plays and ends the room audio's stream.
func (l *Loop) silenceLocked() {
	for s := range l.sounds {
		s.cancel()
	}
	clear(l.sounds)
	if out := l.cfg.Output; out != nil {
		out.Cancel(audio.InputVoice)
		out.Cancel(audio.InputChime)
	}
	l.cfg.Tap.CloseOut()
}

// EnabledChanged follows a settings change of voice.enabled: turned off, the
// voice closes at once (offLocked).
func (l *Loop) EnabledChanged() {
	l.mu.Lock()
	defer l.unlock()
	l.offLocked()
}

// offLocked reports whether the voice is turned off. The first call that sees
// it off closes every conversation and cuts what plays; the room's words from
// before the off go with it.
func (l *Loop) offLocked() bool {
	if l.cfg.Enabled == nil || l.cfg.Enabled() {
		l.off = false
		return false
	}
	if !l.off {
		l.off = true
		l.clearHeldLightLocked()
		for _, tk := range slices.Clone(l.talks) {
			if tk.closing {
				l.closeNowLocked(tk, true, rowDropped)
				continue
			}
			l.closeTalkLocked(tk, closeHow{reason: "voice turned off", pending: rowDropped, now: true})
		}
		if ex := l.ex; ex != nil {
			l.endExchangeLocked(ex, "voice turned off")
		}
		l.silenceLocked()
		l.recent, l.saved, l.savedFor = nil, nil, ""
	}
	return true
}

// --- sounds ---

// Started plays the start sound: capture moved into recording. It plays with
// the voice off too.
func (l *Loop) Started() {
	l.mu.Lock()
	defer l.unlock()
	l.playLocked(StartChime(), func(at monoclock.Stamp) {
		l.mu.Lock()
		defer l.unlock()
		l.timingLocked("start_sound", l.sessionNow(), at)
	})
}

// RedCheckFailed plays the error sound: the light did not read back red.
func (l *Loop) RedCheckFailed() {
	l.mu.Lock()
	defer l.unlock()
	l.playLocked(ErrorChime(), func(at monoclock.Stamp) {
		l.mu.Lock()
		defer l.unlock()
		l.timingLocked("error_sound", l.sessionNow(), at)
	})
}

// exErrorLocked plays the error sound for ex, once.
func (l *Loop) exErrorLocked(ex *loopExchange) {
	if ex.erred {
		return
	}
	ex.erred = true
	l.playLocked(ErrorChime(), func(at monoclock.Stamp) {
		l.mu.Lock()
		defer l.unlock()
		l.exTimingLocked(ex, "error_sound", at)
	})
}

// playLocked plays pcm on the chime input, in 20 ms frames, calling first
// with the time of its first frame; a consent event cuts it.
func (l *Loop) playLocked(pcm []byte, first func(at monoclock.Stamp)) {
	l.playWhenLocked(pcm, first, nil, "")
}

// playWhenLocked plays pcm as playLocked does, while allowed (nil: always)
// says so before each frame, and returns the sound, which sessionID's end
// cuts; nil when it does not play.
func (l *Loop) playWhenLocked(pcm []byte, first func(at monoclock.Stamp), allowed func() bool, sessionID string) *loopSound {
	out := l.cfg.Output
	if out == nil || l.closed {
		return nil
	}
	ctx, cancel := context.WithCancel(l.ctx)
	s := &loopSound{cancel: cancel, sessionID: sessionID}
	l.sounds[s] = struct{}{}
	l.gs.spawn(func() {
		defer cancel()
		pb := out.Begin(audio.InputChime, new(byte))
		const frame = 960 // 20 ms at 24 kHz mono PCM16
		for off := 0; off < len(pcm); off += frame {
			if allowed != nil && !allowed() {
				break
			}
			if pb.Write(ctx, pcm[off:min(off+frame, len(pcm))], ChimeFormat) != nil {
				break
			}
			if off == 0 {
				first(monoclock.Now())
			}
		}
		_ = pb.Drain(ctx)
		l.mu.Lock()
		delete(l.sounds, s)
		l.mu.Unlock()
	})
	return s
}

// cutAnswerSoundsLocked cuts every answer sound playing, with the audio of
// it still queued for the speaker.
func (l *Loop) cutAnswerSoundsLocked() {
	cut := false
	for s := range l.sounds {
		if s.answer {
			s.cancel()
			delete(l.sounds, s)
			cut = true
		}
	}
	if cut && l.cfg.Output != nil {
		l.cfg.Output.Cancel(audio.InputChime)
	}
}

// --- the transcript ---

// OnTranscript reads one Deepgram result. A wake opens an exchange; any room
// result while one is open is its heard text and keeps its input open.
func (l *Loop) OnTranscript(t *Transcript) {
	// A Finalize reply, or a result that arrived while the gate was closed,
	// is about audio from before a stop.
	if t.FromFinalize || !t.GateOpen || strings.TrimSpace(t.Text) == "" {
		return
	}
	l.mu.Lock()
	if l.closed || t.Closings < l.closings || l.offLocked() {
		l.unlock()
		return
	}
	now := l.now()
	own := l.ownLocked(t.Words, t.saidBy())
	if t.IsFinal && !own {
		l.keepRecentLocked(t, now)
	}
	if !own {
		m, wake := l.wakeOf(t)
		switch ex := l.ex; {
		case ex != nil:
			l.bindLocked(ex)
			// The exchange's own wake result (the final of the interim that
			// opened it) is heard from its wake word on, and with nothing after
			// the wake it is no word after the wake: the 4 s rule still holds.
			// Any other result is the room's, words before a wake in it too.
			ownWake := wake && ex.isOwnWake(t, m)
			text := t.Text
			if ownWake && len(ex.finals) == 0 {
				text = fromWake(t, m)
			}
			ex.hear(t, text)
			if !ownWake || strings.TrimSpace(m.Rest) != "" {
				ex.wordAfterWake = true
			}
			ex.lastRoom = now
			l.armQuietLocked(ex)
		case wake:
			l.wakeLocked(t, m, now)
		}
	}
	l.unlock()
}

// OnUtteranceEnd is Deepgram's UtteranceEnd. The voice hears the room's turn
// itself, so the loop reads none.
func (*Loop) OnUtteranceEnd(int, bool, time.Time, monoclock.Stamp) {}

func (l *Loop) wakeOf(t *Transcript) (transcript.Match, bool) {
	if l.cfg.Detector == nil {
		return transcript.Match{}, false
	}
	return l.cfg.Detector.Find(t.Text)
}

// isOwnWake reports whether the wake m in t is the one that opened ex, as the
// final of its interim is: its wake word was captured when ex's was, within
// finalMoves, or, untimed, starts where ex's did on the socket. A result with
// no words cannot be placed, and is not.
func (ex *loopExchange) isOwnWake(t *Transcript, m transcript.Match) bool {
	if len(t.Words) == 0 || !ex.wakeWords {
		return false
	}
	if said := wakeSaidAt(t, m); !said.IsZero() && !ex.wakeSaid.IsZero() {
		return said.Sub(ex.wakeSaid).Abs() <= finalMovesDuration
	}
	return sameStart(ex.wakeStart, wakeStart(t, m))
}

// fromWake is t's text from the wake phrase m on.
func fromWake(t *Transcript, m transcript.Match) string {
	tokens := strings.Fields(t.Text)
	i := len(tokens) - len(strings.Fields(m.Rest)) - len(strings.Fields(m.Phrase))
	if i < 0 || i >= len(tokens) {
		i = 0
	}
	return strings.Join(tokens[i:], " ")
}

// replayOf is how much of the tap's ring a wake's voice hears: from the wake
// word's capture to now, as its words were said before their result came.
func replayOf(t *Transcript, m transcript.Match, now time.Time) time.Duration {
	lag := wakeLag(t, m) + now.Sub(t.At)
	if at := wakeSaidAt(t, m); !at.IsZero() {
		lag = now.Sub(at)
	}
	return min(max(lag, 0), tapRing)
}

// wakeLocked opens an exchange on the wake m in t: the wake sound plays, and
// the voice's session opens, or its kept one unmutes.
func (l *Loop) wakeLocked(t *Transcript, m transcript.Match, now time.Time) {
	// The wake sound plays within 300 ms of the wake (R4): an answer sound
	// still playing gives way, also when no exchange opens.
	l.cutAnswerSoundsLocked()
	v, err := l.cfg.Voice()
	if err == nil && v == nil {
		err = errors.New("no voice")
	}
	if err != nil {
		l.logf("voice: no voice for a wake: %v", err)
		l.playLocked(ErrorChime(), func(at monoclock.Stamp) {
			l.mu.Lock()
			defer l.unlock()
			l.timingLocked("error_sound", l.sessionNow(), at)
		})
		return
	}
	sessionID, starts := l.sessionMark()
	ex := &loopExchange{openSeq: starts, openedAt: now, lastRoom: now, notified: map[string]bool{}}
	l.ex = ex
	l.floor = make(chan struct{})
	if out := l.cfg.Output; out != nil {
		out.Cancel(audio.InputVoice) // other speech on the voice input gives way
	}
	if sessionID != "" {
		l.settleLocked(ex, sessionID)
	}
	l.exTimingLocked(ex, "wake_heard", monoclock.Stamp{Wall: t.At, Mono: t.Mono})
	// The wake goes to /ws now, naming ex's session, or none before it has
	// one: an exchange that starts its recording session gets it only at the
	// question's first final transcript, a second or more after the wake.
	l.notifyLocked(EventWakeHeard, ex.sessionID)
	l.playLocked(WakeChime(), func(at monoclock.Stamp) {
		l.mu.Lock()
		defer l.unlock()
		l.exTimingLocked(ex, "wake_chime_queued", at)
	})
	ex.wakeSaid, ex.wakeStart, ex.wakeWords = wakeSaidAt(t, m), wakeStart(t, m), len(t.Words) > 0
	ex.heardFrom = ex.wakeSaid
	if ex.heardFrom.IsZero() {
		ex.heardFrom = t.From
	}
	if ex.heardFrom.IsZero() {
		ex.heardFrom = t.At
	}
	ex.hear(t, fromWake(t, m))
	ex.wordAfterWake = strings.TrimSpace(m.Rest) != ""

	tk, unmuted := l.talkForLocked(v, ex)
	ex.talk = tk
	tk.exchanges = append(tk.exchanges, ex)
	tk.inExchange = true
	if tk.timer != nil {
		tk.timer.Stop()
	}
	l.holdLocked(tk)
	// The tap's replay starts now, from the wake word; a kept session gets it,
	// and what follows, only once its unmute is done, as a muted session drops
	// what it is sent, and a new session that keeps itself only once it was
	// told its held results (talkForLocked). The tap queues it meanwhile.
	ex.tapDrops = l.cfg.Tap.Dropped()
	stream := l.cfg.Tap.Open(replayOf(t, m, now))
	stopped := tk.stopped
	l.gs.spawn(func() {
		if unmuted != nil {
			select {
			case <-unmuted:
			case <-stopped:
				return
			}
		}
		for f := range stream {
			tk.push(f)
		}
	})
	l.armQuietLocked(ex)
}

// talkForLocked is the conversation ex runs on: the kept one, unmuted, when
// v keeps its session and it is the same voice in the same recorder session,
// else a new one. unmuted, for the kept one, closes once its unmute is done;
// for a new one that keeps its session, once it was told its held results:
// the room's words reach the voice only then.
func (l *Loop) talkForLocked(v Voice, ex *loopExchange) (tk *talk, unmuted <-chan struct{}) {
	if tk := l.keptLocked(); tk != nil {
		if v.KeepsSession() && tk.source == v && sameSession(tk, ex) {
			tk.muted = false
			// The held results first: the room's words reach the voice once
			// its unmute is done, and "Wispr, go ahead" asks for them.
			l.tellHeldLocked(tk)
			done := make(chan struct{})
			tk.ops.push(func() {
				_ = tk.conv.Mute(false)
				close(done)
			})
			l.noteLocked(ex, EventExchangeStarted)
			return tk, done
		}
		l.closeTalkLocked(tk, closeHow{reason: "another voice or meeting", keep: true, pending: rowDropped})
	}
	// The conversations closing now save their turns for this one's seed:
	// its open waits for them (open).
	var saving []chan struct{}
	for _, t := range l.talks {
		if t.closing {
			saving = append(saving, t.gone)
		}
	}
	openCtx, openCancel := context.WithCancel(l.ctx)
	tk = &talk{
		source: v, keeps: v.KeepsSession(), openSeq: ex.openSeq, sessionID: ex.sessionID,
		ops: newLoopQueue(), calls: map[string]*loopCall{}, toldHeld: map[uint64]bool{}, audible: map[uint64]bool{}, startedAt: map[uint64]time.Time{},
		audio: make(chan audio.Frame, loopAudioQueue), gone: make(chan struct{}), stopped: make(chan struct{}),
		eventsDone: make(chan struct{}),
		openCtx:    openCtx, openCancel: openCancel,
	}
	l.talks = append(l.talks, tk)
	start := &Start{SessionID: ex.sessionID, Audio: tk.audio, Out: l.cfg.Output}
	if tk.keeps {
		unmuted = l.tellHeldLocked(tk)
	}
	l.gs.spawn(func() { l.open(v, tk, ex, start, saving) })
	return tk, unmuted
}

// keptLocked is the open conversation of a voice that keeps its session.
func (l *Loop) keptLocked() *talk {
	for _, tk := range l.talks {
		if tk.keeps && !tk.closing {
			return tk
		}
	}
	return nil
}

// sameSession reports whether tk's recorder session is ex's.
func sameSession(tk *talk, ex *loopExchange) bool {
	if tk.sessionID != "" || ex.sessionID != "" {
		return tk.sessionID == ex.sessionID
	}
	return tk.openSeq == ex.openSeq
}

// seedLocked is a new conversation's seed in sessionID: its saved
// conversation and the last two minutes of the room (NewSeed). Of the room's
// words it takes those filed in session in, the meeting the conversation is
// in, and those not filed in any session yet. It leaves out the words filed
// in any other session: the session manager moves off a session before it
// runs the session's end hook (dropEndedSession), so a seed read between the
// two would carry the ended meeting's words into the voice of whatever comes
// next, and a conversation of the ended meeting must not take the next
// meeting's words.
func (l *Loop) seedLocked(sessionID, in string) Seed {
	var saved []SeedTurn
	if sessionID != "" && sessionID == l.savedFor {
		saved = l.saved
	}
	l.fileWaitingLocked()
	var recent []TurnText
	for _, t := range l.recent {
		if t.session != "" && t.session != in && l.cfg.Session != nil {
			continue
		}
		recent = append(recent, t.TurnText)
	}
	return NewSeed(saved, recent, l.now())
}

// seedSessionLocked is the meeting whose room words tk's seed takes: tk's
// recorder session, or the one its open waits for (sessionOfTalkLocked), else
// the settled one now.
func (l *Loop) seedSessionLocked(tk *talk) string {
	if id := l.sessionOfTalkLocked(tk); id != "" {
		return id
	}
	return l.sessionNow()
}

// NewSeed is a new conversation's seed as the loop builds it: saved, the conversation its
// recorder session saved, and the room's finals of recent that came within recentKept before
// now. The loop adds its recorder session's held results; ghost-wispr measure gptlive-timeline
// -product, which has none, seeds its sessions with it too.
func NewSeed(saved []SeedTurn, recent []TurnText, now time.Time) Seed {
	return Seed{Turns: slices.Clone(saved), Recent: recentWithin(recent, now)}
}

// open opens tk's conversation, for ex, and starts reading it. Its seed is
// read once the conversations in saving closed, up to loopSaveWait. A close of
// tk meanwhile (a consent event, a delete) cancels its open context: no seed
// is read and no session opens, or the Open under way ends.
func (l *Loop) open(v Voice, tk *talk, ex *loopExchange, start *Start, saving []chan struct{}) {
	deadline := time.After(loopSaveWait)
wait:
	for _, gone := range saving {
		select {
		case <-gone:
		case <-tk.openCtx.Done():
			break wait
		case <-deadline:
			l.logf("voice: a closing conversation did not save its turns within %v; the new one opens without them", loopSaveWait)
			break wait
		}
	}
	l.mu.Lock()
	if tk.closing {
		tk.openCancel()
		l.talkGoneLocked(tk)
		l.unlock()
		return
	}
	start.Seed = l.seedLocked(start.SessionID, l.seedSessionLocked(tk))
	l.mu.Unlock()
	var seedErr error
	if l.cfg.Recorder != nil && start.SessionID != "" {
		// Earlier late-answer writes must reach the record before this seed.
		ready := make(chan struct{})
		l.effects.push(func() { close(ready) })
		select {
		case <-ready:
			var items []storage.VoiceItem
			items, seedErr = l.cfg.Recorder.VoiceItems(start.SessionID)
			if seedErr == nil {
				start.Seed.Held = storage.HeldResults(items)
			}
		case <-tk.openCtx.Done():
			seedErr = tk.openCtx.Err()
		}
	}
	if l.cfg.Tools != nil {
		start.Functions = l.cfg.Tools.Functions()
	}
	var conv Conversation
	err := seedErr
	if err == nil {
		conv, err = v.Open(tk.openCtx, start)
	}
	if err == nil && conv == nil {
		err = errors.New("no conversation")
	}
	l.mu.Lock()
	tk.functions = start.Functions
	defer l.unlock()
	if err != nil {
		if !tk.closing {
			l.logf("voice: open the voice: %v", err)
			if !ex.ended && l.ctx.Err() == nil {
				l.exErrorLocked(ex)
			}
			l.closeTalkLocked(tk, closeHow{reason: "the voice did not open", pending: rowDropped, now: true})
		}
		tk.openCancel()
		l.talkGoneLocked(tk)
		return
	}
	tk.conv = conv
	conv.HoldAudio(tk.held || tk.closing)
	if tk.closing {
		// Closed while it opened, and opened all the same: it said nothing to
		// keep. Its events are still read, so a call it sends late is refused
		// as its close says.
		l.gs.spawn(func() { l.read(tk, conv) })
		l.gs.spawn(func() {
			if err := conv.Close(); err != nil {
				l.logf("voice: close the voice: %v", err)
			}
			tk.openCancel()
			l.mu.Lock()
			defer l.unlock()
			l.talkGoneLocked(tk)
		})
		return
	}
	if !ex.ended {
		l.noteLocked(ex, EventExchangeStarted)
	}
	l.gs.spawn(tk.ops.run)
	l.gs.spawn(func() { l.read(tk, conv) })
	if !tk.inExchange {
		l.checkSoonLocked(tk)
	}
}

// --- what the voice says and does ---

// read follows tk's events until they end, as the vendor's socket does.
func (l *Loop) read(tk *talk, conv Conversation) {
	defer close(tk.eventsDone)
	for e := range conv.Events() {
		l.mu.Lock()
		l.onTalkLocked(tk, &e)
		l.unlock()
	}
	l.mu.Lock()
	defer l.unlock()
	l.finishDeliveryLocked(tk)
	if !tk.closing {
		l.logf("voice: the voice's session ended")
		l.closeTalkLocked(tk, closeHow{reason: "its session ended", keep: true, pending: rowDropped})
	}
	// Every delivery write of this conversation is queued: its said and
	// heard rows and their decisions, which finishDeliveryLocked and the
	// close have just flushed or abandoned. delivery_settled says the queue
	// has done them, the barrier a reader of the record waits for before it
	// judges a closed conversation's words. It names the exchanges whose
	// rows it covers, so that a reader cannot take another conversation's
	// line for its own, and says whether every delivery write was stored.
	// It does not cover tool rows (messages, writes, acts), call rows and
	// their statuses, or agent replies: their storage failures are logged,
	// and a call's status can still be queued after it.
	sessionID := tk.sessionID
	var numbers []string
	for _, ex := range tk.exchanges {
		if ex.bound && ex.sessionID == sessionID && ex.n > 0 {
			numbers = append(numbers, strconv.Itoa(ex.n))
		}
	}
	exchanges := strings.Join(numbers, ",")
	l.effects.push(func() {
		l.mu.Lock()
		defer l.unlock()
		l.timingLocked("delivery_settled", sessionID, monoclock.Now(), "exchanges", exchanges, "complete", tk.lostDeliveries == 0)
	})
}

// speechStartedLocked maps a speech that started to the exchange its start
// lies in: a later Delivered naming it as final owner moves its fragments
// there.
func (tk *talk) speechStartedLocked(e *TalkEvent) {
	if owner := tk.exchangeFor(e.At); owner != nil && e.Speech != 0 {
		if tk.speechExchange == nil {
			tk.speechExchange = make(map[uint64]*loopExchange)
		}
		tk.speechExchange[e.Speech] = owner
	}
}

func (l *Loop) onTalkLocked(tk *talk, e *TalkEvent) {
	if l.closed {
		return
	}
	if e.Kind == MidAnswerGap {
		// Counted and logged whether the talk is open or closing: the
		// words it concerns were already recorded.
		l.midAnswerGaps.Add(1)
		l.timingLocked("mid_answer_gap", tk.sessionID, monoclock.Now(),
			"gap_ms", e.Gap.Milliseconds(), "speech", e.Speech, "fragment", e.Fragment)
		return
	}
	if tk.closing {
		switch e.Kind {
		case Call:
			l.lateCallLocked(tk, e)
		case Cancelled:
			l.cancelledLocked(tk, e.CallID)
		case SpeechStarted:
			// Only its exchange: a closing talk starts no speech or timer,
			// but a delivery still to come may name it as final owner.
			tk.speechStartedLocked(e)
		case Delivered:
			l.deliveredLocked(tk, e.Fragments, e.Outcome, e.Speech, l.now())
		}
		return
	}
	now := l.now()
	ex := tk.current()
	if ex != nil {
		l.bindLocked(ex) // any event binds it (bindLocked)
	}
	inExchange := ex != nil && l.ex == ex
	switch e.Kind {
	case Said:
		l.saidLocked(tk, e, now)
	case Delivered:
		l.deliveredLocked(tk, e.Fragments, e.Outcome, e.Speech, now)
	case SpeechStarted:
		tk.speechStartedLocked(e)
		if owner, said := tk.saidFor(e.Speech); owner != nil && said == nil {
			owner.said = append(owner.said, &loopSaid{speech: e.Speech, at: now, status: storage.VoiceDeliveryPending})
		}
		tk.speaking, tk.speechID = true, e.Speech
		tk.startedAt[e.Speech] = now
		if !tk.held {
			tk.audible[e.Speech] = true
		}
		if inExchange {
			l.armQuietLocked(ex)
		}
	case SpeechEnded:
		tk.speaking = false
		// The voice's speech ended when the stream took its last voiced
		// sample (At): R5's quiet and the echo window count from there, kept
		// within the speech's start and now. A zero At is the arrival.
		last := now
		if !e.At.IsZero() && e.At.Before(now) {
			last = e.At
			if started, ok := tk.startedAt[e.Speech]; ok && last.Before(started) {
				last = started
			}
		}
		delete(tk.startedAt, e.Speech)
		// Only a speech the room heard can echo back: a held one's end
		// opens no echo window.
		if tk.audible[e.Speech] && last.After(l.ended) {
			l.ended = last
		}
		delete(tk.audible, e.Speech)
		if inExchange {
			if last.After(ex.voiceLast) {
				ex.voiceLast = last
			}
			ex.voiceSpoke = true
			l.noteLocked(ex, EventSpoken)
			l.armQuietLocked(ex)
		}
	case Call:
		l.callLocked(tk, e, now)
	case Cancelled:
		l.cancelledLocked(tk, e.CallID)
	case Err:
		l.logf("voice: the voice failed: %v", e.Err)
		if inExchange {
			l.exErrorLocked(ex)
		}
	case Closed:
		l.logf("voice: the voice's session ended: %v", e.Err)
		l.closeTalkLocked(tk, closeHow{reason: "its session ended", keep: true, pending: rowDropped})
		return
	default:
		return
	}
	if !tk.inExchange {
		l.checkSoonLocked(tk)
	}
}

// saidFor finds the speech's original exchange, even after a new wake. Zero
// has no owner identity and is scoped to the current exchange.
func (tk *talk) saidFor(speech uint64) (*loopExchange, *loopSaid) {
	if speech != 0 {
		if ex := tk.speechExchange[speech]; ex != nil {
			for j := len(ex.said) - 1; j >= 0; j-- {
				if ex.said[j].speech == speech {
					return ex, ex.said[j]
				}
			}
			return ex, nil
		}
	}
	for i := len(tk.exchanges) - 1; i >= 0; i-- {
		ex := tk.exchanges[i]
		for j := len(ex.said) - 1; j >= 0; j-- {
			if ex.said[j].speech == speech {
				return ex, ex.said[j]
			}
		}
		if speech == 0 {
			break
		}
	}
	return tk.current(), nil
}

func (l *Loop) saidLocked(tk *talk, e *TalkEvent, now time.Time) {
	if e.Text == "" {
		return
	}
	key := e.Fragment
	if key == "" {
		l.logf("voice: speech fragment has no key")
		return
	}
	if tk.fragments == nil {
		tk.fragments = make(map[string]*loopFragment)
	}
	if _, exists := tk.fragments[key]; exists {
		l.logf("voice: duplicate speech fragment %q", key)
		return
	}
	l.nextOwn++
	l.addOwnLocked(e.Text, now, l.nextOwn)
	f := &loopFragment{key: key, text: e.Text, at: now, ownID: l.nextOwn, speech: e.Speech}
	tk.fragments[key] = f
	ex, said := tk.saidFor(e.Speech)
	if ex != nil && e.Speech != 0 {
		if tk.speechExchange == nil {
			tk.speechExchange = make(map[uint64]*loopExchange)
		}
		if tk.speechExchange[e.Speech] == nil {
			tk.speechExchange[e.Speech] = ex
		}
	}
	if ex != nil && !tk.noRows && !ex.heardFrom.IsZero() && !ex.heardTo.IsZero() {
		// A held message stored since the run began starts a run of its own
		// at this word: the end counts only the runs that began after a
		// message was stored (storage, queueUnheardNotices), and the words
		// that say it come after it, as the voice is told it only then.
		if said == nil || said.status != storage.VoiceDeliveryPending || (!said.at.After(l.heldAt) && now.After(l.heldAt)) {
			said = &loopSaid{speech: e.Speech, at: now, status: storage.VoiceDeliveryPending}
			ex.said = append(ex.said, said)
		}
		f.ex, f.row = ex, said
		said.fragments = append(said.fragments, f)
		said.dirty = true
		if ex.ended {
			l.settleSaidLocked(ex, now)
		}
	}
}

func (l *Loop) deliveredLocked(tk *talk, keys []string, outcome Outcome, speech uint64, now time.Time) {
	if outcome < OutcomeConfirmed || outcome > OutcomeUnknown {
		l.logf("voice: invalid delivery outcome %d", outcome)
		return
	}
	affected := make(map[*loopSaid]*loopExchange)
	for _, key := range keys {
		f := tk.fragments[key]
		if f == nil || f.outcome != 0 {
			l.logf("voice: duplicate or unknown delivery fragment %q", key)
			continue
		}
		f.outcome = outcome
		if outcome == OutcomeUnknown {
			l.own = slices.DeleteFunc(l.own, func(words ownWords) bool { return words.speech == f.ownID })
		}
		// A run splits in the exchange that holds it now, before the final
		// owner can move the fragment to another.
		if f.row != nil {
			affected[f.row] = f.ex
		}
		// The final owner and the held-answer correction do not depend on a
		// record run: a deletion can leave this conversation's fragments with
		// none, and the voice must still learn its answer was not heard.
		if speech != 0 {
			f.speech = speech
			if f.ex != nil {
				if target := tk.speechExchange[speech]; target != nil {
					f.ex = target
				} else {
					if tk.speechExchange == nil {
						tk.speechExchange = make(map[uint64]*loopExchange)
					}
					tk.speechExchange[speech] = f.ex
				}
			}
		}
		if outcome == OutcomeHeld && !tk.toldHeld[f.speech] {
			tk.toldHeld[f.speech] = true
			l.contextLocked(tk, heldAnswerContext)
		}
	}
	var heard []*loopExchange // exchanges where words the room heard were decided
	for said, ex := range affected {
		for _, changed := range l.splitDeliveryLocked(ex, said) {
			if ex.ended || changed.ended {
				l.settleSaidLocked(changed, now)
			}
			if outcome == OutcomeConfirmed && !slices.Contains(heard, changed) {
				heard = append(heard, changed)
			}
		}
	}
	for _, ex := range heard {
		l.heardHeldLocked(ex)
	}
}

func (l *Loop) splitDeliveryLocked(ex *loopExchange, said *loopSaid) []*loopExchange {
	index := slices.Index(ex.said, said)
	if index < 0 || len(said.fragments) == 0 {
		return nil
	}
	fragments := said.fragments
	var local []*loopSaid
	changed := []*loopExchange{ex}
	for from := 0; from < len(fragments); {
		first := fragments[from]
		status, speech, target := deliveryStatus(first.outcome), first.speech, first.ex
		to := from + 1
		for to < len(fragments) && deliveryStatus(fragments[to].outcome) == status &&
			fragments[to].speech == speech && fragments[to].ex == target {
			to++
		}
		run := said
		if from != 0 {
			// These words leave the row that holds them, which is said's
			// own row, or the row said's words left if it has none yet:
			// the shortening of that row and this run's own row are one
			// write (prepareSplitRestLocked), wherever this run ends up.
			origin := said.row
			if origin == nil {
				origin = said.origin
			}
			run = &loopSaid{at: first.at, origin: origin}
		}
		run.speech, run.status, run.dirty = speech, status, true
		run.fragments = append([]*loopFragment(nil), fragments[from:to]...)
		for _, f := range run.fragments {
			f.row = run
		}
		if target == ex {
			local = append(local, run)
		} else {
			target.said = append(target.said, run)
			if !slices.Contains(changed, target) {
				changed = append(changed, target)
			}
		}
		from = to
	}
	ex.said = slices.Replace(ex.said, index, index+1, local...)
	return changed
}

func (l *Loop) finishDeliveryLocked(tk *talk) {
	var pending []string
	for key, f := range tk.fragments {
		if f.outcome == 0 {
			pending = append(pending, key)
		}
	}
	l.deliveredLocked(tk, pending, OutcomeUnknown, 0, l.now())
	for _, ex := range tk.exchanges {
		l.flushSaidLocked(ex)
	}
}

// flushSaidLocked writes each run, preserving the row of its first fragment.
func (l *Loop) flushSaidLocked(ex *loopExchange) {
	if ex.deleted || ex.talk.noRows || ex.heardFrom.IsZero() || ex.heardTo.IsZero() {
		l.abandonSaidLocked(ex)
		return
	}
	if !ex.bound {
		return
	}
	// A row keeps its run's text as the voice sent it, spaces included:
	// GPT-Live splits words across fragments, a run can end or begin inside a
	// word, and only the spaces tell storage.HeldResults whether the next row
	// continues one. A run of spaces alone that has no row writes none: its
	// spaces begin the next run of its speech, whose row is written again when
	// its text with them is not the text it last carried, as when the spaces
	// are decided after it. A run that has a row is written whatever its text,
	// so a split that leaves it spaces alone still decides its row.
	var spaces map[uint64]string // each speech's spaces not yet in a row
	// Every write this flush makes, queued together below: a split's
	// shortening and the rows the rest of its words need go in one write, so
	// no reader finds those words in no row at all.
	writes := saidWrites{rec: l.cfg.Recorder, tk: ex.talk, sessionID: ex.sessionID}
	for _, said := range ex.said {
		var joined strings.Builder
		for _, f := range said.fragments {
			joined.WriteString(f.text)
		}
		text := joined.String()
		if said.row == nil && strings.TrimSpace(text) == "" {
			if text != "" {
				if spaces == nil {
					spaces = make(map[uint64]string)
				}
				spaces[said.speech] += text
			}
			continue
		}
		text = spaces[said.speech] + text
		delete(spaces, said.speech)
		if !said.dirty && text == said.publishedText {
			continue
		}
		// Words that left a row this flush has not reached yet wait for it.
		// A close names a run's final owner by the speech's start, so the
		// row these words left can be in a later exchange than the run
		// (speechStartedLocked), and the exchanges are flushed in order.
		// Writing the row here would make the split two writes, and the
		// record would hold the words twice until the shortening came.
		// That later flush takes this run into the shortening's own write
		// (prepareSplitRestLocked).
		if said.row == nil && l.originFlushesLaterLocked(ex, said.origin) {
			continue
		}
		said.dirty = false
		status := said.status
		held := status == storage.VoiceDeliveryHeld
		if said.row == nil {
			said.row = &loopRow{announceTalk: ex.talk, originSpeech: said.speech,
				originExchange: ex.n, originFrom: ex.heardFrom, originTo: ex.heardTo}
			from, to := ex.heardFrom, ex.heardTo
			if add, ok := l.prepareRowLocked(ex, &storage.VoiceItem{Kind: "said", At: said.at, Text: text, HeardFrom: &from, HeardTo: &to, Held: held, Status: status, Speech: said.speech}, said.row); ok {
				writes.addLocked(&saidAdd{item: *add, row: said.row})
			}
		} else if writes.rec != nil {
			change := storage.SaidRowChange{Text: text, Status: status, Held: held,
				Exchange: ex.n, Speech: said.speech, From: ex.heardFrom, To: ex.heardTo}
			change.Decide = said.publishedStatus == storage.VoiceDeliveryPending && status != storage.VoiceDeliveryPending
			writes.changeLocked(&change, said.row, said.fragments)
			// The rows the words this row lost now need belong to this
			// write: the shortening and they are one write of the record,
			// whatever speech owns them and whichever exchange keeps them.
			l.prepareSplitRestLocked(&writes, ex, said.row)
		}
		said.publishedStatus, said.publishedText = status, text
	}
	l.queueSaidWritesLocked(&writes)
}

// abandonSaidLocked drops ex's runs. A run whose pending row is written, or
// queued to be, is decided unknown at that row's own exchange and span: no
// later decision can reach it, and a row left pending reads "not confirmed
// heard yet" forever. The row keeps the text it was written with: words that
// came after a deletion are not recorded. A run never written stays
// unwritten, a deleted session's rows are gone, and an update finds no row
// that an erasure removed.
func (l *Loop) abandonSaidLocked(ex *loopExchange) {
	rec := l.cfg.Recorder
	for _, said := range ex.said {
		for _, f := range said.fragments {
			f.row = nil
		}
		if rec == nil || ex.deleted || said.row == nil || said.publishedStatus != storage.VoiceDeliveryPending {
			continue
		}
		text := said.publishedText
		row, sessionID, tk := said.row, ex.sessionID, ex.talk
		l.effects.push(func() {
			if row.id == 0 {
				return
			}
			// Tried once more, as a decision is; a row an erasure removed is
			// gone, not lost. A row still pending leaves the record
			// incomplete (delivery_settled).
			var err error
			for range 2 {
				if _, err = rec.SetVoiceDelivery(row.id, text, storage.VoiceDeliveryUnknown, false,
					row.originExchange, row.originSpeech, row.originFrom, row.originTo); err == nil || errors.Is(err, storage.ErrVoiceItemErased) {
					break
				}
				l.logf("voice: mark an abandoned delivery unknown: %v", err)
			}
			if err != nil && !errors.Is(err, storage.ErrVoiceItemErased) {
				l.lostDelivery(tk)
			}
			if notify := l.cfg.Notify; notify != nil {
				notify(EventRecordUpdated, sessionID)
			}
		})
	}
	ex.said = nil
}

func (l *Loop) announceSaid(tk *talk, sessionID string, speech uint64) {
	if tk.announced == nil {
		tk.announced = make(map[uint64]bool)
	}
	if !tk.announced[speech] {
		tk.announced[speech] = true
		l.announceHeld(sessionID)
	}
}

// settleSaidLocked writes ex's late transcript once loopSaidSettle passed with
// no fragment, so the record holds the burst's last fragment. Its timer holds
// ex, unlike the loop's others (weakly): saidSettled writes the transcript of
// an exchange that may have ended, its talk gone, when nothing else holds it.
func (l *Loop) settleSaidLocked(ex *loopExchange, now time.Time) {
	ex.saidQuiet = now.Add(loopSaidSettle)
	if ex.saidTimer == nil {
		ex.saidTimer = l.after(loopSaidSettle, func() { l.saidSettled(ex) })
	}
}

// saidSettled writes ex's late transcript, or waits again for a fragment that
// came after its timer started.
func (l *Loop) saidSettled(ex *loopExchange) {
	l.mu.Lock()
	defer l.unlock()
	ex.saidTimer = nil
	if l.closed {
		return // Close wrote it as each conversation closed
	}
	if d := ex.saidQuiet.Sub(l.now()); d > 0 {
		ex.saidTimer = l.after(d, func() { l.saidSettled(ex) })
		return
	}
	l.flushSaidLocked(ex)
}

// current is tk's latest exchange.
func (tk *talk) current() *loopExchange {
	if len(tk.exchanges) == 0 {
		return nil
	}
	return tk.exchanges[len(tk.exchanges)-1]
}

// exchangeFor is the exchange a call handed over at at belongs to: a session
// an exchange's one; on a kept session the exchange open at at, else the
// latest that opened before it.
func (tk *talk) exchangeFor(at time.Time) *loopExchange {
	if len(tk.exchanges) == 0 {
		return nil
	}
	if !tk.keeps {
		return tk.exchanges[0]
	}
	if at.IsZero() {
		return tk.current()
	}
	latest := tk.exchanges[0]
	for _, ex := range tk.exchanges {
		if ex.openedAt.After(at) {
			break
		}
		if !ex.ended || !ex.endedAt.Before(at) {
			return ex
		}
		latest = ex
	}
	return latest
}

// contextLocked tells tk's voice text, in turn with what else it is told.
func (l *Loop) contextLocked(tk *talk, text string) {
	tk.ops.push(func() {
		ctx, cancel := context.WithTimeout(l.ctx, loopVoiceWait)
		defer cancel()
		if err := tk.conv.Context(ctx, text); err != nil {
			l.logf("voice: tell the voice: %v", err)
		}
	})
}

// tellHeldLocked tells tk's voice, in turn with what else it is told, the
// held results of its recorder session (storage.HeldResultTexts) as the
// record holds them once the writes queued before are done
// (HeldResultsContext). A record it cannot read tells nothing. told closes
// once it is done, told or not.
func (l *Loop) tellHeldLocked(tk *talk) (told <-chan struct{}) {
	rec := l.cfg.Recorder
	done := make(chan struct{})
	tk.ops.push(func() {
		defer close(done)
		l.mu.Lock()
		sessionID := l.sessionOfTalkLocked(tk)
		l.mu.Unlock()
		var held []string
		if rec != nil && sessionID != "" {
			written := make(chan struct{})
			l.effects.push(func() { close(written) })
			select {
			case <-written:
			case <-tk.stopped:
				return
			}
			items, err := rec.VoiceItems(sessionID)
			if err != nil {
				l.logf("voice: read the held results to tell the voice: %v", err)
				return
			}
			held = storage.HeldResultTexts(items)
		}
		ctx, cancel := context.WithTimeout(l.ctx, loopVoiceWait)
		defer cancel()
		if err := tk.conv.Context(ctx, HeldResultsContext(held)); err != nil {
			l.logf("voice: tell the voice: %v", err)
		}
	})
	return done
}

// holdLocked holds the voice's audio outside an exchange: a late answer.
func (l *Loop) holdLocked(tk *talk) {
	held := !tk.inExchange
	if held == tk.held {
		return
	}
	tk.held = held
	if !held && tk.speaking {
		tk.audible[tk.speechID] = true // the rest of the speech plays
	}
	if tk.conv != nil {
		tk.conv.HoldAudio(held)
	}
}

// push queues f for tk's voice, or drops it when the voice reads too slowly
// or tk is closed.
func (tk *talk) push(f audio.Frame) {
	tk.audioMu.Lock()
	defer tk.audioMu.Unlock()
	if tk.audioShut {
		return
	}
	select {
	case tk.audio <- f:
	default:
	}
}

// shutAudio drops the room audio tk's voice has not read and ends it.
func (tk *talk) shutAudio() {
	tk.audioMu.Lock()
	defer tk.audioMu.Unlock()
	if tk.audioShut {
		return
	}
	tk.audioShut = true
drain:
	for {
		select {
		case <-tk.audio:
		default:
			break drain
		}
	}
	close(tk.audio)
}

// --- the exchange's end ---

// armQuietLocked starts the timer of the quiet that ends ex: none while its
// voice speaks. While its voice works it checks every loopCheckEvery, so the
// quiet starts as the work ends.
func (l *Loop) armQuietLocked(ex *loopExchange) {
	if ex.timer != nil {
		ex.timer.Stop()
		ex.timer = nil
	}
	if ex.ended || ex.talk != nil && ex.talk.speaking {
		return
	}
	d := max(ex.deadline().Sub(l.now()), 0)
	if ex.working {
		d = min(d, loopCheckEvery)
	}
	ex.timer = l.after(d, weakly(ex, l.quietWaited))
}

// deadline is when ex ends unless someone speaks: 4 s after the wake with no
// word and no work of its voice, else 10 s after the room's and the voice's
// last speech and the end of its voice's work.
func (ex *loopExchange) deadline() time.Time {
	if ex.noWord() {
		return ex.openedAt.Add(loopNoWordWait)
	}
	last := ex.lastSpeech()
	if ex.workedAt.After(last) {
		last = ex.workedAt
	}
	return last.Add(ExchangeQuietWait)
}

// noWord reports whether nothing followed ex's wake: no word of the room, no
// speech of the voice and no work of it.
func (ex *loopExchange) noWord() bool {
	return !ex.wordAfterWake && !ex.voiceSpoke && ex.workedAt.IsZero()
}

// lastSpeech is the last speech in ex, the room's or the voice's.
func (ex *loopExchange) lastSpeech() time.Time {
	if ex.voiceLast.After(ex.lastRoom) {
		return ex.voiceLast
	}
	return ex.lastRoom
}

// calling reports whether a call of ex has not settled: it runs (a write the
// room asked for among them, which runs inside its call), waits for ex's
// session, or its answer has not reached the voice.
func (ex *loopExchange) calling() bool {
	if ex.talk == nil {
		return false
	}
	for _, c := range ex.talk.calls {
		if c.ex == ex {
			return true
		}
	}
	return false
}

// weakly is a timer's function that runs f on p and holds p only weakly:
// once nothing else holds p, it does not run. A stopped timer stays in the
// runtime's timer heap, its function with it, until its own time comes or
// enough timers beside it were stopped: a function that held p kept an
// ended exchange reachable for up to its wait after it ended.
// A timer uses weakly only where f acts on p only while the loop still holds
// p, as the current exchange (l.ex) or a talk in l.talks: f has nothing to do
// once nothing else holds p.
func weakly[T any](p *T, f func(*T)) func() {
	w := weak.Make(p)
	return func() {
		if p := w.Value(); p != nil {
			f(p)
		}
	}
}

// quietWaited ends ex once its quiet ran out, unless its voice still works on
// it, up to loopWorkWait after the last speech in it: a call of ex has not
// settled, or its conversation has work pending (a delegated turn, a
// response, a call's answer). While the voice works it checks again every
// loopCheckEvery, and the quiet counts from the first check that finds the
// work done. The conversation's pending work counts whole: an older
// exchange's answer kept back for ex's end holds ex open up to loopWorkWait,
// as no count says which pending work is whose.
func (l *Loop) quietWaited(ex *loopExchange) {
	l.mu.Lock()
	var conv Conversation
	if tk := ex.talk; tk != nil && !tk.closing {
		conv = tk.conv
	}
	l.mu.Unlock()
	pending := conv != nil && conv.Pending() > 0
	l.mu.Lock()
	defer l.unlock()
	if l.closed || ex.ended || l.ex != ex || ex.talk != nil && ex.talk.speaking {
		return
	}
	now := l.now()
	working := ex.calling() || pending
	if ex.working && !working {
		ex.working, ex.workedAt = false, now // the quiet counts from the work's end
	}
	if !ex.working {
		if d := ex.deadline().Sub(now); d > 0 {
			ex.timer = l.after(d, weakly(ex, l.quietWaited))
			return
		}
	}
	if working {
		if now.Before(ex.lastSpeech().Add(loopWorkWait)) {
			ex.working, ex.workedAt = true, now
			ex.timer = l.after(loopCheckEvery, weakly(ex, l.quietWaited))
			return
		}
		l.endExchangeLocked(ex, "its voice worked a minute with no speech")
		return
	}
	reason := "quiet"
	if ex.noWord() {
		reason = "no word after the wake"
	}
	l.endExchangeLocked(ex, reason)
}

// endExchangeLocked ends ex: its input mutes, its voice's audio is held, its
// record is written, and its conversation is left to close.
func (l *Loop) endExchangeLocked(ex *loopExchange, reason string) {
	if ex.ended {
		return
	}
	// Its session settles as it ends: the start it waited for, if settled by
	// now, else none for good.
	l.bindLocked(ex)
	if !ex.bound {
		if len(ex.unsent) > 0 {
			l.logf("voice: the exchange ended before its recording session (start %d) settled; its %d held timing lines name no session, as its session is unknown", ex.openSeq+1, len(ex.unsent))
		}
		l.settleLocked(ex, "")
	}
	ex.ended, ex.endedAt = true, l.now()
	if ex.timer != nil {
		ex.timer.Stop()
	}
	if l.ex == ex {
		l.ex = nil
		close(l.floor)
	}
	l.cfg.Tap.CloseOut()
	if dropped := l.cfg.Tap.Dropped() - ex.tapDrops; dropped > 0 {
		l.logf("voice: the tap dropped %d frames of room audio the voice read too slowly", dropped)
	}
	l.logf("voice: exchange ended (%s)", reason)
	l.exTimingLocked(ex, "exchange_end", monoclock.Now(), "reason", reason)
	tk := ex.talk
	l.flushSaidLocked(ex)
	if text, from, to := ex.heardText(); text != "" && !from.IsZero() && !to.IsZero() && (tk == nil || !tk.noRows) {
		l.rowLocked(ex, &storage.VoiceItem{Kind: "heard", At: ex.openedAt, Text: text, HeardFrom: &from, HeardTo: &to}, nil)
	}
	if tk == nil || tk.closing {
		return
	}
	tk.inExchange = false
	tk.idleSince = ex.endedAt
	l.holdLocked(tk)
	if !tk.muted {
		tk.muted = true
		tk.ops.push(func() { _ = tk.conv.Mute(true) })
	}
	if why := tk.closeAtEnd; why != "" {
		tk.refusal = why
		l.closeTalkLocked(tk, closeHow{reason: "its meeting's words were deleted", refusal: why})
		return
	}
	kept := tk.keptBack
	tk.keptBack = nil
	for _, c := range kept {
		l.answerLocked(c)
	}
	l.armTalkLocked(tk)
	l.checkSoonLocked(tk)
}

// armTalkLocked starts the timer that checks whether tk, out of its
// exchange, can close: a kept session once idle for loopIdleClose, a session
// an exchange every loopCheckEvery up to its cap.
func (l *Loop) armTalkLocked(tk *talk) {
	if tk.timer != nil {
		tk.timer.Stop()
	}
	d := loopCheckEvery
	if tk.keeps {
		if idle := tk.idleSince.Add(loopIdleClose).Sub(l.now()); idle > 0 {
			d = idle
		}
	} else if left := tk.idleSince.Add(loopExchangeCap).Sub(l.now()); left < d {
		d = max(left, 0)
	}
	tk.timer = l.after(d, weakly(tk, l.checkTalk))
}

// checkSoonLocked checks tk once mu is released.
func (l *Loop) checkSoonLocked(tk *talk) {
	l.later = append(l.later, func() { l.checkTalk(tk) })
}

// checkTalk closes tk, out of its exchange, once its work is done: a kept
// session muted loopIdleClose with nothing pending or playing, a session an
// exchange with nothing pending, or at its cap whatever is.
func (l *Loop) checkTalk(tk *talk) {
	l.mu.Lock()
	conv := tk.conv
	if l.closed || tk.closing || tk.inExchange || conv == nil {
		l.mu.Unlock()
		return
	}
	l.mu.Unlock()
	pending := conv.Pending()
	l.mu.Lock()
	defer l.unlock()
	if l.closed || tk.closing || tk.inExchange {
		return
	}
	since := l.now().Sub(tk.idleSince)
	idle := pending == 0 && !tk.speaking && len(tk.calls) == 0
	switch {
	case !tk.keeps && since >= loopExchangeCap:
		l.closeTalkLocked(tk, closeHow{reason: "it reached its cap", keep: true, pending: rowDropped, now: true})
	case !tk.keeps && idle:
		l.closeTalkLocked(tk, closeHow{reason: "its work is done", keep: true, pending: rowDropped})
	case tk.keeps && idle && since >= loopIdleClose:
		l.closeTalkLocked(tk, closeHow{reason: "it was idle", keep: true, pending: rowDropped})
	default:
		l.armTalkLocked(tk)
	}
}

// closeHow says how a conversation closes.
type closeHow struct {
	reason string
	// keep lets its turns join the saved conversation, while its recorder
	// session goes on and it holds no deleted words.
	keep bool
	// pending is the row status of calls stopped without a deletion refusal;
	// a normal drain preserves accepted answers and their result statuses.
	pending string
	// refusal replaces every undelivered function result, including queued
	// answers, with this deletion refusal before closing.
	refusal string
	// now drops the operation queue and cancels answers in flight. Otherwise
	// accepted answers drain before Close, unless refusal replaces them.
	now bool
}

// closeTalkLocked closes tk: its exchange ends, its pending calls settle, its
// room audio ends, and its conversation closes on a goroutine, its turns
// saved when how allows.
func (l *Loop) closeTalkLocked(tk *talk, how closeHow) {
	if tk.closing {
		return
	}
	if how.refusal == "" && tk.closeAtEnd != "" {
		tk.refusal = tk.closeAtEnd
		// Immediate closes retain deletion state but send no answers.
		if !how.now {
			how.refusal = tk.closeAtEnd
		}
	}
	tk.closing = true
	close(tk.stopped)
	if tk.timer != nil {
		tk.timer.Stop()
	}
	if ex := l.ex; ex != nil && ex.talk == tk {
		l.endExchangeLocked(ex, how.reason)
	}
	var refusals []string
	for id, c := range tk.calls {
		if c.queued && !how.now && how.refusal == "" {
			continue
		}
		delete(tk.calls, id)
		c.settled = true
		if c.cancel != nil {
			c.cancel()
		}
		if how.refusal != "" {
			refusals = append(refusals, id)
		}
		if c.row != nil {
			status := how.pending
			if how.refusal != "" {
				status = string(tools.StatusRefused)
			}
			l.setRowLocked(c, status)
		}
	}
	tk.keptBack = nil
	for _, ex := range tk.exchanges {
		l.flushSaidLocked(ex)
		ex.waiting = nil
		ex.finals, ex.interim = nil, ""
	}
	tk.shutAudio()
	conv := tk.conv
	if conv == nil {
		tk.ops.drop()
		tk.openCancel() // its Open, or its wait for the seed, ends now
		return          // it closes as its Open returns
	}
	keep := how.keep
	refuseCtx, refuseCancel := context.WithCancel(l.ctx)
	tk.refuseCancel = refuseCancel
	finish := onceAwaited(func() {
		refuseCancel()
		l.mu.Lock()
		keep = keep && !tk.noRows && !tk.ended && !tk.discard
		l.mu.Unlock()
		var saved []SeedTurn
		if keep {
			saved = conv.Saved()
		}
		if err := conv.Close(); err != nil {
			l.logf("voice: close the voice: %v", err)
		}
		tk.openCancel() // after Close: a voice may tie its session to it
		select {
		case <-tk.eventsDone:
		case <-time.After(loopSaveWait):
			l.mu.Lock()
			l.finishDeliveryLocked(tk)
			l.unlock()
		case <-l.ctx.Done():
		}
		l.mu.Lock()
		defer l.unlock()
		if keep {
			l.saveLocked(tk, saved)
		}
		l.talkGoneLocked(tk)
	})
	tk.finish = finish
	if !tk.keeps && !how.now {
		endedAt := l.now()
		if ex := tk.current(); ex != nil && !ex.endedAt.IsZero() {
			endedAt = ex.endedAt
		}
		// The loop holds tk in l.talks until it is gone, and the cap acts
		// only before that.
		tk.timer = l.after(max(endedAt.Add(loopExchangeCap).Sub(l.now()), 0), weakly(tk, func(tk *talk) {
			l.mu.Lock()
			defer l.unlock()
			if !tk.isGone {
				l.closeNowLocked(tk, false, rowDropped)
			}
		}))
	}
	drain := func() {
		defer refuseCancel()
		for _, id := range refusals {
			if refuseCtx.Err() != nil {
				break
			}
			ctx, cancel := context.WithTimeout(refuseCtx, loopRefuseWait)
			_ = conv.Answer(ctx, id, Refusal(how.refusal))
			cancel()
		}
		finish()
	}
	if how.now {
		tk.ops.drop()
		l.gs.spawn(drain)
		return
	}
	tk.ops.push(drain)
	tk.ops.close()
}

// closeNowLocked makes tk's close, under way, happen at once: what is queued
// for its voice is dropped (R3: a consent event closes the voice within 500
// ms and nothing answers its calls after it). discard keeps its turns out of
// the saved conversation. status records why undelivered answers stopped.
func (l *Loop) closeNowLocked(tk *talk, discard bool, status string) {
	if discard {
		tk.discard = true
	}
	if tk.refuseCancel != nil {
		tk.refuseCancel()
	}
	for id, c := range tk.calls {
		c.settled = true
		if c.cancel != nil {
			c.cancel()
		}
		l.setRowLocked(c, status)
		delete(tk.calls, id)
	}
	tk.ops.drop()
	if tk.finish != nil {
		l.gs.spawn(tk.finish)
	}
}

// talkGoneLocked forgets tk, closed.
func (l *Loop) talkGoneLocked(tk *talk) {
	if tk.timer != nil {
		tk.timer.Stop()
	}
	l.talks = slices.DeleteFunc(l.talks, func(t *talk) bool { return t == tk })
	if !tk.isGone {
		tk.isGone = true
		close(tk.gone)
	}
}

// saveLocked joins saved, tk's turns, to the saved conversation of its
// recorder session, while that session is the one recording.
func (l *Loop) saveLocked(tk *talk, saved []SeedTurn) {
	if tk.noRows || tk.ended || tk.discard || tk.sessionID == "" || tk.sessionID != l.sessionNow() {
		return
	}
	if l.savedFor != tk.sessionID {
		l.saved, l.savedFor = nil, tk.sessionID
	}
	l.saved = JoinSaved(l.saved, saved)
}

// JoinSaved is saved with the turns of more that it lacks, in the order they were said: a
// recorder session's saved conversation, with a closing conversation's turns joined
// (saveLocked), as ghost-wispr measure gptlive-timeline -product joins them too.
func JoinSaved(saved, more []SeedTurn) []SeedTurn {
	for _, t := range more {
		if !slices.ContainsFunc(saved, func(s SeedTurn) bool { return s.Role == t.Role && s.Text == t.Text && s.At.Equal(t.At) }) {
			saved = append(saved, t)
		}
	}
	slices.SortStableFunc(saved, func(a, b SeedTurn) int { return a.At.Compare(b.At) })
	return saved
}

// --- function calls ---

// callLocked takes a function call of tk's voice: it gets its exchange and
// that exchange's heard text, its row and timing line, and runs once the
// exchange has its recorder session. A call with the ID of one not settled
// is dropped, its row refused: the first keeps its entry, through which a
// consent event cancels it, and the voice's one answer to that ID, its own.
func (l *Loop) callLocked(tk *talk, e *TalkEvent, now time.Time) {
	c := &loopCall{call: e.Call, talk: tk}
	c.call.At = now
	ex := tk.exchangeFor(e.HandedAt)
	if ex == nil {
		return
	}
	c.ex = ex
	if ex.deleted {
		c.settled = true
		l.answerRefusedLocked(c, refusedDeleted)
		return
	}
	if first := tk.calls[c.call.ID]; first != nil && !first.settled {
		l.logf("voice: dropped a call with the ID of one still running")
		l.refusedRowLocked(tk, ex, &e.Call, refusedDuplicate)
		return
	}
	c.call.Heard, c.call.HeardFrom, c.call.HeardTo = ex.heardText()
	l.bindLocked(ex)
	tk.calls[c.call.ID] = c
	switch {
	case !ex.bound:
		ex.waiting = append(ex.waiting, c) // it waits for the exchange's session
	case ex.sessionID == "":
		l.refuseUnboundLocked(ex, c)
	default:
		l.startCallLocked(c)
	}
}

// lateCallLocked refuses a call of a conversation that is closing: after a
// consent event its row reads refused (paused); after any other close
// nothing answers or records it.
func (l *Loop) lateCallLocked(tk *talk, e *TalkEvent) {
	if !tk.paused || tk.refusal != "" {
		l.logf("voice: a call of a closed conversation was refused")
		return
	}
	if ex := tk.current(); ex != nil {
		l.refusedRowLocked(tk, ex, &e.Call, refusedPaused)
	}
}

// refusedRowLocked records call of ex, which the loop refused, why: a call
// row that reads refused, with a write's arguments, and its timing line.
func (l *Loop) refusedRowLocked(tk *talk, ex *loopExchange, call *tools.Call, why string) {
	item := &storage.VoiceItem{Kind: "call", At: l.now(), Name: call.Name, Status: string(tools.StatusRefused), Text: why}
	if slices.ContainsFunc(tk.functions, func(f tools.Function) bool {
		return f.Name == call.Name && f.Writes
	}) {
		arguments := string(call.Args)
		item.Arguments = &arguments
	}
	l.rowLocked(ex, item, nil)
	l.exTimingLocked(ex, "function_call", monoclock.Now(), "name", call.Name)
}

// startCallLocked records c and runs it on the function set.
func (l *Loop) startCallLocked(c *loopCall) {
	ex := c.ex
	c.call.SessionID, c.call.Exchange = ex.sessionID, ex.n
	c.row = &loopRow{}
	status := rowRunning
	if c.cancelled {
		status = string(tools.StatusCancelled)
	}
	l.rowLocked(ex, &storage.VoiceItem{Kind: "call", At: c.call.At, Name: c.call.Name, Status: status}, c.row)
	l.exTimingLocked(ex, "function_call", monoclock.Now(), "name", c.call.Name)
	if c.cancelled {
		return
	}
	ctx, cancel := context.WithCancel(l.ctx)
	c.cancel = cancel
	call := c.call
	l.gs.spawn(func() {
		defer cancel()
		r := tools.Result{Output: `{"error":"no functions"}`, Status: tools.StatusError}
		if l.cfg.Tools != nil {
			r = l.cfg.Tools.Run(ctx, call)
		}
		l.mu.Lock()
		defer l.unlock()
		l.resultLocked(c, r)
	})
}

// resultLocked takes c's result: its row reads it, and its voice is
// answered, unless the call settled meanwhile. A kept session's answer to a
// call of an ended exchange waits while a newer exchange is open.
func (l *Loop) resultLocked(c *loopCall, r tools.Result) {
	if c.settled {
		return
	}
	c.result = r
	status := string(r.Status)
	if status == "" {
		status = string(tools.StatusOK)
	}
	l.setRowLocked(c, status)
	tk := c.talk
	if tk.keeps && c.ex.ended && l.ex != nil && l.ex != c.ex && l.ex.talk == tk {
		tk.keptBack = append(tk.keptBack, c)
		return
	}
	l.answerLocked(c)
}

// answerLocked queues c's result, keeping it cancellable through delivery.
func (l *Loop) answerLocked(c *loopCall) {
	tk := c.talk
	c.queued = true
	tk.ops.push(func() {
		l.mu.Lock()
		if c.settled {
			l.unlock()
			return
		}
		if tk.keeps && c.ex.ended && l.ex != nil && l.ex != c.ex && l.ex.talk == tk {
			c.queued = false
			tk.keptBack = append(tk.keptBack, c)
			l.unlock()
			return
		}
		ctx, cancel := context.WithTimeout(l.ctx, loopVoiceWait)
		c.cancel = cancel
		l.exTimingLocked(c.ex, "function_result", monoclock.Now(), "name", c.call.Name, "status", string(c.result.Status))
		l.unlock()
		err := tk.conv.Answer(ctx, c.call.ID, c.result)
		cancel()
		l.mu.Lock()
		defer l.unlock()
		if !c.settled {
			c.settled = true
			delete(tk.calls, c.call.ID)
		}
		if err != nil {
			l.logf("voice: answer a function call: %v", err)
		}
		if !tk.inExchange && !tk.closing {
			l.checkSoonLocked(tk)
		}
	})
	if !tk.inExchange {
		l.checkSoonLocked(tk)
	}
}

// cancelledLocked withdraws a call: the function set cancels it, its row
// reads cancelled, and nothing answers it.
func (l *Loop) cancelledLocked(tk *talk, callID string) {
	l.toolsCancelLocked(callID)
	c := tk.calls[callID]
	if c == nil || c.settled {
		return
	}
	c.settled, c.cancelled = true, true
	delete(tk.calls, callID)
	if c.cancel != nil {
		c.cancel()
	}
	tk.keptBack = slices.DeleteFunc(tk.keptBack, func(k *loopCall) bool { return k == c })
	if c.row != nil {
		l.setRowLocked(c, string(tools.StatusCancelled))
	}
	// A call still waiting for its session gets its row, cancelled, as it
	// binds (settleLocked).
}

func (l *Loop) toolsCancelLocked(callID string) {
	if l.cfg.Tools != nil {
		l.later = append(l.later, func() { l.cfg.Tools.Cancel(callID) })
	}
}

// refuseUnboundLocked refuses c, of an exchange that ended before its
// recorder session settled: no row, and the log counts them.
func (l *Loop) refuseUnboundLocked(ex *loopExchange, c *loopCall) {
	c.settled = true
	delete(c.talk.calls, c.call.ID)
	ex.refused++
	l.logf("voice: refused %d calls of an exchange that ended unbound: %s", ex.refused, refusedUnbound)
	l.answerRefusedLocked(c, refusedUnbound)
}

// answerRefusedLocked answers c refused, why, if its conversation is open.
func (l *Loop) answerRefusedLocked(c *loopCall, why string) {
	tk := c.talk
	delete(tk.calls, c.call.ID)
	if tk.closing {
		return
	}
	id, r := c.call.ID, Refusal(why)
	tk.ops.push(func() {
		ctx, cancel := context.WithTimeout(l.ctx, loopVoiceWait)
		defer cancel()
		_ = tk.conv.Answer(ctx, id, r)
	})
}

// Refusal is a refused result, why, as the model reads it: what the loop answers a call it will
// not run, and ghost-wispr measure gptlive-timeline -product every call.
func Refusal(why string) tools.Result {
	out, _ := json.Marshal(map[string]string{"error": why})
	return tools.Result{Output: string(out), Status: tools.StatusRefused}
}

// --- the recorder session ---

// bindLocked gives ex its recorder session once that session's start has
// settled: the start after the count ex read at its open (openSeq+1), looked
// up by that sequence, never the session current now, which may be a later
// one. Once the record has forgotten that start, ex settles on no session:
// a later start's session is some other meeting's.
func (l *Loop) bindLocked(ex *loopExchange) {
	if ex.bound {
		return
	}
	id, forgotten := l.sessionOfStart(ex.openSeq + 1)
	if id != "" || forgotten {
		l.settleLocked(ex, id)
	}
}

// settleLocked settles ex's session, sessionID, or none for good when it is
// "", and writes what ex held for it: its timing lines, /ws events and
// rows, and the calls that waited for it.
func (l *Loop) settleLocked(ex *loopExchange, sessionID string) {
	ex.bound, ex.sessionID = true, sessionID
	if sessionID != "" {
		l.numbers[sessionID]++
		ex.n = l.numbers[sessionID]
	}
	if tk := ex.talk; tk != nil && tk.sessionID == "" && tk.openSeq == ex.openSeq {
		tk.sessionID = sessionID
	}
	for _, e := range ex.unsent {
		l.timingLocked(e.event, sessionID, e.at, e.kv...)
	}
	ex.unsent = nil
	for _, kind := range ex.unsentNote {
		l.notifyLocked(kind, sessionID)
	}
	ex.unsentNote = nil
	rows := ex.unsentRows
	ex.unsentRows = nil
	for i := range rows {
		l.rowLocked(ex, &rows[i].item, rows[i].row)
	}
	if ex.ended || ex.talk != nil && ex.talk.closing {
		l.flushSaidLocked(ex)
	}
	waiting := ex.waiting
	ex.waiting = nil
	for _, c := range waiting {
		if sessionID != "" {
			l.startCallLocked(c)
		} else if !c.cancelled {
			l.refuseUnboundLocked(ex, c)
		}
	}
}

// sessionOfTalkLocked is tk's recorder session, or the one its open waits
// for; none once the record has forgotten the start it waits for.
func (l *Loop) sessionOfTalkLocked(tk *talk) string {
	if tk.sessionID != "" {
		return tk.sessionID
	}
	id, _ := l.sessionOfStart(tk.openSeq + 1)
	return id
}

func (l *Loop) sessionMark() (string, uint64) {
	if l.cfg.SessionMark == nil {
		return l.sessionNow(), 0
	}
	return l.cfg.SessionMark()
}

func (l *Loop) sessionOfStart(seq uint64) (id string, forgotten bool) {
	if l.cfg.SessionOfStart == nil {
		return "", false
	}
	return l.cfg.SessionOfStart(seq)
}

func (l *Loop) sessionNow() string {
	if l.cfg.Session == nil {
		return ""
	}
	return l.cfg.Session()
}

// --- the record, timing lines and /ws events ---

// rowLocked adds a record row of ex, a copy of item, once ex has its
// session; row, if set, gets its id.
func (l *Loop) rowLocked(ex *loopExchange, item *storage.VoiceItem, row *loopRow) {
	add, ok := l.prepareRowLocked(ex, item, row)
	if !ok {
		return
	}
	rec, tk := l.cfg.Recorder, ex.talk
	l.effects.push(func() { l.writeAddedRow(rec, add, row, tk) })
}

// prepareRowLocked is the row a write of item for ex would store, with its
// session and exchange, and whether there is one to write: an exchange that
// is deleted, or has no recorder, writes none, and one not bound to its
// session yet holds the row until it is (settleLocked).
func (l *Loop) prepareRowLocked(ex *loopExchange, item *storage.VoiceItem, row *loopRow) (*storage.VoiceItem, bool) {
	if l.cfg.Recorder == nil || ex.deleted {
		return nil, false
	}
	if !ex.bound {
		ex.unsentRows = append(ex.unsentRows, loopRowItem{item: *item, row: row})
		return nil, false
	}
	if ex.sessionID == "" {
		return nil, false
	}
	add := *item
	add.SessionID, add.Exchange = ex.sessionID, ex.n
	return &add, true
}

// writeAddedRow stores one prepared row. Only the effects queue calls it.
func (l *Loop) writeAddedRow(rec Recorder, add *storage.VoiceItem, row *loopRow, tk *talk) {
	// A said or heard row is a delivery row, which delivery_settled covers;
	// a call row is not.
	delivery := add.Kind == "said" || add.Kind == "heard"
	if err := l.addRow(rec, add, row); err != nil {
		// A row an erasure refused is gone, not lost.
		if delivery && !errors.Is(err, storage.ErrVoiceItemErased) {
			l.lostDelivery(tk)
		}
		return
	}
	if notify := l.cfg.Notify; notify != nil {
		notify(EventRecordUpdated, add.SessionID)
	}
}

// saidAdd is one row a flush of an exchange's said runs stores.
type saidAdd struct {
	item storage.VoiceItem
	row  *loopRow
}

// saidWrite is one row a flush changes together with the rows the rest of
// that speech's words need. A speech a close splits late makes both, and
// they go in ONE write of the record (Recorder.SplitSaidRow): between two
// writes a message's words are in no row, and a meeting's end that reads
// the record then tells the message's agent nobody heard it.
type saidWrite struct {
	rec       Recorder
	tk        *talk
	sessionID string
	hasChange bool
	change    storage.SaidRowChange
	changeRow *loopRow
	fragments []*loopFragment
	adds      []saidAdd
}

// saidWrites are every record write one flush of an exchange's said runs
// makes, in the order the runs were read: one group for each speech whose
// row the flush changes, and one for each speech it only adds rows for.
type saidWrites struct {
	rec       Recorder
	tk        *talk
	sessionID string
	writes    []saidWrite
}

// changeLocked opens the group of a row this flush changes. The rows the
// words that row lost now need join it (restLocked), so a split is one
// write of the record.
func (w *saidWrites) changeLocked(change *storage.SaidRowChange, row *loopRow, fragments []*loopFragment) {
	w.writes = append(w.writes, saidWrite{rec: w.rec, tk: w.tk, sessionID: w.sessionID,
		hasChange: true, change: *change, changeRow: row, fragments: fragments})
}

// restLocked puts add in the group this flush opened last, which is the
// change of the row add's words left, so the shortening and this row are
// one write. Its one caller (prepareSplitRestLocked) runs from that change,
// so the group is there; if it ever were not, the row takes a write of its
// own rather than none, because a row that is never queued is a message
// with no record at all.
func (w *saidWrites) restLocked(add *saidAdd) {
	n := len(w.writes)
	if n == 0 || !w.writes[n-1].hasChange {
		w.addLocked(add)
		return
	}
	w.writes[n-1].adds = append(w.writes[n-1].adds, *add)
}

// addLocked gives add a write of its own: it is a row this flush adds that
// no row of the record lost its words to.
func (w *saidWrites) addLocked(add *saidAdd) {
	w.writes = append(w.writes, saidWrite{rec: w.rec, tk: w.tk, sessionID: w.sessionID,
		adds: []saidAdd{*add}})
}

// originFlushesLaterLocked reports whether row, the row a run's words left,
// is held by a run of a later exchange of the same talk that still has a
// write to make. The talk's exchanges are flushed in their own order
// (closeTalkLocked, finishDeliveryLocked), so a later one's flush is still
// to come, and it takes the waiting run into the write that shortens row.
// It is false for a row no exchange holds, so no run waits for a write that
// will never come.
func (l *Loop) originFlushesLaterLocked(ex *loopExchange, row *loopRow) bool {
	if row == nil || ex.talk == nil {
		return false
	}
	after := false
	for _, other := range ex.talk.exchanges {
		if other == ex {
			after = true
			continue
		}
		// Only an exchange whose flush will write. A flush abandons the
		// runs of an exchange with no session, no rows, or no heard span
		// (flushSaidLocked, abandonSaidLocked), and an abandoned flush
		// never reaches the waiting run, which would then keep neither a
		// row nor the status it was decided with.
		if !after || !other.bound || other.deleted || other.talk.noRows ||
			other.heardFrom.IsZero() || other.heardTo.IsZero() {
			continue
		}
		for _, run := range other.said {
			if run.row == row && run.dirty {
				return true
			}
		}
	}
	return false
}

// prepareSplitRestLocked gives every run whose words left row the row it
// now needs, in the group of that row's change, so a split is one write of
// the record. It looks for those runs in every exchange of the talk, since
// a split moves a run whose final owner started in a later exchange to that
// exchange (splitDeliveryLocked), and prepares each in the exchange that
// keeps it, which is where its words were heard. A run of spaces alone has
// no words a notice could name, so it waits for its own flush as any other
// run of spaces does. A run whose exchange has no session yet keeps no row
// here: its exchange holds it until it binds (prepareRowLocked), and the
// shortening is then a write of its own.
func (l *Loop) prepareSplitRestLocked(w *saidWrites, ex *loopExchange, row *loopRow) {
	if row == nil || ex.talk == nil {
		return
	}
	for _, other := range ex.talk.exchanges {
		for _, run := range other.said {
			if run.origin != row || run.row != nil {
				continue
			}
			var joined strings.Builder
			for _, f := range run.fragments {
				joined.WriteString(f.text)
			}
			text := joined.String()
			if strings.TrimSpace(text) == "" {
				continue
			}
			status := run.status
			rest := &loopRow{announceTalk: other.talk, originSpeech: run.speech,
				originExchange: other.n, originFrom: other.heardFrom, originTo: other.heardTo}
			from, to := other.heardFrom, other.heardTo
			// The run takes its row before the exchange is asked to store
			// it, as a flush's own run does: an exchange with no session
			// yet holds the row until it binds, and the run must not then
			// make a second one of its own.
			run.row, run.origin = rest, nil
			run.dirty = false
			run.publishedStatus, run.publishedText = status, text
			add, ok := l.prepareRowLocked(other, &storage.VoiceItem{Kind: "said", At: run.at, Text: text,
				HeardFrom: &from, HeardTo: &to, Held: status == storage.VoiceDeliveryHeld, Status: status,
				Speech: run.speech}, rest)
			if !ok {
				continue
			}
			w.restLocked(&saidAdd{item: *add, row: rest})
		}
	}
}

// queueSaidWritesLocked queues w on the effects queue, as one piece of
// work: a split's writes are then one write of the record, and no other
// write of this loop comes between them.
func (l *Loop) queueSaidWritesLocked(w *saidWrites) {
	if w.rec == nil || len(w.writes) == 0 {
		return
	}
	queued := *w
	l.effects.push(func() {
		for i := range queued.writes {
			l.writeSaid(&queued.writes[i])
		}
	})
}

// writeSaid writes one group's rows. Only the effects queue calls it.
func (l *Loop) writeSaid(w *saidWrite) {
	if w.hasChange && len(w.adds) > 0 && w.changeRow.id != 0 {
		l.writeSplitRows(w)
		return
	}
	if w.hasChange {
		l.writeSaidChange(w)
	}
	for i := range w.adds {
		l.writeAddedRow(w.rec, &w.adds[i].item, w.adds[i].row, w.tk)
	}
}

// writeSplitRows shortens the row of a split speech and stores the rest of
// its words in ONE write of the record (Recorder.SplitSaidRow), tried once
// more if it fails, as an insert and a decision are. It never falls back to
// separate writes: between two of them the message's words are in no row,
// and an end or a recovery that reads the record there tells the message's
// agent nobody heard it. A write that still fails leaves the record as it
// was before the split, the whole answer in its row, and counts a delivery
// it could not store; the decision it held is then unknown to the loop, as
// a decision that could not be stored is (writeSaidChange). The store meets
// an erasure in the same write.
func (l *Loop) writeSplitRows(w *saidWrite) {
	var err error
	for range 2 {
		if err = l.splitRowsOnce(w); err == nil {
			break
		}
		l.logf("voice: write the rows of a split speech: %v", err)
	}
	if err != nil {
		l.lostDelivery(w.tk)
		if w.change.Decide {
			l.undecide(w.fragments)
		}
		return
	}
	if notify := l.cfg.Notify; notify != nil {
		notify(EventRecordUpdated, w.sessionID)
	}
}

// splitRowsOnce is one write of writeSplitRows: it stores the split, gives
// each rest row its id, and announces the rows it stored held.
func (l *Loop) splitRowsOnce(w *saidWrite) error {
	row := w.changeRow
	change := w.change
	change.ID = row.id
	change.Origin = storage.SaidRowOrigin{Exchange: row.originExchange, Speech: row.originSpeech, From: row.originFrom, To: row.originTo}
	items := make([]storage.VoiceItem, len(w.adds))
	l.heldMu.Lock()
	change.Held = change.Held && l.sessionNow() == w.sessionID
	for i := range w.adds {
		items[i] = w.adds[i].item
		if items[i].Held {
			items[i].Held = l.sessionNow() == items[i].SessionID
		}
	}
	result, err := w.rec.SplitSaidRow(change, items)
	if err == nil {
		if result.Changed && change.Held {
			l.announceSaid(w.tk, w.sessionID, change.Speech)
		}
		for i, added := range result.Rest {
			rest := w.adds[i].row
			rest.id = added.ID
			if added.Inserted && items[i].Held && rest.announceTalk != nil {
				l.announceSaid(rest.announceTalk, items[i].SessionID, rest.originSpeech)
			}
		}
	}
	l.heldMu.Unlock()
	if err == nil && result.Undecided {
		// An erasure covers the span the decision moves the row to: the
		// store decided it unknown at its own span instead.
		l.undecide(w.fragments)
		l.SegmentsDeleted(w.sessionID)
	}
	return err
}

// undecide makes the outcome of fragments unknown, and forgets them as the
// voice's own words, once the decision they hold could not be stored. Only
// the effects queue calls it, holding no other lock.
func (l *Loop) undecide(fragments []*loopFragment) {
	l.mu.Lock()
	defer l.unlock()
	for _, fragment := range fragments {
		fragment.outcome = OutcomeUnknown
		l.own = slices.DeleteFunc(l.own, func(words ownWords) bool { return words.speech == fragment.ownID })
	}
}

// writeSaidChange decides or rewrites the row a flush changed, on its own.
// Only the effects queue calls it.
func (l *Loop) writeSaidChange(w *saidWrite) {
	rec, row, tk, sessionID := w.rec, w.changeRow, w.tk, w.sessionID
	if row.id == 0 {
		return
	}
	change := w.change
	if change.Decide {
		// A write that fails is tried once more: a row left pending reads
		// "not confirmed heard yet" forever, and no later decision reaches
		// it once the conversation is gone.
		var err error
		for range 2 {
			l.heldMu.Lock()
			active := change.Held && l.sessionNow() == sessionID
			var changed bool
			changed, err = rec.SetVoiceDelivery(row.id, change.Text, change.Status, active, change.Exchange, change.Speech, change.From, change.To)
			if err == nil && changed && active {
				l.announceSaid(tk, sessionID, change.Speech)
			}
			l.heldMu.Unlock()
			if err == nil || errors.Is(err, storage.ErrVoiceItemErased) {
				break
			}
			l.logf("voice: decide speech delivery: %v", err)
		}
		if err != nil {
			// Erased, or still failing: unknown at the row's own exchange
			// and span.
			_, fallbackErr := rec.SetVoiceDelivery(row.id, change.Text, storage.VoiceDeliveryUnknown, false,
				row.originExchange, row.originSpeech, row.originFrom, row.originTo)
			// A row an erasure removed at its own span is gone, not lost.
			if fallbackErr != nil && !errors.Is(fallbackErr, storage.ErrVoiceItemErased) {
				l.logf("voice: mark undecided delivery unknown: %v", fallbackErr)
				l.lostDelivery(tk)
			}
			l.undecide(w.fragments)
			if errors.Is(err, storage.ErrVoiceItemErased) {
				l.SegmentsDeleted(sessionID)
			}
		}
	} else {
		// Tried once more, as an insert and a decision are. A row an
		// erasure removed takes no update, with no error.
		var err error
		for range 2 {
			if err = rec.SetVoiceItemText(row.id, change.Text); err == nil {
				break
			}
			l.logf("voice: record a said row's transcript: %v", err)
		}
		if err != nil {
			l.lostDelivery(tk)
		}
	}
	if notify := l.cfg.Notify; notify != nil {
		notify(EventRecordUpdated, sessionID)
	}
}

// addRow stores add, tried once more if the first insert fails for any
// reason but an erasure of its span, sets row's id and announces a held row
// once stored. It returns the last insert's error. Only the effects queue
// calls it.
func (l *Loop) addRow(rec Recorder, add *storage.VoiceItem, row *loopRow) error {
	if add.Held {
		l.heldMu.Lock()
		defer l.heldMu.Unlock()
		add.Held = l.sessionNow() == add.SessionID
	}
	var (
		id       int64
		inserted bool
		err      error
	)
	for range 2 {
		if id, inserted, err = rec.AddVoiceItem(*add); err == nil || errors.Is(err, storage.ErrVoiceItemErased) {
			break
		}
		l.logf("voice: record a %s row: %v", add.Kind, err)
	}
	if err != nil {
		return err
	}
	if row != nil {
		row.id = id
	}
	if inserted && add.Held {
		if add.Kind == "said" && row != nil && row.announceTalk != nil {
			l.announceSaid(row.announceTalk, add.SessionID, row.originSpeech)
		} else if add.Kind != "said" {
			l.announceHeld(add.SessionID)
		}
	}
	return nil
}

// lostDelivery counts a delivery write of tk that could not be stored: its
// delivery_settled says complete false. Only the effects queue calls it,
// holding no other lock.
func (l *Loop) lostDelivery(tk *talk) {
	if tk == nil {
		return
	}
	l.mu.Lock()
	defer l.unlock()
	tk.lostDeliveries++
}

// setRowLocked sets the status of c's row.
func (l *Loop) setRowLocked(c *loopCall, status string) {
	rec, row := l.cfg.Recorder, c.row
	if rec == nil || row == nil || c.ex.deleted {
		return
	}
	sessionID := c.ex.sessionID
	l.effects.push(func() {
		if row.id == 0 {
			return
		}
		// A call's status is no delivery write: delivery_settled does not
		// cover it, and it can be queued after that line.
		if err := rec.SetVoiceItem(row.id, &storage.VoiceItemUpdate{Status: status}); err != nil {
			l.logf("voice: record a call's status: %v", err)
			return
		}
		if notify := l.cfg.Notify; notify != nil {
			notify(EventRecordUpdated, sessionID)
		}
	})
}

// timingLocked writes a timing line, through the journal: the line holds its
// own times, so its write may come later.
func (l *Loop) timingLocked(event, sessionID string, at monoclock.Stamp, kv ...any) {
	if timing := l.cfg.Timing; timing != nil {
		kv = slices.Clone(kv)
		l.journal.write(func() { timing(event, sessionID, at, kv...) })
	}
}

// exTimingLocked writes a timing line of ex, held until ex has its session.
func (l *Loop) exTimingLocked(ex *loopExchange, event string, at monoclock.Stamp, kv ...any) {
	l.bindLocked(ex)
	if !ex.bound {
		ex.unsent = append(ex.unsent, loopTiming{event: event, at: at, kv: kv})
		return
	}
	l.timingLocked(event, ex.sessionID, at, kv...)
}

// noteLocked sends a /ws event of ex, once per kind, held until ex has its
// session.
func (l *Loop) noteLocked(ex *loopExchange, kind string) {
	if ex.notified[kind] {
		return
	}
	ex.notified[kind] = true
	if !ex.bound {
		ex.unsentNote = append(ex.unsentNote, kind)
		return
	}
	l.notifyLocked(kind, ex.sessionID)
}

func (l *Loop) notifyLocked(kind, sessionID string) {
	if notify := l.cfg.Notify; notify != nil {
		l.effects.push(func() { notify(kind, sessionID) })
	}
}

// onSpeech times the voice's speech on the speaker: its first audio in an
// exchange, and each speech's end, naming the exchange it began in.
func (l *Loop) onSpeech(e *audio.SpeechEvent) {
	if e.Input != audio.InputVoice {
		return
	}
	_, voice := e.Owner.(uint64) // a voice's speech names its id (K1)
	if !voice {
		return
	}
	l.mu.Lock()
	defer l.unlock()
	at := monoclock.Stamp{Wall: e.At, Mono: e.AtMono}
	if e.Started {
		if ex := l.ex; ex != nil && voice {
			l.speeches[e.Speech] = ex
			if !ex.firstAudio {
				ex.firstAudio = true
				l.exTimingLocked(ex, "first_audio", at, "speech", e.Speech)
			}
		}
		return
	}
	if ex, ok := l.speeches[e.Speech]; ok {
		delete(l.speeches, e.Speech)
		l.exTimingLocked(ex, "speech_end", at, "speech", e.Speech)
		return
	}
	l.timingLocked("speech_end", l.sessionNow(), at, "speech", e.Speech)
}

// onAudible writes an "audible" timing line when a sound on any of the
// Output's inputs, the chime's or the voice's, left its buffer for the
// device, by the stream's own account (audio.AudibleEvent): the acceptance
// driver times the answer against the chime in one recording of the room,
// and the device's latency, the same for both, cancels. The line is stamped
// at that instant on both clocks, so its at_mono_ns is its audible_mono_ns,
// and names its speech, as first_audio and speech_end do. A line heard while
// an exchange is open names that exchange's session, held until it has one
// (exTimingLocked); any other names the session now.
func (l *Loop) onAudible(e *audio.AudibleEvent) {
	l.mu.Lock()
	defer l.unlock()
	kv := []any{"input", e.Input, "speech", e.Speech, "audible_mono_ns", e.At.Mono, "audible_lead_ns", e.Lead, "audible_err_ns", e.Err, "disruptions", e.Disruptions}
	if ex := l.ex; ex != nil {
		l.exTimingLocked(ex, "audible", e.At, kv...)
		return
	}
	l.timingLocked("audible", l.sessionNow(), e.At, kv...)
}

// --- what the room said ---

// hear takes t's text into ex's heard text: a final joins it, an interim
// stands for what follows the last final.
func (ex *loopExchange) hear(t *Transcript, text string) {
	text = strings.TrimSpace(text)
	if t.IsFinal {
		if text != "" {
			ex.finals = append(ex.finals, text)
		}
		ex.interim = ""
	} else {
		ex.interim = text
	}
	ex.heardTo = t.endsAt()
	if ex.heardFrom.IsZero() {
		ex.heardFrom = t.At
	}
}

// heardText is what the room said in ex so far, and when, by capture.
func (ex *loopExchange) heardText() (string, time.Time, time.Time) {
	parts := slices.Clone(ex.finals)
	if ex.interim != "" {
		parts = append(parts, ex.interim)
	}
	return strings.Join(parts, " "), ex.heardFrom, ex.heardTo
}

// dropHeard forgets what the room said in ex.
func (ex *loopExchange) dropHeard() {
	ex.finals, ex.interim, ex.heardFrom, ex.heardTo = nil, "", time.Time{}, time.Time{}
	ex.said = nil
}

// roomTurn is a final of the room the loop keeps, with the recorder session
// its words are filed in (Transcript.FiledIn), else the one current then: ""
// when they go to the next session, which takes them as it starts
// (SessionStarted). A meeting's end drops only its own (dropEndedSession).
// waiting: the session manager filed the words for the next session, and
// its filing event after the count after names their session once it comes
// (fileWaitingLocked), whatever order the session hooks run in.
type roomTurn struct {
	TurnText
	session string
	waiting bool
	after   uint64
}

// keepRecentLocked keeps final t among the room's recent words, under the
// session its words are filed in. A final filed in a session that is no
// longer the settled one came after that session's end, whose hook may have
// dropped the session's words already (dropEndedSession): it is not kept, so
// no later meeting's seed gets it. The session manager moves off a session
// only once its end is written, and runs the end's hook after that, so a
// final kept here under its session is one that hook drops. Without a
// session source (LoopConfig.Session), every final is kept.
func (l *Loop) keepRecentLocked(t *Transcript, now time.Time) {
	speaker := -1
	if len(t.Words) > 0 {
		speaker = t.Words[0].Speaker
	}
	turn := roomTurn{TurnText: TurnText{Speaker: speaker, Text: strings.TrimSpace(t.Text), At: now}}
	turn.session = l.sessionNow()
	if t.Filed {
		turn.session = t.FiledIn
		if t.FiledIn == "" && l.cfg.SessionOfFiling != nil {
			// The start that takes these words can settle, and its hook
			// run, before the transcript callback hands this final on: the
			// record of filing events, not the hook, names their session.
			turn.waiting, turn.after = true, t.FiledAfter
			if l.fileTurnLocked(&turn) {
				// The record no longer names where these words went: they
				// belong to a meeting this loop cannot name, so no meeting
				// keeps them and no meeting's voice hears them.
				return
			}
		}
		// Read after the record: a session it names has settled by then.
		if turn.session != "" && turn.session != l.sessionNow() && l.cfg.Session != nil {
			return
		}
	}
	l.recent = append(l.recentLocked(now), turn)
}

// fileTurnLocked gives waiting turn t the session its filing event names,
// once that event has come (LoopConfig.SessionOfFiling), and reports whether
// the record has forgotten that event instead. A record that has not come
// yet leaves t waiting; a record that is forgotten never names a session, so
// the caller drops t rather than leave it to a later meeting.
func (l *Loop) fileTurnLocked(t *roomTurn) (forgotten bool) {
	id, forgotten := l.cfg.SessionOfFiling(t.after)
	if id != "" {
		t.session, t.waiting = id, false
	}
	return forgotten
}

// fileWaitingLocked gives each waiting room turn the session its filing
// event names, once that event has come, and drops the turns whose filing
// event the record has forgotten: their words belong to a meeting this loop
// cannot name, so they reach no meeting's voice. Each reader of the turns'
// sessions calls it first, so the order in which the session hooks run does
// not change where the words go.
func (l *Loop) fileWaitingLocked() {
	kept := l.recent[:0]
	for i := range l.recent {
		if l.recent[i].waiting && l.fileTurnLocked(&l.recent[i]) {
			continue
		}
		kept = append(kept, l.recent[i])
	}
	l.recent = kept
}

// recentLocked is the room's finals of the last recentKept.
func (l *Loop) recentLocked(now time.Time) []roomTurn {
	var kept []roomTurn
	for _, t := range l.recent {
		if now.Sub(t.At) < recentKept {
			kept = append(kept, t)
		}
	}
	return kept
}

// recentWithin is the finals of recent that came within recentKept before now.
func recentWithin(recent []TurnText, now time.Time) []TurnText {
	var kept []TurnText
	for _, r := range recent {
		if now.Sub(r.At) < recentKept {
			kept = append(kept, r)
		}
	}
	return kept
}

// addOwnLocked keeps the words of text, which Wispr says, for the own-speech
// filter.
func (l *Loop) addOwnLocked(text string, now time.Time, speech uint64) {
	words := map[string]bool{}
	for _, w := range strings.Fields(text) {
		if n := normWord(w); n != "" {
			words[n] = true
		}
	}
	horizon := now.Add(-ownWordsKept)
	l.own = slices.DeleteFunc(l.own, func(o ownWords) bool { return !o.at.After(horizon) })
	l.own = append(l.own, ownWords{words: words, at: now, speech: speech})
}

// ownLocked reports whether words, said at said, are Wispr's own heard back:
// said while its voice played, or within echoHold of its end, and most of
// them words it said.
func (l *Loop) ownLocked(words []Word, said time.Time) bool {
	if len(words) == 0 {
		return false
	}
	speaking := slices.ContainsFunc(l.talks, func(tk *talk) bool { return tk.speaking && !tk.held })
	if !speaking && said.Sub(l.ended) >= echoHold {
		return false
	}
	from := said.Add(-ownWordsKept)
	set := map[string]bool{}
	for _, o := range l.own {
		if o.at.After(from) {
			for w := range o.words {
				set[w] = true
			}
		}
	}
	matched := 0
	for _, w := range words {
		if set[normWord(w.Text)] {
			matched++
		}
	}
	return matched*10 >= 6*len(words)
}

// --- the floor ---

// WithFloor waits until no exchange is open, then runs start, which begins
// other speech (POST /api/tts/speak) on the voice input, while no exchange
// can open: one that opens afterwards cuts that speech. start runs under the
// loop's lock, so it must only begin the playback.
func (l *Loop) WithFloor(ctx context.Context, start func()) error {
	for {
		l.mu.Lock()
		if l.ex == nil {
			start()
			l.unlock()
			return nil
		}
		free := l.floor
		l.unlock()
		select {
		case <-free:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// --- goroutines and queues ---

// loopGoroutines tracks the goroutines Close waits for.
type loopGoroutines struct {
	mu      sync.Mutex
	running int
	closing bool
	done    bool
	idle    chan struct{}
}

// spawn runs f on a goroutine Close waits for, unless Close already found
// none running: then f runs untracked.
func (g *loopGoroutines) spawn(f func()) {
	g.mu.Lock()
	tracked := !g.done
	if tracked {
		g.running++
	}
	g.mu.Unlock()
	go func() {
		if tracked {
			defer g.exit()
		}
		f()
	}()
}

func (g *loopGoroutines) exit() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.running--
	g.idleIfDoneLocked()
}

func (g *loopGoroutines) idleIfDoneLocked() {
	if g.closing && g.running == 0 && !g.done {
		g.done = true
		close(g.idle)
	}
}

// wait waits up to d for every tracked goroutine, and reports whether they
// all returned.
func (g *loopGoroutines) wait(d time.Duration) bool {
	g.mu.Lock()
	g.closing = true
	g.idleIfDoneLocked()
	g.mu.Unlock()
	select {
	case <-g.idle:
		return true
	case <-time.After(d):
		return false
	}
}

// loopQueue runs functions one at a time, in the order they were pushed,
// once run is called; push never waits.
type loopQueue struct {
	mu     sync.Mutex
	fs     []func()
	closed bool
	wake   chan struct{}
}

func newLoopQueue() *loopQueue { return &loopQueue{wake: make(chan struct{}, 1)} }

func (q *loopQueue) push(f func()) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.fs = append(q.fs, f)
	q.mu.Unlock()
	q.signal()
}

func (q *loopQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// close ends the queue once what it holds has run.
func (q *loopQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	q.signal()
}

// drop ends the queue, dropping what it holds.
func (q *loopQueue) drop() {
	q.mu.Lock()
	q.closed, q.fs = true, nil
	q.mu.Unlock()
	q.signal()
}

func (q *loopQueue) run() {
	for {
		q.mu.Lock()
		for len(q.fs) == 0 {
			if q.closed {
				q.mu.Unlock()
				return
			}
			q.mu.Unlock()
			<-q.wake
			q.mu.Lock()
		}
		// Clear the slot: the backing array outlives the slice's start, and
		// an effect it kept would keep what it captured (a talk, an exchange)
		// reachable after it ran.
		f := q.fs[0]
		q.fs[0] = nil
		q.fs = q.fs[1:]
		q.mu.Unlock()
		f()
	}
}
