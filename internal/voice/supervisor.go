package voice

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log"
	"maps"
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
	SessionOfStart func(uint64) string
	// StartSettledAt is when that start settled, on Clock: an answer whose
	// conversation is gone waits for a start only so long. With nil, or a zero
	// time, the start is in time.
	StartSettledAt func(uint64) time.Time
	Waiting        WaitingLight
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
	// pending or playing. An answer whose conversation is gone waits as long
	// for its recorder session to start (awaitStartLocked).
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
	// for its next fragment or decision before it is written, unless a wake
	// (talkForLocked) or a close writes it sooner: each run of fragments
	// decided together is one write, and one voice_record_updated.
	loopSaidSettle = 250 * time.Millisecond
)

// HeldResultsContext is what the loop tells a voice that keeps its session at each wake, and at
// its open: the held results of its recorder session, which the room has not heard, or that none
// is held, so that the voice says on "Wispr, go ahead" only what the room has not heard. It says
// nothing of what the room heard: the record cannot show that of every word the voice said.
// ghost-wispr measure gptlive-timeline -product tells its sessions the same, with none held.
func HeldResultsContext(held []string) string { return heldContext(held, false) }

// nothingHeldContext is what a voice is told when no result is held. It does not say that the
// room heard what the voice said: a row that is not held can still be unknown. On the real
// GPT-Live, "Wispr, go ahead" after this text brought an earlier answer again in 49 of 800
// sessions, and after "the room has heard everything you said" in 46 of 800. Asked for its last
// answer, the voice gave it more often after this text: in 959 of 1000 sessions against 888 when
// that was the wake, and in 301 of 400 against 239 later in the exchange. After a wake or a
// session's end that cut an answer short, "finished" is false.
const nothingHeldContext = "No result of an earlier request is held. Your earlier answers are finished: do not say any of them again unless someone asks for it."

// heldContext is HeldResultsContext for a wake that may have come in the middle of the voice's
// last answer among held (unfinished).
func heldContext(held []string, unfinished bool) string {
	if len(held) == 0 {
		return nothingHeldContext
	}
	var b strings.Builder
	b.WriteString("The room has not heard these results of earlier requests. Say them only when someone asks for them, as with \"Wispr, go ahead\", and then say only them. Do not say anything else you said before again unless someone asks for it.")
	if unfinished {
		b.WriteString(" You may have been in the middle of the last of your own answers here when the room spoke to you.")
	}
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
	heldChanged    map[string]bool // the sessions ended or deleted since the delivery under way began (Deliver); nil while none is
	heldLit        bool
	heldFor        string
	// markQueued holds each session whose said marks a queued write will
	// set (markSaidLaterLocked); markMu orders the writes of the marks.
	markQueued map[string]bool
	markMu     sync.Mutex

	// spoken holds, for each recorder session until it ends or is deleted,
	// the counted runs of the voice's words (spokenRunsLocked) in each
	// exchange of a conversation that is gone (talkGoneLocked), so a
	// meeting's end can decide from them which held messages the voice said
	// without keeping the conversation.
	spoken       map[string][][][]heardFragment
	later        []func() // run once mu is released (unlock)
	closed       bool
	off          bool
	closings     int
	ex           *loopExchange // the open exchange; at most one is
	floor        chan struct{} // closed once no exchange is open
	talks        []*talk       // the voice's conversations, open or closing
	unstarted    []*talk       // those that are gone and whose answers wait for a start (awaitStartLocked)
	numbers      map[string]int
	recent       []recentTurn
	saved        []SeedTurn // the saved conversation of savedFor
	savedFor     string
	savedKept    []SeedTurn                // savedFor's saved turns kept across an earlier meeting's end (endSavedLocked)
	savedOK      map[turnKey]bool          // whether each turn of saved and savedKept is proven of savedFor (flagSavedLocked)
	learned      learnedStart              // the latest start the loop learned of (learnStartLocked)
	endedThrough string                    // the latest plain session id whose end reached the loop
	tellings     map[exchangeKey]*tellings // what the voice of each exchange with a said row was told
	nextOwn      uint64
	owed         []*loopRow // the said rows that no insert stored yet (storeOwed); only the effects queue uses it
	own          []ownWords
	ended        time.Time                // when the voice last stopped speaking
	speeches     map[uint64]*loopExchange // the Output's voice speeches, by number
	sounds       map[*loopSound]struct{}  // sounds playing on the chime input
	consent      *consentEvent            // the next one: each conversation takes it as it opens
	// cutNotes are each session's late words that a wake or a close found
	// undecided, which its next wake has to know and the record cannot tell.
	// That wake forgets the other sessions' (wakeCutsLocked).
	cutNotes map[loopSession]map[*loopFragment]*cutNote
	// settling are the exchanges whose late transcript is still to be written,
	// each with the timer that writes it (settleSaidLocked). It can be all that
	// holds one whose conversation is gone.
	settling map[*loopExchange]loopTimer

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
	// startBy is the time before which a start must settle to take the words that
	// wait in tk, once tk is gone (awaitStartLocked); zero while it is not.
	startBy   time.Time
	ops       *loopQueue
	exchanges []*loopExchange
	tellings  *tellings // what its voice was told of the record
	// lostDeliveries counts its delivery writes that could not be stored, but
	// for a said row that the record is owed (storeOwed):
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
	settled      bool          // its delivery_settled line is queued
	ended        bool          // its recorder session ended: it joins no saved conversation
	paused       bool          // a consent event closed it: a later call reads refused (paused)
	consent      *consentEvent // the first one after it opened: once it has a reason, no start or sound follows
	refusal      string        // a later call is refused with this, with no row
	gone         chan struct{} // closed once it closed and its turns are saved
	eventsDone   chan struct{} // closed once delivery events have been handled
	isGone       bool
	finish       func()             // closes its conversation, once (closeTalkLocked)
	refuseCancel context.CancelFunc // interrupts deletion refusals independently of finish
	discard      bool               // its turns are not saved
	// markFor is the session the mark of the wake that opened it named (the
	// mark wakeLocked reads), and markAt that wake's time. heardOK says each
	// result its exchanges heard, their wakes included, is proven of markFor
	// (tagLocked), and seedOK that its seed is; seedTurnOK is each seed turn's
	// flag. They decide which of its saved turns outlive an end of an earlier
	// meeting (flagSavedLocked), and markFor and markAt which kept words and
	// turns its seed takes (addKeptLocked); keptWords and keptTurns are those
	// it took, which open checks again before the voice opens.
	markFor    string
	markAt     time.Time
	heardOK    bool
	seedOK     bool
	seedTurnOK map[turnKey]bool
	keptWords  []TurnText
	keptTurns  []SeedTurn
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
	bound     bool // its session is settled: sessionID, or none (but see takeStartsLocked)
	noCalls   bool // it ended before its session started, so its calls are refused
	ended     bool
	deleted   bool // its session was deleted
	openedAt  time.Time
	endedAt   time.Time

	// What the room said in it (K2's Call.Heard).
	finals             []string
	interim            string
	heardFrom, heardTo time.Time
	said               []*loopSaid // transcript fragments, grouped by speech owner
	// gone are the runs a deletion dropped (abandonSaidLocked): their words
	// are in no row, yet they still say a held message (BeforeSessionEnd).
	gone []*loopSaid
	// Once it ended: when its late transcript will have had no fragment for
	// loopSaidSettle (Loop.settling).
	saidQuiet time.Time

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
	read      *recordRead // the record that result lists, if it read one
	// answer, set as the voice's Answer of result begins, gets what that
	// Answer returned: a deletion's close then refuses the call only on an error.
	answer chan error
}

// loopRow is a record row's id, which the effects queue sets once it added
// the row. Only that queue sets it; what tells a voice the held results
// (tellHeldLocked, open) reads it once the queue has done the writes before.
// Only that queue uses owed, writes and waits.
type loopRow struct {
	id             atomic.Int64
	run            *loopSaid // the run a said row is of
	announceTalk   *talk
	originSpeech   uint64
	originExchange int
	originFrom     time.Time
	originTo       time.Time

	// owed is a said row whose insert failed, not for an erasure of its words:
	// the record is owed it until storeRow stores it. Until then the row has no
	// id, writes are its later writes, in their order, and waits says whether
	// it is part of a held result once they are done.
	owed   *storage.VoiceItem
	writes []func()
	waits  bool
}

// loopRowItem is a record row an exchange holds until it has its session.
type loopRowItem struct {
	item storage.VoiceItem
	row  *loopRow
}

// loopSaid is one run of a speech's fragments with the same delivery status.
// Once decided, or once a wake wrote it, all of them wait or none does (waits).
type loopSaid struct {
	speech          uint64
	at              time.Time
	fragments       []*loopFragment
	row             *loopRow
	status          string
	publishedStatus string
	publishedText   string // the text its row last carried
	dirty           bool
	unrecorded      bool // the room heard it before its exchange had a session: it gets no row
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
	// late says the voice said it while its audio was held. released says that
	// its words wait when their delivery is left unknown: a wake or the
	// conversation's close came before it was decided (cutLocked), or the write
	// of a decision that it waits failed (flushSaidLocked).
	late     bool
	released bool
	// told says that a wake told the voice the fragment as part of a held
	// result (tellHeldLocked).
	told bool
	// closed says that no new word goes on after the fragment in its run: the
	// record was read when it was the last of words that wait (readRecordLocked),
	// or it came after such a border itself and began no word (loopSaid.border).
	closed bool
}

// waits reports whether f's words wait for the room as part of a held result:
// held back from it; late and not yet decided; or left unknown by a wake or a
// close that came after them. Such a wake lets the rest of a late answer play,
// so that the voice cannot tell which of the words around it the room heard; the
// close of a conversation ends its words not yet decided unknown. An unknown
// word that came after the wake does not wait: all its audio plays, since
// GPT-Live sends a word's text before its audio.
func (f *loopFragment) waits() bool {
	switch f.outcome {
	case OutcomeHeld:
		return true
	case OutcomeUnknown:
		return f.released
	case 0: // not decided yet
		return f.late
	default: // OutcomeConfirmed: the room heard it
		return false
	}
}

// unheard reports whether f has words that the room is not known to have heard.
// Spaces alone can have no row (flushSaidLocked), and are no words.
func (f *loopFragment) unheard() bool {
	return f.outcome != OutcomeConfirmed && strings.TrimSpace(f.text) != ""
}

// stored is the row that f's words are written to, nil for none.
func (f *loopFragment) stored() *loopRow {
	if f.row == nil {
		return nil
	}
	return f.row.row
}

// waits reports whether all of said's words wait for the room, and whether
// said is mixed: some wait and some do not. A mixed run is written as one that
// does not wait: a wake or a decision splits it, and only then can the record
// hold its late words alone.
func (said *loopSaid) waits() (all, mixed bool) {
	n := 0
	for _, f := range said.fragments {
		if f.waits() {
			n++
		}
	}
	return n > 0 && n == len(said.fragments), n > 0 && n < len(said.fragments)
}

// takes reports whether f, new words of said's speech, goes on in said. A run
// that is decided takes none. A run that waits takes none that the voice says
// once a wake let it play: they are no part of what waits. Nor does it take any
// that come after a border: the room can hear the run's words from another
// conversation, which ends its row (endHeardResults), and has not heard f. What
// begins no word, as a full stop or the end of a split word, goes on in the run
// all the same.
func (said *loopSaid) takes(f *loopFragment) bool {
	if said.status != storage.VoiceDeliveryPending {
		return false
	}
	if len(said.fragments) == 0 { // its speech started, with no words yet
		return true
	}
	if said.border(f) && beginsWord(said.fragments[len(said.fragments)-1].text, f.text) {
		return false
	}
	waits, _ := said.waits()
	return !waits || f.late
}

// border reports whether something came between said's words, when they wait, and
// f: a read of the record, which can tell another conversation said's words and
// not f, or other words of the voice.
func (said *loopSaid) border(f *loopFragment) bool {
	if len(said.fragments) == 0 {
		return false
	}
	last := said.fragments[len(said.fragments)-1]
	return last.waits() && (last.closed || last.ownID+1 != f.ownID)
}

// joined is said's text as the voice sent it, spaces included. Its row carries
// it, after the spaces of the run before when that run has no row
// (flushSaidLocked).
func (said *loopSaid) joined() string {
	var b strings.Builder
	for _, f := range said.fragments {
		b.WriteString(f.text)
	}
	return b.String()
}

// loopSound is a sound the loop plays.
type loopSound struct {
	cancel    context.CancelFunc
	sessionID string
	answer    bool            // a held result's answer sound, which a wake cuts
	pb        *audio.Playback // its playback once begun (set under mu before it writes); nil before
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
		cutNotes: map[loopSession]map[*loopFragment]*cutNote{}, tellings: map[exchangeKey]*tellings{},
		settling: map[*loopExchange]loopTimer{},
		consent:  &consentEvent{},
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
// seq settled: each exchange that waits for it takes it, by the rule every
// binding follows (takeStartsLocked), and writes what it held. While the open
// exchange waits for another start, whose word is still to come, none does.
func (l *Loop) SessionStarted(sessionID string, seq uint64) {
	l.mu.Lock()
	defer l.unlock()
	l.learnStartLocked(sessionID, seq)
	ex := l.ex
	if ex != nil && !ex.bound && seq != ex.openSeq+1 {
		return // the exchanges wait for another start
	}
	l.takeStartsLocked()
	if ex == nil {
		return
	}
	if !ex.bound && sessionID != "" {
		l.takeSessionLocked(ex, sessionID)
	}
	l.bindLocked(ex)
}

// MidAnswerGaps is how many times the voice reported, since the loop
// started, that its audio resumed after a quiet of 2 s or more in the
// middle of an answer whose text had all come (MidAnswerGap): each one
// can record words as heard before they played.
func (l *Loop) MidAnswerGaps() int64 {
	return l.midAnswerGaps.Load()
}

// SessionEnded drops what the loop holds of the meeting that ended: its
// saved conversation and the recent text, so the next meeting gets none of
// this one's words. Words and saved turns it can prove are of a later meeting
// stay (dropRecentLocked, endSavedLocked): they are none of this one's. Its
// kept session closes with its conversation discarded; a session an exchange
// of it runs on until its work is done and joins nothing. The end's write
// queued a notice for each held message the room never heard
// (storage.SQLiteStore.EndSession), and the senders get them once the loop
// has let go of the meeting. It runs as work the stop waits for
// (session.Manager.SetSessionEndedHook), so a send may hold it. It calls
// Send with a context the loop's own close does not cancel, since a caller
// whose context is done runs no round (Outbox.Send): at shutdown the
// recorder session ends after the voice has closed, while the unit's Envoy
// session is still open.
func (l *Loop) SessionEnded(sessionID string) {
	l.dropEndedSession(sessionID)
	l.cfg.Unheard.Send(context.WithoutCancel(l.ctx))
}

// BeforeSessionEnd sets the said mark of each held message of sessionID to
// whether the voice said it (markSaidNow), from the words of every exchange
// of the meeting, pending words too. The session manager calls it before the
// end's clearing write (session.Manager.SetBeforeSessionEndHook), which
// queues a notice for each held message still unmarked
// (storage.SQLiteStore.EndSession). It reads and writes the record itself,
// never through the loop's queue, so the end waits for no other record
// write; it runs after the loop has closed too, as at a stop, which closes
// the voice before it ends the meeting.
func (l *Loop) BeforeSessionEnd(sessionID string) {
	rec := l.cfg.Recorder
	if rec == nil || sessionID == "" {
		return
	}
	if !l.markSaidNow(rec, sessionID) {
		l.logf("voice: warning: session %s ends with the said marks of its held messages as they were last written: a message the voice said since gets a notice", sessionID)
	}
}

func (l *Loop) dropEndedSession(sessionID string) {
	l.mu.Lock()
	defer l.unlock()
	l.heldChangedLocked(sessionID)
	delete(l.spoken, sessionID)
	l.cancelHeldSessionLocked(sessionID)
	l.clearPendingAnnouncementsLocked(sessionID)
	maps.DeleteFunc(l.tellings, func(key exchangeKey, _ *tellings) bool { return key.sessionID == sessionID })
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
	l.endedLocked(sessionID)
	l.dropRecentLocked(sessionID)
	l.endSavedLocked(sessionID)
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
// saved conversation, the recent text, and what the room and the voice said in
// each of its exchanges. Room words and saved turns it can prove are of a later
// meeting stay (dropRecentLocked, dropKeptSavedLocked). A conversation that holds them closes with its
// conversation discarded: a kept one at the end of its exchange, any other at
// once. Another meeting's conversation keeps its words. An answer that waits, in
// this meeting too, waits on in the record, unless its own words were erased: the
// store refuses those. One that is not decided yet is left unknown, as when its
// conversation closes. A row that the record is owed stays owed. What a gone
// conversation said stays until it is written (settling), and its notes until a
// wake in a later recording session (wakeCutsLocked), since that answer waits on.
func (l *Loop) SegmentsDeleted(sessionID string) {
	l.mu.Lock()
	defer l.unlock()
	l.dropRecentLocked(sessionID)
	if l.savedFor == sessionID {
		l.saved, l.savedFor = nil, ""
	}
	l.dropKeptSavedLocked(sessionID)
	l.takeStartsLocked() // an answer that waits needs its session to be written below
	for _, tk := range l.talks {
		if l.sessionOfTalkLocked(tk) != sessionID {
			continue
		}
		l.leaveUndecidedLocked(tk, func(f *loopFragment) bool { return f.late })
		for _, ex := range tk.exchanges {
			l.writeDecidedLocked(ex)
			l.abandonSaidLocked(ex)
			ex.dropHeard()
			// A call that waits for its session took the words at its call; it
			// starts with none of them.
			for _, c := range ex.waiting {
				c.call.Heard, c.call.HeardFrom, c.call.HeardTo = "", time.Time{}, time.Time{}
			}
		}
	}
	l.deleteTalksLocked(sessionID, refusedErased)
}

// SessionsDeleted forgets deleted sessions: what SegmentsDeleted drops of
// each, and the exchanges of them, whose later calls are refused with no row.
// An exchange whose start settled on one of them before the loop heard of it
// is one of them too, and a call that waits for that start is refused, also in
// a kept conversation that the delete leaves open until its exchange ends. An
// answer that waits for a start that is one of them goes with it, and the log
// of the deletion is its trace.
func (l *Loop) SessionsDeleted(sessionIDs []string) {
	l.mu.Lock()
	l.heldChangedLocked(sessionIDs...)
	defer l.unlock()
	l.dropOwedLocked(sessionIDs...)
	l.dropRecentLocked(sessionIDs...)
	if slices.Contains(sessionIDs, l.savedFor) {
		l.saved, l.savedFor = nil, ""
	}
	l.dropKeptSavedLocked(sessionIDs...)
	// The session of each conversation, read once for the exchanges and the
	// answers below, before the exchanges are forgotten: an exchange with no
	// session yet is of a conversation with none (sameSession), and waits for
	// its start, which may have settled on a deleted session before the loop
	// heard of it.
	ofTalk := make(map[*talk]string, len(l.talks)+len(l.unstarted))
	for _, tk := range slices.Concat(l.talks, l.unstarted) {
		ofTalk[tk] = l.sessionOfTalkLocked(tk)
	}
	forget := func(ex *loopExchange) {
		deleted := ex.bound && slices.Contains(sessionIDs, ex.sessionID)
		if id, known := ofTalk[ex.talk]; !ex.bound && known {
			deleted = slices.Contains(sessionIDs, id)
		}
		if !deleted {
			return
		}
		ex.deleted = true
		l.abandonSaidLocked(ex)
		ex.dropHeard()
		// A call that waits for the deleted start runs in no case. A
		// conversation that deleteTalksLocked closes refuses its calls, but
		// ends the exchange first, which would bind it and start them; one it
		// leaves open until its exchange ends refuses them here.
		waiting := ex.waiting
		ex.waiting = nil
		if tk := ex.talk; tk != nil && tk.keeps && tk.inExchange && tk.conv != nil && !tk.closing {
			for _, c := range waiting {
				c.settled = true
				if c.cancelled {
					delete(tk.calls, c.call.ID)
					continue
				}
				l.answerRefusedLocked(c, refusedDeleted)
			}
		}
	}
	for _, tk := range l.talks {
		for _, ex := range tk.exchanges {
			forget(ex)
		}
	}
	for ex := range l.settling { // its conversation may be gone
		forget(ex)
	}
	for _, tk := range slices.Concat(l.talks, l.unstarted) {
		if slices.Contains(sessionIDs, ofTalk[tk]) {
			l.forgetAnswerLocked(tk)
		}
	}
	l.letGoStartedLocked()
	maps.DeleteFunc(l.tellings, func(key exchangeKey, _ *tellings) bool { return slices.Contains(sessionIDs, key.sessionID) })
	for _, id := range sessionIDs {
		delete(l.spoken, id)
		delete(l.cutNotes, loopSession{id: id})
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

// Stop closes the voice, as the Jabra button does; reason, never "", says why.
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
		l.awaitStartLocked(tk) // its drop's line is logged now: tk can go after Close returned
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

// consentEvent is what stops the voice for a pause, a light hold, the mute button
// or the shutdown (consentLocked). Its reason is set as it comes, and each
// conversation opened before it, also one that is gone by then, has it.
type consentEvent struct{ reason string }

// consentLocked closes every conversation at once (R3), cancels the speaker
// and the room audio, and leaves every later call refused. keep says a
// conversation's turns may still be saved: its recorder session goes on. An
// answer that waits for a start that has not settled yet is dropped, as the held
// results of a session that a pause ends are: no later session gets what was said
// before it. That of a conversation closed here is dropped as it goes
// (takeStartsLocked, awaitStartLocked).
func (l *Loop) consentLocked(reason string, keep bool) {
	l.takeStartsLocked()
	l.consent.reason = reason
	l.consent = &consentEvent{}
	for _, tk := range l.unstarted {
		l.dropAnswerLocked(tk, reason)
	}
	l.unstarted = nil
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
		l.savedKept, l.savedOK = nil, nil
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
		l.mu.Lock()
		s.pb = pb
		l.mu.Unlock()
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
	l.cutSoundsLocked(func(s *loopSound) bool { return s.answer })
}

// cutSoundsLocked cuts the sounds pick chooses, with the audio of them still
// queued for the speaker, and no other sound on the chime input. A sound whose
// playback has not begun queues nothing once its context is done.
func (l *Loop) cutSoundsLocked(pick func(*loopSound) bool) {
	var begun []*audio.Playback
	for s := range l.sounds {
		if !pick(s) {
			continue
		}
		s.cancel()
		delete(l.sounds, s)
		if s.pb != nil {
			begun = append(begun, s.pb)
		}
	}
	if len(begun) > 0 && l.cfg.Output != nil {
		l.cfg.Output.CancelPlaybacks(begun...)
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
			if ex.talk != nil {
				l.heardLocked(ex.talk, t)
			}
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
	if sessionID != "" {
		l.learnStartLocked(sessionID, starts)
	}
	ex := &loopExchange{openSeq: starts, openedAt: now, lastRoom: now, notified: map[string]bool{}}
	l.ex = ex
	l.floor = make(chan struct{})
	if out := l.cfg.Output; out != nil {
		out.Cancel(audio.InputVoice) // other speech on the voice input gives way
	}
	if sessionID != "" {
		l.takeStartsLocked() // the wake tells what waits in the exchanges before ex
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
	if len(tk.exchanges) == 0 {
		tk.markFor, tk.markAt, tk.heardOK = sessionID, now, true
	} else if sessionID != tk.markFor {
		tk.heardOK = false
	}
	l.heardLocked(tk, t)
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
// the room's words reach the voice only then. It first writes the late
// transcript that still waits for its next fragment (settleSaidLocked): the
// voice learns its held results from the record, told at a wake or in a new
// session's seed. What came after an answer's exchange ended waits for the
// room, and what came before does not, so a run of both splits.
func (l *Loop) talkForLocked(v Voice, ex *loopExchange) (tk *talk, unmuted <-chan struct{}) {
	for _, t := range l.talks {
		for _, earlier := range t.exchanges {
			for _, said := range slices.Clone(earlier.said) {
				if _, mixed := said.waits(); mixed {
					l.splitDeliveryLocked(earlier, said)
				}
			}
			l.flushSaidLocked(earlier)
		}
	}
	l.wakeCutsLocked(ex.session())
	if tk := l.keptLocked(); tk != nil {
		if v.KeepsSession() && tk.source == v && sameSession(tk, ex) {
			tk.muted = false
			// The held results first: the room's words reach the voice once
			// its unmute is done, and "Wispr, go ahead" asks for them.
			l.tellHeldLocked(tk, ex)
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
		eventsDone: make(chan struct{}), tellings: &tellings{},
		openCtx: openCtx, openCancel: openCancel, consent: l.consent,
	}
	l.talks = append(l.talks, tk)
	start := &Start{SessionID: ex.sessionID, Audio: tk.audio, Out: l.cfg.Output}
	if tk.keeps {
		unmuted = l.tellHeldLocked(tk, ex)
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

// loopSession is a recorder session, or the time between two of them: that has
// no id, and the count of starts before it.
type loopSession struct {
	id      string
	openSeq uint64
}

func sessionOf(id string, openSeq uint64) loopSession {
	if id != "" {
		return loopSession{id: id}
	}
	return loopSession{openSeq: openSeq}
}

// session is tk's recorder session.
func (tk *talk) session() loopSession { return sessionOf(tk.sessionID, tk.openSeq) }

// session is ex's recorder session.
func (ex *loopExchange) session() loopSession { return sessionOf(ex.sessionID, ex.openSeq) }

// sameSession reports whether tk's recorder session is ex's.
func sameSession(tk *talk, ex *loopExchange) bool { return tk.session() == ex.session() }

// seedLocked is a new conversation's seed in sessionID: its saved
// conversation and the last two minutes of the room (NewSeed).
func (l *Loop) seedLocked(sessionID string) Seed {
	var saved []SeedTurn
	if sessionID != "" && sessionID == l.savedFor {
		saved = l.saved
	}
	return NewSeed(saved, l.unkeptRecentLocked(), l.now())
}

// NewSeed is a new conversation's seed as the loop builds it: saved, the conversation its
// recorder session saved, and the room's finals of recent that came within recentKept before
// now. The loop adds its recorder session's held results; ghost-wispr measure gptlive-timeline
// -product, which has none, seeds its sessions with it too.
func NewSeed(saved []SeedTurn, recent []TurnText, now time.Time) Seed {
	return Seed{Turns: slices.Clone(saved), Recent: recentWithin(recent, now)}
}

// open opens tk's conversation, for ex, and starts reading it. Its seed is read
// in the write queue (readRecordLocked), once the conversations in saving
// closed, up to loopSaveWait. A close of tk meanwhile (a consent event, a
// delete) cancels its open context: no session opens, or the Open under way
// ends.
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
	start.Seed = l.seedLocked(start.SessionID)
	l.addKeptLocked(tk, &start.Seed, start.SessionID)
	record := l.readRecordLocked(tk, start.SessionID, nil)
	cut := l.cutRowsLocked(tk) // after the writes just queued, which give rows to cut words too
	l.mu.Unlock()
	var err error
	select {
	case <-record.done:
		// A voice that opens without an answer that could not be stored is
		// better than none: a later wake tells it.
		if err = record.err; errors.Is(err, errHeldUnstored) {
			l.logf("voice: open the voice: %v", err)
			err = nil
		}
		if err == nil {
			start.Seed.Held = storage.HeldResults(record.items)
			start.Unfinished = holdsCut(start.Seed.Held, cut)
		}
	case <-tk.openCtx.Done():
		err = tk.openCtx.Err()
	}
	if l.cfg.Tools != nil {
		start.Functions = l.cfg.Tools.Functions()
	}
	var conv Conversation
	if err == nil {
		l.mu.Lock()
		l.recheckKeptLocked(tk, &start.Seed, start.SessionID)
		l.mu.Unlock()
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
	if !tk.keeps { // a kept session is told by tellHeldLocked
		l.toldLocked(tk, record)
	}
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
	if !tk.keeps && record.err == nil {
		// Its seed told it all that waits. One that closed as it opened was told
		// nothing, and one that opened without an answer (errHeldUnstored) writes
		// no line, since its count would leave that answer out.
		toldCut(cut)
		l.wakeToldLocked(tk, ex, len(storage.HeldTexts(start.Seed.Held)))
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
	// close have just flushed or abandoned.
	tk.settled = true
	l.deliverySettledLocked(tk)
}

// deliverySettledLocked queues tk's delivery_settled line, once every delivery
// write of tk is queued. The line says the queue has done them, the barrier a
// reader of the record waits for before it judges a closed conversation's
// words. It names the exchanges whose rows it covers, so that a reader cannot
// take another conversation's line for its own, and says whether every delivery
// write was stored. An exchange that takes its session after the line has rows
// that it does not cover: one more line then names it (takeStartsLocked). It
// does not cover tool rows (messages, writes, acts), call rows and their
// statuses, or agent replies: their storage failures are logged, and a call's
// status can still be queued after it.
func (l *Loop) deliverySettledLocked(tk *talk) {
	sessionID := tk.sessionID
	var numbers []string
	for _, ex := range tk.exchanges {
		if ex.bound && ex.sessionID == sessionID && ex.n > 0 {
			numbers = append(numbers, strconv.Itoa(ex.n))
		}
	}
	exchanges := strings.Join(numbers, ",")
	l.effects.push(func() {
		l.storeOwed()
		owed := slices.ContainsFunc(l.owed, func(row *loopRow) bool { return row.announceTalk == tk })
		l.mu.Lock()
		defer l.unlock()
		l.timingLocked("delivery_settled", sessionID, monoclock.Now(), "exchanges", exchanges, "complete", tk.lostDeliveries == 0 && !owed)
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
	if e.Kind == UserSpeechStarted {
		// The meeting loop takes the room's words from Heard, and cuts its
		// voice through the engine; the start of the room's turn is the
		// phone's, and binds no exchange here.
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
			l.deliveredLocked(tk, e.Fragments, e.Outcome, e.AtClose, e.Speech, l.now())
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
		l.deliveredLocked(tk, e.Fragments, e.Outcome, e.AtClose, e.Speech, now)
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
	f := &loopFragment{key: key, text: e.Text, at: now, ownID: l.nextOwn, speech: e.Speech, late: tk.held}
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
		if said == nil || !said.takes(f) {
			said = &loopSaid{speech: e.Speech, at: now, status: storage.VoiceDeliveryPending}
			ex.said = append(ex.said, said)
		}
		f.closed = said.border(f)
		f.ex, f.row = ex, said
		said.fragments = append(said.fragments, f)
		said.dirty = true
		if ex.ended {
			l.settleSaidLocked(ex, now)
		}
	}
}

func (l *Loop) deliveredLocked(tk *talk, keys []string, outcome Outcome, atClose bool, speech uint64, now time.Time) {
	if outcome < OutcomeConfirmed || outcome > OutcomeUnknown {
		l.logf("voice: invalid delivery outcome %d", outcome)
		return
	}
	affected := make(map[*loopSaid]*loopExchange)
	var decided []*loopExchange // exchanges where words the voice said were decided heard or unknown
	for _, key := range keys {
		f := tk.fragments[key]
		if f == nil || f.outcome != 0 {
			l.logf("voice: duplicate or unknown delivery fragment %q", key)
			continue
		}
		if atClose && f.late {
			l.cutLocked(tk, f, true)
		}
		f.outcome = outcome
		if outcome == OutcomeUnknown {
			l.own = slices.DeleteFunc(l.own, func(words ownWords) bool { return words.speech == f.ownID })
		}
		// A run splits in the exchange that holds it now, before the final
		// owner can move the fragment to another.
		if f.row != nil {
			affected[f.row] = f.ex
		} else if f.ex != nil && outcome != OutcomeHeld && !slices.Contains(decided, f.ex) {
			// Words a deletion took out of their run (abandonSaidLocked)
			// still say a held message.
			decided = append(decided, f.ex)
		}
		// The final owner and what the voice is told of an answer that the room
		// did not hear do not depend on a record run: a deletion can leave this
		// conversation's fragments with none. A word decided held moves to its
		// final owner. A word left unknown that still waits, as one a wake or a
		// close left undecided, keeps its answer's speech and exchange, so that
		// the answer stays one held result (storage.HeldResults).
		if speech != 0 && (outcome != OutcomeUnknown || !f.waits()) {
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
		if outcome == OutcomeHeld && strings.TrimSpace(f.text) != "" {
			l.tellUnheardLocked(tk, f)
		}
	}
	for said, ex := range affected {
		for _, changed := range l.splitDeliveryLocked(ex, said) {
			if ex.ended || changed.ended {
				l.settleSaidLocked(changed, now)
			}
			if outcome != OutcomeHeld && !slices.Contains(decided, changed) {
				decided = append(decided, changed)
			}
		}
	}
	for _, ex := range decided {
		l.heardHeldLocked(ex)
	}
	// Any outcome changes which words say a held message: a held one takes
	// words out, and the others confirm those pending.
	for _, key := range keys {
		if f := tk.fragments[key]; f != nil && f.ex != nil && f.ex.bound {
			l.markSaidLaterLocked(f.ex.sessionID)
		}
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
			fragments[to].speech == speech && fragments[to].ex == target && fragments[to].waits() == first.waits() {
			to++
		}
		run := said
		if from != 0 {
			run = &loopSaid{at: first.at}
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
	l.leaveUndecidedLocked(tk, func(*loopFragment) bool { return true })
	l.takeStartsLocked() // SessionStarted can have come before these words
	for _, ex := range tk.exchanges {
		l.flushSaidLocked(ex)
	}
}

// leaveUndecidedLocked leaves unknown each of tk's fragments in words that is not
// decided yet, as the close of tk does: a late one goes on waiting (cutLocked).
func (l *Loop) leaveUndecidedLocked(tk *talk, words func(*loopFragment) bool) {
	var pending []string
	for key, f := range tk.fragments {
		if f.outcome == 0 && words(f) {
			pending = append(pending, key)
		}
	}
	l.deliveredLocked(tk, pending, OutcomeUnknown, true, 0, l.now())
}

// flushSaidLocked writes each run, preserving the row of its first fragment. A
// run decided to wait can hold what the room heard meanwhile (endHeardLocked).
func (l *Loop) flushSaidLocked(ex *loopExchange) {
	if ex.deleted || ex.talk.noRows || ex.heardFrom.IsZero() || ex.heardTo.IsZero() {
		l.abandonSaidLocked(ex)
		return
	}
	if ex.sessionID == "" { // its words wait here for it (takeStartsLocked, awaitStartLocked)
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
	var since time.Time          // when the voice said the first words of ex that wait
	waits := false               // a run that waits was decided: what the room heard meanwhile ends it
	for _, said := range ex.said {
		if said.unrecorded {
			continue
		}
		held, _ := said.waits()
		if held && (since.IsZero() || said.at.Before(since)) {
			since = said.at
		}
		text := said.joined()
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
		said.dirty = false
		status := said.status
		waits = waits || held && status != storage.VoiceDeliveryPending
		if said.row == nil {
			l.tellings[exchangeKey{ex.sessionID, ex.n}] = ex.talk.tellings
			said.row = &loopRow{run: said, announceTalk: ex.talk, originSpeech: said.speech,
				originExchange: ex.n, originFrom: ex.heardFrom, originTo: ex.heardTo}
			from, to := ex.heardFrom, ex.heardTo
			l.rowLocked(ex, &storage.VoiceItem{Kind: "said", At: said.at, Text: text, HeardFrom: &from, HeardTo: &to, Held: held, Status: status, Speech: said.speech}, said.row)
		} else if rec := l.cfg.Recorder; rec != nil {
			row, sessionID, old, tk, run := said.row, ex.sessionID, said.publishedStatus, ex.talk, said
			exchange, from, to, speech := ex.n, ex.heardFrom, ex.heardTo, said.speech
			fragments := said.fragments
			l.writeRowLocked(row, held, func() {
				if old == storage.VoiceDeliveryPending && status != storage.VoiceDeliveryPending {
					// decide writes the run's delivery as, at the span of exchange n, held
					// when it waits and its session still records, and sounds a held answer
					// once it is stored.
					decide := func(as string, wait bool, n int, rowSpeech uint64, heardFrom, heardTo time.Time) error {
						l.heldMu.Lock()
						defer l.heldMu.Unlock()
						active := wait && l.sessionNow() == sessionID
						changed, err := rec.SetVoiceDelivery(row.id.Load(), text, as, active, n, rowSpeech, heardFrom, heardTo)
						if err == nil && changed && active {
							l.announceSaid(tk, sessionID, speech)
						}
						return err
					}
					// A write that fails is tried once more: a row left pending
					// reads "not confirmed heard yet" forever, and no later
					// decision reaches it once the conversation is gone.
					var err error
					for range 2 {
						if err = decide(status, held, exchange, speech, from, to); err == nil || errors.Is(err, storage.ErrVoiceItemErased) {
							break
						}
						l.logf("voice: decide speech delivery: %v", err)
					}
					if err != nil {
						// Erased, or still failing: unknown at the row's own
						// exchange and span. A run that waits stays a held result,
						// as a decided one is, with its answer sound; its words
						// wait as words left unknown. An erased row is never held
						// again.
						erased := errors.Is(err, storage.ErrVoiceItemErased)
						fallbackErr := decide(storage.VoiceDeliveryUnknown, held && !erased,
							row.originExchange, row.originSpeech, row.originFrom, row.originTo)
						// A row an erasure removed at its own span is gone,
						// not lost.
						if fallbackErr != nil && !errors.Is(fallbackErr, storage.ErrVoiceItemErased) {
							l.logf("voice: mark undecided delivery unknown: %v", fallbackErr)
							l.lostDelivery(tk)
						}
						l.mu.Lock()
						for _, fragment := range fragments {
							// Held words never played, whatever status the
							// record could take: the said marks still count
							// them unsaid.
							if fragment.outcome != OutcomeHeld {
								fragment.outcome = OutcomeUnknown
							}
							fragment.released = fragment.released || held && !erased
							l.own = slices.DeleteFunc(l.own, func(words ownWords) bool { return words.speech == fragment.ownID })
						}
						l.unlock()
						if erased {
							l.SegmentsDeleted(sessionID)
						}
					}
				} else {
					// Tried once more, as an insert and a decision are. A row an
					// erasure removed takes no update, with no error.
					var err error
					for range 2 {
						if err = rec.SetVoiceItemText(row.id.Load(), text); err == nil {
							break
						}
						l.logf("voice: record a said row's transcript: %v", err)
					}
					// A text that is not stored is written again at the next
					// flush.
					if err != nil {
						l.lostDelivery(tk)
						l.mu.Lock()
						run.dirty = true
						l.unlock()
					}
				}
				if notify := l.cfg.Notify; notify != nil {
					notify(EventRecordUpdated, sessionID)
				}
			})
		}
		said.publishedStatus, said.publishedText = status, text
	}
	if waits {
		l.endHeardLocked(ex.sessionID, since)
	}
	l.markSaidLaterLocked(ex.sessionID)
}

// writeDecidedLocked writes the words of ex that were decided to wait and whose
// decision no settle wrote yet: they wait as those written before. With them it
// writes what else was decided, since the decision can have split them from a row
// that they shared.
func (l *Loop) writeDecidedLocked(ex *loopExchange) {
	all := ex.said
	decided := slices.DeleteFunc(slices.Clone(all), func(said *loopSaid) bool {
		return said.status == storage.VoiceDeliveryPending
	})
	if !slices.ContainsFunc(decided, func(said *loopSaid) bool { waits, _ := said.waits(); return waits }) {
		return
	}
	ex.said = decided
	l.flushSaidLocked(ex)
	ex.said = all
}

// abandonSaidLocked drops ex's runs, and what the loop noted of their words for
// the next wake (cutNotes). A run whose pending row is written, or
// queued to be, is decided unknown at that row's own exchange and span: no
// later decision can reach it, and a row left pending reads "not confirmed
// heard yet" forever. The row keeps the text it was written with: words that
// came after a deletion are not recorded. A run never written stays
// unwritten, as does one of a deleted meeting that the record is owed
// (dropOwedLocked), a deleted session's rows are gone, and an update finds no
// row that an erasure removed. The runs of a session not deleted stay among
// ex's gone runs: the voice said their words, so they still count for a held
// message (BeforeSessionEnd).
func (l *Loop) abandonSaidLocked(ex *loopExchange) {
	rec := l.cfg.Recorder
	for _, said := range ex.said {
		for _, f := range said.fragments {
			f.row = nil
			for _, cut := range l.cutNotes { // another conversation that took a start moved them (takeSessionLocked)
				delete(cut, f)
			}
		}
		if rec == nil || ex.deleted || said.row == nil || said.publishedStatus != storage.VoiceDeliveryPending {
			continue
		}
		text := said.publishedText
		row, sessionID, tk := said.row, ex.sessionID, ex.talk
		l.writeRowLocked(row, false, func() {
			// Tried once more, as a decision is; a row an erasure removed is
			// gone, not lost. A row still pending leaves the record
			// incomplete (delivery_settled).
			var err error
			for range 2 {
				if _, err = rec.SetVoiceDelivery(row.id.Load(), text, storage.VoiceDeliveryUnknown, false,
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
	if ex.bound && ex.sessionID != "" && !ex.deleted {
		ex.gone = append(ex.gone, ex.said...)
	}
	ex.said = nil
	if timer := l.settling[ex]; timer != nil { // nothing is left to write
		timer.Stop()
		delete(l.settling, ex)
	}
}

func (l *Loop) announceSaid(tk *talk, sessionID string, speech uint64) {
	if tk.announced == nil {
		tk.announced = make(map[uint64]bool)
	}
	if tk.announced[speech] {
		return
	}
	tk.announced[speech] = true
	l.mu.Lock()
	defer l.unlock()
	if tk.consent.reason == "" { // a consent event cut the voice's sounds: none comes after it
		l.announceHeldLocked(sessionID)
	}
}

// settleSaidLocked writes ex's late transcript once loopSaidSettle passed with
// no fragment and no decision on one, so the record holds the burst's last
// fragment. Until then the loop holds ex (settling), whose talk may be gone.
func (l *Loop) settleSaidLocked(ex *loopExchange, now time.Time) {
	ex.saidQuiet = now.Add(loopSaidSettle)
	if l.settling[ex] == nil {
		l.settling[ex] = l.after(loopSaidSettle, weakly(ex, l.saidSettled))
	}
}

// saidSettled writes ex's late transcript, or waits again for a fragment or a
// decision that came after its timer started.
func (l *Loop) saidSettled(ex *loopExchange) {
	l.mu.Lock()
	defer l.unlock()
	if l.settling[ex] == nil {
		return // its words were dropped while this waited for mu (abandonSaidLocked)
	}
	delete(l.settling, ex)
	if l.closed {
		return // Close wrote it as each conversation closed
	}
	if d := ex.saidQuiet.Sub(l.now()); d > 0 {
		l.settling[ex] = l.after(d, weakly(ex, l.saidSettled))
		return
	}
	l.takeStartsLocked()
	l.flushSaidLocked(ex)
}

// endHeardLocked ends each held result of recorder session sessionID that the
// room heard before the record held its decision: a wake tells the voice an
// answer not yet decided, and that conversation, or the next one, can say it to
// the room first. It takes what the room heard from the record, and what the
// record does not hold yet from the open conversations. As in heardHeldLocked,
// one exchange alone must hold a result's content. since is when the voice said
// the first words that wait in the exchange just written: what the room heard
// before cannot end them (endHeardResults). Each exchange it heard is one more
// read of the record, and a wake's telling waits for them. A conversation that is
// gone and waits for a start counts as open here (awaitStartLocked).
func (l *Loop) endHeardLocked(sessionID string, since time.Time) {
	rec := l.cfg.Recorder
	if rec == nil || sessionID == "" {
		return
	}
	for _, tk := range slices.Concat(l.unstarted, l.talks) {
		for _, ex := range tk.exchanges {
			if l.sessionOfExchangeLocked(ex) == sessionID && slices.ContainsFunc(ex.said, func(said *loopSaid) bool {
				return said.status == "" && (said.row == nil || said.dirty)
			}) {
				l.heardHeldLocked(ex)
			}
		}
	}
	l.effects.push(func() {
		l.storeOwed()
		l.endHeard(rec, sessionID, since)
	})
}

// endHeard ends each held result of sessionID that the room heard after since,
// as the record says (endHeardLocked). Only the effects queue calls it.
func (l *Loop) endHeard(rec Recorder, sessionID string, since time.Time) {
	items, err := rec.VoiceItems(sessionID)
	if err != nil {
		l.logf("voice: read what the room heard of the held results: %v", err)
		return
	}
	heard := heardSpeeches(items, since)
	for _, exchange := range slices.Sorted(maps.Keys(heard)) {
		l.mu.Lock()
		told := l.tellings[exchangeKey{sessionID, exchange}]
		l.mu.Unlock()
		l.endHeardResults(rec, sessionID, heard[exchange], told)
	}
}

// heardSpeeches are the words of the voice that the room heard after since among
// a recorder session's rows, by exchange number, each speech apart. Runs of one
// speech with no other row of the voice between them are one: a word can span
// two rows.
func heardSpeeches(items []storage.VoiceItem, since time.Time) map[int][]heardSpeech {
	type speech struct {
		exchange int
		id       uint64
	}
	began := make(map[speech]time.Time) // when the voice began each, whatever the room heard of it
	heard := make(map[int][]heardSpeech)
	var last *storage.VoiceItem // the row before, if the next can go on in its run
	for i := range items {
		item := &items[i]
		if item.Kind != "said" {
			continue
		}
		key := speech{item.Exchange, item.Speech}
		if at, ok := began[key]; !ok || item.At.Before(at) {
			began[key] = item.At
		}
		if item.Status != "" || !item.At.After(since) {
			last = nil
			continue
		}
		speeches := heard[item.Exchange]
		if last == nil || last.Exchange != item.Exchange || last.Speech != item.Speech {
			speeches = append(speeches, heardSpeech{began: began[key]})
		}
		n := len(speeches) - 1
		speeches[n].words = append(speeches[n].words, heardFragment{at: item.At, text: item.Text})
		heard[item.Exchange], last = speeches, item
	}
	return heard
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

// tellUnheardLocked tells tk's voice, in turn with what else it is told, that
// the room has not heard the answer f is part of: once for a speech, and not
// when a wake told it f's words as a held result (tellHeldLocked).
func (l *Loop) tellUnheardLocked(tk *talk, f *loopFragment) {
	tk.ops.push(func() {
		l.mu.Lock()
		told := f.told || tk.toldHeld[f.speech]
		if !told {
			tk.toldHeld[f.speech] = true
		}
		l.mu.Unlock()
		if told {
			return
		}
		ctx, cancel := context.WithTimeout(l.ctx, loopVoiceWait)
		defer cancel()
		if err := tk.conv.Context(ctx, heldAnswerContext); err != nil {
			l.logf("voice: tell the voice: %v", err)
		}
	})
}

// wakeCutsLocked cuts, at a wake in session, its late words not decided yet
// (cutLocked), and forgets the other sessions' notes: no wake comes for those
// any more.
func (l *Loop) wakeCutsLocked(session loopSession) {
	maps.DeleteFunc(l.cutNotes, func(s loopSession, _ map[*loopFragment]*cutNote) bool { return s != session })
	for _, tk := range l.talks {
		if tk.session() != session {
			continue
		}
		for _, f := range tk.fragments {
			if f.late && f.outcome == 0 {
				l.cutLocked(tk, f, false)
			}
		}
	}
}

// cutLocked notes that a wake, or the close of tk, came before f was decided.
// Left unknown, f goes on waiting (waits).
//
// The voice may have been in the middle of the answer that f is part of. That
// is owed from the wake or the close that finds f undecided until one voice is
// told it (cutRowsLocked, toldCut). The close of tk, f's own conversation, makes
// it owed again, unless another conversation whose voice was told it, or is
// about to be, is still open. The record cannot say any of this: a close
// decides its words.
func (l *Loop) cutLocked(tk *talk, f *loopFragment, atClose bool) {
	f.released = true
	if f.row == nil { // its words were dropped (abandonSaidLocked)
		return
	}
	cut := l.cutNotes[tk.session()]
	if n := cut[f]; atClose && n != nil && n.by != nil && n.by != tk && !n.by.closing {
		return
	}
	if cut == nil {
		cut = make(map[*loopFragment]*cutNote)
		l.cutNotes[tk.session()] = cut
	}
	cut[f] = &cutNote{}
}

// cutRowsLocked are the rows of the words of tk's session that were cut and that
// no voice was told of since. tk sets out to tell its voice.
func (l *Loop) cutRowsLocked(tk *talk) map[*cutNote]*loopRow {
	rows := make(map[*cutNote]*loopRow)
	for f, n := range l.cutNotes[tk.session()] {
		if row := f.stored(); row != nil && !n.told {
			n.by = tk
			rows[n] = row
		}
	}
	return rows
}

// toldCut notes that the voice was told of cut.
func toldCut(cut map[*cutNote]*loopRow) {
	for n := range cut {
		n.told = true
	}
}

// holdsCut reports whether one of results has a row of cut (cutRowsLocked),
// whose writes are done but for a row that the record is still owed.
func holdsCut(results []storage.HeldResultRows, cut map[*cutNote]*loopRow) bool {
	for _, row := range cut {
		if slices.ContainsFunc(results, func(r storage.HeldResultRows) bool { return slices.Contains(r.IDs, row.id.Load()) }) {
			return true
		}
	}
	return false
}

// exchangeKey is an exchange as its rows name it: its recorder session, and its
// number in it.
type exchangeKey struct {
	sessionID string
	n         int
}

// tellings are the reads of the record that one conversation's voice got, in
// their order. They outlive the conversation: a later decision can judge what the
// room heard of it from its rows (endHeard).
type tellings struct{ reads []*telling }

// telling is one read of the record that a conversation's voice got (toldLocked):
// when it got it, and the rows that waited in it.
type telling struct {
	at   time.Time
	rows waitingRows
}

// waitingRows are the rows that waited in a read of the record, by ID, each with
// when the voice said the last word that the read has of it. A decision can split
// a row later: the parts that the read has are the ones that began by then. The
// time is zero for a row that lacked words that waited, since a write of its text
// failed: they can come into the row later, and no part of it counts as told.
type waitingRows map[int64]time.Time

// waitingRun is a run that waits as the record is read: its row, its text, and
// when the voice said its last word.
type waitingRun struct {
	row  *loopRow
	text string
	last time.Time
}

// waitingIn are the rows of items that wait, as the runs in waiting waited when
// they were read.
func waitingIn(items []storage.VoiceItem, waiting []waitingRun) waitingRows {
	rows := make(waitingRows)
	texts := make(map[int64]string)
	for i := range items {
		if item := &items[i]; storage.HeldResult(item) {
			rows[item.ID], texts[item.ID] = item.At, item.Text
		}
	}
	for _, run := range waiting {
		id := run.row.id.Load()
		if _, waits := rows[id]; !waits {
			continue
		}
		rows[id] = run.last
		if !strings.Contains(texts[id], run.text) {
			rows[id] = time.Time{}
		}
	}
	return rows
}

// toldLocked notes that tk's voice got read just now. What the room hears that
// voice say in a later speech can end the rows that read told it, and no other
// (heardRows). A read that the voice did not get tells it nothing: one that
// failed, or whose words did not reach the voice.
func (l *Loop) toldLocked(tk *talk, read *recordRead) {
	if read.rows != nil {
		tk.tellings.reads = append(tk.tellings.reads, &telling{l.now(), read.rows})
	}
}

// told reports whether the read told row, of answer.
func (read *telling) told(answer []*storage.VoiceItem, row *storage.VoiceItem) bool {
	return slices.ContainsFunc(answer, func(whole *storage.VoiceItem) bool {
		last, ok := read.rows[whole.ID]
		return ok && !row.At.Before(whole.At) && !row.At.After(last)
	})
}

// recordRead is one reading of a recorder session's rows (readRecordLocked).
type recordRead struct {
	done  chan struct{} // closes once it is done
	items []storage.VoiceItem
	rows  waitingRows // what a voice that gets the read is told (toldLocked); nil with no rows read
	err   error
}

// errHeldUnstored is the error of a read of a record that lacks words that
// wait: their row could not be stored.
var errHeldUnstored = errors.New("a result that waits could not be stored")

// readRecordLocked reads the rows of recorder session sessionID in the write
// queue: after each write that the loop queued before, and before each later
// one. It first tries again to store what the record is owed (storeOwed): while
// a row that waits is owed, the read has its rows and errHeldUnstored. look, if
// any, gets the rows there too, with l.mu held, since only the queue gives a row
// its ID, unless the read fails. When sessionID is empty or there is no
// recorder, the read has no rows and is done at once, with look run now: the
// voice does not wait for the queue.
//
// A decision can split a row, which is two writes with words missing from the
// record between them. When it moves words to the exchange of a later reply
// (deliveredLocked), each of the two exchanges writes its part when its own
// settle ends. So, under the hold of l.mu that queues the read, it first writes
// what each exchange of the conversations of tk's recorder session has not
// written (flushSaidLocked): each one that ended, and the open one when its
// settle is pending, as after such a move. Both writes then come before the
// read. Else the open exchange is written when it ends, as before. An exchange
// with no recorder session yet still writes nothing.
//
// The runs that wait are closed, and a word that comes after the read gets
// another row, since the read can tell tk's voice the rows as they are now
// (toldLocked).
func (l *Loop) readRecordLocked(tk *talk, sessionID string, look func(items []storage.VoiceItem)) *recordRead {
	var waiting []waitingRun
	for _, t := range l.talks {
		if t.session() != tk.session() {
			continue
		}
		for _, ex := range t.exchanges {
			if ex.ended || l.settling[ex] != nil {
				l.flushSaidLocked(ex)
			}
			for _, said := range ex.said {
				if waits, _ := said.waits(); waits {
					last := said.fragments[len(said.fragments)-1]
					last.closed = true
					if said.row != nil {
						waiting = append(waiting, waitingRun{said.row, said.joined(), last.at})
					}
				}
			}
		}
	}
	read := &recordRead{done: make(chan struct{})}
	rec := l.cfg.Recorder
	if rec == nil || sessionID == "" {
		if look != nil {
			look(nil)
		}
		close(read.done)
		return read
	}
	l.effects.push(func() {
		defer close(read.done)
		l.storeOwed()
		if read.items, read.err = rec.VoiceItems(sessionID); read.err != nil {
			return
		}
		if slices.ContainsFunc(l.owed, func(row *loopRow) bool { return row.waits && row.owed.SessionID == sessionID }) {
			read.err = errHeldUnstored
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		read.rows = waitingIn(read.items, waiting)
		if look != nil {
			look(read.items)
		}
	})
	return read
}

// tellHeldLocked tells tk's voice, in turn with what else it is told, the
// held results of its recorder session as the record holds them once the
// writes queued before are done (heldContext). It tells nothing of what the
// room heard. A record it cannot read, or that lacks an answer that waits, tells
// nothing. told closes once it is done, told or not. ex is the exchange of the
// wake that tells it.
func (l *Loop) tellHeldLocked(tk *talk, ex *loopExchange) (told <-chan struct{}) {
	done := make(chan struct{})
	tk.ops.push(func() {
		defer close(done)
		l.mu.Lock()
		if tk.closing { // the next voice is told, not this one
			l.mu.Unlock()
			return
		}
		var named []*loopFragment // the words not known heard that a held result has
		record := l.readRecordLocked(tk, l.sessionOfTalkLocked(tk), func(items []storage.VoiceItem) {
			waiting := make(map[int64]string, len(items)) // the texts of the rows that wait
			for i := range items {
				if storage.HeldResult(&items[i]) {
					waiting[items[i].ID] = items[i].Text
				}
			}
			for _, t := range l.talks {
				if t.session() != tk.session() {
					continue
				}
				for _, f := range t.fragments {
					// The voice is told f only when the row as read holds f's run as
					// it is now: a text write can have failed, or be queued after the
					// read. The row can begin with the spaces of the run before.
					if row := f.stored(); f.unheard() && row != nil {
						if text, ok := waiting[row.id.Load()]; ok && strings.Contains(text, f.row.joined()) {
							named = append(named, f)
						}
					}
				}
			}
		})
		cut := l.cutRowsLocked(tk) // after the writes just queued, which give rows to cut words too
		l.mu.Unlock()
		select {
		case <-record.done:
		case <-tk.stopped:
			return
		}
		if record.err != nil {
			l.logf("voice: read the held results to tell the voice: %v", record.err)
			return
		}
		ctx, cancel := context.WithTimeout(l.ctx, loopVoiceWait)
		defer cancel()
		results := storage.HeldResults(record.items)
		held := storage.HeldTexts(results)
		if err := tk.conv.Context(ctx, heldContext(held, holdsCut(results, cut))); err != nil {
			l.logf("voice: tell the voice: %v", err)
			return
		}
		l.mu.Lock()
		l.toldLocked(tk, record)
		for _, f := range named {
			f.told = true
		}
		toldCut(cut)
		l.wakeToldLocked(tk, ex, len(held))
		l.unlock()
	})
	return done
}

// wakeToldLocked writes the timing line of what the wake of ex told tk's voice:
// which voice, whether it was told held results or that none is held, and how
// many are held. It gives none of their words.
func (l *Loop) wakeToldLocked(tk *talk, ex *loopExchange, held int) {
	text := "held"
	if held == 0 {
		text = "nothing-held"
	}
	l.exTimingLocked(ex, "wake_told", monoclock.Now(), "voice", tk.source.Engine(), "text", text, "held", held)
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
// p, as the current exchange (l.ex), one in l.settling, or a talk in l.talks or
// l.unstarted: f has nothing to do once nothing else holds p. f can have p in hand
// and still wait for mu as the loop lets go of p, and no Stop stops it then: once it
// has mu, it looks whether the loop still holds p before it changes anything or
// waits again.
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
	// now, else none, until that start settles if words said in it wait
	// (takeStartsLocked).
	l.bindLocked(ex)
	if !ex.bound {
		if len(ex.unsent) > 0 {
			l.logf("voice: the exchange ended before its recording session (start %d) settled; its %d held timing lines name no session, as its session is unknown", ex.openSeq+1, len(ex.unsent))
		}
		ex.noCalls = true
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
	// a normal drain preserves accepted answers and their result statuses. The
	// row of an answer in flight that went then keeps its result's status,
	// except at shutdown (answerLocked).
	pending string
	// refusal replaces every undelivered function result, including queued
	// answers, with this deletion refusal before closing. An answer in flight
	// is waited for within the refusal's time, and the call is refused only if
	// that answer failed.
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
	var refusals []*loopCall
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
			refusals = append(refusals, c)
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
		for _, c := range refusals {
			ctx, cancel := context.WithTimeout(refuseCtx, loopRefuseWait)
			refuse := true
			if c.answer != nil { // its result's Answer began
				select {
				case err := <-c.answer:
					refuse = err != nil // nil: the voice has the result
				case <-time.After(loopRefuseWait):
					refuse = false // still under way: the voice would turn a refusal down
				}
			}
			if refuse && refuseCtx.Err() == nil {
				_ = conv.Answer(ctx, c.call.ID, Refusal(how.refusal))
			}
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

// talkGoneLocked forgets tk, closed, but for an answer in it that waits for a
// start (awaitStartLocked).
func (l *Loop) talkGoneLocked(tk *talk) {
	if tk.timer != nil {
		tk.timer.Stop()
	}
	l.talks = slices.DeleteFunc(l.talks, func(t *talk) bool { return t == tk })
	for _, ex := range tk.exchanges {
		if _, kept := l.spoken[ex.sessionID]; !kept || !ex.bound {
			continue
		}
		if runs := voiceRuns(slices.Concat(ex.gone, ex.said), saidStatus); len(runs) > 0 {
			l.spoken[ex.sessionID] = append(l.spoken[ex.sessionID], runs)
		}
	}
	if !tk.isGone {
		tk.isGone = true
		close(tk.gone)
		l.awaitStartLocked(tk)
	}
}

// awaitStartLocked keeps tk, which is gone, while words said in it wait for
// their recorder session to start: takeStartsLocked then gives them their
// session, as it does those of an open conversation. They wait for
// loopIdleClose, as long as an idle voice would have stayed open, and not past
// what stopped tk's voice (consentLocked). After that they are dropped. No
// record holds them, so the log says so.
func (l *Loop) awaitStartLocked(tk *talk) {
	if why := tk.consent.reason; why != "" {
		l.dropAnswerLocked(tk, why)
		return
	}
	if !tk.awaitsStart() {
		return
	}
	tk.startBy = l.now().Add(loopIdleClose)
	l.unstarted = append(l.unstarted, tk)
	l.after(loopIdleClose, weakly(tk, func(tk *talk) {
		l.mu.Lock()
		defer l.unlock()
		if !slices.Contains(l.unstarted, tk) {
			return // its answer was recorded or dropped
		}
		l.takeStartsLocked() // the loop may not know of a start that settled before startBy
		if slices.Contains(l.unstarted, tk) {
			l.dropAnswerLocked(tk, "none started within "+loopIdleClose.String()+" of the end of the voice's session")
			l.letGoStartedLocked()
		}
	}))
}

// awaitsStart says whether words said in tk wait for their recorder session
// to start (takeStartsLocked).
func (tk *talk) awaitsStart() bool {
	return slices.ContainsFunc(tk.exchanges, func(ex *loopExchange) bool { return ex.sessionID == "" && ex.waits() })
}

// answerDropped logs why an answer that waited for a start was dropped, without
// its words.
const answerDropped = "voice: dropped an answer that waited for a recording session: %s"

// dropAnswerLocked drops what was said in tk with no recorder session. It logs
// why, if words there waited for a start.
func (l *Loop) dropAnswerLocked(tk *talk, why string) {
	if tk.awaitsStart() {
		l.logf(answerDropped, why)
	}
	l.forgetAnswerLocked(tk)
}

// forgetAnswerLocked lets go of what was said in tk with no recorder session: tk
// then waits for no start.
func (l *Loop) forgetAnswerLocked(tk *talk) {
	for _, ex := range tk.exchanges {
		if ex.sessionID == "" {
			l.abandonSaidLocked(ex)
		}
	}
}

// letGoStartedLocked lets go of the gone conversations in which nothing waits for
// a start any more.
func (l *Loop) letGoStartedLocked() {
	l.unstarted = slices.DeleteFunc(l.unstarted, func(tk *talk) bool { return !tk.awaitsStart() })
}

// cutNote is for one cut word: the last conversation that set out to tell its
// voice of it, and whether it did. A word that is cut again gets a new one, so
// that a telling under way then does not count for it.
type cutNote struct {
	by   *talk
	told bool
}

// saveLocked joins saved, tk's turns, to the saved conversation of its
// recorder session, while that session is the one recording.
func (l *Loop) saveLocked(tk *talk, saved []SeedTurn) {
	if tk.noRows || tk.ended || tk.discard || tk.sessionID == "" || tk.sessionID != l.sessionNow() {
		return
	}
	if l.savedFor != tk.sessionID {
		l.saved, l.savedFor = nil, tk.sessionID
		l.savedKept, l.savedOK = nil, nil
	}
	l.flagSavedLocked(tk, saved)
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
	if first := tk.calls[c.call.ID]; first != nil && !first.settled {
		l.logf("voice: dropped a call with the ID of one still running")
		l.refusedRowLocked(tk, ex, &e.Call, refusedDuplicate)
		return
	}
	if ex.deleted {
		c.settled = true
		l.answerRefusedLocked(c, refusedDeleted)
		return
	}
	c.call.Heard, c.call.HeardFrom, c.call.HeardTo = ex.heardText()
	l.bindLocked(ex)
	tk.calls[c.call.ID] = c
	switch {
	case !ex.bound:
		ex.waiting = append(ex.waiting, c) // it waits for the exchange's session
	case ex.noCalls:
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

// startCallLocked records c and runs it on the function set. With a recorder,
// c reads the record as a wake does (recordOfCall); without one the loop writes
// no record, and the function set reads its own store.
func (l *Loop) startCallLocked(c *loopCall) {
	ex := c.ex
	c.call.SessionID, c.call.Exchange = ex.sessionID, ex.n
	if l.cfg.Recorder != nil {
		c.call.Record = l.recordOfCall(c, ex.sessionID)
	}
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

// recordOfCall is c's read of the rows of recorder session sessionID
// (tools.Call.Record). Its voice is told them once it gets c's answer
// (answerLocked). It reads them as a wake reads what it tells the voice
// (readRecordLocked): it first queues the writes of what the exchanges of the
// voice's recorder session hold and have not written, the pieces that wait for
// loopSaidSettle and both parts of a row that a decision split, and then reads
// in the write queue, after them. So wispr_state lists what the record holds
// once those writes are in, and not a record between the two writes of a split.
// It does not split a run as a wake does (talkForLocked): a run of words from
// before and after its exchange ended is written as one that does not wait until
// a wake or a decision splits it, so wispr_state does not list its late words
// before then. Nor does it list words that the voice said in an exchange still
// open and that the room did not hear: they wait once that exchange ends
// (readRecordLocked).
//
// It waits until the read is done or ctx ends. So a queue that a slow store
// holds still keeps the call only while the call runs, and a read that did not
// run gives ctx's error, not an empty record. A read that lacks an answer that
// waits is an error too (errHeldUnstored). It holds l.mu to queue the writes and
// the read, and waits with no lock held. It runs on the call's own goroutine
// (startCallLocked): under l.mu it would never get the lock, and on the queue it
// would wait for itself until ctx ends.
func (l *Loop) recordOfCall(c *loopCall, sessionID string) func(context.Context) ([]storage.VoiceItem, error) {
	return func(ctx context.Context) ([]storage.VoiceItem, error) {
		l.mu.Lock()
		read := l.readRecordLocked(c.talk, sessionID, nil)
		l.unlock()
		select {
		case <-read.done:
			if read.err == nil {
				l.mu.Lock()
				c.read = read
				l.mu.Unlock()
			}
			return read.items, read.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// resultLocked takes c's result: its row reads it, and its voice is
// answered, unless the call settled meanwhile. A kept session's answer to a
// call of an ended exchange waits while a newer exchange is open.
func (l *Loop) resultLocked(c *loopCall, r tools.Result) {
	if c.settled {
		return
	}
	c.result = r
	l.setRowLocked(c, rowStatus(r))
	tk := c.talk
	if tk.keeps && c.ex.ended && l.ex != nil && l.ex != c.ex && l.ex.talk == tk {
		tk.keptBack = append(tk.keptBack, c)
		return
	}
	l.answerLocked(c)
}

// rowStatus is what a call's row reads for its result r: r's status, ok when
// it has none.
func rowStatus(r tools.Result) string { return string(cmp.Or(r.Status, tools.StatusOK)) }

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
		answer := make(chan error, 1)
		c.answer = answer
		l.exTimingLocked(c.ex, "function_result", monoclock.Now(), "name", c.call.Name, "status", string(c.result.Status))
		l.unlock()
		err := tk.conv.Answer(ctx, c.call.ID, c.result)
		cancel()
		answer <- err
		l.mu.Lock()
		defer l.unlock()
		if !c.settled {
			c.settled = true
			delete(tk.calls, c.call.ID)
		} else if err == nil && !c.cancelled {
			// A close settled it meanwhile, but the answer went: the row keeps
			// the function's outcome, not refused or dropped. A call the voice
			// withdrew stays cancelled, and after the loop's Close, which takes
			// no more writes, the row stays as the close left it.
			l.setRowLocked(c, rowStatus(c.result))
		}
		if err != nil {
			l.logf("voice: answer a function call: %v", err)
		} else if c.read != nil {
			l.toldLocked(tk, c.read)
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
// one. The exchanges before ex take theirs first (takeStartsLocked). The calls
// that wait for ex's session then start.
func (l *Loop) bindLocked(ex *loopExchange) {
	if !ex.bound {
		l.takeStartsLocked()
	}
	if ex.bound {
		l.startWaitingLocked(ex)
	}
}

// takeStartsLocked gives each exchange whose start has settled that start's
// session, the oldest first: the open exchange, and each one that ended before
// its start settled if words said in it still wait, also when its conversation is
// gone (awaitStartLocked), but not when a pause closed it first (consentLocked).
// Those are then recorded, and wait, as the words of any other exchange do. The
// calls that wait for the open exchange's session wait on until the next
// bindLocked. It looks each start up once, as one can settle meanwhile: a later
// exchange must not take a start that an earlier one did not find.
func (l *Loop) takeStartsLocked() {
	var waiting []*loopExchange
	for _, tk := range slices.Concat(l.unstarted, l.talks) {
		if tk.consent.reason != "" {
			continue
		}
		for _, ex := range tk.exchanges {
			if ex.sessionID == "" && (!ex.bound || ex.waits()) {
				waiting = append(waiting, ex)
			}
		}
	}
	slices.SortStableFunc(waiting, func(a, b *loopExchange) int { return a.openedAt.Compare(b.openedAt) })
	starts := make(map[uint64]string)
	var took []*talk
	for _, ex := range waiting {
		seq := ex.openSeq + 1
		if _, looked := starts[seq]; !looked {
			starts[seq] = l.sessionOfStart(seq)
		}
		if id := starts[seq]; id != "" && !l.tooLateFor(ex.talk, seq) {
			l.takeSessionLocked(ex, id)
			if !slices.Contains(took, ex.talk) {
				took = append(took, ex.talk)
			}
		}
	}
	for _, tk := range took {
		if tk.settled {
			l.deliverySettledLocked(tk)
		}
	}
	l.letGoStartedLocked()
}

// tooLateFor reports whether start seq, which settled, did so once tk, which is
// gone, waited for none any more. A start that the limit's timer did not find is
// late by this too: the session manager reads the time of a start under the lock
// under which it answers SessionOfStart.
func (l *Loop) tooLateFor(tk *talk, seq uint64) bool {
	return !tk.startBy.IsZero() && l.cfg.StartSettledAt != nil && !l.cfg.StartSettledAt(seq).Before(tk.startBy)
}

// waits says whether words said in ex wait (loopFragment.waits).
func (ex *loopExchange) waits() bool {
	return slices.ContainsFunc(ex.said, func(said *loopSaid) bool {
		return slices.ContainsFunc(said.fragments, (*loopFragment).waits)
	})
}

// settleLocked settles ex's session, sessionID, or none when it is "", writes
// what ex held for it, its timing lines, /ws events and rows, and starts the
// calls that waited for it.
func (l *Loop) settleLocked(ex *loopExchange, sessionID string) {
	l.takeSessionLocked(ex, sessionID)
	l.startWaitingLocked(ex)
}

// takeSessionLocked is settleLocked without the calls. Of the words of an
// exchange that ended before its session started, it records those that wait or
// are not decided yet. What the room heard then is in no record, and can end an
// answer that waits only while the loop has ex's conversation (endHeardLocked).
func (l *Loop) takeSessionLocked(ex *loopExchange, sessionID string) {
	ex.bound, ex.sessionID = true, sessionID
	if sessionID != "" {
		l.numbers[sessionID]++
		ex.n = l.numbers[sessionID]
		// A session that is no longer the current one has had its end
		// written, which decided its held messages (BeforeSessionEnd).
		if _, kept := l.spoken[sessionID]; !kept && (l.cfg.Session == nil || sessionID == l.sessionNow()) {
			if l.spoken == nil {
				l.spoken = make(map[string][][][]heardFragment)
			}
			l.spoken[sessionID] = nil
		}
	}
	if tk := ex.talk; tk != nil && sessionID != "" && tk.sessionID == "" && tk.openSeq == ex.openSeq {
		waited := tk.session()
		tk.sessionID = sessionID
		if cut := l.cutNotes[waited]; cut != nil {
			delete(l.cutNotes, waited)
			maps.Copy(cut, l.cutNotes[tk.session()])
			l.cutNotes[tk.session()] = cut
		}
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
	if ex.ended {
		for _, said := range ex.said {
			waits, _ := said.waits()
			said.unrecorded = !waits && said.status != storage.VoiceDeliveryPending
		}
	}
	if ex.ended || ex.talk != nil && ex.talk.closing {
		l.flushSaidLocked(ex)
	}
}

// startWaitingLocked starts the calls that wait for ex's session, or refuses
// them when it has none.
func (l *Loop) startWaitingLocked(ex *loopExchange) {
	waiting := ex.waiting
	ex.waiting = nil
	for _, c := range waiting {
		if ex.sessionID != "" {
			l.startCallLocked(c)
		} else if !c.cancelled {
			l.refuseUnboundLocked(ex, c)
		}
	}
}

// sessionOfTalkLocked is tk's recorder session, or the one its open waits
// for. One that a pause closed waits for none (consentLocked).
func (l *Loop) sessionOfTalkLocked(tk *talk) string {
	if tk.sessionID != "" || tk.consent.reason != "" {
		return tk.sessionID
	}
	return l.startForLocked(tk, tk.openSeq+1)
}

// startForLocked is the session of start seq, if tk can take it.
func (l *Loop) startForLocked(tk *talk, seq uint64) string {
	if id := l.sessionOfStart(seq); id != "" && !l.tooLateFor(tk, seq) {
		return id
	}
	return ""
}

// sessionOfExchangeLocked is ex's recorder session, or the one its start has
// become, also for an exchange that ended before that and took none.
func (l *Loop) sessionOfExchangeLocked(ex *loopExchange) string {
	if ex.sessionID != "" {
		return ex.sessionID
	}
	return l.startForLocked(ex.talk, ex.openSeq+1)
}

func (l *Loop) sessionMark() (string, uint64) {
	if l.cfg.SessionMark == nil {
		return l.sessionNow(), 0
	}
	return l.cfg.SessionMark()
}

func (l *Loop) sessionOfStart(seq uint64) string {
	if l.cfg.SessionOfStart == nil {
		return ""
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
	rec := l.cfg.Recorder
	if rec == nil || ex.deleted {
		return
	}
	if !ex.bound {
		ex.unsentRows = append(ex.unsentRows, loopRowItem{item: *item, row: row})
		return
	}
	if ex.sessionID == "" {
		return
	}
	add := *item
	add.SessionID, add.Exchange = ex.sessionID, ex.n
	// A said or heard row is a delivery row, which delivery_settled covers;
	// a call row is not.
	tk, delivery := ex.talk, add.Kind == "said" || add.Kind == "heard"
	l.effects.push(func() {
		if err := l.addRow(rec, &add, row); err != nil {
			switch {
			case errors.Is(err, storage.ErrVoiceItemErased): // gone, not lost
			case row != nil && row.run != nil:
				row.owed, row.waits = &add, add.Held
				l.owed = append(l.owed, row)
				l.mu.Lock()
				row.run.dirty = true // the next flush writes it again
				l.unlock()
			case delivery:
				l.lostDelivery(tk)
			}
			return
		}
		if notify := l.cfg.Notify; notify != nil {
			notify(EventRecordUpdated, add.SessionID)
		}
	})
}

// addRow stores item, tried once more if the first insert fails for any
// reason but an erasure of its span, sets row's id and announces a held row
// once stored. It returns the last insert's error. Only the effects queue
// calls it.
func (l *Loop) addRow(rec Recorder, item *storage.VoiceItem, row *loopRow) error {
	add := *item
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
		if id, inserted, err = rec.AddVoiceItem(add); err == nil || errors.Is(err, storage.ErrVoiceItemErased) {
			break
		}
		l.logf("voice: record a %s row: %v", add.Kind, err)
	}
	if err != nil {
		return err
	}
	if row != nil {
		row.id.Store(id)
	}
	// An answer the voice may still be saying sounds once it is decided.
	if inserted && add.Held && add.Status != storage.VoiceDeliveryPending {
		if add.Kind == "said" && row != nil && row.announceTalk != nil {
			l.announceSaid(row.announceTalk, add.SessionID, row.originSpeech)
		} else if add.Kind != "said" {
			l.announceHeld(add.SessionID)
		}
	}
	return nil
}

// writeRowLocked queues write, a later write of the said row row, after which
// the row is part of a held result or not (waits). A row that the record is owed
// is stored first, or keeps write until it is. A row that an erasure refused or
// a deletion dropped takes no write.
func (l *Loop) writeRowLocked(row *loopRow, waits bool, write func()) {
	l.effects.push(func() {
		switch {
		case row.owed != nil:
			row.writes, row.waits = append(row.writes, write), waits
			l.storeRow(row)
		case row.id.Load() != 0:
			write()
		}
	})
}

// storeOwed tries again to store each said row whose insert failed: before a
// read of the record, which would lack its words, and before delivery_settled.
// It stops at the first one that fails again, since a store that is down can
// take seconds to say so, and the next call tries that one last. Only the
// effects queue calls it.
func (l *Loop) storeOwed() {
	for range len(l.owed) {
		if row := l.owed[0]; !l.storeRow(row) {
			l.owed = append(l.owed[1:], row)
			return
		}
	}
}

// storeRow tries again to store row, which the record is owed, and reports
// whether it is owed no more: stored, with its later writes done, or refused as
// its words were erased. What the room heard while row was not in the record
// could not end it, so it is judged now. Only the effects queue calls it.
func (l *Loop) storeRow(row *loopRow) bool {
	rec, item, writes := l.cfg.Recorder, row.owed, row.writes
	err := l.addRow(rec, item, row)
	if err != nil && !errors.Is(err, storage.ErrVoiceItemErased) {
		return false
	}
	l.owed = slices.DeleteFunc(l.owed, func(owed *loopRow) bool { return owed == row })
	row.owed, row.writes = nil, nil
	if err != nil {
		return true
	}
	if notify := l.cfg.Notify; notify != nil {
		notify(EventRecordUpdated, item.SessionID)
	}
	for _, write := range writes {
		write()
	}
	if row.waits {
		l.endHeard(rec, item.SessionID, item.At)
	}
	return true
}

// dropOwedLocked forgets the said rows of the recorder sessions sessionIDs that
// the record is owed: the sessions were deleted.
func (l *Loop) dropOwedLocked(sessionIDs ...string) {
	l.effects.push(func() {
		l.owed = slices.DeleteFunc(l.owed, func(row *loopRow) bool {
			if !slices.Contains(sessionIDs, row.owed.SessionID) {
				return false
			}
			row.owed, row.writes = nil, nil
			return true
		})
	})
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
		if row.id.Load() == 0 {
			return
		}
		// A call's status is no delivery write: delivery_settled does not
		// cover it, and it can be queued after that line.
		if err := rec.SetVoiceItem(row.id.Load(), &storage.VoiceItemUpdate{Status: status}); err != nil {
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

func (l *Loop) keepRecentLocked(t *Transcript, now time.Time) {
	speaker := -1
	if len(t.Words) > 0 {
		speaker = t.Words[0].Speaker
	}
	session, proven := l.tagLocked(t)
	l.recent = append(l.recentLocked(now), recentTurn{TurnText: TurnText{Speaker: speaker, Text: strings.TrimSpace(t.Text), At: now}, session: session, proven: proven})
}

// recentLocked is the room's finals of the last recentKept.
func (l *Loop) recentLocked(now time.Time) []recentTurn {
	return slices.DeleteFunc(slices.Clone(l.recent), func(r recentTurn) bool { return now.Sub(r.At) >= recentKept })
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

// unkeptRecentLocked is the room's finals that no end or delete kept
// (dropRecentLocked): the words every seed takes.
func (l *Loop) unkeptRecentLocked() []TurnText {
	var words []TurnText
	for _, r := range l.recent {
		if !r.kept {
			words = append(words, r.TurnText)
		}
	}
	return words
}

// recentTurn is a room final the loop keeps for seeds, with the session
// tagLocked gave it as it came and whether it is proven of that session. A
// kept one outlived an end or delete of an earlier meeting.
type recentTurn struct {
	TurnText
	session      string
	proven, kept bool
}

// learnedStart is a settled start the loop learned of: its session, its
// number, when the loop learned it on its own clock, and whether it ended.
type learnedStart struct {
	session string
	seq     uint64
	at      time.Time
	ended   bool
}

// learnStartLocked learns that start seq settled as sessionID, when it is a
// later start than the one the loop knows, in the start counter's wrapping
// order, in which the session manager drops its record of starts too. Hooks
// run on goroutines, so a start's can come after a later start's, and after
// its own end's: a start at or before the latest end is learned ended.
func (l *Loop) learnStartLocked(sessionID string, seq uint64) {
	if sessionID == "" || l.learned.session != "" && int64(seq-l.learned.seq) <= 0 {
		return
	}
	ended := plainSessionID(sessionID) && sessionID <= l.endedThrough
	l.learned = learnedStart{session: sessionID, seq: seq, at: l.now(), ended: ended}
}

// endedLocked notes that sessionID's meeting ended. One session records at a
// time, so every meeting that started before it ended too.
func (l *Loop) endedLocked(sessionID string) {
	if plainSessionID(sessionID) && sessionID > l.endedThrough {
		l.endedThrough = sessionID
	}
	if s := l.learned.session; s == sessionID || plainSessionID(s) && s <= l.endedThrough {
		l.learned.ended = true
	}
}

// tagLocked is the session t's words are of as far as the loop can prove it:
// the latest start it learned, while that meeting has not ended, proven when
// t came into the session manager after the loop learned that start. t.At is
// stamped before the manager keeps t, and the loop learns a start only once
// it settled, so the manager kept t in that meeting or a later one, never in
// an earlier one. Only an id the manager makes is proven, as only those sort
// in start order (sortsAfter).
func (l *Loop) tagLocked(t *Transcript) (session string, proven bool) {
	s := l.learned
	if s.ended {
		return "", false
	}
	return s.session, plainSessionID(s.session) && !t.At.IsZero() && t.At.After(s.at)
}

// heardLocked notes that tk heard t: what tk heard stays proven of the
// meeting its wake marked only while every result it hears is.
func (l *Loop) heardLocked(tk *talk, t *Transcript) {
	if session, proven := l.tagLocked(t); !proven || session != tk.markFor {
		tk.heardOK = false
	}
}

// plainSessionID says whether id is a recording session's id as the session
// manager makes them, UTC seconds as 20060102150405: those of one manager's
// life sort in start order. A merged session's id is not one.
func plainSessionID(id string) bool {
	if len(id) != len("20060102150405") {
		return false
	}
	for _, c := range id {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// sortsAfter says whether session, a plain id, is a later meeting than each
// plain id of ids, the sessions one event names. A merged session's id is
// not compared when the event also names a plain id: a session delete names
// the merged session with every session merged into it. An event that names
// no plain id, such as a line delete's first notice in a merged session, may
// be of any meeting, the latest start included when its end has not reached
// the loop yet, so no session sorts after it.
func sortsAfter(session string, ids []string) bool {
	if !plainSessionID(session) || !slices.ContainsFunc(ids, plainSessionID) {
		return false
	}
	for _, id := range ids {
		if plainSessionID(id) && session <= id {
			return false
		}
	}
	return true
}

// dropRecentLocked drops every room word an end or delete of ids may hold:
// all but those proven of a later meeting than each of ids, which it keeps
// and marks kept.
func (l *Loop) dropRecentLocked(ids ...string) {
	l.recent = slices.DeleteFunc(l.recent, func(r recentTurn) bool { return !r.proven || !sortsAfter(r.session, ids) })
	for i := range l.recent {
		l.recent[i].kept = true
	}
}

// turnKey is a saved turn as JoinSaved tells turns apart: its role, its text
// and the instant it was said, whatever its time's location or monotonic
// reading.
type turnKey struct {
	role, text string
	sec        int64
	nsec       int
}

func keyOf(t SeedTurn) turnKey { return turnKey{t.Role, t.Text, t.At.Unix(), t.At.Nanosecond()} }

// endSavedLocked empties saved, the saved conversation seeds take, at
// sessionID's end. While savedFor is a later meeting than sessionID's, the
// proven turns of saved and savedKept stay in savedKept; otherwise all go.
func (l *Loop) endSavedLocked(sessionID string) {
	if !sortsAfter(l.savedFor, []string{sessionID}) {
		l.saved, l.savedFor, l.savedKept, l.savedOK = nil, "", nil, nil
		return
	}
	l.savedKept = slices.DeleteFunc(JoinSaved(slices.Clone(l.savedKept), l.saved), func(t SeedTurn) bool { return !l.savedOK[keyOf(t)] })
	l.saved = nil
}

// dropKeptSavedLocked drops the kept saved turns at a delete of ids unless
// savedFor is a later meeting than each of them; a delete of savedFor
// clears saved too (SessionsDeleted, SegmentsDeleted). The turns saved
// still holds then, and those a conversation the delete may reach saves
// later, may hold the deleted words, so they lose their proof and a later
// end keeps none of them.
func (l *Loop) dropKeptSavedLocked(ids ...string) {
	if !sortsAfter(l.savedFor, ids) {
		l.savedKept, l.savedOK = nil, nil
	}
	for _, tk := range slices.Concat(l.talks, l.unstarted) {
		if !sortsAfter(tk.markFor, ids) {
			tk.heardOK, tk.seedOK = false, false
			for k := range tk.seedTurnOK {
				tk.seedTurnOK[k] = false
			}
		}
	}
}

// flagSavedLocked gives each turn of saved, tk's turns, that the saved
// conversation lacks its flag. A turn of tk's seed keeps the seed turn's
// flag. A user turn, the room's words as the voice heard them, is proven when
// all tk heard is (heardOK): the voice hears the room only from each of its
// exchanges' wake words on, and room results reach the session manager one at
// a time in audio order, so the manager kept each word after a proven wake
// after that wake's result, in its meeting or a later one. Any other turn
// needs a proven seed too (seedOK), as it can restate the seed. A kept turn
// saved again moves back from savedKept to saved, which no longer holds it.
func (l *Loop) flagSavedLocked(tk *talk, saved []SeedTurn) {
	if l.savedOK == nil {
		l.savedOK = map[turnKey]bool{}
	}
	for _, t := range saved {
		same := func(s SeedTurn) bool { return s.Role == t.Role && s.Text == t.Text && s.At.Equal(t.At) }
		if slices.ContainsFunc(l.saved, same) {
			continue
		}
		l.savedKept = slices.DeleteFunc(l.savedKept, same)
		ok, seeded := tk.seedTurnOK[keyOf(t)]
		if !seeded {
			ok = tk.heardOK && (t.Role == "user" || tk.seedOK)
		}
		l.savedOK[keyOf(t)] = ok
	}
}

// addKeptLocked adds to seed, tk's seed in sessionID, the room words and
// saved turns of sessionID that the loop kept across an end or delete
// (dropRecentLocked, endSavedLocked), which seedLocked's seed lacks, then
// notes how proven the seed is (noteSeedLocked). It adds them only when the
// wake that opened tk marked sessionID and sessionID is the latest start the
// loop learned and has not ended: a conversation of a later meeting, or of
// one the loop cannot place, gets none. A kept word goes in only if it
// reached the loop before that wake: the manager kept it before then, while
// the next start had not settled. Every kept word came before every word
// that is not kept, as an end or delete marks every word it leaves kept, so
// they go first.
func (l *Loop) addKeptLocked(tk *talk, seed *Seed, sessionID string) {
	words, turns := l.keptForLocked(tk, sessionID)
	seed.Recent = append(slices.Clip(words), seed.Recent...)
	if len(turns) > 0 {
		seed.Turns = JoinSaved(seed.Turns, turns)
	}
	tk.keptWords, tk.keptTurns = slices.Clone(words), turns
	l.noteSeedLocked(tk, seed, sessionID)
}

// keptForLocked is what addKeptLocked adds to tk's seed in sessionID: the
// kept room words that reached the loop before tk's wake, and the kept saved
// turns.
func (l *Loop) keptForLocked(tk *talk, sessionID string) ([]TurnText, []SeedTurn) {
	if sessionID == "" || tk.markFor != sessionID || l.learned.session != sessionID || l.learned.ended {
		return nil, nil
	}
	var words []TurnText
	for _, r := range l.recentLocked(l.now()) {
		if r.kept && r.session == sessionID && r.At.Before(tk.markAt) {
			words = append(words, r.TurnText)
		}
	}
	var turns []SeedTurn
	if sessionID == l.savedFor {
		turns = slices.Clone(l.savedKept)
	}
	return words, turns
}

// recheckKeptLocked takes out of seed each kept word and turn that
// addKeptLocked gave it and the loop no longer keeps for it: open reads the
// record unlocked between the two, and an end or delete then may drop them.
// The seed's flags stay as noted, or as a delete since left them.
func (l *Loop) recheckKeptLocked(tk *talk, seed *Seed, sessionID string) {
	if len(tk.keptWords) == 0 && len(tk.keptTurns) == 0 {
		return
	}
	words, turns := l.keptForLocked(tk, sessionID)
	seed.Recent = slices.DeleteFunc(seed.Recent, func(w TurnText) bool {
		return slices.Contains(tk.keptWords, w) && !slices.Contains(words, w)
	})
	keyed := func(list []SeedTurn, t SeedTurn) bool {
		return slices.ContainsFunc(list, func(s SeedTurn) bool { return keyOf(s) == keyOf(t) })
	}
	seed.Turns = slices.DeleteFunc(seed.Turns, func(t SeedTurn) bool {
		return keyed(tk.keptTurns, t) && !keyed(turns, t)
	})
	tk.keptWords = slices.DeleteFunc(tk.keptWords, func(w TurnText) bool { return !slices.Contains(words, w) })
	tk.keptTurns = slices.DeleteFunc(tk.keptTurns, func(t SeedTurn) bool { return !keyed(turns, t) })
}

// noteSeedLocked notes whether seed, tk's seed in sessionID, is proven of
// sessionID, each room word and each turn of it (seedOK), and each turn's
// flag, which a turn the voice saves again keeps (flagSavedLocked).
func (l *Loop) noteSeedLocked(tk *talk, seed *Seed, sessionID string) {
	tk.seedOK = sessionID != ""
	for _, r := range l.recent {
		if slices.Contains(seed.Recent, r.TurnText) && (!r.proven || r.session != sessionID) {
			tk.seedOK = false
		}
	}
	tk.seedTurnOK = make(map[turnKey]bool, len(seed.Turns))
	for _, t := range seed.Turns {
		ok := sessionID == l.savedFor && l.savedOK[keyOf(t)]
		tk.seedTurnOK[keyOf(t)] = ok
		tk.seedOK = tk.seedOK && ok
	}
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
