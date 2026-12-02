package voice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// The /ws events the Supervisor sends. Each carries a session id and never
// words, and none is stored.
const (
	EventWakeHeard       = "voice_wake"
	EventExchangeStarted = "voice_exchange_started"
	EventAnswerReady     = "voice_answer_ready"
	EventSpoken          = "voice_spoken"
)

// Defaults for SupervisorConfig's waits.
const (
	// DefaultTurnWait is how long an exchange waits for a word from the asker
	// before it ends with no question, and for Deepgram's endpoint after the
	// last word before it takes the turn as final.
	DefaultTurnWait = 4 * time.Second
	// DefaultSilenceWait is how long the room must be silent before a holder's
	// answer speaks by itself.
	DefaultSilenceWait = 3 * time.Second
	// DefaultIdleWait is how long an exchange with a voice that drives its
	// own turn stays open with nobody and nothing speaking.
	DefaultIdleWait = 10 * time.Second
	// DefaultSoundGap is the gap with no transcript word the answer sound
	// waits for (R10).
	DefaultSoundGap = time.Second
	// DefaultFollowUpWait is how long an exchange stays open after Wispr's
	// answer for a follow-up with no wake phrase (R10).
	DefaultFollowUpWait = 6 * time.Second
	// DefaultReplayWindow is how early in a held answer a stop keeps it
	// pending; cut later, it counts as heard (R11).
	DefaultReplayWindow = 2 * time.Second
	// DefaultAnswerWait is how long a held answer waits to be spoken before
	// it drops unspoken, as a raised hand does (R7, R17): a late answer
	// interrupts a topic that has moved on, and LED 2 must not flash for
	// the rest of the meeting (dispatch://INFRA-6916).
	DefaultAnswerWait = 60 * time.Second
)

const (
	// bargeInGap is how close two words of someone else's must start to stop
	// the voice: real words over it, not a cough and a word.
	bargeInGap = 0.5
	// finalMoves is how far, in seconds, Deepgram's final may move a word
	// from where an interim put it, edge included.
	finalMoves = 0.3
	// echoHold is how long after the voice's speech ends its own words, heard
	// back, still count as its own.
	echoHold = 1500 * time.Millisecond
	// sorryLine is said for a failed answer when the Concierge said nothing.
	sorryLine = "Sorry, I could not answer that."
)

// ownWordsKept is how long Wispr's spoken words are kept for the own-speech
// match, unless a span they could echo in is kept longer (addOwnLocked); a
// test shortens it.
var ownWordsKept = 30 * time.Second

// recentKept is how much of the transcript an exchange gets as Recent; a
// test shortens it.
var recentKept = 2 * time.Minute

// exchangeMax bounds one exchange, whatever its voice or Concierge do; a test
// shortens it.
var exchangeMax = 5 * time.Minute

// capExchange ends ex when it reaches exchangeMax, and says so: a voice whose
// session ends with the context would log it as ending by itself.
func (s *Supervisor) capExchange(ex *exchange) {
	limit := exchangeMax
	context.AfterFunc(ex.ctx, func() {
		if !errors.Is(ex.ctx.Err(), context.DeadlineExceeded) {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.ex == ex && !ex.ended {
			s.endLocked(ex, true, fmt.Sprintf("it reached its limit of %v", limit))
		}
	})
}

// backchannels are R11's words that alone never stop the voice: "mm-hm",
// "uh-huh", "yeah", "right" and "okay", in the spellings Deepgram writes.
var backchannels = map[string]bool{
	"mm-hm": true, "mm-hmm": true, "mhm": true, "mmhmm": true, "mm": true, "mmm": true,
	"uh-huh": true, "uh-uh": true, "uhhuh": true,
	"yeah": true, "yea": true,
	"right": true,
	"okay":  true, "ok": true,
}

// Speaker is the speaker output as the Supervisor uses it; SpeakerOf adapts
// *audio.Output. Begin's owner, which may be nil, comes back on the speech
// events of a speech the playback's audio starts (audio.SpeechEvent.Owner).
// FlushSpeech delivers the speech events it has queued, on the caller's
// goroutine, so a decision that reads the voice's speech sees every start and
// end the speaker has had (audio.Output.FlushSpeech).
type Speaker interface {
	Begin(input string, owner any) Playback
	Cancel(input string)
	OnSpeech(fn func(audio.SpeechEvent)) (remove func())
	FlushSpeech()
}

// SpeakerOf adapts the speaker output.
func SpeakerOf(o *audio.Output) Speaker { return outputSpeaker{o} }

type outputSpeaker struct{ o *audio.Output }

func (s outputSpeaker) Begin(input string, owner any) Playback { return s.o.Begin(input, owner) }
func (s outputSpeaker) Cancel(input string)                    { s.o.Cancel(input) }
func (s outputSpeaker) OnSpeech(fn func(audio.SpeechEvent)) func() {
	return s.o.OnSpeech(fn)
}
func (s outputSpeaker) FlushSpeech() { s.o.FlushSpeech() }
func (s outputSpeaker) OnAudible(fn func(audio.AudibleEvent)) func() {
	return s.o.OnAudible(fn)
}

// audibleSpeaker is a Speaker that reports when each speech's first sample
// left its buffer for the device (audio.Output.OnAudible).
type audibleSpeaker interface {
	OnAudible(fn func(audio.AudibleEvent)) (remove func())
}

// TurnDriver is implemented by a Voice whose vendor drives the turn itself
// (voices B and C): the Supervisor then hands the Concierge no turn, and the
// voice calls Exchange.Tools.
type TurnDriver interface {
	DrivesTurn() bool
}

// NamedEngine is implemented by a Voice that names its engine as
// voice.engine does ("tts", "gptlive" or "dgagent"), for the question log
// (Question.Engine).
type NamedEngine interface {
	Engine() string
}

// Transcript is one Deepgram result, as the Supervisor reads it.
type Transcript struct {
	Text         string
	Words        []Word
	IsFinal      bool
	SpeechFinal  bool      // Deepgram's endpoint: the speaker's turn is over
	FromFinalize bool      // the reply to a Finalize, which a capture pause sends
	Closings     int       // the capture gate's closings count when it arrived
	GateOpen     bool      // the capture gate was open when it arrived
	At           time.Time // when the unit's transcript callback began handling it, before the session manager's work on it
	Mono         int64     // CLOCK_MONOTONIC read with At (monoclock), for the timing log
	// From is when the result's audio began, by capture: Deepgram's start of
	// the result, which an interim and the final that replaces it share
	// while their first words can move (Sol's twenty-eighth review of #191);
	// zero when the stream gave no capture time.
	From time.Time
	// FromExact: the capture clock timed From exactly. A start older than
	// the clock's history is timed by the oldest audio it holds, the latest
	// it can be, and is not exact (Sol's twenty-ninth review of #191).
	FromExact bool
}

// Word is one word of a Transcript, with Deepgram's speaker label and its
// times on the socket, in seconds. At is when its start was captured, on the
// system clock, as the live stream times it (main.go's voiceTranscript); a
// word older than the stream's clock history is timed by the oldest audio
// that history keeps, the latest it can have been said. A word with no At is
// taken as captured when its result arrived (Transcript.At), as the session
// manager takes the words of a result with no live stream.
type Word struct {
	Text       string
	Speaker    int
	Start, End float64
	At         time.Time
}

// SupervisorConfig wires a Supervisor.
type SupervisorConfig struct {
	// Voice builds the voice for the next exchange: it is read at each
	// exchange, so a change of voice applies from the next one.
	Voice       func() (Voice, error)
	Concierge   Concierge
	Speaker     Speaker
	WakePhrases []string
	Session     func() string // the recording session now, "" before its start is done: for events of no exchange
	// SessionMark is the recording session now, once its start is done ("" while
	// none is, or a start is under way), and the count of settled session
	// starts, read together. An exchange reads it at its open: with no session,
	// its session is the start after that count (SessionOfStart), never the one
	// that happens to be current later. nil reads Session and a count of 0.
	SessionMark func() (sessionID string, starts uint64)
	// SessionOfStart is the id of the settled session start with that sequence
	// number, counted from 1 with no gaps, whether or not it ended since; ""
	// while it has not settled. nil reads "": an exchange that opened with no
	// session then names none.
	SessionOfStart func(seq uint64) string
	Red            func() bool // the light reads red and room audio passes the gate
	// Enabled reports voice.enabled, read on each result; nil is always on.
	Enabled func() bool
	Notify  func(kind, sessionID string)
	// ProjectKeys are Dispatch's project keys, whose spoken keys the turn
	// writes as keys; nil writes none. It must return at once.
	ProjectKeys func() []string
	// TakeBack finds the room's last take-back in a turn's finals, one a
	// line, keys unwritten (the Concierge's rule, concierge.TakeBack): taken
	// reports one, and rest is what the finals say after it. The turn's
	// words before it then leave the room's recent words (Exchange.Recent),
	// so no later answer hears them. nil finds none. It must return at once.
	TakeBack func(finals string) (rest string, taken bool)
	// Asks reports whether a final the room said is a question to Wispr (the
	// Concierge's own gate, concierge.Asks: a question mark, or a clause
	// that starts with a question word or a verb a question puts first).
	// After a chime whose final held the name but no call, a final it
	// accepts within TurnWait is the asker's turn (misheardHold). nil reads
	// a question mark only (isQuestion). It must return at once.
	Asks func(turn string) bool
	// WaitingLight is told On while something waits for a person, and Off
	// once nothing does (Supervisor.waitingLocked); nil shows nothing.
	WaitingLight WaitingLight
	Tap          *Tap
	TurnWait     time.Duration // 0: DefaultTurnWait
	SilenceWait  time.Duration // 0: DefaultSilenceWait
	IdleWait     time.Duration // 0: DefaultIdleWait
	SoundGap     time.Duration // 0: DefaultSoundGap
	FollowUpWait time.Duration // 0: DefaultFollowUpWait
	ReplayWindow time.Duration // 0: DefaultReplayWindow
	AnswerWait   time.Duration // 0: DefaultAnswerWait
	// Timing gets the timing events the acceptance driver reads, each with
	// the recording session it belongs to ("" only while none has started),
	// both clocks read where its time was taken (monoclock), and no words;
	// nil drops them. An exchange's events wait for its session to start,
	// so they keep their own times, not the log's order. turn_signal, just
	// before turn_end, names what ended the asker's turn (kind speech_final,
	// utterance_end or turn_wait) at the time the unit's callback began
	// handling that signal. The SDK runs the callbacks in turn off its one
	// receive loop, so this is callback-entry time, not Deepgram's transport
	// time: a slow earlier callback delays it. turn_end minus turn_signal is
	// the unit's own work after the callback began.
	Timing func(event, sessionID string, at monoclock.Stamp, kv ...any)
	// HandDone is told how each raised hand came down (RaiseHand); nil
	// tells nobody. It runs on a goroutine of its own, never under the
	// Supervisor's lock.
	HandDone func(h *Hand, outcome HandOutcome)
	// Question gets each turn the Concierge handled once its outcome is
	// known, for the question log; nil drops them. It runs on a goroutine
	// of its own, never under the Supervisor's lock, after the turn's answer
	// was spoken or cut, so nothing it does, a failed write included, can
	// change the answer.
	Question func(q *Question)
	// Segment gets each final transcript segment of the room, for the joined
	// agents' pointers; nil drops them. It runs on the transcript reader,
	// never under the Supervisor's lock, and must return at once.
	Segment func(s *Segment)
	// Meeting is the context of a recording session's meeting, which the
	// recorder cancels in the same step that ends the session; an exchange
	// ends with it. nil leaves an exchange to the session-ended hook. It runs
	// under the Supervisor's lock, so it must return at once and never call
	// the Supervisor.
	Meeting func(sessionID string) context.Context
	Logf    func(string, ...any)
	// followUpAfter starts a driving voice's follow-up window timer:
	// time.AfterFunc, unless a test of this package sets it to run the
	// window's expiry when the test says.
	followUpAfter func(d time.Duration, f func()) *time.Timer
}

// Supervisor owns every exchange's lifetime: it opens one on the wake phrase,
// hands the asker's turn to the Concierge, and stops it all on a gate closing
// (a pause or a light hold), the Jabra button, "Wispr, stop", barge-in and
// shutdown. One exchange holds the floor at a time, and other speech waits
// for it (WithFloor). Holders' answers wait for a red light and a free floor,
// or for a person's "Wispr, go ahead" (R7).
//
// Its methods never block on a voice, the Concierge or the speaker: those run
// in goroutines, so a capture pause and the transcript reader are never held.
type Supervisor struct {
	cfg    SupervisorConfig
	wake   *transcript.Detector
	ctx    context.Context
	cancel context.CancelFunc
	notes  chan [2]string
	logf   func(string, ...any)

	unlisten func()
	unhear   func() // stops onAudible

	mu         sync.Mutex
	closed     bool
	off        bool      // the voice is turned off, and offLocked has stopped it
	closings   int       // the gate's closings count after the latest closing
	ex         *exchange // the exchange holding the floor
	floor      chan struct{}
	lastStopAt time.Time // when the latest stop came
	// The notification sound being made, the answer sound or the hand
	// sound: chimeCancel ends it, nil while none is; chimeOwners are the
	// answers or hands it sounds for. It is theirs from its first frame
	// until the speaker has played its last (chimeDraining once every frame
	// is written), however late the speaker plays it.
	chimeCancel   context.CancelFunc
	chimeCtx      *soundContext
	chimeHands    bool
	chimeOwners   []*pendingAnswer
	chimeDraining bool
	// errorSounds are the error sounds scheduled and neither played out nor
	// cut: a cut of the chime input ends each of them, begun or not
	// (cancelChimeLocked), and one still here when its meeting ends cuts
	// what is queued of it itself.
	errorSounds map[*soundContext]struct{}
	pending     []*pendingAnswer
	arrivals    uint64 // answers taken so far; each held answer's arrived
	// taken holds, by task, the session of each held answer the Concierge
	// took off the floor (takeHeld): an announcement of it that comes again
	// is not held. A session's end or delete forgets its tasks.
	taken         map[string]string
	lit           bool      // the waiting light was last told On (showWaitingLocked)
	voiceSpeaking bool      // the voice input plays
	voiceStarted  time.Time // when it last started
	voiceMono     int64     // CLOCK_MONOTONIC read with voiceStarted
	voiceEnded    time.Time // when it last stopped
	own           []ownWords
	recent        []TurnText
	recentSeq     uint64         // the id of the newest recent entry (TurnText.seq)
	recentOf      *Transcript    // the final that entry was kept from
	lastHeard     time.Time      // the last word heard
	lastRoomWord  time.Time      // the last word heard that was not Wispr's own
	lastTimes     *exchangeTimes // the newest exchange a wake opened: its times, no words
	chimedAt      time.Time
	heard         []heardCall // Heard calls OnTranscript makes once it unlocks
	segments      []Segment   // Segment calls OnTranscript makes once it unlocks
	// running counts the goroutines spawn started that Close waits for.
	// Once Close began and found none running, it closes idle, and a
	// goroutine spawn starts after that runs untracked: a WaitGroup's Add
	// from zero while its Wait runs is a race, and spawn runs on callers that
	// are no goroutine of the Supervisor's (LowerHands from the roster). All
	// three are guarded by spawnMu.
	spawnMu  sync.Mutex
	running  int
	closing  bool
	idle     chan struct{}
	idleDone bool // idle is closed
	// speechEx is the exchange whose voice's speech plays now, as the
	// speaker's report of its start said (audio.SpeechEvent.Owner); nil for
	// other speech. speechSession is the session a speech of no exchange's,
	// such as POST /api/tts/speak, began in, which its speech_end names; nil
	// while none plays, and for one that began before the Supervisor
	// listened.
	speechEx      *exchange
	speechSession *string

	// commands counts a person's commands on held answers: each "Wispr,
	// never mind" and each "Wispr, go ahead". neverMinds is how many never
	// minds still wait for the Concierge, and lastNeverMind closes when the
	// newest is done, so each decides after the one before it.
	commands      uint64
	neverMinds    int
	lastNeverMind chan struct{}
}

// heardCall is one Concierge.Heard call, made outside the lock.
type heardCall struct {
	ctx   context.Context
	x     Exchange
	words string
}

// pendingAnswer is a holder's answer or a joined agent's raised hand (hand)
// that waits to be spoken, or a line said once in an exchange of its own
// (line), such as who has a hand up, which is never held.
type pendingAnswer struct {
	PendingAnswer
	hand        *Hand
	line        bool
	needsInvite bool // a stop or a room word came after its question, or it is a hand: only "Wispr, go ahead" speaks it
	chimed      bool
	// arrived orders held answers by arrival: an answer cut early goes back
	// to the front of pending, and keeps its place in time.
	arrived uint64
	// arrivedAt is when it began to wait, the first time.
	arrivedAt time.Time
	// takenAt is commands when a "Wispr, go ahead" last picked it, 0 before:
	// a never mind said before that no longer drops it.
	takenAt uint64
	// expires is when a held answer drops unspoken: AnswerWait after it
	// last began to wait. A hand expires at its own Hand.Expires.
	expires time.Time
}

type ownWords struct {
	words map[string]bool
	at    time.Time
}

// exchangeTimes are when an exchange's wake and its last turn were; they hold
// no words, so they may outlive the exchange and a delete.
type exchangeTimes struct {
	wakeAt, lastTurnEnd time.Time
}

// timingEvent is a timing event an exchange holds until it has its recording
// session's id (exTimingLocked).
type timingEvent struct {
	event string
	at    monoclock.Stamp
	kv    []any
}

// turnSignal is what ended the asker's turn, as the turn_signal timing event
// names it, and when it reached the unit: before the session manager's work
// on it, which starts the recording session on its first words.
type turnSignal struct {
	kind string
	at   monoclock.Stamp
}

// The kinds of turnSignal.
const (
	signalSpeechFinal  = "speech_final"  // Deepgram's endpoint, on a final result
	signalUtteranceEnd = "utterance_end" // Deepgram's UtteranceEnd
	signalTurnWait     = "turn_wait"     // TurnWait ran out with neither
)

// exchange is one exchange: a wake, or a held answer spoken. Its fields are
// guarded by the Supervisor's mu.
type exchange struct {
	ctx    context.Context
	cancel context.CancelFunc
	// authority is ctx as an exchangeContext, which bindMeetingLocked binds
	// to the recorder's meeting; nil for an exchange made otherwise.
	authority *exchangeContext
	x         Exchange
	session   Session
	opened    chan struct{} // closed once Open returned, or failed
	drives    bool          // the voice drives its own turn
	answering bool          // the turn went to the Concierge (or a held answer is spoken)
	// answerGen numbers the answers handed to the Concierge; answerCancel
	// ends the newest one's context, a child of ctx. answerRunning: its
	// Answer has not returned. reopened: the asker went on with the turn
	// while the answer had played only its acknowledgement, so the answer was
	// cancelled and the joined turn is handed again (continuesLocked);
	// interrupted closes once the voice's own interrupt for it returned, which
	// the joined turn's answer waits for.
	answerGen     uint64
	answerCancel  context.CancelFunc
	answerRunning bool
	reopened      bool
	interrupted   chan struct{}
	answer        *pendingAnswer
	// held are the held answers the Concierge speaks in this exchange's
	// answers (Exchange.TakeHeld), oldest first, until each is heard or goes
	// back on the floor (heldPlayedLocked, settleHeldLocked).
	held         []*heldSpeech
	wakeStart    float64 // the wake word's start on the socket; later results of its utterance repeat it
	wakeAt       time.Time
	turn         []string  // final words of the asker's turn
	turnSeqs     []uint64  // each final's entry in the room's recent words, 0 for none
	replySeqs    []uint64  // the same for ex.reply
	interim      string    // the turn's words not final yet
	interimFrom  time.Time // when the interim's result began, by capture (Transcript.startOf); zero untimed
	interimKind  startKind // what interimFrom is
	roomRevision uint64    // each new final: a fresh RoomView (Exchange.Room)
	// owned holds the exchange's finals, every turn's, in order, as its
	// requests own them (Exchange.Room's Request, Exchange.Claim). A new
	// turn keeps them: a turn's words no request asked stay pending
	// (requestSpansLocked).
	owned []ownedFinal
	// parsedOf and parsedCut keep cutLocked's last parse: parsedCut is its
	// cut, for ex.owned's first parsedOf finals (0: none parsed yet).
	parsedOf, parsedCut int
	// answeredTo is the latest time the voice answered by itself what the
	// room said before it (Exchange.Answered): a final Deepgram sends later
	// whose words ended before it is answered already.
	answeredTo time.Time
	// claimedWords counts, by their words, the requests a claim committed
	// whose tool call has not been handed yet (Exchange.Claim): a claimed
	// call's turn is the words it committed, not whatever turn is current
	// when it is handed. Two claims of identical words committed identical
	// words, so the words are the key.
	claimedWords map[string]int
	// voiceLine is the transcript of the voice's own speech (EventAgentText),
	// judged whole when the speaker reports that speech ended by itself
	// (voiceSpokeLocked), never on a fragment. When it ends in a question,
	// voiceAsked marks askedBack as the voice's own, not a line of the
	// Concierge's; voiceAskedAbout is the room's question it followed, the
	// last request the voice took up then (lastAsked, claimed or answered by
	// itself), in its own field, so a later claim of the reply does not
	// change it (Exchange.VoiceAsked); and voiceAskedAt is when it asked: the
	// ask-back lapses recentKept after (voiceAskExpiredLocked). A later
	// speech that does not end in a question takes it away (Sol's
	// twenty-third review of #191). eventsRead counts the session's events
	// read (readEvents), and spoken holds the speeches that ended before
	// the events queued at their end were read, judged once they are
	// (judgeSpokenLocked).
	voiceLine       string
	voiceAsked      bool
	voiceAskedAbout string
	voiceAskedAt    time.Time
	lastAsked       string
	eventsRead      uint64
	spoken          []spokenSpeech
	// turnParsed* keep the take-back rule's last parse of the current turn's
	// finals (turnTakeBackLocked): the request, the history and the asker's
	// words read it on every Room read, and the parse runs again only when
	// those finals change.
	turnParsedFinals, turnParsedRest string
	turnParsedTaken                  bool
	// requestKeys and askerKeys keep the request's and the asker's words with
	// the keys written (keysOfLocked), until those words or the keys change.
	requestKeys, askerKeys keysMemo
	// misheardHold is set when, after the chime, a final held the name where
	// the wake was heard but no call ("Whisper. No. Oh, yeah,"). The
	// exchange stays open for TurnWait from that final; until then only a
	// final that asks (Config.Asks) is the asker's turn, and when none comes,
	// the exchange ends as a misheard wake (holdExpired).
	misheardHold bool
	// holdGen numbers the holds begun: an expiry carries the number of the
	// hold it was set for, and ends no later hold (holdExpired).
	holdGen int
	// roomChanged closes at the next change to the room's view (a final, a
	// claim, the exchange's end) and is then replaced (RoomView.Changed).
	roomChanged  chan struct{}
	takeBacks    uint64 // every take-back of this exchange, for RoomView
	takeBackCut  string // raw words through the last take-back counted
	timer        *time.Timer
	said         bool
	spokeAt      time.Time  // when its speech first started
	last         Playback   // its latest playback on the voice input
	ended        bool       // torn down
	saidMu       sync.Mutex // guards said texts for the answer tool
	firstOutDone bool       // the turn's first audio was reported
	factPending  bool       // a fact was queued while nothing played: its audio is the next start
	factDone     bool       // the turn's first fact audio was reported
	factText     string     // that fact, for a voice that reports when a text plays
	// factPB and factOffset are where that voice queued the fact's first
	// frame (EventTextAudio): it has played once factPB's stream took more
	// than factOffset of it (factPlayedLocked).
	factPB     Playback
	factOffset time.Duration
	followUp   bool // the exchange waits for a follow-up after Wispr's answer
	// followUpTurn: the turn now heard began in the follow-up window with no
	// wake phrase, so it continues the exchange only as a question (R10).
	// turnInWindow: it began in the follow-up window, as a reply to Wispr's
	// question or not (judgeSpokenLocked reads it).
	followUpTurn bool
	turnInWindow bool
	// turnByName: the turn now heard began right after the wake phrase, so
	// its first words are where a name goes (transcript.WriteKeysAfterName).
	turnByName bool
	turnFinal  bool // the turn now heard has a final result
	// askedBack: Wispr's last line asked a question ("Did you mean A or
	// B?"), so the next utterance answers it and continues the exchange.
	askedBack bool
	// handedTurn is ex.x.Turn+1 of the turn last handed to an answer, 0 for
	// none: while that turn is current, its words are no later answer's, and
	// AskerTurn and Finals stay clear (Sol's eleventh review of #191).
	handedTurn uint64
	// times are when its wake and last turn were: R7's t0 for an answer to a
	// question it asked. The Supervisor keeps the newest exchange's after it
	// ends, and they hold no words.
	times *exchangeTimes
	// unspokenAnswer: the answer tool returned words, at unspokenSince, and
	// no audio of the driving voice has played since: no speech began after,
	// and none went on past that time. Only then is the answer known to be
	// unspoken, and the idle wait plays the error sound for it (idleWaited).
	unspokenAnswer bool
	unspokenSince  time.Time
	// erred: the error sound played for it (exErrorLocked).
	erred  bool
	turnAt time.Time // when the turn was handed to the Concierge, or a held answer chosen to speak
	// unsent are its timing events reported before it had its recording
	// session's id: the session starts when Deepgram's first speech_final or
	// UtteranceEnd flushes its finals, after the wake was heard on an interim
	// result.
	unsent []timingEvent
	// openSeq is the count of settled session starts when the exchange opened
	// with no session (SessionMark); its session is then the start with
	// sequence openSeq+1, the one under way or the next to begin, whichever
	// session is current when it looks (sessionLocked).
	openSeq  uint64
	notified map[string]bool
	idle     *time.Timer // a driving voice's idle wait
	idleGen  int         // a superseded idle wait's callback finds it changed
	// A driving voice's follow-up window: armed when its speech ends, unless
	// a barge-in cut it; a person's word disarms it (R10).
	followUpTimer *time.Timer
	followUpGen   int  // a stale window's timer finds it changed
	cutSpeech     bool // a barge-in cut the driving voice's speech
	newTurn       bool // the driving voice spoke: the room's next words are a new turn
	// uttered: Deepgram ended the utterance of the turn now heard, by a final
	// result's speech_final or by UtteranceEnd: the room's next words are a
	// new turn, as on the path of a voice that does not drive its turn, which
	// hands the turn over there; whatever a cut of the voice did.
	uttered bool
	// heardTo is when the latest word of the turn now heard began, by
	// capture (Transcript.heardAt), interim words included: an endpoint ends
	// the turn only when it ends no earlier (endsTurn).
	heardTo time.Time
	// reply is every final the room said since the driving voice last
	// spoke, in order, across endpoints (Exchange.Reply): a turn the voice
	// did not answer yet. An endpoint ends a turn, not the reply; the
	// voice's next speech begins a new one.
	reply     []string
	toolCalls int // answer tools still running: the exchange stays open
	// turnEnd is when the driving voice first spoke after the turn it now
	// answers began, or its speech ended by itself over a turn begun while
	// it spoke: a result whose words were all said before it is that turn's,
	// which Deepgram sent late (stale). A cut of the speech (a barge-in's, a
	// call's) leaves both alone: the turn begun over the speech goes on to
	// the end of its utterance (uttered). turnFrom is turnEnd as it was when
	// that turn began: a stale result none of whose words was said after it
	// is an earlier turn's (ofTurn). starts are when each of its voice's
	// speeches began: a stale result a word of which was said after a speech
	// that began after the turn now heard began is of a turn the voice
	// answered before any result of it came (answeredUnheard).
	turnEnd, turnFrom time.Time
	starts            []time.Time
	// played are the spans in which its voice played since its latest cut
	// (cutAt), which the Supervisor records when it cancels the voice
	// (cutDriverLocked): only words said in one talk over it (talksOver).
	// playedFrom is when its voice first played.
	played     []span
	cutAt      time.Time
	playedFrom time.Time
	// answerFrom is when a voice that does not drive its turn first spoke
	// after the turn it answers was handed over (answerPending until then):
	// in the follow-up window, a result whose words were all said before it
	// is that turn's, or an earlier one's, which Deepgram sent late (stale).
	answerFrom    time.Time
	answerPending bool
	// wakeSaid is when the call's wake word was captured, or zero when it
	// was untimed: it tells the call from a new one on a new socket, whose
	// stream restarts where wakeStart was (sameCall).
	wakeSaid time.Time
	// overLast is the last word of the latest final that talked over its
	// voice, which pairs with the next result's first (bargesIn).
	overLast *overWord
	// turnSaidAt is when the asker said the last word of the turn a driving
	// voice answers, by its capture time: the routing line's limit counts
	// from it.
	turnSaidAt time.Time
	// dropsAtOpen is the tap's drop count when the exchange opened.
	dropsAtOpen uint64
	// unbindMeeting stops the callback that ends the exchange when its
	// meeting ends (bindMeetingLocked); endLocked calls it. Nil until bound.
	unbindMeeting func() bool
	// sayCtx, when set, is the context of a hand's words, derived from its
	// membership's: its end stops them, and exchangeOutput refuses any frame
	// written once it ended.
	sayCtx context.Context
	// engine names its voice (NamedEngine), for the question log.
	engine string
	// wordsFrom and wordsTo are when the turn now heard (wordsTurn, its
	// Exchange.Turn) was said (questionHeardLocked); finalsTo and interimTo
	// are where its finals' words end and where its interim's after them do
	// (heardToLocked); questions are the turns the Concierge handles now,
	// oldest first, until the question log has each (openQuestionLocked);
	// claimedSpans are, by a claimed request's words, when the words each
	// claim committed were said, oldest first; endedAs is how the question
	// log tells the end endLocked makes of it, when a stop's is not right: a
	// never mind or a failure.
	wordsTurn                               uint64
	wordsFrom, wordsTo, finalsTo, interimTo time.Time
	questions                               []*openQuestion
	claimedSpans                            map[string][][2]time.Time
	endedAs                                 QuestionOutcome
}

// heldSpeech is a held answer the Concierge speaks in an exchange's answer
// (Exchange.TakeHeld), as an invitation's own exchange speaks its answer
// (exchange.answer): p is off the floor while it plays, nil when it no
// longer waited there when it was taken; sessionID is its meeting's. text is
// what the voice was given for it, "" before; given is when the voice took
// that text. For a voice that reports its texts' audio (voice A), pb is the
// playback its audio went to, start where in pb its first frame is, and
// end, once written, where its last frame ends; for another, from is when
// its audio began. dropped: the Concierge dropped it since (dropHeld), so it
// is neither heard nor put back.
type heldSpeech struct {
	taskID, sessionID string
	p                 *pendingAnswer
	text              string
	given, from       time.Time
	pb                Playback
	start, end        time.Duration
	written           bool
	dropped           bool
}

// NewSupervisor starts a Supervisor; Close stops it.
func NewSupervisor(c *SupervisorConfig) *Supervisor {
	cfg := *c
	if cfg.TurnWait <= 0 {
		cfg.TurnWait = DefaultTurnWait
	}
	if cfg.SilenceWait <= 0 {
		cfg.SilenceWait = DefaultSilenceWait
	}
	if cfg.IdleWait <= 0 {
		cfg.IdleWait = DefaultIdleWait
	}
	if cfg.SoundGap <= 0 {
		cfg.SoundGap = DefaultSoundGap
	}
	if cfg.FollowUpWait <= 0 {
		cfg.FollowUpWait = DefaultFollowUpWait
	}
	if cfg.followUpAfter == nil {
		cfg.followUpAfter = time.AfterFunc
	}
	if cfg.ReplayWindow <= 0 {
		cfg.ReplayWindow = DefaultReplayWindow
	}
	if cfg.AnswerWait <= 0 {
		cfg.AnswerWait = DefaultAnswerWait
	}
	if cfg.Notify == nil {
		cfg.Notify = func(string, string) {}
	}
	if cfg.Tap == nil {
		cfg.Tap = NewTap()
	}
	logf := cfg.Logf
	if logf == nil {
		logf = log.Printf
	}
	ctx, cancel := context.WithCancel(context.Background())
	floor := make(chan struct{})
	close(floor)
	s := &Supervisor{
		cfg:    cfg,
		wake:   transcript.New(cfg.WakePhrases),
		ctx:    ctx,
		cancel: cancel,
		notes:  make(chan [2]string, 64),
		logf:   logf,
		floor:  floor,
		idle:   make(chan struct{}),
		taken:  map[string]string{},
	}
	s.unlisten = cfg.Speaker.OnSpeech(func(e audio.SpeechEvent) { s.onSpeech(&e) })
	s.unhear = func() {}
	if a, ok := cfg.Speaker.(audibleSpeaker); ok {
		s.unhear = a.OnAudible(func(e audio.AudibleEvent) { s.onAudible(&e) })
	}
	s.spawn(s.sendNotes)
	s.spawn(s.offerAnswers)
	return s
}

// closeWait bounds how long Close waits for the Supervisor's goroutines.
const closeWait = 2 * time.Second

// Close stops every exchange, as shutdown does, and the Supervisor with it.
// It waits, up to closeWait, for every goroutine it started to return.
func (s *Supervisor) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.stopLocked("shutdown")
	s.closed = true
	s.showWaitingLocked()
	s.mu.Unlock()
	s.unlisten()
	s.unhear()
	s.cancel()
	s.spawnMu.Lock()
	s.closing = true
	s.idleIfDoneLocked()
	s.spawnMu.Unlock()
	select {
	case <-s.idle:
	case <-time.After(closeWait):
		s.logf("voice: a goroutine of the voice did not return within %v of shutdown", closeWait)
	}
}

// spawn runs f on a goroutine that Close waits for, unless Close already
// found none of them running: then f runs untracked, as the shutdown no
// longer waits.
func (s *Supervisor) spawn(f func()) {
	s.spawnMu.Lock()
	tracked := !s.idleDone
	if tracked {
		s.running++
	}
	s.spawnMu.Unlock()
	go func() {
		if tracked {
			defer s.spawned()
		}
		f()
	}()
}

// spawned counts a tracked goroutine's return.
func (s *Supervisor) spawned() {
	s.spawnMu.Lock()
	defer s.spawnMu.Unlock()
	s.running--
	s.idleIfDoneLocked()
}

// idleIfDoneLocked closes idle once Close began and no tracked goroutine
// runs. spawnMu is held.
func (s *Supervisor) idleIfDoneLocked() {
	if s.closing && s.running == 0 && !s.idleDone {
		s.idleDone = true
		close(s.idle)
	}
}

// GateClosed stops every exchange because the capture gate closed, for a pause
// or a light hold; closings is the gate's closings count after it. A wake in a
// transcript from before it is dropped.
func (s *Supervisor) GateClosed(closings int) {
	s.cfg.Tap.Reset()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closings = max(s.closings, closings)
	s.recent = nil // a delete may follow, and a pause ends the session
	s.stopLocked("capture gate closed")
}

// Stop stops every exchange, as the Jabra button does.
func (s *Supervisor) Stop(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopLocked(reason)
}

// Started plays the start sound: capture moved into recording, from any
// control. It plays with the voice off too (R13). It is no meeting's sound;
// its timing line names the session now.
func (s *Supervisor) Started() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.soundLocked(StartChime(), "start_sound", "", s.cfg.Session())
}

// RedCheckFailed plays the error sound: the light did not read back red. It
// plays with the voice off too (R13). It is no meeting's sound; its timing
// line names the session now.
func (s *Supervisor) RedCheckFailed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.soundLocked(ErrorChime(), "error_sound", "", s.cfg.Session())
}

// errorLocked plays the error sound, for a failed voice, a failed vendor or a
// Concierge that cannot reach Dispatch or Envoy (R10).
func (s *Supervisor) errorLocked(sessionID string) {
	s.soundLocked(ErrorChime(), "error_sound", sessionID, sessionID)
}

// exErrorLocked plays the error sound for ex, once: a voice that reports its
// failure and a speech that therefore did not play to its end are one fault.
func (s *Supervisor) exErrorLocked(ex *exchange, sessionID string) {
	if ex.erred {
		return
	}
	ex.erred = true
	s.errorLocked(sessionID)
}

// soundLocked plays pcm on the chime input at once, unless the Supervisor is
// closed, and reports event, naming timingSession, at its first frame. A
// sound for a meeting (sessionID) is that meeting's until the speaker has
// played its last frame: it is written and drained under the meeting's
// context (SupervisorConfig.Meeting), read at each frame, so none of it is
// written once the recorder ended the meeting, and its producer then cuts
// what is still queued of it. It is in errorSounds from now until it plays
// out: a cut of the chime input meanwhile ends it whether or not its playback
// has begun, and then it cuts nothing more, so a sound begun after that cut,
// a newer one, plays on.
func (s *Supervisor) soundLocked(pcm []byte, event, sessionID, timingSession string) {
	if s.closed {
		return
	}
	var meeting context.Context
	if s.cfg.Meeting != nil && sessionID != "" {
		meeting = s.cfg.Meeting(sessionID)
	}
	ctx := newSoundContext(s.ctx, meeting, nil)
	if s.errorSounds == nil {
		s.errorSounds = map[*soundContext]struct{}{}
	}
	s.errorSounds[ctx] = struct{}{}
	s.spawn(func() {
		defer ctx.cancel()
		pb, err := s.playChime(ctx, pcm, func(at monoclock.Stamp) { s.timing(event, timingSession, at) })
		if err == nil {
			err = pb.Drain(ctx)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		_, uncut := s.errorSounds[ctx]
		delete(s.errorSounds, ctx)
		if err != nil && uncut && ctx.Err() != nil && !s.closed {
			s.cutChimeLocked(true) // its meeting ended it: what is still queued of it plays no further
		}
	})
}

// timing reports a timing event, for the acceptance driver. Each names the
// recording session it belongs to; "" only while none has started.
func (s *Supervisor) timing(event, sessionID string, at monoclock.Stamp, kv ...any) {
	if s.cfg.Timing != nil {
		s.cfg.Timing(event, sessionID, at, kv...)
	}
}

// exTimingLocked reports a timing event of ex with its recording session's
// id. Before ex has one, as its wake heard before the session began, it holds
// the event until it does (sessionLocked). Once ex ended its session is
// settled, none included, and an event reported later names that.
func (s *Supervisor) exTimingLocked(ex *exchange, event string, at monoclock.Stamp, kv ...any) {
	s.sessionLocked(ex)
	if ex.x.SessionID == "" && !ex.ended {
		ex.unsent = append(ex.unsent, timingEvent{event: event, at: at, kv: kv})
		return
	}
	s.timing(event, ex.x.SessionID, at, kv...)
}

// sessionLocked gives ex its recording session once that session's start has
// settled, until ex ends, binds that session's meeting (bindMeetingLocked),
// and reports the timing events it held for it. Every path that binds an
// exchange to a session comes here, with one rule: an exchange that opened
// with no session takes the start after the count it read at its open
// (openSeq+1), looked up by that sequence, never the session that is current
// now, which may be a later one: the start may have ended and another begun
// before anything bound it, and its hook may come late or not at all.
func (s *Supervisor) sessionLocked(ex *exchange) {
	if ex.x.SessionID == "" && !ex.ended {
		ex.x.SessionID = s.sessionOfStart(ex.openSeq + 1)
		s.bindMeetingLocked(ex, ex.x.SessionID)
	}
	if ex.x.SessionID != "" {
		s.sendUnsentLocked(ex)
	}
}

// sendUnsentLocked reports the timing events ex held, with its session's id
// as it stands.
func (s *Supervisor) sendUnsentLocked(ex *exchange) {
	for _, e := range ex.unsent {
		s.timing(e.event, ex.x.SessionID, e.at, e.kv...)
	}
	ex.unsent = nil
}

// enabled reports voice.enabled now.
func (s *Supervisor) enabled() bool {
	return s.cfg.Enabled == nil || s.cfg.Enabled()
}

// EnabledChanged follows a settings change of voice.enabled: turned off, the
// voice stops at once (offLocked).
func (s *Supervisor) EnabledChanged() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.offLocked()
}

// offLocked reports whether the voice is turned off (R13). The first call
// that sees it off ends every exchange and sound, as a stop does, and drops
// the held answers, which stay in writing on their session's page; every
// path that could speak, sound or hand a turn asks it first.
func (s *Supervisor) offLocked() bool {
	if s.enabled() {
		s.off = false
		return false
	}
	if !s.off {
		s.off = true
		s.stopLocked("voice turned off")
		s.dropPendingLocked(func(string) bool { return true })
		s.lastTimes = nil
		s.recent = nil // the room's words from before the off go with it
	}
	return true
}

// sessionMark is the settled session now and the count of settled session
// starts, read together (SessionMark); without it, Session and 0.
func (s *Supervisor) sessionMark() (string, uint64) {
	if s.cfg.SessionMark == nil {
		return s.cfg.Session(), 0
	}
	return s.cfg.SessionMark()
}

// sessionOfStart is the id of the settled session start with sequence seq, ""
// while it has not settled or without SessionOfStart.
func (s *Supervisor) sessionOfStart(seq uint64) string {
	if s.cfg.SessionOfStart == nil {
		return ""
	}
	return s.cfg.SessionOfStart(seq)
}

// sessionNow is the recording session now (Session), "" without it.
func (s *Supervisor) sessionNow() string {
	if s.cfg.Session == nil {
		return ""
	}
	return s.cfg.Session()
}

// SessionStarted is the session manager's word that the session start with
// sequence seq settled. If it is the start the exchange under way waits for
// (seq is its openSeq plus one), the exchange takes that session at once, by
// the rule every binding follows (sessionLocked), and writes the timing lines
// it held: the acceptance driver acts on first_audio as it comes. Any other
// start's word, as a later session's arriving first, binds nothing.
func (s *Supervisor) SessionStarted(_ string, seq uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ex := s.ex; ex != nil && seq == ex.openSeq+1 {
		s.sessionLocked(ex)
	}
}

// SessionEnded drops the held answers of a session that ended, and the recent
// transcript: the Concierge keeps the answers for its page and never
// announces them in a later meeting.
func (s *Supervisor) SessionEnded(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropPendingLocked(func(id string) bool { return id == sessionID })
	s.recent = nil // the next meeting gets none of this one's words
	if ex := s.ex; ex != nil && ex.answer != nil && ex.answer.SessionID == sessionID {
		ex.answer = nil // not put back: its meeting ended
		s.endLocked(ex, true, "its session ended")
	}
}

// SessionsDeleted forgets deleted sessions: their held answers and the recent
// transcript, and ends an exchange speaking for one of them.
func (s *Supervisor) SessionsDeleted(sessionIDs []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropPendingLocked(func(id string) bool { return slices.Contains(sessionIDs, id) })
	s.recent = nil
	if ex := s.ex; ex != nil && slices.Contains(sessionIDs, ex.x.SessionID) {
		s.endLocked(ex, true, "its session was deleted")
	}
}

// SegmentsDeleted forgets the recent transcript, which may hold the deleted
// words, after a segment delete or cut in sessionID.
func (s *Supervisor) SegmentsDeleted(string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recent = nil
}

// dropPendingLocked drops the held answers and raised hands of the meetings
// that of names; a hand's agent is told it was withdrawn. The held answers of
// those meetings that the Concierge took are forgotten too, and one it speaks
// now never goes back on the floor.
func (s *Supervisor) dropPendingLocked(of func(sessionID string) bool) {
	s.pending = slices.DeleteFunc(s.pending, func(p *pendingAnswer) bool {
		if !of(p.SessionID) {
			return false
		}
		s.handDoneLocked(p, HandWithdrawn)
		return true
	})
	maps.DeleteFunc(s.taken, func(_, sessionID string) bool { return of(sessionID) })
	if ex := s.ex; ex != nil {
		ex.held = slices.DeleteFunc(ex.held, func(h *heldSpeech) bool { return of(h.sessionID) })
	}
	s.showWaitingLocked()
}

// waitingLocked reports whether something waits for a person: a held answer
// or a raised hand waits for "Wispr, go ahead", or a held answer to speak by
// itself. Nothing waits once the Supervisor closed.
func (s *Supervisor) waitingLocked() bool {
	return !s.closed && len(s.pending) > 0
}

// showWaitingLocked tells the waiting light On or Off when waitingLocked
// changed, and cuts a notification sound none of whose answers or hands is
// left (endOrphanSoundsLocked). Every change of what waits calls it.
func (s *Supervisor) showWaitingLocked() {
	s.endOrphanSoundsLocked()
	waiting := s.waitingLocked()
	if waiting == s.lit {
		return
	}
	s.lit = waiting
	switch light := s.cfg.WaitingLight; {
	case light == nil:
	case waiting:
		light.On()
	default:
		light.Off()
	}
}

// endOrphanSoundsLocked cuts the chime input once the notification sound
// under way, being made or still playing from the speaker, has no owner
// left: its answers were dropped, its hands came down, or their memberships
// ended. Its owners alone own it, so it does not begin, or plays no further,
// after the last of them is gone. Its producer reads its hands' memberships
// at each frame itself (soundContext); this cuts what it already queued.
func (s *Supervisor) endOrphanSoundsLocked() {
	if s.chimeCancel != nil && !s.ownedLocked(s.chimeOwners) {
		s.cutChimeLocked(true)
	}
}

// ownedLocked reports whether any of owners still waits: a held answer, or a
// raised hand whose membership is live.
func (s *Supervisor) ownedLocked(owners []*pendingAnswer) bool {
	return slices.ContainsFunc(owners, func(p *pendingAnswer) bool {
		return slices.Contains(s.pending, p) && (p.hand == nil || p.hand.Context == nil || p.hand.Context.Err() == nil)
	})
}

// cutChimeLocked cuts the chime input: the notification sound under way,
// being made or still playing from the speaker, with whatever else plays
// there. With rearm, each of its owners still waiting sounds again at the
// next gap: a notification counts as given only once it played out.
func (s *Supervisor) cutChimeLocked(rearm bool) {
	if s.chimeCancel != nil {
		s.chimeCancel() // even one whose playback has not begun
		for _, p := range s.chimeOwners {
			if rearm && slices.Contains(s.pending, p) {
				p.chimed = false
			}
		}
		s.chimeCancel, s.chimeCtx, s.chimeOwners, s.chimeDraining = nil, nil, nil, false
	}
	s.cancelChimeLocked()
}

// cancelChimeLocked cancels the chime input, every playback begun on it, and
// every error sound scheduled for it, begun or not (errorSounds).
func (s *Supervisor) cancelChimeLocked() {
	for c := range s.errorSounds {
		c.cancel()
	}
	clear(s.errorSounds)
	s.cfg.Speaker.Cancel(audio.InputChime)
}

// dropEndedLocked drops the held answers of every session but the one
// recording now: their meeting ended, so they are never spoken, and they stay
// on their session's page. SessionEnded drops them too; this closes the window
// in which an answer is handed over just as its session ends.
func (s *Supervisor) dropEndedLocked() {
	if len(s.pending) == 0 {
		return
	}
	current := s.cfg.Session()
	s.dropPendingLocked(func(id string) bool { return id != current })
}

// WithFloor waits until no exchange holds the floor, then runs start, which
// begins other speech (POST /api/tts/speak) on the voice input, while no
// exchange can take the floor: an exchange that takes it afterwards cuts that
// speech, and none can take it in between. start runs under the Supervisor's
// lock, so it must only begin the playback.
func (s *Supervisor) WithFloor(ctx context.Context, start func()) error {
	for {
		s.mu.Lock()
		if s.ex == nil {
			start()
			s.mu.Unlock()
			return nil
		}
		free := s.floor
		s.mu.Unlock()
		select {
		case <-free:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// OnUtteranceEnd takes Deepgram's UtteranceEnd as the end of the asker's
// turn, as SpeechFinal is: for a voice that drives its own turn, the room's
// next words begin the next turn (uttered). lastWordEnd is when the last
// word of the utterance it ends was captured to have ended (its
// last_word_end), zero when that cannot be timed. at is when it reached the
// unit, on both clocks.
func (s *Supervisor) OnUtteranceEnd(closings int, gateOpen bool, lastWordEnd time.Time, at monoclock.Stamp) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || !gateOpen || closings < s.closings || s.offLocked() {
		return
	}
	if ex := s.ex; ex != nil && !ex.answering && s.turnOf(ex) != "" {
		// It ends only the utterance whose last word ended at lastWordEnd:
		// a turn a word of which began later goes on, and one that cannot
		// be placed may be an earlier utterance's (Main, after Sol's fourth
		// review of #191). A late one cut "okay, ABC-12 can wait" in two
		// after Wispr asked the room a question, and "can wait" was read as
		// a question.
		if !ex.endsTurn(lastWordEnd) {
			return
		}
		if ex.drives {
			ex.uttered = true
			return
		}
		s.handTurnLocked(ex, turnSignal{kind: signalUtteranceEnd, at: at})
	}
}

// endsTurn reports whether an endpoint of an utterance whose last word ended
// at end, by capture, ends ex's turn now heard: no word of the turn began
// after it (heardTo). An endpoint that cannot be placed (zero) ends none.
func (ex *exchange) endsTurn(end time.Time) bool {
	return !end.IsZero() && !ex.heardTo.After(end)
}

// sameResult is how far apart, by capture, two results' first words may
// start and still be taken for one result of Deepgram's, when a result
// carries no start of its own (Transcript.From): an interim and the final
// that replaces it share the result's start, but their first words can move
// (Sol's twenty-eighth review of #191), so first words stand in for it only
// where nothing else does.
const sameResult = time.Millisecond

// startKind says what a result's start (Transcript.startOf) is.
type startKind uint8

const (
	startNone    startKind = iota // untimed
	startExact                    // the result's own start, timed exactly
	startClamped                  // the result's own start, older than the capture clock's history: the latest it can be
	startWord                     // no result start: its first word's
)

// startOf is when t's result began, by capture: its own start (From), or
// else its first word's capture time, and which it is.
func (t *Transcript) startOf() (time.Time, startKind) {
	switch {
	case !t.From.IsZero() && t.FromExact:
		return t.From, startExact
	case !t.From.IsZero():
		return t.From, startClamped
	case len(t.Words) > 0 && !t.Words[0].At.IsZero():
		return t.Words[0].At, startWord
	}
	return time.Time{}, startNone
}

// supersedes reports whether t, a final, replaces the words now pending in
// ex's turn: the pending interim, when t is the same result, even if it is
// shorter, as a correction that drops words is ("Wispr, send these notes"
// finalized as "Whisper. No. Wait,"); else, as endpoints are placed, when no
// word of the turn began after t ended (endsTurn). Results are the same when
// their starts are equal and both exact, or, with no result start, when
// their first words start within sameResult. A start the capture clock had
// to clamp (FromExact false) names no result: every point older than its
// history has the same one (Sol's twenty-ninth review of #191), so such a
// final is placed by endsTurn alone. A final that ended before the pending
// words began is older, sent late, and replaces nothing. Untimed results,
// whose words carry no capture time, are placed by arrival, as before (Sol's
// twenty-seventh and twenty-eighth reviews).
func (ex *exchange) supersedes(t *Transcript) bool {
	if ex.interim != "" {
		switch from, kind := t.startOf(); {
		case kind == startExact && ex.interimKind == startExact && from.Equal(ex.interimFrom):
			return true
		case kind == startWord && ex.interimKind == startWord && from.Sub(ex.interimFrom).Abs() <= sameResult:
			return true
		}
	}
	return ex.endsTurn(t.endsAt())
}

// olderThanInterim reports whether t ended at or before the pending interim
// began, by capture: a call that Deepgram sent after the interim of words said
// later ("Wispr, check the budget", then "Can you send these notes?"). An
// untimed interim is placed by nothing, so no call is older than it.
func (ex *exchange) olderThanInterim(t *Transcript) bool {
	return ex.interim != "" && !ex.interimFrom.IsZero() && !t.endsAt().After(ex.interimFrom)
}

// calledBefore reports whether t's call was said before the call ex now
// answers, by capture: another, older call, not this call's own result.
func (ex *exchange) calledBefore(t *Transcript, m transcript.Match) bool {
	said := wakeSaidAt(t, m)
	return !said.IsZero() && !ex.wakeSaid.IsZero() && said.Before(ex.wakeSaid)
}

// OnTranscript reads one Deepgram result: the wake phrase, the asker's turn,
// commands, and barge-in. It first takes in the speaker's queued speech
// events: the result is read against every speech the speaker has had.
func (s *Supervisor) OnTranscript(t *Transcript) {
	s.cfg.Speaker.FlushSpeech()
	s.mu.Lock()
	s.onTranscriptLocked(t)
	heard, segments := s.heard, s.segments
	s.heard, s.segments = nil, nil
	s.mu.Unlock()
	// The Concierge's Heard takes its own lock: never under the Supervisor's,
	// so a stop never waits on it. One reader calls OnTranscript, so the calls
	// keep their order.
	for i := range heard {
		s.cfg.Concierge.Heard(heard[i].ctx, &heard[i].x, heard[i].words)
	}
	for i := range segments {
		s.cfg.Segment(&segments[i])
	}
}

func (s *Supervisor) onTranscriptLocked(t *Transcript) {
	// A Finalize reply, a result that arrived while the gate was closed, or one
	// from before the latest closing is about audio from before a stop.
	if s.closed || t.FromFinalize || !t.GateOpen || t.Closings < s.closings || strings.TrimSpace(t.Text) == "" {
		return
	}
	// With the voice off, nothing reads the transcript for it (R13), and the
	// first result heard with it off stops what still runs.
	if s.offLocked() {
		return
	}
	now := time.Now()
	s.lastHeard = now
	own := s.ownLocked(t.Words, t.saidBy())
	if !own {
		s.lastRoomWord = now
	}
	if t.IsFinal && !own {
		s.keepRecentLocked(t, now)
		s.segmentLocked(t)
	}

	if m, ok := s.wake.Find(t.Text); ok {
		cmd := transcript.CommandOf(m.Rest)
		if cmd == transcript.Stop {
			// Always, even over Wispr's own words.
			s.stopLocked("Wispr, stop")
			return
		}
		if own {
			return
		}
		ex := s.ex
		if cmd == transcript.GoAhead && (ex == nil || ex.answer == nil) && !s.invitableLocked() {
			// Nothing to invite (dispatch://INFRA-6916). Words that ask for
			// more ("Wispr, go ahead and summarize ABC-12?") are a call like
			// any other, the Concierge's on voice A, as the same words split
			// across two results are; in a driving voice's exchange every
			// go-ahead is the vendor's to hear. An interim that asks nothing
			// yet does nothing: its final decides, so it reads nothing ahead
			// and hands no turn (Sol's review of #217). A final bare
			// go-ahead on voice A stays the command, which ends the call as
			// before.
			var projects []string
			if s.cfg.ProjectKeys != nil {
				projects = s.cfg.ProjectKeys()
			}
			switch {
			case ex != nil && ex.drives, transcript.GoAheadAsks(m.Rest, projects):
				cmd = transcript.Ask
			case !t.IsFinal:
				if ex != nil && !ex.answering && ex.sameCall(t, m) && !ex.stale(t) {
					// It replaces what this call's earlier interim said ("Wispr,
					// go", or a request it took back) with nothing yet, so no
					// timer hands those words over (Sol's second review of
					// #217). A late result of the call already answered owns
					// no turn now, and leaves the follow-up's alone (its third).
					s.turnLocked(ex, t, "")
				}
				return
			}
		}
		same := ex != nil && ex.answer == nil && ex.sameCall(t, m)
		switch {
		case cmd == transcript.GoAhead:
			s.goAheadCommandLocked(ex, transcript.IssueKeys(m.Rest), t.At)
		case cmd == transcript.HandsUp:
			if !t.IsFinal {
				return // once, on the final: it says the hands up
			}
			if ex != nil && ex.answer != nil && ex.answer.line {
				return // already said
			}
			if ex != nil {
				// The wake its own interim opened, or any other exchange: a
				// new call ends it.
				s.endLocked(ex, true, "Wispr, who has a hand up")
			}
			s.handsUpLocked(s.cfg.Session(), t.At)
		case cmd == transcript.NeverMind:
			if !t.IsFinal {
				return // once, on the final: it cancels a question
			}
			if ex != nil && ex.answer == nil {
				// The question it cancels leaves the room's recent words,
				// as a take-back's does (Sol's eleventh review of #191).
				s.neverMindTurnLocked(ex)
				ex.endedAs = OutcomeNeverMind
				s.endLocked(ex, true, "Wispr, never mind")
			}
			s.neverMindLocked(s.cfg.Session())
		case same && !ex.answering:
			if ex.drives {
				// The wake is the call this exchange already took: a turn
				// these words begin after the voice spoke does not follow it.
				s.driverHeardLocked(ex, t, m.Rest)
			} else if !ex.stale(t) { // else the answered call, sent late
				s.turnLocked(ex, t, m.Rest)
			}
			s.bargeInLocked(ex, t, now)
		case same:
			// More of the utterance the exchange already answers, and maybe
			// words said over its answer.
			s.bargeInLocked(ex, t, now)
		case ex != nil && !ex.answering && ex.answer == nil:
			// "Wispr." then "Wispr, what …", or a call in the follow-up
			// window: the same exchange. Said while a driving voice played,
			// it is a barge-in with new words. Said before the driving voice
			// spoke, it is the turn the voice answers, which Deepgram sent
			// late; once a later turn has begun, or if it was said before that
			// turn began, it is nothing. A call closes the follow-up window
			// (R10) when it is read at once, or was said over the voice and
			// read once it went quiet; the call the voice answers, sent late,
			// leaves the window.
			stale := ex.stale(t)
			if stale && (!ex.newTurn || !ex.ofTurn(t)) {
				s.bargeInLocked(ex, t, now)
				break
			}
			older := ex.olderThanInterim(t)
			if older && ex.calledBefore(t, m) {
				// Another call, said before the call the exchange now hears
				// and sent after that call's interim ("Wispr, what is the
				// budget?" at 2 s, after "Wispr, can you send these notes?"
				// at 10 s): it stands apart. The later call is the turn, and
				// the older call's words are the room's history only (Sol's
				// twenty-eighth review of #191).
				s.bargeInLocked(ex, t, now)
				break
			}
			// A call that ended at or before the pending interim began, the
			// call of words heard first ("Wispr, send these notes to Raj."
			// sent after its continuation "and to Lee."), resets nothing:
			// its words join the turn as the final they are, before the
			// interim (Sol's twenty-seventh review of #191). It is a call all
			// the same, so the turn is by name and no follow-up's (Sol's
			// twenty-eighth).
			if !older {
				if from, ok := ex.answeredUnheard(t); stale && ok {
					ex.turnFrom = from // the voice answered this call before its result came
				}
				ex.turn, ex.interim, ex.turnFinal, ex.uttered, ex.heardTo, ex.reply = nil, "", false, false, time.Time{}, nil
			}
			ex.wakeStart, ex.wakeSaid = wakeStart(t, m), wakeSaidAt(t, m)
			ex.followUpTurn, ex.turnByName = false, true // a call, with the wake phrase
			// A call ends the misheard-name hold: it addresses Wispr by name,
			// so its continuation ("Wispr, send these notes", "to Raj.") is
			// its turn without the hold's question gate, and the hold's
			// expiry, if already queued, ends nothing (Sol's twenty-fourth
			// review of #191).
			s.endHoldLocked(ex)
			if !stale && !older {
				ex.x.Turn++ // a new call; a late result keeps the turn it completes
				s.roomChangedLocked(ex)
			}
			cut := false
			if ex.drives {
				s.touchLocked(ex)
				if !stale || !ex.playedFrom.IsZero() && t.heardAt(wakeWord(t, m)).After(ex.playedFrom) {
					s.disarmFollowUpLocked(ex)
				}
				if !stale {
					ex.newTurn, ex.turnFrom = false, ex.turnEnd
					if cut = s.voiceSpeaking && s.speechEx == ex && ex.talksOver(t.heardAt(wakeWord(t, m))); cut {
						s.logf("voice: barge-in with a call")
						s.cutDriverLocked(ex)
					}
				}
			}
			s.turnLocked(ex, t, m.Rest)
			if !cut {
				s.bargeInLocked(ex, t, now)
			}
		case ex != nil && !ex.playedFrom.IsZero() && !t.heardAt(wakeWord(t, m)).After(ex.playedFrom):
			// A call said before the exchange's voice first played, which
			// Deepgram sent late, is no new call over its answer: it is the
			// call the voice answers, its final moved, or one said with it.
			s.bargeInLocked(ex, t, now)
		default:
			if ex != nil {
				s.endLocked(ex, true, "a new call")
			}
			s.startLocked(t, m)
		}
		return
	}
	if own {
		return
	}
	ex := s.ex
	if ex == nil {
		return
	}
	s.touchLocked(ex)
	if t.IsFinal && ex.answer == nil && s.wake.Thanks(t.Text) {
		s.endLocked(ex, true, "thanks")
		return
	}
	if ex.answer == nil && !ex.answering && !ex.misheardHold && ex.turnByName && s.turnOf(ex) == "" &&
		(ex.wakeSaid.IsZero() || t.saidAfter(ex.wakeSaid)) && !transcript.Quoted(t.Text) &&
		transcript.CommandOf(t.Text) == transcript.GoAhead && s.invitableLocked() {
		// "Whisper." and then "Go ahead." in a result of its own, while an
		// answer or a hand waits: the call has said nothing yet, so these
		// words are its command, as if one result held both
		// (dispatch://INFRA-6916). With nothing waiting they are the call's
		// request ("Go ahead and summarize ABC-12?"); after a name the final
		// took back (the misheard-name hold), in a quotation ("“Go ahead.”
		// is what she said."), or said before the name (a late result of
		// earlier speech) they are no call at all (Sol's second and third
		// reviews of #216). A wake with no capture time checks none.
		s.goAheadCommandLocked(ex, transcript.IssueKeys(t.Text), t.At)
		return
	}
	if ex.answer == nil && !ex.answering && !ex.drives && s.nameAt(t.Words, ex.wakeStart) {
		// The result still hears the name where the interim wake heard it, but
		// not as a call ("Whisper networks are a problem.", "Whisper. No. Oh,
		// yeah,"): not the asker's turn, so nothing of it is read for or
		// handed over. A final that dropped the name keeps the call:
		// Deepgram's live finals sometimes do. On the final, the chime has
		// played, and a person who says the name, hesitates and then asks
		// asks in the next finals, maybe as another of Deepgram's speaker
		// numbers (the office, 2026-11-27, dispatch://INFRA-4592): the
		// exchange waits TurnWait for them, the wait it gives any asker after
		// a wake for a first word, and ends as misheard only if none asks.
		if !t.IsFinal || !ex.supersedes(t) {
			// An interim, or a final older than the words now pending: a
			// late final of an earlier utterance ("Whisper networks are a
			// problem." after the call "Wispr." and the interim "Can you
			// send these notes?") replaces none of them, so it withdraws
			// nothing and holds nothing (Sol's twenty-sixth review of #191).
			// A final that starts where the pending interim started replaces
			// it, even when it is shorter (supersedes; Sol's twenty-seventh).
			return
		}
		if ex.interim != "" {
			// The final replaces the interim it was heard from ("Wispr,
			// send these notes" became "Whisper networks are a problem."):
			// those words were never said, so they are no turn's, and no
			// endpoint or timer may hand them over (Sol's twenty-fifth
			// review of #191).
			ex.interim = ""
			if ex.handedTurn != ex.x.Turn+1 {
				ex.x.AskerTurn, ex.x.Finals = s.turnOf(ex), finalsOf(ex)
			}
			s.roomChangedLocked(ex)
		}
		if !ex.misheardHold {
			ex.misheardHold = true
			ex.holdGen++
			if ex.timer != nil {
				ex.timer.Stop()
			}
			gen := ex.holdGen
			ex.timer = time.AfterFunc(s.cfg.TurnWait, func() { s.holdExpired(ex, gen) })
		}
		return
	}
	if ex.drives && ex.answer == nil {
		s.driverHeardLocked(ex, t, t.Text)
	}
	if !ex.answering && !ex.drives {
		if ex.misheardHold {
			// After a misheard wake, only a final that asks addresses Wispr;
			// talk that asks nothing, and every interim, is not the asker's.
			if !t.IsFinal || !s.asks(t.Text) {
				return
			}
			s.endHoldLocked(ex)
		}
		if !ex.stale(t) { // else a late result of a turn answered already
			s.turnLocked(ex, t, t.Text)
		}
		return
	}
	if s.continuesLocked(ex, t) {
		// The asker goes on across a pause while the answer has said only
		// its acknowledgement: the request is not whole yet.
		s.reopenTurnLocked(ex)
		s.turnLocked(ex, t, t.Text)
		return
	}
	s.bargeInLocked(ex, t, now)
}

// driverHeardLocked takes words, of t, into the turn of ex, whose voice
// drives its own turn. A person spoke: the follow-up window holds for the
// vendor's answer, and after the voice spoke, the words are the asker's next
// turn, a follow-up when the window was open (R10). A result whose words were
// all said before the voice spoke after the turn it answers (stale) is that
// turn's, which Deepgram sent late, if a word of it was said after that turn
// began (ofTurn): it completes that turn, begins no new one, and the window
// stays. When the voice answered a turn before any result of it came, in one
// speech or several, that turn's late result begins it (answeredUnheard), as
// main begins a new turn, and the turn heard before is dropped. Once a later
// turn has begun, or if it is an earlier turn's, it is nothing. A turn begun
// here, after the voice spoke, does not follow the wake phrase (turnByName):
// a wake in its result is the call the exchange already took, and a new call
// begins its turn where the wake is read.
func (s *Supervisor) driverHeardLocked(ex *exchange, t *Transcript, words string) {
	if !ex.stale(t) {
		if ex.newTurn || ex.uttered {
			if ex.newTurn {
				ex.reply = nil // the voice spoke: a new reply begins
			}
			ex.newTurn, ex.turnFrom = false, ex.turnEnd
			ex.turn, ex.interim, ex.turnFinal, ex.uttered, ex.heardTo = nil, "", false, false, time.Time{}
			s.voiceAskExpiredLocked(ex)
			ex.turnInWindow = ex.followUpTimer != nil
			ex.followUpTurn, ex.turnByName = ex.turnInWindow && !ex.askedBack, false
			ex.x.Turn++
			s.roomChangedLocked(ex) // the request's current turn moved (Exchange.Claim)
		}
		s.disarmFollowUpLocked(ex)
		s.turnLocked(ex, t, words)
		return
	}
	if !ex.newTurn {
		return
	}
	if from, ok := ex.answeredUnheard(t); ok {
		// The voice's speeches since answer it: the room's next words are
		// still a new turn.
		ex.turnFrom = from
		ex.turn, ex.interim, ex.turnFinal, ex.uttered, ex.heardTo, ex.reply = nil, "", false, false, time.Time{}, nil
		s.voiceAskExpiredLocked(ex)
		ex.turnInWindow = ex.followUpTimer != nil
		ex.followUpTurn, ex.turnByName = ex.turnInWindow && !ex.askedBack, false
		ex.x.Turn++
		s.roomChangedLocked(ex)
		s.turnLocked(ex, t, words)
	} else if ex.ofTurn(t) {
		s.turnLocked(ex, t, words)
	}
}

// bargeInLocked stops ex's voice when t's words talk over its speech
// (bargesIn), with the last such word of the final before t: a voice that
// drives its own turn stays open to hear the interruption; any other voice's
// exchange ends. It keeps that last word also while the voice is silent, as
// in a pause between two of its speeches: a word said while it played pairs
// with the next one said over it, whenever its result came. It stops the
// voice only while its speech plays: a talk-over recognized once the voice
// has gone quiet stops nothing.
func (s *Supervisor) bargeInLocked(ex *exchange, t *Transcript, now time.Time) {
	cut, last := bargesIn(t, s.ownSetLocked(t.saidBy()), ex, ex.overLast)
	if t.IsFinal && last != nil {
		ex.overLast = last
	}
	if !cut || !s.voiceSpeaking || s.speechEx != ex {
		return // or other speech plays, or the voice that was talked over is quiet
	}
	s.logf("voice: barge-in")
	if !ex.drives {
		if s.continuableLocked(ex) && goesOn(ex, t) {
			// The asker talks over the acknowledgement alone: the request
			// goes on, and the acknowledgement stops with its answer.
			s.reopenTurnLocked(ex)
			s.turnLocked(ex, t, t.Text)
			return
		}
		s.endLocked(ex, true, "barge-in")
		return
	}
	s.cutDriverLocked(ex)
}

// stale reports whether t is a late result of a turn ex's voice answered,
// which Deepgram sent late: for a voice that drives its turn, every word of
// it was said before the voice spoke after that turn began (turnEnd); for
// another voice, in the follow-up window after its answer, every word was
// said before the voice first spoke after the turn was handed over
// (answerFrom).
func (ex *exchange) stale(t *Transcript) bool {
	if !ex.drives {
		return ex.followUp && !ex.answering && !ex.answerFrom.IsZero() && !t.saidAfter(ex.answerFrom)
	}
	return !ex.turnEnd.IsZero() && !t.saidAfter(ex.turnEnd)
}

// ofTurn reports whether t, a stale result, is the turn ex's driving voice
// answers: a word of it was said after that turn began (turnFrom). The
// original question's late final, read once a follow-up has begun and the
// voice answers it, is not.
func (ex *exchange) ofTurn(t *Transcript) bool {
	return t.saidAfter(ex.turnFrom)
}

// answeredUnheard reports whether t, a stale result, is of a turn ex's
// driving voice answered before any result of it came, and when that turn
// began: a word of t was said after a speech that began after the turn now
// heard began (turnFrom), as when the voice answered a follow-up, in one
// speech or several, from its own audio of the room. The turn began with
// the latest such speech, the one the room's words came after.
func (ex *exchange) answeredUnheard(t *Transcript) (time.Time, bool) {
	for i := len(ex.starts) - 1; i >= 0; i-- {
		s := ex.starts[i]
		if !s.After(ex.turnFrom) {
			break
		}
		if t.saidAfter(s) {
			return s, true
		}
	}
	return time.Time{}, false
}

// neverMindLocked answers "Wispr, never mind" (R7): the Concierge cancels the
// session's newest working question; with none, the session's newest held
// answer by arrival is dropped, and nothing of it plays. A raised hand is no
// answer: never mind leaves it up; only its agent, its expiry or its meeting
// takes it down. Never minds decide one after another, each once the
// Concierge answered it, so two in a row cancel and drop as if each waited
// for the last. The answer a never mind drops is the newest of those held
// when it was said that no "Wispr, go ahead" picked since: the later word
// wins. The Concierge cancels only a question asked before it was said.
// While a never mind waits, no answer sounds or speaks by itself (offer): an
// answer sound already chosen, being made or still in the speaker's queue,
// is cut when it is said, and sounds again for its answers still waiting
// once the never mind is decided. When its Concierge call fails, the answer
// it would have dropped waits for "Wispr, go ahead". One still queued when
// the Supervisor closes asks nothing.
func (s *Supervisor) neverMindLocked(sessionID string) {
	s.commands++
	// The questions asked by now, which orders this never mind among them
	// whatever the wall clock does.
	said, asked := s.commands, s.cfg.Concierge.QuestionsAsked()
	var candidates []*pendingAnswer
	for _, p := range s.pending {
		if p.SessionID == sessionID && p.hand == nil {
			candidates = append(candidates, p)
		}
	}
	s.neverMinds++
	if s.answerSoundLocked() {
		s.cutChimeLocked(true)
	}
	before, done := s.lastNeverMind, make(chan struct{})
	s.lastNeverMind = done
	s.spawn(func() {
		defer close(done)
		if before != nil {
			<-before
		}
		cancelled, err := false, s.ctx.Err()
		if err == nil {
			ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
			cancelled, err = s.cfg.Concierge.NeverMind(ctx, sessionID, asked)
			cancel()
			if err != nil {
				s.logf("voice: cancel the newest question: %v", err)
			}
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.neverMinds--
		var held *pendingAnswer
		for _, p := range candidates {
			if p.takenAt < said && slices.Contains(s.pending, p) && (held == nil || p.arrived > held.arrived) {
				held = p
			}
		}
		switch {
		case held == nil || cancelled:
		case err != nil:
			held.needsInvite = true
		default:
			s.pending = slices.DeleteFunc(s.pending, func(p *pendingAnswer) bool { return p == held })
			s.logf("voice: never mind dropped a held answer (task %s)", held.TaskID)
			s.showWaitingLocked() // cuts an answer sound left with no answer
			// The ledger keeps when the room dropped it (Concierge.Dropped).
			id := held.TaskID
			s.spawn(func() { s.dropped(id) })
		}
	})
}

// answerSoundLocked reports whether the sound under way, being made or still
// playing from the speaker, is an answer sound.
func (s *Supervisor) answerSoundLocked() bool {
	return s.chimeCancel != nil && !s.chimeHands
}

// cutDriverLocked stops the speech of ex's voice, which drives its own turn,
// at once, and keeps it open: its vendor hears the interruption and answers
// it. Nothing said before the cut talks over its speech after it.
func (s *Supervisor) cutDriverLocked(ex *exchange) {
	ex.cutSpeech = true
	ex.cutLocked(time.Now())
	s.settleQuestionsLocked(ex, OutcomeStopped, answered) // the answers it cuts; an Answer still running goes on
	// The held answers the voice was given take R11's rule as a stop's do;
	// one an Answer still running says goes to the voice after the cut.
	ex.held = slices.DeleteFunc(ex.held, func(h *heldSpeech) bool {
		if h.given.IsZero() {
			return false
		}
		s.settleHeldLocked(h, true)
		return true
	})
	s.cfg.Speaker.Cancel(audio.InputVoice)
	if sess := ex.session; sess != nil {
		s.spawn(sess.Interrupt)
	}
}

// span is a stretch in which an exchange's voice played: from its first
// audio to its last, which is zero while it plays.
type span struct{ from, to time.Time }

// playLocked follows e, a speech of ex's voice: a start opens a span, an end
// closes it. A cancelled end is no new cut: every Cancel of the voice is the
// Supervisor's own, which records its cut when it makes it (cutDriverLocked),
// while the speaker reports the end only once its mixer takes the Cancel in,
// which can be after a later line was called.
func (ex *exchange) playLocked(e *audio.SpeechEvent) {
	if e.Started {
		if ex.playedFrom.IsZero() {
			ex.playedFrom = e.At
		}
		if ex.answerPending {
			ex.answerFrom, ex.answerPending = e.At, false
		}
		ex.played = append(ex.played, span{from: e.At})
		return
	}
	if n := len(ex.played); n > 0 && ex.played[n-1].to.IsZero() {
		ex.played[n-1].to = e.At
	}
}

// cutLocked marks at as a cut of ex's voice: its spans up to then are over.
func (ex *exchange) cutLocked(at time.Time) {
	if at.After(ex.cutAt) {
		ex.cutAt = at
	}
	ex.played = ex.played[:0]
}

// talksOver reports whether a word said at at talked over ex's voice: it
// was said while the voice played, after its latest cut. A word said while
// the voice was silent, as between two of its answers, talks over nothing.
func (ex *exchange) talksOver(at time.Time) bool {
	if !at.After(ex.cutAt) {
		return false
	}
	for _, sp := range ex.played {
		if at.After(sp.from) && (sp.to.IsZero() || !at.After(sp.to)) {
			return true
		}
	}
	return false
}

// spanBefore returns the last span of ex's voice that began before at: the
// speech a word said at at was heard in, or heard just after.
func (ex *exchange) spanBefore(at time.Time) (span, bool) {
	for i := len(ex.played) - 1; i >= 0; i-- {
		if at.After(ex.played[i].from) {
			return ex.played[i], true
		}
	}
	return span{}, false
}

// startLocked opens an exchange on a wake: the wake chime, the voice, and a
// tap of room audio from the wake word on. A notification sound gives way to
// the wake first, and sounds again after it, whether or not the exchange then
// starts: a wake with the light not red starts none, and one whose voice
// cannot be built plays the error sound, which must not play over it.
func (s *Supervisor) startLocked(t *Transcript, m transcript.Match) {
	s.cutChimeLocked(true)
	if !s.cfg.Red() {
		return
	}
	voice, err := s.cfg.Voice()
	if err != nil || voice == nil {
		if err == nil {
			err = errors.New("no voice")
		}
		s.logf("voice: no voice for a call: %v", err)
		s.errorLocked(s.cfg.Session())
		return
	}
	ctx := newExchangeContext(s.ctx)
	// The session now and the count of settled starts, read together: with no
	// session, the exchange's is the start after that count (sessionLocked).
	sessionID, starts := s.sessionMark()
	ex := &exchange{ctx: ctx, cancel: ctx.cancel, authority: ctx, opened: make(chan struct{}), wakeStart: wakeStart(t, m), wakeSaid: wakeSaidAt(t, m), wakeAt: t.At, openSeq: starts, notified: map[string]bool{}, times: &exchangeTimes{wakeAt: t.At}, turnByName: true}
	s.capExchange(ex)
	if d, ok := voice.(TurnDriver); ok && d.DrivesTurn() {
		ex.drives = true
	}
	if named, ok := voice.(NamedEngine); ok {
		ex.engine = named.Engine()
	}
	ex.dropsAtOpen = s.cfg.Tap.Dropped()
	s.takeFloorLocked(ex)
	s.lastTimes = ex.times
	// Before its session's start settles there is none: the exchange takes
	// the start after the count it read, and that session's meeting, once it
	// settles (sessionLocked).
	s.bindMeetingLocked(ex, sessionID)
	ex.x = Exchange{
		SessionID: sessionID,
		WakeAt:    t.At,
		AskerTurn: strings.TrimSpace(m.Rest),
		Recent:    s.recentLocked(),
		Tap:       s.tapFor(voice, wakeLag(t, m)),
		Out:       exchangeOutput{s: s, ex: ex},
	}
	s.hookLocked(ex, ex.drives)
	s.exTimingLocked(ex, "wake_heard", monoclock.Stamp{Wall: t.At, Mono: t.Mono})
	s.noteLocked(ex, EventWakeHeard, sessionID)
	s.turnLocked(ex, t, m.Rest)
	x := s.modelViewLocked(ex, &ex.x)
	s.spawn(func() { s.open(ex, voice, &x, true) })
}

// bindMeetingLocked binds ex to the meeting of recording session sessionID
// (SupervisorConfig.Meeting): ex's context is done the moment the recorder
// ends that meeting, read at each check (exchangeContext), so Open, Say, a
// Write waiting for room and Drain stop then, with no lock and no session-
// ended hook. Once the meeting ended, a callback ends ex's state under s.mu;
// it authorises nothing. An exchange with no session yet binds none: the
// meeting of no session is ended from the start, and an exchange that opened
// with none takes its session's meeting once that start settles
// (sessionLocked).
func (s *Supervisor) bindMeetingLocked(ex *exchange, sessionID string) {
	if s.cfg.Meeting == nil || sessionID == "" || ex.authority == nil {
		return
	}
	meeting := s.cfg.Meeting(sessionID)
	ex.authority.bind(meeting)
	// The callback stays until ex ends (endLocked), not until ex's context
	// is done: the meeting's end makes that context done too, and a stop run
	// then could come before the callback, so the meeting's end would not
	// end ex.
	ex.unbindMeeting = context.AfterFunc(meeting, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.ex == ex && !ex.ended {
			s.endLocked(ex, true, "its meeting ended")
		}
	})
}

// exchangeContext is an exchange's context: done when the exchange is (its
// exchangeMax, or an end), and, once bound to its recording session's meeting
// (bindMeetingLocked), the moment the recorder ends that meeting. Its Err
// reads the meeting at each check, so the recorder's end stops any check at
// that very moment, before a callback runs; Done closes once either is done.
type exchangeContext struct {
	context.Context // the exchange's own: its Done, Value and Deadline
	cancel          context.CancelFunc
	meeting         atomic.Pointer[meetingRef]
}

// meetingRef holds a bound meeting context.
type meetingRef struct{ ctx context.Context }

func newExchangeContext(parent context.Context) *exchangeContext {
	ctx, cancel := context.WithTimeout(parent, exchangeMax)
	return &exchangeContext{Context: ctx, cancel: cancel}
}

// bind ties the context to meeting: done once it is.
func (c *exchangeContext) bind(meeting context.Context) {
	c.meeting.Store(&meetingRef{ctx: meeting})
	stop := context.AfterFunc(meeting, c.cancel)
	context.AfterFunc(c.Context, func() { stop() })
}

func (c *exchangeContext) Err() error {
	if err := c.Context.Err(); err != nil {
		return err
	}
	if m := c.meeting.Load(); m != nil && m.ctx.Err() != nil {
		c.cancel()
		return context.Canceled
	}
	return nil
}

// open opens ex's voice and, for a wake, plays the wake chime alongside.
func (s *Supervisor) open(ex *exchange, voice Voice, x *Exchange, chime bool) {
	if chime {
		s.spawn(func() {
			_, _ = s.playChime(ex.ctx, WakeChime(), func(at monoclock.Stamp) {
				s.mu.Lock()
				defer s.mu.Unlock()
				s.exTimingLocked(ex, "wake_chime_queued", at)
			})
		})
	}
	sess, err := voice.Open(ex.ctx, x)
	s.mu.Lock()
	defer s.mu.Unlock()
	defer close(ex.opened)
	if err != nil {
		s.logf("voice: open the voice: %v", err)
		if ex.ctx.Err() == nil {
			s.errorLocked(x.SessionID)
		}
		if p := ex.answer; p != nil && !p.line && !ex.ended {
			// Not heard: it waits for "Wispr, go ahead" again.
			s.waitAgainLocked(p)
		}
		s.endLocked(ex, false, "the voice did not open")
		return
	}
	if ex.ended {
		s.spawn(func() { _ = sess.Close() })
		return
	}
	ex.session = sess
	if ex.drives {
		s.noteLocked(ex, EventExchangeStarted, x.SessionID)
		s.touchLocked(ex)
	}
	s.spawn(func() { s.readEvents(ex, sess) })
}

// playChime plays pcm on the chime input, in 20 ms frames, and calls queued
// with the time of its first frame. Each Write reads ctx and queues nothing
// once it is done (audio.Playback.Write), so a sound whose owner is gone
// (soundContext) writes no further frame. It returns the playback, and the
// error of a Write that refused a frame.
func (s *Supervisor) playChime(ctx context.Context, pcm []byte, queued func(at monoclock.Stamp)) (Playback, error) {
	pb := s.cfg.Speaker.Begin(audio.InputChime, nil)
	const frame = 960 // 20 ms at 24 kHz mono PCM16
	for off := 0; off < len(pcm); off += frame {
		if err := pb.Write(ctx, pcm[off:min(off+frame, len(pcm))], ChimeFormat); err != nil {
			return pb, err
		}
		if off == 0 {
			queued(monoclock.Now())
		}
	}
	return pb, nil
}

// readEvents follows a session's events until they end. A voice that drives
// its own turn and fails ends its exchange, as does any voice whose events
// end before the Supervisor closed it.
func (s *Supervisor) readEvents(ex *exchange, sess Session) {
	for e := range sess.Events() {
		s.mu.Lock()
		switch e.Kind {
		case EventAgentText:
			s.addOwnLocked(e.Text, time.Now())
			// A question the voice asks by itself (GPT-Live's own "What is
			// its key?") makes the room's next words a reply to the voice,
			// as a question of Wispr's does (Main, after Sol's twenty-second
			// review of #191): not side talk by the follow-up rule, and read
			// by the Concierge as a reply to an offer (Exchange.VoiceAsked).
			// The line is judged whole when the speaker reports the speech
			// ended, once every event queued by then is read
			// (voiceSpokeLocked), never on a fragment. A voice that does not
			// drive its turns speaks the Concierge's lines, whose questions
			// are its offers already.
			if ex.drives {
				ex.voiceLine += e.Text
			}
		case EventFactCheck:
			s.logf("voice: GPT-Live spoken fact errors %d", e.Count)
		case EventSpeechStarted:
			if ex.spokeAt.IsZero() {
				ex.spokeAt = time.Now()
			}
			s.touchLocked(ex)
		case EventTextAudio:
			if e.Text != "" && e.Text == ex.factText && !ex.factDone {
				ex.factDone = true
				s.exTimingLocked(ex, "fact_audio", monoclock.Now())
				// The fact's first frame is queued: the continuation lasts
				// until it plays (factPlayedLocked).
				ex.factPB, ex.factOffset = e.Playback, e.Offset
			}
			// A held reply's first frame: what of it played is read from
			// here on its playback (heldSpeech.playedOf).
			for _, h := range ex.held {
				if e.Playback != nil && h.pb == nil && h.text == e.Text {
					h.pb, h.start = e.Playback, e.Offset
					break
				}
			}
		case EventTextWritten:
			// A held reply's last frame is queued: it is heard once that
			// frame played, whatever speech follows it (heldCompleted).
			for _, h := range ex.held {
				if h.pb != nil && h.pb == e.Playback && h.text == e.Text && !h.written {
					h.end, h.written = e.Offset, true
					s.spawn(func() { s.heldCompleted(ex, h) })
					break
				}
			}
		case EventSpeechEnded:
			// voice_spoken comes from the speaker (driverSpeechLocked).
			s.touchLocked(ex)
		case EventErr:
			s.logf("voice: %v", e.Err)
			current := s.ex == ex && !ex.ended
			if ex.drives && s.ex == ex {
				// The cut first: it cancels the chime input, and the error
				// sound begun before it would go with it.
				ex.endedAs = OutcomeFailed
				s.endLocked(ex, true, "the voice failed")
			}
			if current && ex.answer == nil {
				s.exErrorLocked(ex, ex.x.SessionID)
			}
		}
		// A speech that ended before this event was read is judged once
		// the events queued at its end are.
		ex.eventsRead++
		s.judgeSpokenLocked(ex)
		s.mu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ex == ex {
		ex.endedAs = OutcomeFailed
		s.endLocked(ex, true, "the voice ended by itself")
	}
}

// touchLocked restarts the idle wait of an exchange whose voice drives its own
// turn: something was said, by the room or the voice.
func (s *Supervisor) touchLocked(ex *exchange) {
	if !ex.drives || ex.ended {
		return
	}
	if ex.idle != nil {
		ex.idle.Stop()
	}
	ex.idleGen++
	gen := ex.idleGen
	ex.idle = time.AfterFunc(s.cfg.IdleWait, func() { s.idleWaited(ex, gen) })
}

// idleWaited ends an exchange nobody and nothing spoke in for IdleWait, if
// its idle wait gen is still the current one: a Stop cannot recall a
// callback already under way when touchLocked began a new wait. It first
// takes in the speaker's queued speech events, so a speech that began just
// before counts though its delivery waits.
func (s *Supervisor) idleWaited(ex *exchange, gen int) {
	s.cfg.Speaker.FlushSpeech()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ex != ex || ex.ended || ex.idleGen != gen {
		return
	}
	if s.voiceSpeaking || ex.toolCalls > 0 {
		s.touchLocked(ex)
		return
	}
	unspoken := ex.unspokenAnswer
	if unspoken {
		ex.endedAs = OutcomeFailed
	}
	s.endLocked(ex, false, "idle")
	if unspoken {
		// The voice got an answer to speak and played no audio after it:
		// the room hears that it failed (R10), not silence.
		s.logf("voice: the voice did not speak the answer it got")
		s.errorLocked(ex.x.SessionID)
	}
}

// driverSpeechLocked follows the speech of ex's voice, which drives its own
// turn, as the speaker reports it: the room's next words are a new turn, and
// once its speech ends by itself, it was spoken (EventSpoken, once for the
// exchange) and the follow-up window opens (R10). A speech a cancel cut, a
// barge-in's included, was not spoken: the speaker reports it cancelled.
// voice_spoken comes from the speaker's report, not from the voice's own,
// which can trail it, and it is ex's, the exchange whose playback started the
// speech (audio.SpeechEvent.Owner): the report is made even when ex has ended
// since, before the speaker's callback came, and a barge-in after the speech
// had played to its end does not take it back. at is when the speech's first
// audio, or on its end its last, went to the speaker.
func (s *Supervisor) driverSpeechLocked(ex *exchange, started, cancelled bool, at time.Time) {
	if !started && !cancelled {
		s.noteLocked(ex, EventSpoken, ex.x.SessionID)
	}
	if ex.ended {
		return
	}
	s.answerSpeechLocked(ex, started, cancelled, at)
	s.heldSpeechLocked(ex, started, cancelled, at)
	s.disarmFollowUpLocked(ex)
	// Each speech the voice starts answers what was said before it; a turn
	// begun while it spoke ends with the speech when it ends by itself. A cut
	// ends the speech, not the turn begun over it, a barge-in's or a call's:
	// the person still speaks, and words said past the speaker's report of
	// the cut go on with that turn, under its number (Exchange.Turn), to the
	// end of its utterance (uttered). A new number then would let a
	// read-ahead search again for a question already handed over (Sol's
	// second review of #191).
	if started {
		ex.starts = append(ex.starts, at)
	}
	if !cancelled {
		if started || !ex.newTurn {
			ex.turnEnd = at
		}
		ex.newTurn = true
	}
	// Audio of the voice after the answer came, the start of a speech or the
	// end of one that went on past it, is no evidence the answer went
	// unspoken: it may have been the answer (INFRA-4592; Sol's review of
	// #195 at 75c3253). Each is read by the time the speaker gives it, not
	// when its report comes: a speech that began and ended before the answer
	// came, reported after it, played nothing after it (Sol's review at
	// 14fd94eb).
	if !at.Before(ex.unspokenSince) {
		ex.unspokenAnswer = false
	}
	if started {
		return
	}
	s.voiceSpokeLocked(ex, cancelled)
	if ex.cutSpeech { // a barge-in: the person speaks now
		ex.cutSpeech = false
		return
	}
	gen := ex.followUpGen
	ex.followUpTimer = s.cfg.followUpAfter(s.cfg.FollowUpWait, func() { s.driverFollowUpWaited(ex, gen) })
}

// heldSpeechLocked follows the speech of ex's voice, which drives its own
// turn, for the held answers the answer tool gave it (exchange.held): a
// speech it began once given them plays them, from at, and once that speech
// ends by itself they were heard. A speech a cut ended settles nothing here
// (cutDriverLocked, endLocked do).
func (s *Supervisor) heldSpeechLocked(ex *exchange, started, cancelled bool, at time.Time) {
	if started {
		for _, h := range ex.held {
			if !h.given.IsZero() && h.from.IsZero() && !at.Before(h.given) {
				h.from = at
			}
		}
		return
	}
	if cancelled {
		return
	}
	ex.held = slices.DeleteFunc(ex.held, func(h *heldSpeech) bool {
		if h.from.IsZero() {
			return false
		}
		s.heardHeldLocked(h)
		return true
	})
}

// disarmFollowUpLocked closes ex's follow-up window without ending ex.
func (s *Supervisor) disarmFollowUpLocked(ex *exchange) {
	ex.followUpGen++
	if ex.followUpTimer != nil {
		ex.followUpTimer.Stop()
		ex.followUpTimer = nil
	}
}

// driverFollowUpWaited ends ex when nobody spoke in its follow-up window. It
// first takes in the speaker's queued speech events, so a speech that began
// just before counts though its delivery waits.
func (s *Supervisor) driverFollowUpWaited(ex *exchange, gen int) {
	s.cfg.Speaker.FlushSpeech()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ex != ex || ex.ended || ex.followUpGen != gen || s.voiceSpeaking || ex.toolCalls > 0 {
		return
	}
	s.endLocked(ex, false, "no follow-up")
}

// turnLocked adds words of the asker's turn, and hands the turn to the
// Concierge once Deepgram marks it final.
func (s *Supervisor) turnLocked(ex *exchange, t *Transcript, words string) {
	replaces := t.IsFinal && ex.supersedes(t) // before t's words count in heardTo
	for i := range t.Words {
		if at := t.heardAt(&t.Words[i]); at.After(ex.heardTo) {
			ex.heardTo = at
		}
	}
	// A speech_final ends the utterance its own words end: it ends a turn
	// none of whose words, an earlier interim's included, began after them
	// (endsTurn), not whichever turn is now heard. A late final from a
	// replaced socket can come after the next words' interim.
	endpoint := t.IsFinal && t.SpeechFinal && ex.endsTurn(t.endsAt())
	words = strings.TrimSpace(words)
	ex.questionHeardLocked(t)
	if t.IsFinal {
		// A final that replaces the pending interim supersedes it: a
		// take-back counted on the final must not also see the interim's
		// obsolete copy (finding 5, Sol's eighteenth review of #191). An
		// older final, sent late, leaves the newer interim pending, and its
		// words join the turn before it (Sol's twenty-seventh review).
		if replaces {
			ex.interim = ""
		}
		if words != "" {
			ex.turn = append(ex.turn, words)
			ex.roomRevision++
			defer s.roomChangedLocked(ex) // after the take-back below is counted
			// ex.turnSeqs keeps ex.turn's last entries, one a final: a
			// reset of ex.turn drops the rest of them here.
			seq := uint64(0)
			if s.recentOf == t {
				seq = s.recentSeq
			}
			arrived := time.Now()
			end := arrived
			if len(t.Words) > 0 {
				end = t.endsAt()
			}
			from, _ := spanOf(t)
			own := ownedFinal{turn: ex.x.Turn, seq: seq, from: from, end: end, arrived: arrived, text: words, sent: len(words)}
			if !ex.answeredTo.IsZero() && !end.After(ex.answeredTo) {
				// Its words were said before a speech GPT-Live gave by itself,
				// though Deepgram's final came after it (Exchange.Answered).
				own.sent = 0
			}
			ex.owned = append(ex.owned, own)
			keep := min(len(ex.turnSeqs), len(ex.turn)-1)
			ex.turnSeqs = append(ex.turnSeqs[len(ex.turnSeqs)-keep:], seq)
			if ex.drives {
				ex.reply = append(ex.reply, words)
				keep = min(len(ex.replySeqs), len(ex.reply)-1)
				ex.replySeqs = append(ex.replySeqs[len(ex.replySeqs)-keep:], seq)
			}
			s.noteTakeBackLocked(ex)
		}
		ex.turnFinal = true
		if ex.drives {
			ex.times.lastTurnEnd = time.Now()
			ex.turnSaidAt = ex.times.lastTurnEnd
			if len(t.Words) > 0 {
				ex.turnSaidAt = t.endsAt()
			}
		}
	} else {
		ex.interim = words
		ex.interimFrom, ex.interimKind = t.startOf()
	}
	// The recording session starts when Deepgram's first speech_final or
	// UtteranceEnd flushes its finals, often after the wake: the exchange
	// takes its id as soon as there is one.
	s.sessionLocked(ex)
	turn := s.turnOf(ex)
	if ex.handedTurn != ex.x.Turn+1 {
		ex.x.AskerTurn, ex.x.Finals = turn, finalsOf(ex)
	}
	// A follow-up with no wake phrase may be side talk, which leaves the
	// unit for nothing: it is read for only once it is the next turn.
	if turn != "" && !ex.followUpTurn {
		s.heard = append(s.heard, heardCall{ctx: ex.ctx, x: s.modelViewLocked(ex, &ex.x), words: turn})
	}
	if ex.drives {
		// The vendor drives the turn. Deepgram's endpoint ends it all the
		// same, as below: the room's next words begin the next turn.
		if endpoint && turn != "" {
			ex.uttered = true
		}
		return
	}
	if endpoint && s.turnOf(ex) != "" {
		s.handTurnLocked(ex, turnSignal{kind: signalSpeechFinal, at: monoclock.Stamp{Wall: t.At, Mono: t.Mono}})
		return
	}
	if ex.timer != nil {
		ex.timer.Stop()
	}
	ex.timer = time.AfterFunc(s.cfg.TurnWait, func() { s.turnWaited(ex) })
}

// turnOf is the asker's turn so far. A key of Dispatch's projects said in a
// spoken form ("in for forty five ninety two"), whose words may come in two
// results, is written as the key, which the Concierge reads (R4).
func (s *Supervisor) turnOf(ex *exchange) string {
	return s.withKeys(ex, strings.Join(append(ex.turn[:len(ex.turn):len(ex.turn)], ex.interim), " "))
}

// withKeys is turn, trimmed, with the keys of Dispatch's projects said in a
// spoken form written as keys, as ex's turn writes them (turnOf).
func (s *Supervisor) withKeys(ex *exchange, turn string) string {
	if s.cfg.ProjectKeys == nil {
		return strings.TrimSpace(turn)
	}
	return writeKeysOf(ex, turn, s.cfg.ProjectKeys())
}

// writeKeysOf is withKeys with the project keys given: one snapshot of them.
func writeKeysOf(ex *exchange, turn string, keys []string) string {
	turn = strings.TrimSpace(turn)
	if ex.turnByName {
		return transcript.WriteKeysAfterName(turn, keys)
	}
	return transcript.WriteKeys(turn, keys)
}

// keysMemo keeps one withKeys result: out for raw, written with keys and
// byName.
type keysMemo struct {
	raw, keys, out string
	byName, set    bool
}

// keysOfLocked is withKeys(ex, raw), kept in m until raw, the project keys or
// ex.turnByName change. Writing the keys reads the whole text, and every Room
// read writes the request and the asker's words, under s.mu, which a speech's
// start waits for (Sol's twenty-third review of #191); comparing the inputs
// costs less than writing them. The project keys are read once, and that one
// snapshot is both the memo's key and the keys written, so a refresh between
// two reads of them cannot file one set's words under the other (Sol's
// twenty-fourth review of #191).
func (s *Supervisor) keysOfLocked(ex *exchange, m *keysMemo, raw string) string {
	if s.cfg.ProjectKeys == nil {
		if !m.set || m.raw != raw || m.keys != "" || m.byName != ex.turnByName {
			*m = keysMemo{raw: raw, byName: ex.turnByName, set: true, out: strings.TrimSpace(raw)}
		}
		return m.out
	}
	snapshot := s.cfg.ProjectKeys()
	keys := strings.Join(snapshot, "\n")
	if !m.set || m.raw != raw || m.keys != keys || m.byName != ex.turnByName {
		*m = keysMemo{raw: raw, keys: keys, byName: ex.turnByName, set: true, out: writeKeysOf(ex, raw, snapshot)}
	}
	return m.out
}

// finalsOf is ex's turn so far as Deepgram wrote it (Exchange.Finals): each
// final, and the interim after them, one a line, keys unwritten, so a
// take-back a final's end closed stays a clause of its own.
func finalsOf(ex *exchange) string {
	lines := make([]string, 0, len(ex.turn)+1)
	for _, line := range append(ex.turn[:len(ex.turn):len(ex.turn)], ex.interim) {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// replyOf is ex's reply as the Concierge reads it (Exchange.Reply): the
// room's finals since the voice last spoke, as Deepgram wrote them, one a
// line, so a take-back said as its own utterance ("okay, never mind" then
// "okay, sure") stays a clause of its own though Deepgram put no stop after
// it. No key is written here: a key split across finals ("ABC forty" /
// "two") would be written in halves. The Concierge writes keys over what
// the reply says after its last take-back, joined as a turn is (Main, after
// Sol's seventh review of #191).
func replyOf(ex *exchange) string {
	finals := make([]string, 0, len(ex.reply))
	for _, final := range ex.reply {
		finals = append(finals, strings.TrimSpace(final))
	}
	return strings.Join(finals, "\n")
}

// isQuestion reports whether Deepgram punctuated turn as a question.
func isQuestion(turn string) bool {
	return strings.HasSuffix(strings.TrimSpace(turn), "?")
}

// followUpTurnWait bounds how long the answer tool waits for the final
// result of a follow-up turn, whose words the Concierge's model reads: the
// vendor may call it before Deepgram's final comes.
const followUpTurnWait = 1500 * time.Millisecond

// errNoSuchTool is a voice's call of a tool other than the answer tool: the
// Concierge's model chooses every other tool (R5).
var errNoSuchTool = errors.New("voice: a voice may call only the answer tool")

// followUpTurn is the exchange's turn as heard. For a follow-up turn, said
// with no wake phrase, it waits up to followUpTurnWait for the turn's final
// result, so the Concierge's model reads the words the room said. Its error
// is ctx's when ctx ends before the final: the vendor cancelled the call
// (Deepgram does when the person speaks on), and the words so far are not
// the turn; or a stop or the exchange's end cancelled it, which ends the
// exchange already.
func (t exchangeTools) followUpTurn(ctx context.Context) (turn string, err error) {
	s := t.s
	deadline := time.Now().Add(followUpTurnWait)
	for {
		s.mu.Lock()
		follow, final, turn := t.ex.followUpTurn, t.ex.turnFinal, s.turnOf(t.ex)
		if turn == "" {
			turn = t.ex.x.AskerTurn
		}
		s.mu.Unlock()
		switch {
		case !follow, final:
			return turn, nil
		case ctx.Err() != nil:
			return turn, ctx.Err()
		case time.Now().After(deadline):
			return turn, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// awaitSpokenJudged waits until every ended speech of the voice is judged
// (judgeSpokenLocked): until the session's events queued at each one's end
// are read. Its error is ctx's, which a stop or the exchange's end cancels
// (exchangeTools.Run), so an event that never comes holds nothing past them.
func (t exchangeTools) awaitSpokenJudged(ctx context.Context) error {
	s := t.s
	for {
		s.mu.Lock()
		pending := len(t.ex.spoken) > 0
		s.mu.Unlock()
		if !pending {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// replyTurn is the room's reply to Wispr's own question, for a voice that
// drives its turn: askedBack reports that the last line the exchange's
// answer tool returned asked one, and reply is the turn begun since the
// voice spoke, once Deepgram marked it final. It waits up to
// followUpTurnWait for that final; reply is "" when none came, or no turn
// began. Its error is ctx's.
func (t exchangeTools) replyTurn(ctx context.Context) (reply string, askedBack bool, err error) {
	s := t.s
	deadline := time.Now().Add(followUpTurnWait)
	for {
		s.mu.Lock()
		s.voiceAskExpiredLocked(t.ex)
		askedBack = t.ex.askedBack
		final := !t.ex.newTurn && t.ex.turnFinal
		reply = strings.TrimSpace(s.turnOf(t.ex))
		s.mu.Unlock()
		switch {
		case !askedBack:
			return "", false, nil
		case final && reply != "":
			return reply, true, nil
		case ctx.Err() != nil:
			return "", true, ctx.Err()
		case time.Now().After(deadline):
			return "", true, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// turnWaited ends an exchange nobody asked anything in, or takes what the
// asker said as the turn when Deepgram's endpoint never came. The wait ran out
// as it was called, before it waited for the lock.
func (s *Supervisor) turnWaited(ex *exchange) {
	ranOut := monoclock.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ex != ex || ex.answering || ex.drives || ex.misheardHold || s.offLocked() {
		return // a hold's own expiry, not the turn's wait, ends a held exchange
	}
	if s.turnOf(ex) == "" {
		reason := "no question after the wake phrase"
		if ex.followUp {
			reason = "no follow-up"
		}
		s.endLocked(ex, false, reason)
		return
	}
	s.handTurnLocked(ex, turnSignal{kind: signalTurnWait, at: ranOut})
}

// holdExpired ends, as a misheard wake, an exchange whose final held the name
// but no call, once TurnWait passed with no final that asks (misheardHold).
// gen is the hold the expiry was set for: a final that asked in that time, or
// a call, ended that hold (endHoldLocked), and its expiry, even one already
// waiting for s.mu, ends nothing, nor a hold begun after it (Sol's
// twenty-fourth review of #191).
func (s *Supervisor) holdExpired(ex *exchange, gen int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ex != ex || ex.ended || !ex.misheardHold || ex.holdGen != gen {
		return
	}
	s.endLocked(ex, true, "the wake was misheard")
}

// endHoldLocked ends ex's misheard-name hold, if it holds one: a final that
// asks, or a call, addressed Wispr. Its timer stops, and an expiry already
// waiting for s.mu finds no hold, or a later one, and ends nothing
// (holdExpired; Sol's twenty-fourth review of #191).
func (s *Supervisor) endHoldLocked(ex *exchange) {
	if !ex.misheardHold {
		return
	}
	ex.misheardHold = false
	if ex.timer != nil {
		ex.timer.Stop()
	}
}

// spokenSpeech is a speech of the voice's own that ended, awaiting its
// judgment (judgeSpokenLocked) until the session's events queued at its end
// (queued, EventCounter) are read: cancelled, a cut ended it; about, the
// request the voice last took up when it ended.
type spokenSpeech struct {
	queued    uint64
	cancelled bool
	about     string
}

// voiceSpokeLocked takes the speaker's report that a speech of the voice's
// own ended, and has its transcript (voiceLine) judged once, on the whole
// completed text, never on a fragment of it (judgeSpokenLocked). The
// Supervisor reads the session's events on a goroutine of its own, so the
// transcript, which the voice sent before the speech's audio, can still wait
// in the session's queue: the speech is judged once every event queued at
// its end is read (EventCounter), at once when they all are, or when the
// session does not count them (INFRA-4592; Sol's review of #195).
func (s *Supervisor) voiceSpokeLocked(ex *exchange, cancelled bool) {
	queued := ex.eventsRead
	if counter, ok := ex.session.(EventCounter); ok {
		queued = max(queued, counter.EventsQueued())
	}
	ex.spoken = append(ex.spoken, spokenSpeech{queued: queued, cancelled: cancelled, about: ex.lastAsked})
	s.judgeSpokenLocked(ex)
}

// judgeSpokenLocked judges each ended speech whose events are read, in
// order. A speech that ended by itself with a question at its end makes the
// room's next turn a reply to the voice (askedBack, voiceAsked), and records,
// in its own field, the room's question it followed (voiceAskedAbout: the
// last request the voice took up when it ended) and when it was judged
// (voiceAskedAt). A later speech whose last sentence is not a question takes
// the voice's ask-back away, as does the lapse of recentKept
// (voiceAskExpiredLocked). A speech a cut ended asked nothing the room heard
// whole, and a speech with no transcript changes nothing. An ask-back of the
// Concierge's own line (voiceAsked false) is never cleared here (Sol's
// twenty-third review of #191). A turn the room began after the last speech
// ended, before that speech was judged, is a reply or a follow-up by the
// judgment (followUpTurn).
func (s *Supervisor) judgeSpokenLocked(ex *exchange) {
	for len(ex.spoken) > 0 && ex.spoken[0].queued <= ex.eventsRead {
		sp := ex.spoken[0]
		ex.spoken = ex.spoken[1:]
		line := strings.TrimSpace(ex.voiceLine)
		ex.voiceLine = ""
		asked := ex.askedBack
		switch {
		case sp.cancelled || line == "":
		case isQuestion(line):
			ex.askedBack, ex.voiceAsked = true, true
			ex.voiceAskedAbout, ex.voiceAskedAt = sp.about, time.Now()
		case ex.voiceAsked:
			s.dropVoiceAskLocked(ex)
		}
		if len(ex.spoken) == 0 && !ex.newTurn && ex.askedBack != asked {
			ex.followUpTurn = ex.turnInWindow && !ex.askedBack
		}
	}
}

// voiceAskExpiredLocked takes the voice's own ask-back away recentKept after
// it asked: a reply that long after is no reply to it, as nothing older than
// recentKept is any model's history either (Main, after Sol's twenty-third
// review of #191).
func (s *Supervisor) voiceAskExpiredLocked(ex *exchange) {
	if ex.voiceAsked && time.Since(ex.voiceAskedAt) >= recentKept {
		s.dropVoiceAskLocked(ex)
	}
}

// dropVoiceAskLocked ends the voice's own ask-back.
func (s *Supervisor) dropVoiceAskLocked(ex *exchange) {
	ex.askedBack, ex.voiceAsked, ex.voiceAskedAbout, ex.voiceAskedAt = false, false, "", time.Time{}
}

// asks reports whether turn, a final the room said, is a question to Wispr
// (Config.Asks), or ends in a question mark when no gate was given.
func (s *Supervisor) asks(turn string) bool {
	if s.cfg.Asks != nil {
		return s.cfg.Asks(turn)
	}
	return isQuestion(turn)
}

// handTurnLocked hands the asker's turn to the Concierge, on signal.
func (s *Supervisor) handTurnLocked(ex *exchange, signal turnSignal) {
	// A misheard-name hold hands nothing over: only a call or a final that
	// asks ends it (endHoldLocked), and then that turn is handed as any
	// other. An endpoint, or a turn timer already queued, during the hold
	// would hand words the hold was set because nobody addressed Wispr
	// with (Sol's twenty-fifth review of #191).
	if ex.answering || ex.drives || ex.misheardHold || s.offLocked() {
		return
	}
	if ex.timer != nil {
		ex.timer.Stop()
	}
	ex.x.FollowUpTurn = ex.followUpTurn
	ex.followUpTurn = false
	ex.answering = true
	ex.answerFrom, ex.answerPending = time.Time{}, true
	turnEnd := monoclock.Now()
	ex.turnAt = turnEnd.Wall
	ex.times.lastTurnEnd = ex.turnAt
	ex.firstOutDone, ex.factPending, ex.factDone, ex.factText, ex.factPB = false, false, false, "", nil
	turn := s.turnOf(ex)
	ex.x.AskerTurn, ex.x.Finals = turn, finalsOf(ex)
	s.sessionLocked(ex)
	// The history the voice opens with is a view of the retained segments,
	// cut by the one parse (cutTextsLocked), never a deletion: a later
	// segment may restore what that parse cut.
	ex.x.Recent = withTexts(s.recentLocked(), s.cutTextsLocked(ex))
	s.exTimingLocked(ex, "turn_signal", signal.at, "kind", signal.kind)
	s.exTimingLocked(ex, "turn_end", turnEnd)
	s.noteLocked(ex, EventExchangeStarted, ex.x.SessionID)
	x := s.modelViewLocked(ex, &ex.x)
	// A turn the asker went on with is acknowledged already (reopened).
	x.Continued, ex.reopened = ex.reopened, false
	// A handed turn's words are no later answer's (Sol's tenth review of
	// #191): a take-back in them cuts that turn alone.
	ex.x.AskerTurn, ex.x.Finals, ex.handedTurn = "", "", ex.x.Turn+1
	// Each answer runs under a context of its own, a child of the
	// exchange's, which a request going on cancels (reopenTurnLocked).
	ctx, cancel := context.WithCancel(ex.ctx)
	ex.answerGen++
	ex.answerCancel, ex.answerRunning = cancel, true
	gen, interrupted := ex.answerGen, ex.interrupted
	ex.interrupted = nil
	s.spawn(func() { s.answer(ctx, ex, &x, turn, gen, interrupted) })
}

// continuableLocked reports whether ex's answer may yet take more of the
// asker's words: voice A's answer (ex does not drive its turn, and speaks no
// held answer) still runs, and no audio of its but its acknowledgement (R6
// (1)) has begun: the first fact's playback ends that (factPlayedLocked),
// not the fact's text given to the voice, which may still make it (Sol's
// first review of #225), nor its first frame queued (its second).
func (s *Supervisor) continuableLocked(ex *exchange) bool {
	return !ex.drives && ex.answering && ex.answer == nil && ex.answerRunning && !ex.factPlayedLocked() && !ex.ended
}

// factPlayedLocked reports whether ex's first fact has begun to play: for a
// voice that reported where it queued the fact's first frame
// (EventTextAudio), once the speaker's stream took that frame
// (audio.Playback.Played); for any other, by its speech (factDone). Only
// voice A reports it, and every speaker it plays through outside tests
// reports what played (TestEverySpeakerVoiceAPlaysThroughReportsWhatPlayed);
// voices B and C drive their own turns, so continuableLocked never asks.
// A test's speaker that cannot tell, whose frames play as they are written,
// counts the frame played once queued. s.mu is held; the playback's lock is
// taken under it.
func (ex *exchange) factPlayedLocked() bool {
	if ex.factPB == nil {
		return ex.factDone
	}
	played, ok := playedOf(ex.factPB)
	return !ok || played > ex.factOffset
}

// playedOf is how much of pb's audio the speaker's stream took
// (audio.Playback.Played), through the exchange's own wrapper; ok is false
// for a playback that cannot tell, as a test's.
func playedOf(pb Playback) (played time.Duration, ok bool) {
	if sp, isSay := pb.(sayPlayback); isSay {
		pb = sp.Playback // the speaker's own, which tells what played
	}
	p, ok := pb.(interface{ Played() time.Duration })
	if !ok {
		return 0, false
	}
	return p.Played(), true
}

// continuesLocked reports whether t, a result heard while ex's answer runs,
// goes on with the asker's request across a pause (row 8 of the review of
// 2026-11-30): ex's answer may take more words (continuableLocked), t's
// words begin after the words of the turn handed over ended (goesOn), they
// are no echo of Wispr's own, and they hold a word that is no backchannel
// ("yeah", "okay") in a final, or two in an interim. An interim counts
// because a long request has no final until it ends, which may be past the
// answer's bound: the request there went on for 13 s. A floor command with
// the wake phrase never gets here: it is done in code before
// (onTranscriptLocked).
func (s *Supervisor) continuesLocked(ex *exchange, t *Transcript) bool {
	if !s.continuableLocked(ex) || !goesOn(ex, t) || s.ownLocked(t.Words, t.saidBy()) {
		return false
	}
	need := 1
	if !t.IsFinal {
		need = 2
	}
	for _, w := range strings.Fields(t.Text) {
		if n := normWord(w); n != "" && !backchannels[n] {
			if need--; need == 0 {
				return true
			}
		}
	}
	return false
}

// goesOn reports whether t's words begin at or after the end of the words of
// ex's turn, by when they were said (spanOf), not when the result came: a
// final that replaces the turn's interim, or one Deepgram sends late for
// words already handed over, begins inside them and goes on with nothing
// (Sol's twenty-seventh review of #191). The turn's words end where its
// finals do, or the interim after them (heardToLocked), not where an interim
// a final replaced guessed more (Sol's first review of #225).
func goesOn(ex *exchange, t *Transcript) bool {
	end := ex.heardToLocked()
	from, _ := spanOf(t)
	return !end.IsZero() && !from.Before(end)
}

// reopenTurnLocked cancels ex's answer, which has played only its
// acknowledgement, so the asker's turn goes on: the room's next words join
// it, and its next endpoint hands the whole request to the Concierge again,
// marked Continued. The voice is cut as a barge-in cuts it: the speaker's
// queued audio at once, and the voice's own speech (Interrupt), which the
// joined turn's answer waits for; words said before the cut talk over none of
// that answer's speech. The cancelled answer writes no row of the question
// log: the joined turn's row has its words.
func (s *Supervisor) reopenTurnLocked(ex *exchange) {
	s.logf("voice: the asker went on with the turn; the answer begins again")
	ex.answerGen++
	if ex.answerCancel != nil {
		ex.answerCancel()
		ex.answerCancel = nil
	}
	ex.answering, ex.answerRunning, ex.answerPending, ex.reopened = false, false, false, true
	ex.handedTurn = 0
	ex.cutLocked(time.Now())
	s.cfg.Speaker.Cancel(audio.InputVoice)
	// A held answer the cancelled answer took did not play: R11's rule, as
	// a stop's (settleHeldLocked).
	for _, h := range ex.held {
		s.settleHeldLocked(h, true)
	}
	ex.held = nil
	if sess := ex.session; sess != nil {
		interrupted := make(chan struct{})
		ex.interrupted = interrupted
		s.spawn(func() {
			defer close(interrupted)
			sess.Interrupt()
		})
	}
}

// answer runs the Concierge on the turn under ctx, the answer's own
// context, and speaks what it says, then ends the exchange once the speech
// has played. It begins once the voice's interrupt for a reopened turn
// returned (interrupted, nil for none). An answer that a request going on
// cancelled (gen is no longer ex's newest, reopenTurnLocked) ends there: the
// joined turn is answered next.
func (s *Supervisor) answer(ctx context.Context, ex *exchange, x *Exchange, turn string, gen uint64, interrupted <-chan struct{}) {
	if interrupted != nil {
		select {
		case <-interrupted:
		case <-ex.ctx.Done():
			return
		}
	}
	select {
	case <-ex.opened:
	case <-ex.ctx.Done():
		return
	}
	s.mu.Lock()
	sess := ex.session
	// The question log's row of the turn: a turn cut before the Concierge
	// got it has none. It keeps the room's words past their last take-back
	// (x is the model's view, modelViewLocked), never the words taken back;
	// the Concierge tells the words it read (Exchange.Asked).
	var q *openQuestion
	if sess != nil && !ex.ended {
		heard := turn
		if s.cfg.TakeBack != nil {
			heard = x.AskerTurn // turn, or what follows its last take-back, "" when it took itself back whole
		}
		x.Asked = heard
		q = s.openQuestionLocked(ex, heard, "", ex.turnAt, time.Time{}, time.Time{})
	}
	s.mu.Unlock()
	if sess == nil {
		return
	}
	_, reportsText := sess.(TextAudioReporter)
	say := func(ctx context.Context, text string, mode SayMode) error {
		s.mu.Lock()
		s.addOwnLocked(text, time.Now())
		// A holder's answer the Concierge speaks is a fact of the answer,
		// as a fact from the record is.
		fact := mode == Fact || mode == Answer
		// Only the newest answer's texts are its turn's facts: one a request
		// going on cancelled times nothing (reopenTurnLocked).
		current := ex.answerGen == gen
		if reportsText && fact && current && !ex.factDone && ex.factText == "" {
			// The voice reports when this text begins to play.
			ex.factText = text
		}
		var held *heldSpeech
		if mode == Answer && current {
			held = ex.heldTextLocked(text) // the held answer the Concierge took for it (TakeHeld)
		}
		s.mu.Unlock()
		called := monoclock.Now()
		if err := sess.Say(ctx, text, mode); err != nil {
			if held != nil {
				s.mu.Lock()
				s.unsaidHeldLocked(ex, held) // not heard: it waits again
				s.mu.Unlock()
			}
			return err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if held != nil {
			// Say returns once the text's audio is queued. A voice that
			// reports its texts' audio (voice A) times the reply by its own
			// playback (EventTextAudio, EventTextWritten); another plays it
			// from now, and it is heard once its playback drained.
			held.given = time.Now()
			if !reportsText {
				held.from = held.given
				pb := ex.last
				s.spawn(func() { s.heldDrained(ex, held, pb) })
			}
		}
		ex.said = true
		ex.askedBack, ex.voiceAsked = isQuestion(text), false
		if q != nil {
			q.said = append(q.said, text)
			if q.firstAudio.IsZero() && s.voiceSpeaking && s.speechEx == ex && s.voiceStarted.Before(called.Wall) {
				// The speech of the answer before still plays, as the
				// speaker holds it a moment past its last audio: this text
				// plays in it, with no start of its own, as soon as queued.
				q.firstAudio = called.Wall
			}
		}
		if !reportsText && fact && current && !ex.factDone && !ex.factPending {
			// The first fact's audio, for a voice whose Say returns once
			// the last of its audio is queued: at its speech's start when
			// it began during Say; when Say was called if earlier speech
			// still played, since the Output queues 200 ms at most; else
			// when it starts.
			switch {
			case !s.voiceStarted.Before(called.Wall):
				ex.factDone = true
				s.exTimingLocked(ex, "fact_audio", monoclock.Stamp{Wall: s.voiceStarted, Mono: s.voiceMono})
			case s.voiceSpeaking:
				ex.factDone = true
				s.exTimingLocked(ex, "fact_audio", called)
			default:
				ex.factPending = true
			}
		}
		return nil
	}
	err := s.cfg.Concierge.Answer(ctx, x, turn, say)
	s.mu.Lock()
	if ex.answerGen != gen {
		// The asker went on with the turn (reopenTurnLocked): the joined
		// turn is answered next, and this one writes no row.
		ex.questions = slices.DeleteFunc(ex.questions, func(open *openQuestion) bool { return open == q })
		s.mu.Unlock()
		return
	}
	ex.answerRunning = false
	if q != nil {
		s.answeredLocked(ex, q, x, err, false)
	}
	s.mu.Unlock()
	if errors.Is(err, ErrSideTalk) {
		// The Concierge's model took the turn for words not meant for Wispr:
		// it said nothing, and the exchange closes with no sorry and no error
		// sound (R5, R10).
		s.mu.Lock()
		s.endLocked(ex, false, "side talk")
		s.mu.Unlock()
		return
	}
	if err != nil && ex.ctx.Err() == nil {
		// A Concierge that cannot reach Dispatch or Envoy has said so; any
		// other failure is a vendor's. Both get the error sound (R10).
		s.logf("voice: the Concierge did not answer: %v", err)
		s.mu.Lock()
		said := ex.said
		s.exErrorLocked(ex, x.SessionID)
		s.mu.Unlock()
		if !said {
			_ = say(ex.ctx, sorryLine, Ack)
		}
	}
	s.finish(ex, x.SessionID)
}

// finish waits until ex's speech has played, then ends ex. It reports
// whether ex spoke and played to its end, with no stop. A hand's words are
// waited for under their own context (exchange.sayCtx), and before anything
// is decided, the hand's membership is read under the lock: one that ended
// while its words played out is withdrawn, never reported spoken, put back or
// met with the error sound, whatever the speech did.
func (s *Supervisor) finish(ex *exchange, sessionID string) bool {
	s.mu.Lock()
	last, said, sess := ex.last, ex.said, ex.session
	authority := ex.ctx
	if ex.sayCtx != nil {
		authority = ex.sayCtx
	}
	s.mu.Unlock()
	var unplayed error
	if said {
		if waiter, ok := sess.(SpeechWaiter); ok {
			unplayed = waiter.WaitSpoken(authority)
		} else if last != nil {
			unplayed = last.Drain(authority)
		}
	}
	played := unplayed == nil
	// The speaker's queued speech events first, so the question log has the
	// start of a speech whose report still waits (openQuestion.firstAudio).
	s.cfg.Speaker.FlushSpeech()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ex != ex || ex.ended {
		return false
	}
	if p := ex.answer; p != nil && p.hand != nil && !p.hand.live() {
		s.handEndedLocked(ex, p)
		return false
	}
	spoken := said && played && ex.ctx.Err() == nil
	if spoken {
		s.noteLocked(ex, EventSpoken, sessionID)
		if !ex.drives {
			// Each held answer the Concierge spoke in it played to its end.
			s.heldPlayedLocked(ex)
		}
	}
	if spoken && ex.answer == nil && !ex.drives {
		s.followUpLocked(ex)
		return spoken
	}
	if !spoken && said && ex.ctx.Err() == nil {
		// The engine or the Output cut the speech after Say queued its
		// first frame, with no stop: the room hears the error sound, not a
		// silence (R10). A held answer gets R11's replay rule exactly as a
		// stop does first; the error sound begins on the new chime input
		// the cut just opened.
		s.logf("voice: the answer did not play to its end: %v", unplayed)
		ex.endedAs = OutcomeFailed
		s.endLocked(ex, ex.answer != nil, "the voice did not finish")
		s.exErrorLocked(ex, sessionID)
		return false
	}
	s.endLocked(ex, false, "done")
	return spoken
}

// followUpLocked keeps ex open after Wispr's answer for FollowUpWait: an
// utterance in it is the next turn, with no wake phrase (R10). The answer
// played to its end: the question log has its turn.
func (s *Supervisor) followUpLocked(ex *exchange) {
	s.settleQuestionsLocked(ex, "", nil)
	ex.followUp = true
	ex.followUpTurn = !ex.askedBack // an answer to Wispr's own question needs none
	ex.answering = false
	ex.turn, ex.interim, ex.turnByName, ex.heardTo = nil, "", false, time.Time{}
	ex.x.Turn++
	s.roomChangedLocked(ex)
	ex.said, ex.last = false, nil
	delete(ex.notified, EventSpoken) // each spoken answer reports itself
	if ex.timer != nil {
		ex.timer.Stop()
	}
	ex.timer = time.AfterFunc(s.cfg.FollowUpWait, func() { s.turnWaited(ex) })
}

// goAheadCommandLocked runs "Wispr, go ahead", heard at at and naming keys,
// with ex the exchange open, if any. It ends ex when ex speaks no held
// answer and has not handed its turn to the Concierge: the wake that this
// invitation's own interim opened, or the follow-up window of the last call.
// A voice that drives its turn hears the room itself, and may already have
// delegated the call's first words ("Whisper," before "go ahead."): its
// exchange, and the Concierge's call with it, ends only when an answer or a
// hand waits, so the invitation speaks that (dispatch://INFRA-6916). Then it
// speaks what waits.
func (s *Supervisor) goAheadCommandLocked(ex *exchange, keys []string, at time.Time) {
	if ex != nil && ex.answer == nil && !ex.answering && (!ex.drives || s.invitableLocked()) {
		s.endLocked(ex, true, "Wispr, go ahead")
	}
	s.goAheadLocked(keys, at)
}

// waitAgainLocked puts p, a held answer or a hand the room did not hear, back
// at the front of what waits for "Wispr, go ahead": an answer waits a new
// AnswerWait from now.
func (s *Supervisor) waitAgainLocked(p *pendingAnswer) {
	p.needsInvite = true
	p.expires = time.Now().Add(s.cfg.AnswerWait)
	s.pending = append([]*pendingAnswer{p}, s.pending...)
	s.showWaitingLocked()
}

// goAheadLocked speaks a held answer on "Wispr, go ahead", heard at at,
// while the light reads red: the one whose key the invitation names, else
// the oldest (R11).
func (s *Supervisor) goAheadLocked(keys []string, at time.Time) {
	if !s.invitableLocked() || s.ex != nil {
		return
	}
	p := s.pending[0]
	for _, q := range s.pending {
		if q.IssueKey != "" && slices.Contains(keys, q.IssueKey) {
			p = q
			break
		}
	}
	p.needsInvite = false
	s.commands++
	p.takenAt = s.commands // the later word: a never mind said before no longer drops it
	s.speakLocked(p, at)
}

// invitableLocked reports whether "Wispr, go ahead" has something to speak
// now: the light reads red, and a held answer or a raised hand waits. It first
// drops what no invitation may speak any more: the answers of a meeting that
// ended, and the answers and hands that expired or were withdrawn.
func (s *Supervisor) invitableLocked() bool {
	s.dropEndedLocked()
	s.dropExpiredLocked(time.Now())
	s.dropWithdrawnLocked() // asked now, right before an invitation is accepted
	return s.cfg.Red() && len(s.pending) > 0
}

// speakLocked speaks a held answer, a raised hand or a line in an exchange of
// its own. turnAt is its turn for first_audio: the invitation that asked for
// it, or when it was chosen to speak by itself. A held answer or a hand is
// the holder's: its first audio is its fact's. A line has no fact.
func (s *Supervisor) speakLocked(p *pendingAnswer, turnAt time.Time) {
	voice, err := s.cfg.Voice()
	if err != nil || voice == nil {
		s.logf("voice: no voice for a held answer: %v", err)
		s.errorLocked(p.SessionID)
		p.needsInvite = true
		return
	}
	s.pending = slices.DeleteFunc(s.pending, func(q *pendingAnswer) bool { return q == p })
	s.showWaitingLocked()
	ctx := newExchangeContext(s.ctx)
	ex := &exchange{ctx: ctx, cancel: ctx.cancel, authority: ctx, opened: make(chan struct{}), answering: true, answer: p, wakeStart: -1, notified: map[string]bool{}, times: &exchangeTimes{}, turnAt: turnAt, factPending: !p.line}
	s.capExchange(ex)
	ex.dropsAtOpen = s.cfg.Tap.Dropped()
	s.takeFloorLocked(ex)
	// A held answer names its own session; one that names none takes the
	// session as a wake would (sessionMark, sessionLocked).
	sessionID, starts := s.sessionMark()
	if p.SessionID != "" {
		sessionID = p.SessionID
	}
	ex.openSeq = starts
	ex.x = Exchange{SessionID: sessionID, WakeAt: time.Now(), IssueKey: p.IssueKey, Recent: s.recentLocked(), Tap: s.tapFor(voice, 0), Out: exchangeOutput{s: s, ex: ex}}
	d, ok := voice.(TurnDriver)
	s.hookLocked(ex, ok && d.DrivesTurn())
	s.bindMeetingLocked(ex, sessionID)
	x := s.modelViewLocked(ex, &ex.x)
	sayCtx, release := context.Context(ex.ctx), func() {}
	if p.hand != nil && p.hand.Context != nil {
		// A hand's words run under a context done once their exchange or the
		// hand's membership is, the membership read at each check
		// (joinContexts): its end stops them at once, wherever they have got
		// to, and ends their exchange.
		var stopJoin func()
		sayCtx, stopJoin = joinContexts(ex.ctx, p.hand.Context)
		stopHand := context.AfterFunc(p.hand.Context, func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.handEndedLocked(ex, p)
		})
		release = func() { stopJoin(); stopHand() }
		ex.sayCtx = sayCtx
	}
	s.spawn(func() {
		defer release()
		// The ledger may have dropped it since it came ("Wispr, never mind",
		// drop_held): such an answer is never spoken, and stays in writing.
		if p.TaskID != "" && p.hand == nil && !p.line && !s.cfg.Concierge.Holds(ex.ctx, p.TaskID) {
			s.logf("voice: a held answer the ledger dropped is not spoken (task %s)", p.TaskID)
			s.mu.Lock()
			s.endLocked(ex, false, "its answer was dropped")
			s.mu.Unlock()
			return
		}
		s.open(ex, voice, &x, false)
		select {
		case <-ex.opened:
		case <-ex.ctx.Done():
			return
		}
		s.mu.Lock()
		sess := ex.session
		if p.hand != nil && !p.hand.live() {
			// Its membership ended after the invitation: withdrawn, not said.
			s.handEndedLocked(ex, p)
			s.mu.Unlock()
			return
		}
		s.addOwnLocked(p.Text, time.Now())
		s.mu.Unlock()
		if sess == nil {
			return
		}
		if err := sess.Say(sayCtx, p.Text, Answer); err != nil {
			s.logf("voice: speak a held answer: %v", err)
			s.mu.Lock()
			if p.hand != nil && p.hand.Context != nil && p.hand.Context.Err() != nil {
				// Its membership ended while the words were on their way.
				s.handEndedLocked(ex, p)
				s.mu.Unlock()
				return
			}
			if ex.ctx.Err() == nil {
				s.errorLocked(p.SessionID)
			}
			s.mu.Unlock()
			// Not heard: it waits for "Wispr, go ahead" again, unless a stop
			// already put it back.
			s.mu.Lock()
			if !ex.ended && !p.line && ex.ctx.Err() == nil {
				s.waitAgainLocked(p)
			}
			s.mu.Unlock()
		} else {
			s.mu.Lock()
			ex.said = true
			s.mu.Unlock()
		}
		if s.finish(ex, p.SessionID) {
			s.heardOut(p)
		}
	})
}

// handEndedLocked ends ex, whose words are hand p's, as p's membership ended:
// p is withdrawn, never spoken and never put back, and the words are cut.
// It runs once for p, whichever of the membership's end and the failed Say
// comes first.
func (s *Supervisor) handEndedLocked(ex *exchange, p *pendingAnswer) {
	if ex.answer != p {
		return
	}
	ex.answer = nil
	s.pending = slices.DeleteFunc(s.pending, func(q *pendingAnswer) bool { return q == p })
	s.showWaitingLocked()
	s.handDoneLocked(p, HandWithdrawn)
	s.endLocked(ex, true, "its membership ended")
}

// tapFor opens the tap for voice when it drives its own turn and so hears the
// room (voices B and C), replaying replay of the ring. Voice A never reads room
// audio, so it gets none: nothing is copied or dropped for it.
func (s *Supervisor) tapFor(voice Voice, replay time.Duration) <-chan audio.Frame {
	if d, ok := voice.(TurnDriver); !ok || !d.DrivesTurn() {
		return nil
	}
	return s.cfg.Tap.Open(replay)
}

func (s *Supervisor) spoken(taskID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.cfg.Concierge.Spoken(ctx, taskID); err != nil {
		s.logf("voice: record a held answer as spoken: %v", err)
	}
}

func (s *Supervisor) dropped(taskID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.cfg.Concierge.Dropped(ctx, taskID); err != nil {
		s.logf("voice: record a held answer as dropped: %v", err)
	}
}

// offerAnswers takes holders' answers as they land, and speaks each once the
// light is red and the room silent, unless a stop came after its question.
func (s *Supervisor) offerAnswers() {
	tick := time.NewTicker(min(s.cfg.SilenceWait/4, 250*time.Millisecond))
	defer tick.Stop()
	answers := s.cfg.Concierge.Answers()
	for {
		select {
		case <-s.ctx.Done():
			return
		case a, ok := <-answers:
			if !ok {
				answers = nil
				continue
			}
			s.mu.Lock()
			// An answer that lands with the voice off is dropped, as offLocked
			// drops those held when it turns off: it stays in writing on its
			// session's page. So is one the Concierge took off the floor
			// already (takeHeld): it spoke or dropped it in an answer, or a
			// stop put the entry takeHeld made for it back on the floor.
			if _, taken := s.taken[a.TaskID]; !s.closed && !s.offLocked() && (!taken || a.TaskID == "") {
				// It waits for "Wispr, go ahead" unless the floor stayed free
				// since its question (R7): no stop and no room word since t0.
				// t0 is the end of the last turn of the exchange that asked,
				// so a reply to Wispr's own question ("The first one.") is part
				// of the exchange, not room speech. One that does not say when
				// it was asked waits too.
				t0 := a.AskedAt
				if lt := s.lastTimes; lt != nil && !lt.wakeAt.After(a.AskedAt) && lt.lastTurnEnd.After(t0) {
					t0 = lt.lastTurnEnd
				}
				stoppedSince := !s.lastStopAt.IsZero() && !s.lastStopAt.Before(a.AskedAt)
				talkedSince := !s.lastRoomWord.IsZero() && s.lastRoomWord.After(t0)
				s.arrivals++
				s.pending = append(s.pending, &pendingAnswer{PendingAnswer: a, arrived: s.arrivals, arrivedAt: time.Now(), expires: time.Now().Add(s.cfg.AnswerWait), needsInvite: a.AskedAt.IsZero() || stoppedSince || talkedSince})
				s.showWaitingLocked()
				s.timing("answer_ready", a.SessionID, monoclock.Now())
				select {
				case s.notes <- [2]string{EventAnswerReady, a.SessionID}:
				default:
					s.logf("voice: dropped a %s event", EventAnswerReady)
				}
			}
			s.mu.Unlock()
		case <-tick.C:
		}
		s.offer()
	}
}

// offer chimes each held answer and raised hand once while the light reads
// red, and speaks by itself the oldest answer that needs no invitation, once
// the room is silent. It takes down the hands that expired or were withdrawn.
// While a "Wispr, never mind" waits for the Concierge, answers wait: the one
// it may drop must not sound or speak first. Hands do not wait for it.
func (s *Supervisor) offer() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropEndedLocked()
	if s.closed || s.offLocked() {
		return
	}
	now := time.Now()
	s.dropExpiredLocked(now)
	s.dropWithdrawnLocked()
	if len(s.pending) == 0 || !s.cfg.Red() {
		return
	}
	holdAnswers := s.neverMinds > 0
	if ex := s.ex; ex != nil && !s.idleLocked(ex) {
		return
	}
	// The answer sound first, then the hand sound: each sounds for its own.
	hands := holdAnswers || !slices.ContainsFunc(s.pending, func(p *pendingAnswer) bool { return !p.chimed && p.hand == nil })
	unchimed := slices.ContainsFunc(s.pending, func(p *pendingAnswer) bool { return !p.chimed && (p.hand != nil) == hands })
	if unchimed {
		// The sound waits for a gap with no transcript word (R10). One sound
		// for every answer, or every hand, that has not had one: those that
		// land together, or while their sound is being made, share it, so
		// sounds never overlap on the one input. The other sound plays first,
		// and a sound whose every frame is written plays out before the next
		// begins: a hand raised then is not counted as sounded by it.
		if s.voiceSpeaking || now.Sub(s.lastHeard) < s.cfg.SoundGap {
			return
		}
		if s.chimeCancel != nil && (s.chimeHands != hands || s.chimeDraining) {
			return
		}
		var owners []*pendingAnswer
		for _, p := range s.pending {
			if (p.hand != nil) == hands && !p.chimed {
				p.chimed = true
				owners = append(owners, p)
			}
		}
		s.chimedAt = now
		if s.chimeCancel != nil { // the sound under way sounds for these too
			s.chimeOwners = append(s.chimeOwners, owners...)
			s.chimeCtx.own(owners)
			return
		}
		pcm, event := AnswerChime(), "answer_chime"
		if hands {
			pcm, event = HandChime(), "hand_chime"
		}
		sessionID := owners[len(owners)-1].SessionID
		var meeting context.Context
		if s.cfg.Meeting != nil && sessionID != "" {
			meeting = s.cfg.Meeting(sessionID)
		}
		ctx := newSoundContext(s.ctx, meeting, owners)
		s.chimeCancel, s.chimeCtx, s.chimeHands, s.chimeOwners = ctx.cancel, ctx, hands, owners
		s.spawn(func() {
			pb, err := s.playChime(ctx, pcm, func(at monoclock.Stamp) { s.timing(event, sessionID, at) })
			if err == nil {
				s.mu.Lock()
				if ctx == s.chimeCtx {
					s.chimeDraining = true
				}
				s.mu.Unlock()
				// Its owners keep it until the speaker has played its last
				// frame, however late: only then has it sounded, and until then
				// their going cuts it (endOrphanSoundsLocked).
				err = pb.Drain(ctx)
			}
			ctx.cancel()
			s.mu.Lock()
			defer s.mu.Unlock()
			if ctx != s.chimeCtx {
				return // cut meanwhile
			}
			s.chimeCancel, s.chimeCtx, s.chimeOwners, s.chimeDraining = nil, nil, nil, false
			if err != nil {
				// Its own authority ended it (its meeting, or the membership of
				// its last hand): what is still queued of it plays no further.
				s.cancelChimeLocked()
			}
		})
		return
	}
	if holdAnswers {
		return // an answer speaks by itself only once no never mind waits
	}
	quietSince := s.lastHeard
	for _, t := range []time.Time{s.voiceEnded, s.chimedAt} {
		if t.After(quietSince) {
			quietSince = t
		}
	}
	if s.voiceSpeaking || now.Sub(quietSince) < s.cfg.SilenceWait {
		return
	}
	for _, p := range s.pending {
		if !p.needsInvite {
			if ex := s.ex; ex != nil {
				s.endLocked(ex, false, "a holder's answer takes the floor")
			}
			s.speakLocked(p, now)
			return
		}
	}
}

// idleLocked reports whether ex holds the floor only by its follow-up window,
// with no turn begun, no tool call and no speech: a held answer may then
// sound and speak without waiting for the window to run out.
func (s *Supervisor) idleLocked(ex *exchange) bool {
	if ex.ended || ex.answer != nil || s.voiceSpeaking {
		return false
	}
	if ex.drives {
		return ex.followUpTimer != nil && ex.toolCalls == 0
	}
	return ex.followUp && !ex.answering && s.turnOf(ex) == ""
}

// stopLocked ends the exchange holding the floor for reason, and makes every
// held answer wait for an invitation.
func (s *Supervisor) stopLocked(reason string) {
	stamp := monoclock.Now()
	now := stamp.Wall
	s.lastStopAt = now
	sessionID := s.cfg.Session()
	if s.ex != nil && s.ex.x.SessionID != "" {
		sessionID = s.ex.x.SessionID
	}
	s.timing("stop", sessionID, stamp, "reason", reason)
	for _, p := range s.pending {
		p.needsInvite = true
	}
	// The notification sounds stop with the rest, even one whose playback
	// has not begun; a stop is heard as dismissing them, so they do not sound
	// again for it.
	s.cutChimeLocked(false)
	if ex := s.ex; ex != nil {
		s.endLocked(ex, true, reason)
	}
}

// endLocked ends ex. cut says a stop or a barge-in ended it: its voice and
// chime are cut at once, and a held answer cut within ReplayWindow stays
// pending. An exchange whose context already ended, as a meeting's end ends
// it before its callback runs, has its voice and chime cut too, with no
// replay: a refused write stops none of the samples the speaker holds. A
// held answer its Concierge spoke and did not hear to its end takes R11's
// rule too (settleHeldLocked), and goes back on the floor at any end but
// such a one.
func (s *Supervisor) endLocked(ex *exchange, cut bool, reason string) {
	if ex.ended {
		return
	}
	s.takeBackLocked(ex) // the exchange's last parse is final: no later segment of it can restore what it cut
	silence := cut || ex.ctx.Err() != nil
	for _, h := range ex.held {
		s.settleHeldLocked(h, cut || ex.ctx.Err() == nil)
	}
	ex.held = nil
	// Its session settles as it ends: the start it waited for, if that start
	// has settled by now, is its, whatever session is current. One that never
	// settled leaves its session unknown: the timing events held for it
	// report with none, and the log says so.
	s.sessionLocked(ex)
	if ex.x.SessionID == "" && len(ex.unsent) > 0 {
		s.logf("voice: the exchange ended before its recording session (start %d) settled; its %d held timing lines name no session, as its session is unknown", ex.openSeq+1, len(ex.unsent))
	}
	// The question log's turn ends with ex: cut by a stop, a barge-in or the
	// meeting's end, unless a never mind or a failure ended it (endedAs). An
	// answer of a driving voice that no speech of its own played, at an end
	// with no cut, as the follow-up window's, is unconfirmed: nothing failed,
	// and nothing shows it was spoken (answerSpeechLocked).
	how := ex.endedAs
	if how == "" && silence {
		how = OutcomeStopped
	}
	for _, q := range slices.Clone(ex.questions) {
		cut := how
		if cut == "" && ex.drives && q.answered && !q.playing {
			cut = OutcomeUnconfirmed
		}
		s.settleQuestionLocked(ex, q, cut)
	}
	ex.ended = true
	s.roomChangedLocked(ex) // a delegation waiting for a final ends its wait
	if ex.unbindMeeting != nil {
		ex.unbindMeeting()
	}
	s.sendUnsentLocked(ex)
	if ex.timer != nil {
		ex.timer.Stop()
	}
	if ex.idle != nil {
		ex.idle.Stop()
	}
	if s.ex == ex {
		s.ex = nil
		close(s.floor)
	}
	s.cfg.Tap.CloseOut()
	if dropped := s.cfg.Tap.Dropped() - ex.dropsAtOpen; dropped > 0 {
		s.logf("voice: the tap dropped %d frames of room audio the voice read too slowly", dropped)
	}
	if p := ex.answer; cut && p != nil && !p.line {
		switch {
		case ex.spokeAt.IsZero() || time.Since(ex.spokeAt) < s.cfg.ReplayWindow:
			s.waitAgainLocked(p)
		case p.hand != nil:
			s.handDoneLocked(p, HandSpoken)
		default:
			s.spawn(func() { s.spoken(p.TaskID) })
		}
	}
	sess := ex.session
	s.logf("voice: exchange ended (%s)", reason)
	// Its context first, then the speaker, both at once under the lock: a
	// chime or a speech whose playback begins after this cannot play, and a
	// cut landing late can never end the next exchange's chime. The voice's
	// own interrupt and close may wait on its vendor, so they run apart.
	ex.cancel()
	if silence {
		s.cfg.Speaker.Cancel(audio.InputVoice)
		s.cutChimeLocked(true)
	}
	s.spawn(func() {
		if sess == nil {
			return
		}
		if silence {
			sess.Interrupt()
		}
		if err := sess.Close(); err != nil {
			s.logf("voice: close the voice: %v", err)
		}
	})
}

// takeFloorLocked makes ex the exchange holding the floor, and cuts other
// speech on the voice input, such as POST /api/tts/speak, whether or not it
// has sounded yet, and the answer sound. Speech begun after this waits for
// the floor (WithFloor).
func (s *Supervisor) takeFloorLocked(ex *exchange) {
	s.ex = ex
	s.floor = make(chan struct{})
	s.cfg.Speaker.Cancel(audio.InputVoice)
	s.cutChimeLocked(true) // a notification sound gives way to the exchange, and sounds again after it
}

// noteLocked queues a /ws event for ex, once per kind.
func (s *Supervisor) noteLocked(ex *exchange, kind, sessionID string) {
	if ex.notified[kind] {
		return
	}
	ex.notified[kind] = true
	select {
	case s.notes <- [2]string{kind, sessionID}:
	default:
		s.logf("voice: dropped a %s event", kind)
	}
}

func (s *Supervisor) sendNotes() {
	for {
		select {
		case n := <-s.notes:
			s.cfg.Notify(n[0], n[1])
		case <-s.ctx.Done():
			return
		}
	}
}

// onAudible reports in the timing log when a sound on any of the speaker's
// inputs, the chime's or the voice's, left the speaker's buffer for the
// device, by the stream's own account (audio.AudibleEvent): the acceptance
// driver times the answer against the chime in one recording of the room,
// and the device's latency, the same for both, cancels. The line is stamped
// at that instant on both clocks (AudibleEvent.At), so its at_mono_ns is its
// audible_mono_ns, CLOCK_MONOTONIC, the driver's clock. It names its speech
// (speech), as the voice's first_audio and speech_end lines do, so that the
// driver times an answer by its own speech's line, not another's. A line
// heard during an exchange names its session, held until it has one, as its
// other timing lines are (exTimingLocked); any other names the session now.
func (s *Supervisor) onAudible(e *audio.AudibleEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kv := []any{"input", e.Input, "speech", e.Speech, "audible_mono_ns", e.At.Mono, "audible_lead_ns", e.Lead, "audible_err_ns", e.Err, "disruptions", e.Disruptions}
	if s.ex != nil {
		s.exTimingLocked(s.ex, "audible", e.At, kv...)
		return
	}
	s.timing("audible", s.sessionNow(), e.At, kv...)
}

// onSpeech follows the voice input's speech, for barge-in and the own-speech
// filter. A speech is the exchange's whose playback started it, as the
// speaker's report says (audio.SpeechEvent.Owner), whenever the report
// comes: the exchange may have ended, and others taken the floor, since. A
// speech no exchange's playback started, such as POST /api/tts/speak, is no
// exchange's. speechEx is the exchange whose speech plays now, for barge-in.
func (s *Supervisor) onSpeech(e *audio.SpeechEvent) {
	if e.Input != audio.InputVoice {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.voiceSpeaking = e.Started
	at := monoclock.Stamp{Wall: e.At, Mono: e.AtMono}
	ex, _ := e.Owner.(*exchange)
	if ex != nil {
		s.sessionLocked(ex)
	}
	if e.Started {
		s.speechEx = ex
		s.voiceStarted, s.voiceMono = e.At, e.AtMono
		s.speechSession = nil
		if ex == nil {
			id := s.sessionNow()
			s.speechSession = &id
		}
	} else {
		s.speechEx = nil
		s.voiceEnded = time.Now()
		switch {
		case ex != nil:
			s.exTimingLocked(ex, "speech_end", at, "speech", e.Speech)
		case s.speechSession != nil:
			s.timing("speech_end", *s.speechSession, at, "speech", e.Speech)
		default: // it began before the Supervisor listened
			s.timing("speech_end", s.sessionNow(), at, "speech", e.Speech)
		}
		s.speechSession = nil
	}
	if ex == nil {
		return
	}
	ex.playLocked(e)
	s.touchLocked(ex)
	if ex.drives {
		s.driverSpeechLocked(ex, e.Started, e.Cancelled, e.At)
	}
	// The first audio's and the fact's timings are a running exchange's: a
	// late report of an ended exchange's speech carries only its spoken.
	if !e.Started || ex.ended {
		return
	}
	// A start reported late, of a speech begun before the turn was asked, is
	// no audio of its answer.
	for _, q := range ex.questions {
		if q.firstAudio.IsZero() && !e.At.Before(q.q.AskedAt) {
			q.firstAudio = e.At
		}
	}
	if !ex.turnAt.IsZero() && !ex.firstOutDone {
		ex.firstOutDone = true
		s.exTimingLocked(ex, "first_audio", at, "speech", e.Speech)
		s.logf("voice: first spoken audio %v after the turn ended", e.At.Sub(ex.turnAt).Round(time.Millisecond))
	}
	if ex.factPending {
		ex.factPending, ex.factDone = false, true
		s.exTimingLocked(ex, "fact_audio", at)
	}
}

// addOwnLocked keeps the words of text, which Wispr speaks, for the own-speech
// filter. It forgets the words of lines said more than ownWordsKept before
// now, or before the exchange holding the floor began, or its latest cut, or
// its oldest span, whichever is earliest: a word said in a span is matched
// against the lines said up to ownWordsKept before that span began
// (ownSetLocked), a span can begin with its start event still queued, and an
// echo of an old speech, however late its result, must still be found its
// own.
func (s *Supervisor) addOwnLocked(text string, now time.Time) {
	words := map[string]bool{}
	for _, w := range strings.Fields(text) {
		if n := normWord(w); n != "" {
			words[n] = true
		}
	}
	base := now
	if ex := s.ex; ex != nil {
		from := ex.wakeAt
		if ex.cutAt.After(from) {
			from = ex.cutAt
		}
		if len(ex.played) > 0 && ex.played[0].from.Before(from) {
			from = ex.played[0].from
		}
		if !from.IsZero() && from.Before(base) {
			base = from
		}
	}
	horizon := base.Add(-ownWordsKept)
	kept := s.own[:0]
	for _, o := range s.own {
		if o.at.After(horizon) {
			kept = append(kept, o)
		}
	}
	kept = append(kept, ownWords{words: words, at: now})
	s.own = kept
}

// ownSetLocked returns the words of Wispr's lines that words said at said,
// by when they were captured (Transcript.saidBy), could be heard back from:
// if it was speaking, or had stopped less than echoHold before; else nil. A
// word said in, or just after, a speech of the exchange holding the floor
// matches the lines said from ownWordsKept before that speech began,
// however long it played. A word said where no span is kept, as after a
// cut, matches the lines said up to ownWordsKept before it. A line the
// Supervisor read after the speech ended still matches: a voice's text can
// be read late, after its audio played, so the line is kept by when it was
// read, which can hide a talk-over by a later line with the same words, as
// on main.
func (s *Supervisor) ownSetLocked(said time.Time) map[string]bool {
	if !s.voiceSpeaking && said.Sub(s.voiceEnded) >= echoHold {
		return nil
	}
	from := said.Add(-ownWordsKept)
	if s.ex != nil {
		if sp, ok := s.ex.spanBefore(said); ok {
			from = sp.from.Add(-ownWordsKept)
		}
	}
	set := map[string]bool{}
	for _, o := range s.own {
		if o.at.After(from) {
			for w := range o.words {
				set[w] = true
			}
		}
	}
	return set
}

// ownLocked reports whether words, said at said, are Wispr's own, heard
// back: most of them are words it is speaking, or just spoke.
func (s *Supervisor) ownLocked(words []Word, said time.Time) bool {
	set := s.ownSetLocked(said)
	if len(set) == 0 || len(words) == 0 {
		return false
	}
	matched := 0
	for _, w := range words {
		if set[normWord(w.Text)] {
			matched++
		}
	}
	return matched*10 >= 6*len(words)
}

// overWord is a word said over the voice, by its start and end on the
// capture clock (Word.At).
type overWord struct {
	at, endAt time.Time
}

// bargesIn reports two words, not backchannels and not Wispr's own, that
// start within bargeInGap of each other, each said while ex's voice played
// since its latest cut (talksOver): two of t, or carried, the last such word
// of the final result before t, then one of t said after it ended. Words are
// spaced by when they were captured, not by their places in Deepgram's
// stream, which a drop of the send queue or a new socket moves; a word with
// no capture time pairs only within its result, by its socket start. A word
// of t that starts before the carried word ended, or with it, is that word's
// audio again, however short, and no second word. It also returns t's last
// such timed word, read to the end of t also once a pair is found: a final
// read while the voice is quiet carries it to the voice's next speech. The
// words of the question the voice answers were said before it played,
// whenever their result comes: Deepgram can send it seconds after the voice
// began, and they talk over nothing.
func bargesIn(t *Transcript, own map[string]bool, ex *exchange, carried *overWord) (bool, *overWord) {
	if carried != nil && !ex.talksOver(carried.at) {
		carried = nil
	}
	cut := false
	var prev *Word
	var last *overWord
	for i := range t.Words {
		w := &t.Words[i]
		n := normWord(w.Text)
		at := t.heardAt(w)
		if n == "" || backchannels[n] || own[n] || !ex.talksOver(at) {
			continue
		}
		if !w.At.IsZero() {
			cur := &overWord{at: w.At, endAt: w.At.Add(time.Duration(math.Round((w.End - w.Start) * float64(time.Second))))}
			if carried != nil && cur.at.After(carried.at) && !cur.at.Before(carried.endAt) && cur.at.Sub(carried.at) <= bargeInGapDuration {
				cut = true
			}
			last = cur
		}
		if prev != nil && startedNear(prev, w) {
			cut = true
		}
		prev = w
	}
	return cut, last
}

// bargeInGapDuration is bargeInGap as a duration.
const bargeInGapDuration = time.Duration(bargeInGap * float64(time.Second))

// startedNear reports whether b, a word of the same result after a, started
// within bargeInGap of it: by when each was captured when both were timed,
// else by their socket starts, on the one socket a result comes from.
func startedNear(a, b *Word) bool {
	if !a.At.IsZero() && !b.At.IsZero() {
		d := b.At.Sub(a.At)
		return d >= 0 && d <= bargeInGapDuration
	}
	return b.Start-a.Start <= bargeInGap
}

// heardAt is when w, a word of t or nil, was said: when its start was
// captured, or, untimed, when its result arrived.
func (t *Transcript) heardAt(w *Word) time.Time {
	if w == nil || w.At.IsZero() {
		return t.At
	}
	return w.At
}

// saidBy is when t's last word was said, by its capture time (heardAt), or
// when t came with no words: the own-speech filter asks whether the voice
// could be heard back then, not when the result arrived, which can be
// seconds later.
func (t *Transcript) saidBy() time.Time {
	if len(t.Words) == 0 {
		return t.At
	}
	var by time.Time
	for i := range t.Words {
		if at := t.heardAt(&t.Words[i]); at.After(by) {
			by = at
		}
	}
	return by
}

// endsAt is when t's last word ended, by capture (heardAt and its length),
// or when t came with no words: where a speech_final on it ends the
// utterance.
func (t *Transcript) endsAt() time.Time {
	if len(t.Words) == 0 {
		return t.At
	}
	last := &t.Words[len(t.Words)-1]
	return t.heardAt(last).Add(time.Duration(math.Round((last.End - last.Start) * float64(time.Second))))
}

// saidAfter reports whether a word of t was said after since.
func (t *Transcript) saidAfter(since time.Time) bool {
	if len(t.Words) == 0 {
		return t.At.After(since)
	}
	for i := range t.Words {
		if t.heardAt(&t.Words[i]).After(since) {
			return true
		}
	}
	return false
}

func (s *Supervisor) keepRecentLocked(t *Transcript, now time.Time) {
	speaker := -1
	if len(t.Words) > 0 {
		speaker = t.Words[0].Speaker
	}
	kept := s.recent[:0]
	for _, r := range s.recent {
		if now.Sub(r.At) < recentKept {
			kept = append(kept, r)
		}
	}
	s.recentSeq++
	s.recentOf = t
	kept = append(kept, TurnText{Speaker: speaker, Text: strings.TrimSpace(t.Text), At: now, seq: s.recentSeq})
	s.recent = kept
}

// takeBackLocked makes ex's last cut of the room's recent words final, in the
// Supervisor's own and the exchange's (withTexts): no later answer, of this
// exchange or a later one, hears words the room cancelled (Main, after Sol's
// tenth review of #191). It runs only as ex ends (endLocked), when no later
// segment of ex can restore what the parse cut. Until then the history is a
// view of the retained segments (cutTextsLocked), never a deletion: a
// quotation still open when its "cancel" is heard may close later, and the
// words it quoted are no take-back (Main, after Sol's thirteenth and
// twenty-second reviews of #191). Only ex's finals' own entries change, never
// another speaker's or another exchange's matching words (Sol's eleventh
// review). Words older than recentKept leave the history as they age
// (recentLocked), cut or not.
func (s *Supervisor) takeBackLocked(ex *exchange) {
	s.dropRecentLocked(ex, s.cutTextsLocked(ex))
}

// cutTextsLocked is the room's recent words as the model may read them now:
// each of ex's finals as the one parse over every segment ex holds leaves it
// (historyTextsLocked). The model's history and the request are cut by that
// same parse, so words withdrawn from one leave the other (Sol's twenty-first
// review of #191, finding 4), and words a closing quote restores to one come
// back to the other (Sol's twenty-second review).
func (s *Supervisor) cutTextsLocked(ex *exchange) map[uint64]string {
	return s.historyTextsLocked(ex)
}

// hookLocked gives ex's Exchange the Supervisor's hooks: the answer tool,
// the room's words, the claim and the voice's own answers, whether its voice
// drives its turn, and the floor the Concierge reads, speaks held answers
// from and drops them off (Floor, TakeHeld, DropHeld).
func (s *Supervisor) hookLocked(ex *exchange, drives bool) {
	ex.x.Tools, ex.x.Room, ex.x.Claim, ex.x.Answered = exchangeTools{s: s, ex: ex}, s.roomOf(ex), s.claimOf(ex), s.answeredOf(ex)
	ex.x.DrivesTurn, ex.x.Floor = drives, s.floorNow
	ex.x.TakeHeld = func(answer PendingAnswer) bool { return s.takeHeld(ex, &answer) }
	ex.x.DropHeld = func(taskID string) bool { return s.dropHeld(ex, taskID) }
}

// floorNow is what waits on the floor now (Exchange.Floor): the held answers
// and raised hands not yet spoken, expired or withdrawn, oldest first, each
// with whether its sound played, with whether the light reads red, which
// sounds offer holds back now, and the voice in use.
func (s *Supervisor) floorNow() Floor {
	var engine string
	if v, err := s.cfg.Voice(); err == nil && v != nil {
		if named, ok := v.(NamedEngine); ok {
			engine = named.Engine()
		}
	}
	recording := s.cfg.Red()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropEndedLocked()
	s.dropExpiredLocked(time.Now())
	s.dropWithdrawnLocked()
	f := Floor{Recording: recording, Engine: engine}
	// offer's gates: no sound starts while an exchange holds the floor,
	// another sound plays, the voice speaks, or within SoundGap of the last
	// word heard; and a never mind that waits holds the answer sound too.
	busy := (s.ex != nil && !s.idleLocked(s.ex)) || s.chimeCancel != nil || s.voiceSpeaking || time.Since(s.lastHeard) < s.cfg.SoundGap
	f.AnswerSoundHeld, f.HandSoundHeld = busy || s.neverMinds > 0, busy
	for _, p := range s.pending {
		if p.line {
			continue
		}
		w := Waiting{TaskID: p.TaskID, IssueKey: p.IssueKey, Arrived: p.arrivedAt, Expires: p.expires, NeedsInvite: p.needsInvite, Sounded: p.chimed}
		if p.hand != nil {
			w = Waiting{IssueKey: p.hand.IssueKey, Hand: true, Agent: p.hand.Name, Arrived: p.arrivedAt, Expires: p.hand.Expires, NeedsInvite: true, Sounded: p.chimed}
		}
		f.Waiting = append(f.Waiting, w)
	}
	return f
}

// takeHeld takes the held answer of task answer.TaskID for ex's answer to
// speak (Exchange.TakeHeld of ex), as an invitation's exchange takes its
// own: off the floor while it plays (heldSpeech), heard once it played to
// its end (heldPlayedLocked), and back on the floor when the voice did not
// say it or a stop came within ReplayWindow (settleHeldLocked). It reports
// whether the answer waited. One whose announcement has not come yet gets
// its floor entry from answer, so it goes back on the floor as one that
// waited does; one with no text, which the room heard already, never goes
// back. One that ex took and has not said yet is not taken twice. Its task
// is remembered, with the session of the answer or else of ex, so its
// announcement, when it comes, adds no second entry (offerAnswers).
func (s *Supervisor) takeHeld(ex *exchange, answer *PendingAnswer) bool {
	taskID := answer.TaskID
	if taskID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ex.ended || slices.ContainsFunc(ex.held, func(h *heldSpeech) bool { return h.taskID == taskID && h.text == "" }) {
		return false
	}
	h := &heldSpeech{taskID: taskID, sessionID: ex.x.SessionID}
	s.pending = slices.DeleteFunc(s.pending, func(p *pendingAnswer) bool {
		if p.hand != nil || p.line || p.TaskID != taskID {
			return false
		}
		h.p, h.sessionID = p, p.SessionID
		return true
	})
	waited := h.p != nil
	if !waited && answer.Text != "" {
		s.arrivals++
		h.p = &pendingAnswer{PendingAnswer: *answer, arrived: s.arrivals, arrivedAt: time.Now(), needsInvite: true}
		if answer.SessionID != "" {
			h.sessionID = answer.SessionID
		}
	}
	ex.held = append(ex.held, h)
	s.taken[taskID] = h.sessionID
	if waited {
		s.showWaitingLocked()
	}
	return waited
}

// dropHeld takes the held answer of task taskID off the floor for good
// (Exchange.DropHeld of ex): the Concierge dropped it unheard. It reports
// whether the answer waited. Its task is remembered, as takeHeld's is.
func (s *Supervisor) dropHeld(ex *exchange, taskID string) bool {
	if taskID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sessionID := ex.x.SessionID
	waited := false
	s.pending = slices.DeleteFunc(s.pending, func(p *pendingAnswer) bool {
		if p.hand != nil || p.line || p.TaskID != taskID {
			return false
		}
		waited, sessionID = true, p.SessionID
		return true
	})
	s.taken[taskID] = sessionID
	// One ex's answer took to speak is retired too: neither heard nor put
	// back, whatever its speech does.
	for _, h := range ex.held {
		if h.taskID == taskID {
			h.dropped = true
		}
	}
	if waited {
		s.showWaitingLocked()
	}
	return waited
}

// heardHeldLocked records h, a held answer ex's answer spoke, heard
// (Concierge.Spoken), unless the Concierge dropped it (dropHeld).
func (s *Supervisor) heardHeldLocked(h *heldSpeech) {
	if h.dropped {
		return
	}
	id := h.taskID
	s.spawn(func() { s.spoken(id) })
}

// restoreHeldLocked puts h, a held answer the room did not hear, back on
// the floor, unless it has no entry there or the Concierge dropped it.
func (s *Supervisor) restoreHeldLocked(h *heldSpeech) {
	if h.p != nil && !h.dropped {
		s.waitAgainLocked(h.p)
	}
}

// heldTextLocked gives text, which ex's answer says as a holder's answer
// (Answer), to the oldest held answer ex took that has no text yet, and
// returns it; nil when there is none.
func (ex *exchange) heldTextLocked(text string) *heldSpeech {
	for _, h := range ex.held {
		if h.text == "" {
			h.text = text
			return h
		}
	}
	return nil
}

// unsaidHeldLocked puts h, a held answer the voice did not say, back on
// the floor, unspoken, unless ex let it go already.
func (s *Supervisor) unsaidHeldLocked(ex *exchange, h *heldSpeech) {
	i := slices.Index(ex.held, h)
	if i < 0 {
		return
	}
	ex.held = slices.Delete(ex.held, i, i+1)
	s.restoreHeldLocked(h)
}

// heldPlayedLocked records each held answer ex's voice took as spoken: its
// speech played to its end. One it never got goes back on the floor.
func (s *Supervisor) heldPlayedLocked(ex *exchange) {
	for _, h := range ex.held {
		if h.given.IsZero() {
			s.settleHeldLocked(h, true)
			continue
		}
		s.heardHeldLocked(h)
	}
	ex.held = nil
}

// settleHeldLocked settles h, a held answer whose speech did not play to its
// end, by R11's rule for an invitation's: heard once its last frame played
// (playedToEnd), whether or not heldCompleted's wait has run out yet, or
// once ReplayWindow of its own audio played (heldSpeech.playedOf); else back
// on the floor, unspoken, when putBack. One none of whose audio played is
// never heard.
func (s *Supervisor) settleHeldLocked(h *heldSpeech, putBack bool) {
	switch played, ok := h.playedOf(); {
	case h.playedToEnd(), ok && played > 0 && played >= s.cfg.ReplayWindow:
		s.heardHeldLocked(h)
	case putBack:
		s.restoreHeldLocked(h)
	}
}

// playedToEnd reports whether h's last frame has played: voice A reported
// where its audio ends (EventTextWritten), and its playback took that much
// (Played). The output may take audio ahead of the wall clock, so this can
// hold before heldCompleted's wait runs out.
func (h *heldSpeech) playedToEnd() bool {
	if h.pb == nil || !h.written {
		return false
	}
	played, ok := playedOf(h.pb)
	return ok && played >= h.end
}

// playedOf is how much of h's own audio the room heard: for a voice that
// reports its texts' audio, what its playback took from h's first frame on,
// up to its last; for another, the time since its audio began. ok is false
// when none of it can be said to have begun.
func (h *heldSpeech) playedOf() (time.Duration, bool) {
	if h.pb != nil {
		played, ok := playedOf(h.pb)
		if !ok {
			return 0, false
		}
		played -= h.start
		if h.written {
			played = min(played, h.end-h.start)
		}
		return max(played, 0), true
	}
	if !h.from.IsZero() {
		return time.Since(h.from), true
	}
	return 0, false
}

// heldCompleted waits until h, a held answer voice A was given to say in
// ex's answer, whose last frame is queued (EventTextWritten), has played to
// its own end on its own playback: heard then, however long the model works
// on after it, and whatever speech follows it in voice A's speech group, so
// a later stop does not put it back. It reads the playback, then waits the
// audio time left to the reply's end before it reads again: no work while
// the audio plays. A reply that did not play to its end settles at the
// exchange's end (settleHeldLocked).
func (s *Supervisor) heldCompleted(ex *exchange, h *heldSpeech) {
	for {
		s.mu.Lock()
		i := slices.Index(ex.held, h)
		if i < 0 || ex.ended {
			s.mu.Unlock()
			return
		}
		played, ok := playedOf(h.pb)
		if !ok || played >= h.end {
			ex.held = slices.Delete(ex.held, i, i+1)
			s.heardHeldLocked(h)
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		left, stop := heldWait(h.end - played)
		select {
		case <-left:
		case <-ex.ctx.Done():
			stop()
			return
		}
	}
}

// heldWait is how heldCompleted waits d, the audio time left to a reply's
// end: a channel that receives once d passed, and what stops it. A test holds
// the wait (HoldHeldWaits), so a stop lands while it waits.
var heldWait = func(d time.Duration) (<-chan time.Time, func() bool) {
	t := time.NewTimer(d)
	return t.C, t.Stop
}

// heldDrained is heldCompleted for a voice that does not report its texts'
// audio: h, the held answer it was given, is heard once pb, the playback its
// text went to, drained.
func (s *Supervisor) heldDrained(ex *exchange, h *heldSpeech, pb Playback) {
	if pb == nil {
		return
	}
	if err := pb.Drain(ex.ctx); err != nil || ex.ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.Index(ex.held, h)
	if i < 0 || ex.ended {
		return
	}
	ex.held = slices.Delete(ex.held, i, i+1)
	s.heardHeldLocked(h)
}

// roomOf is ex's Exchange.Room: the asker's words and the room's recent
// words as a model may read them when a voice calls it, under s.mu, so a
// send after Open never repeats words the room took back since (Main, after
// Sol's fifteenth review of #191). The recent words are the retained store as
// it is now, aged and cut by the one parse (modelViewLocked), as the answer
// tool reads them, never the copy ex opened with: a final retained since is
// in them, and an entry past its two minutes is not (Sol's twenty-third
// review of #191). The asker's words are ex's current turn after its last
// take-back (askerNowLocked). The request is the turn's unclaimed finals
// (requestLocked), read with the Changed that closes at the view's next
// change, so no change falls between the two.
func (s *Supervisor) roomOf(ex *exchange) func() RoomView {
	return func() RoomView {
		s.mu.Lock()
		defer s.mu.Unlock()
		if ex.ended || ex.ctx.Err() != nil {
			return RoomView{}
		}
		now := ex.x
		now.Recent = s.recentLocked()
		x := s.modelViewLocked(ex, &now)
		if asker := s.askerNowLocked(ex); asker != "" {
			x.AskerTurn = asker
		}
		return RoomView{
			Live: true, Asker: x.AskerTurn, Recent: x.Recent, Revision: ex.roomRevision, TakeBacks: ex.takeBacks,
			Turn: ex.x.Turn, Request: s.requestLocked(ex), Changed: s.roomChangesLocked(ex),
		}
	}
}

// claimOf is ex's Exchange.Claim: it commits the request of turn at
// revision, if that is still ex's current request, and marks the exact spans
// of the finals it holds as sent. A view read before a later final, a
// take-back, a new turn or another delegation's claim no longer matches, so
// it claims nothing and its voice reads the room again.
func (s *Supervisor) claimOf(ex *exchange) func(turn, revision uint64) bool {
	return func(turn, revision uint64) bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		if ex.ended || ex.ctx.Err() != nil || turn != ex.x.Turn || revision != ex.roomRevision {
			return false
		}
		spans := s.requestSpansLocked(ex)
		words := s.requestLocked(ex)
		if len(spans) == 0 || words == "" {
			return false
		}
		var span [2]time.Time // when the claimed words were said, for the question log
		for i, sp := range spans {
			own := &ex.owned[sp.final]
			own.sent = sp.from
			if i == 0 || own.from.Before(span[0]) {
				span[0] = own.from
			}
			if i == 0 || own.end.After(span[1]) {
				span[1] = own.end
			}
		}
		if ex.claimedWords == nil {
			ex.claimedWords = map[string]int{}
		}
		ex.claimedWords[words]++
		if ex.claimedSpans == nil {
			ex.claimedSpans = map[string][][2]time.Time{}
		}
		ex.claimedSpans[words] = append(ex.claimedSpans[words], span)
		ex.lastAsked = words
		s.roomChangedLocked(ex)
		return true
	}
}

// ownedFinal is one of the exchange's finals as its requests own it: its
// turn, its words, when they ended, the room's recent entry that holds them
// (seq, 0 for none), and how much of them a request already sent or the voice
// already answered.
type ownedFinal struct {
	turn    uint64
	seq     uint64
	from    time.Time // when its words began, by capture, for the question log
	end     time.Time // when its words ended, as Deepgram timed them
	arrived time.Time // when the final reached the Supervisor
	text    string
	// sent is where the words a claimed request sent begin: text[sent:] was
	// sent, text[:sent] was not. len(text) when none of it was sent, 0 when
	// all of it was, or when the voice answered it by itself. A request sends
	// a final's surviving words up to sent, which is always a suffix of what
	// survives, so one number keeps the whole record.
	sent int
}

// requestSpan is the part of ex.owned[final] a request asks: text[from:sent].
type requestSpan struct{ final, from int }

// requestLocked is ex's current request (RoomView.Request): the words of its
// finals that survive the take-back rule and that no claimed request sent,
// joined in order and keys written (requestSpansLocked).
func (s *Supervisor) requestLocked(ex *exchange) string {
	var words []string
	for _, sp := range s.requestSpansLocked(ex) {
		f := ex.owned[sp.final]
		words = append(words, f.text[sp.from:f.sent])
	}
	return s.keysOfLocked(ex, &ex.requestKeys, strings.Join(strings.Fields(strings.Join(words, " ")), " "))
}

// cutLocked parses every final ex holds for take-backs and quotations, once
// and in order, and returns where, in those finals joined one a line, the
// words after the last take-back begin (0 for none). Turn endpoints are final
// boundaries like any other, so a quotation opened in one turn and closed in a
// later one keeps its "cancel" quoted text, and a take-back in a later turn
// withdraws every earlier word no request asked (Sol's twenty-first review of
// #191, finding 3). Finals a request already sent are parsed too, for the
// quotations they open (Sol's twenty-second review,
// TestParseLaneClaimedQuotePrefix). The request and the history are both
// read from this one parse (requestSpansLocked, historyTextsLocked), each
// time either is read.
func (s *Supervisor) cutLocked(ex *exchange) int {
	if len(ex.owned) == 0 || s.cfg.TakeBack == nil {
		return 0
	}
	// The parse reads only the finals' words, which never change once kept,
	// and ex.owned only grows: with no final since, the last parse stands.
	// Every read of the request and the history comes here, under s.mu, which
	// a speech's start waits for (Sol's twenty-third review of #191).
	if ex.parsedOf != len(ex.owned) {
		ex.parsedOf, ex.parsedCut = len(ex.owned), s.parseCutLocked(ex)
	}
	return ex.parsedCut
}

// parseCutLocked is cutLocked's parse of every final ex holds.
func (s *Supervisor) parseCutLocked(ex *exchange) int {
	texts := make([]string, 0, len(ex.owned))
	for _, f := range ex.owned {
		texts = append(texts, f.text)
	}
	finals := strings.Join(texts, "\n")
	if rest, taken := s.cfg.TakeBack(finals); taken {
		if !strings.HasSuffix(finals, rest) {
			return len(finals) // a cut the finals cannot place owns nothing
		}
		return len(finals) - len(rest)
	}
	return 0
}

// requestSpansLocked is what ex's next request asks, owned by final and by
// span, never by text (Sol's nineteenth, twentieth and twenty-first reviews
// of #191): the words after the last take-back (cutLocked) that no request
// sent and the voice did not answer by itself (Exchange.Answered). Words the
// rule restores later, when a closing quote turns a provisional take-back
// back into quoted text, were never sent, so they are asked; words already
// sent never are. An earlier turn's unsent words stay pending, in order, each
// turn whole. The one filter is the Supervisor's own backchannel list, the
// words that never stop the voice: an earlier turn whose words to ask are
// only those ("okay") is no request; the current turn is never filtered.
func (s *Supervisor) requestSpansLocked(ex *exchange) []requestSpan {
	cut := s.cutLocked(ex)
	var spans []requestSpan
	for start, at := 0, 0; start < len(ex.owned); {
		turn := ex.owned[start].turn
		var own []requestSpan
		backchannel := true
		end := start
		for ; end < len(ex.owned) && ex.owned[end].turn == turn; end++ {
			f := ex.owned[end]
			if from := max(at, cut) - at; from < f.sent {
				own = append(own, requestSpan{final: end, from: from})
				for _, w := range strings.Fields(f.text[from:f.sent]) {
					if n := normWord(w); n != "" && !backchannels[n] {
						backchannel = false
					}
				}
			}
			at += len(f.text) + 1 // past the newline
		}
		if turn == ex.x.Turn || !backchannel {
			spans = append(spans, own...)
		}
		start = end
	}
	return spans
}

// historyTextsLocked is the room's recent words as the model may read them
// now (withTexts), derived from the same parse as the request (cutLocked)
// each time it is read, never by deleting a provisional cut: a quotation
// still open when its "cancel" is heard may close later and restore the
// words that "cancel" seemed to take back (Sol's twenty-second review of
// #191). Each of ex's finals shows its words from where the parse cut them or
// where the words a request sent begin, whichever comes first: words a request
// sent, or the voice answered by itself, stay, for they were said and
// answered (Sol's twenty-first review, finding 4); words no request asked
// before the last take-back do not. A final cut whole is left out.
func (s *Supervisor) historyTextsLocked(ex *exchange) map[uint64]string {
	texts := map[uint64]string{}
	cut := s.cutLocked(ex)
	for i, at := 0, 0; i < len(ex.owned) && at < cut; i++ {
		f := ex.owned[i]
		if from := min(cut-at, len(f.text), f.sent); f.seq != 0 && from > 0 {
			texts[f.seq] = strings.TrimSpace(f.text[from:])
		}
		at += len(f.text) + 1
	}
	return texts
}

// answeredOf is ex's Exchange.Answered: the voice spoke by itself, with no
// delegation open and nothing the client sent to explain it, so it answered
// what the room said before at. Every final that reached the Supervisor
// before at, or whose words ended before at, leaves the request, as if sent;
// it stays in the history, for it was said. A final whose words ended before
// at but that Deepgram sends later is born answered (Sol's twenty-first
// review of #191, finding 1; Main). Arrival is the client's own clock and
// always comes after the words it carries, so it is the order the client
// knows; the words' end is what places a final still in flight.
func (s *Supervisor) answeredOf(ex *exchange) func(at time.Time) {
	return func(at time.Time) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if ex.ended || ex.ctx.Err() != nil {
			return
		}
		if words := s.requestLocked(ex); words != "" {
			ex.lastAsked = words // the question this speech answered
		}
		if at.After(ex.answeredTo) {
			ex.answeredTo = at
		}
		changed := false
		for i := range ex.owned {
			if f := &ex.owned[i]; f.sent > 0 && (!f.arrived.After(at) || !f.end.After(at)) {
				f.sent, changed = 0, true
			}
		}
		if changed {
			s.roomChangedLocked(ex)
		}
	}
}

// roomChangesLocked is the channel that closes at ex's next room change.
func (s *Supervisor) roomChangesLocked(ex *exchange) <-chan struct{} {
	if ex.roomChanged == nil {
		ex.roomChanged = make(chan struct{})
	}
	return ex.roomChanged
}

// roomChangedLocked tells every reader of ex's room that it changed.
func (s *Supervisor) roomChangedLocked(ex *exchange) {
	if ex.roomChanged != nil {
		close(ex.roomChanged)
		ex.roomChanged = nil
	}
}

// askerNowLocked is ex's current turn as a model may read it: its words
// after the last take-back of its raw finals, keys written (turnOf).
func (s *Supervisor) askerNowLocked(ex *exchange) string {
	if finals := finalsOf(ex); s.cfg.TakeBack != nil && finals != "" {
		if rest, taken := s.turnTakeBackLocked(ex, finals); taken {
			return s.keysOfLocked(ex, &ex.askerKeys, strings.Join(strings.Fields(rest), " "))
		}
	}
	return s.keysOfLocked(ex, &ex.askerKeys, strings.Join(append(ex.turn[:len(ex.turn):len(ex.turn)], ex.interim), " ")) // turnOf, kept
}

// turnTakeBackLocked is the take-back rule on finals, ex's current turn's
// raw finals (finalsOf), parsed again only when those finals changed: every
// Room read and every final ask for it, under s.mu, which a speech's start
// waits for (Sol's twenty-third review of #191). The rule is a function of
// its input alone, so the same finals give the same cut.
func (s *Supervisor) turnTakeBackLocked(ex *exchange, finals string) (rest string, taken bool) {
	if finals != ex.turnParsedFinals || ex.turnParsedFinals == "" {
		rest, taken := s.cfg.TakeBack(finals)
		ex.turnParsedFinals, ex.turnParsedRest, ex.turnParsedTaken = finals, rest, taken
	}
	return ex.turnParsedRest, ex.turnParsedTaken
}

// noteTakeBackLocked records a new take-back in ex's raw finals for
// RoomView.TakeBacks. The cut through it is stable as later finals add what
// follows it: TrimSpace makes a whole-turn take-back's later newline no new
// take-back. A later distinct take-back changes the cut and counts once.
func (s *Supervisor) noteTakeBackLocked(ex *exchange) {
	if s.cfg.TakeBack == nil {
		return
	}
	finals := finalsOf(ex)
	rest, taken := s.turnTakeBackLocked(ex, finals)
	if !taken {
		ex.takeBackCut = ""
		return
	}
	cut := finals
	if rest != "" {
		cut = strings.TrimSuffix(finals, rest)
	}
	cut = strings.TrimSpace(cut)
	if cut != "" && cut != ex.takeBackCut {
		ex.takeBacks++
		ex.takeBackCut = cut
	}
}

// modelViewLocked is a copy of from, an exchange of ex, as every model and
// vendor reads it: the room's recent words (Recent) cut by the one parse over
// every final ex holds (cutTextsLocked), and the asker's words (AskerTurn)
// with what ex's current turn took back left out (Main, after Sol's
// fourteenth and twenty-second reviews of #191). The retained history and
// the raw finals (Finals, Reply) stay as they were until the exchange ends
// (takeBackLocked): a quotation still open may close and make its "cancel"
// no take-back. Every copy of an exchange the Supervisor hands out is this
// view: a voice's Open, the Concierge's Heard and Answer, and the answer
// tool; a voice's later sends read it through Exchange.Room (roomOf).
func (s *Supervisor) modelViewLocked(ex *exchange, from *Exchange) Exchange {
	x := *from
	if s.cfg.TakeBack == nil {
		return x
	}
	x.Recent = withTexts(x.Recent, s.cutTextsLocked(ex))
	if finals := finalsOf(ex); x.AskerTurn != "" && finals != "" {
		if rest, taken := s.turnTakeBackLocked(ex, finals); taken {
			x.AskerTurn = s.keysOfLocked(ex, &ex.askerKeys, strings.Join(strings.Fields(rest), " "))
		}
	}
	return x
}

// neverMindTurnLocked drops from the room's recent words the question
// "Wispr, never mind" cancels: ex's turn not yet answered, whose finals the
// answer would have read (cutWords).
func (s *Supervisor) neverMindTurnLocked(ex *exchange) {
	if ex.newTurn {
		return // the voice spoke since: that turn was answered
	}
	_, seqs := ex.cutWords()
	texts := map[uint64]string{}
	for _, seq := range seqs {
		if seq != 0 {
			texts[seq] = ""
		}
	}
	s.dropRecentLocked(ex, texts)
}

// dropRecentLocked gives the room's recent words, the Supervisor's and ex's,
// the texts texts names (withTexts).
func (s *Supervisor) dropRecentLocked(ex *exchange, texts map[uint64]string) {
	if len(texts) == 0 {
		return
	}
	s.recent = withTexts(s.recent, texts)
	ex.x.Recent = withTexts(ex.x.Recent, texts)
}

// cutWords is the room's finals the answer cuts at a take-back, one an
// element, and each one's entry in the room's recent words: after Wispr's
// own question, for a voice that drives its turn, the whole reply since it
// (Exchange.Reply), else the turn.
func (ex *exchange) cutWords() ([]string, []uint64) {
	if ex.drives && ex.askedBack && len(ex.reply) > 0 {
		return ex.reply, ex.replySeqs
	}
	return ex.turn, ex.turnSeqs
}

// withTexts is recent, a new slice, with each entry texts names given its
// text there, and left out where that text is "".
func withTexts(recent []TurnText, texts map[uint64]string) []TurnText {
	out := make([]TurnText, 0, len(recent))
	for _, r := range recent {
		if text, ok := texts[r.seq]; ok {
			if text == "" {
				continue
			}
			r.Text = text
		}
		out = append(out, r)
	}
	return out
}

// recentLocked is the transcript of the last recentKept, pruned by age as it
// is read: nothing may have been heard since to prune it.
func (s *Supervisor) recentLocked() []TurnText {
	var kept []TurnText
	now := time.Now()
	for _, r := range s.recent {
		if now.Sub(r.At) < recentKept {
			kept = append(kept, r)
		}
	}
	return kept
}

// wakeStart is the start on the socket of the wake phrase's first word in t.
func wakeStart(t *Transcript, m transcript.Match) float64 {
	if w := wakeWord(t, m); w != nil {
		return w.Start
	}
	return 0
}

// wakeWord is the wake phrase's first word in t, or t's first word when the
// words do not line up with the text; nil when t has no words.
func wakeWord(t *Transcript, m transcript.Match) *Word {
	if len(t.Words) == 0 {
		return nil
	}
	rest := len(strings.Fields(m.Rest))
	phrase := len(strings.Fields(m.Phrase))
	i := len(t.Words) - rest - phrase
	if i < 0 || i >= len(t.Words) {
		i = 0
	}
	return &t.Words[i]
}

// wakeLag is how far back from the end of t's audio the wake word started:
// the tap replays that much, so the voice hears no audio from before it.
func wakeLag(t *Transcript, m transcript.Match) time.Duration {
	if len(t.Words) == 0 {
		return 0
	}
	lag := t.Words[len(t.Words)-1].End - wakeStart(t, m)
	return max(0, time.Duration(lag*float64(time.Second)))
}

// nameAt reports whether words hold the name at stream time at, within
// finalMoves.
func (s *Supervisor) nameAt(words []Word, at float64) bool {
	for _, w := range words {
		if moved(w.Start, at) && s.wake.IsName(w.Text) {
			return true
		}
	}
	return false
}

// sameStart reports whether two results' wake words are one word: Deepgram's
// final may move it by up to finalMoves, and a later call starts later still.
func sameStart(a, b float64) bool {
	return moved(a, b)
}

// sameCall reports whether the wake word of m in t is the call ex answers:
// by when each was captured, within finalMoves, when both were timed, else by
// their starts on the socket (sameStart). A new socket restarts the socket's
// stream, so a new call there can start where the call did.
func (ex *exchange) sameCall(t *Transcript, m transcript.Match) bool {
	if said := wakeSaidAt(t, m); !said.IsZero() && !ex.wakeSaid.IsZero() {
		return (said.Sub(ex.wakeSaid)).Abs() <= finalMovesDuration
	}
	return sameStart(ex.wakeStart, wakeStart(t, m))
}

// finalMovesDuration is finalMoves as a duration, with the slack moved
// allows.
const finalMovesDuration = time.Duration(finalMoves*float64(time.Second)) + time.Microsecond

// wakeSaidAt is when the wake phrase's first word in t was captured, or zero
// when it was untimed.
func wakeSaidAt(t *Transcript, m transcript.Match) time.Time {
	if w := wakeWord(t, m); w != nil {
		return w.At
	}
	return time.Time{}
}

// moved reports whether two stream times are at most finalMoves apart, edge
// included: the times are binary fractions, so 10.3 - 10 is a little over
// 0.3, and a nanosecond's slack keeps the edge.
func moved(a, b float64) bool {
	return math.Abs(a-b) <= finalMoves+1e-9
}

func normWord(w string) string {
	return strings.ToLower(strings.Trim(w, ".,!?;:\"'()[]"))
}

// exchangeOutput is ex's voice input: it keeps ex's latest playback, so the
// Supervisor can wait for its speech to play. A playback begun once ex has
// ended refuses every write: the speaker's Cancel ends only the playbacks
// begun before it, and a voice that synthesised ahead (voice A) may begin
// one for its next sentence before its own Interrupt runs. endLocked marks ex
// ended under s.mu before it cancels, and Begin reads that under s.mu, so no
// playback begun after the cut can play. Every playback writes and drains
// under ex's context (with the recorder's meeting, exchangeContext), or a
// hand's words under theirs (with its membership, exchange.sayCtx), read at
// each check, so a frame waiting for room commits nothing once either ended.
type exchangeOutput struct {
	s  *Supervisor
	ex *exchange
}

func (o exchangeOutput) Begin() Playback {
	o.s.mu.Lock()
	defer o.s.mu.Unlock()
	authority := o.ex.ctx
	if o.ex.sayCtx != nil {
		authority = o.ex.sayCtx
	}
	if o.ex.ended || authority.Err() != nil {
		return endedPlayback{}
	}
	// The playback is ex's: the speech its audio starts carries ex on its
	// start and end (audio.SpeechEvent.Owner), which onSpeech reads.
	pb := sayPlayback{Playback: o.s.cfg.Speaker.Begin(audio.InputVoice, o.ex), ctx: authority, joins: &frameJoin{}}
	o.ex.last = pb
	return pb
}

// errExchangeEnded refuses the writes of a playback begun after its exchange
// ended.
var errExchangeEnded = errors.New("voice: the exchange has ended")

// endedPlayback is a playback begun after its exchange ended: it plays
// nothing.
type endedPlayback struct{}

func (endedPlayback) Write(context.Context, []byte, audio.AudioFormat) error {
	return errExchangeEnded
}

func (endedPlayback) Drain(context.Context) error { return nil }

// sayPlayback is a playback of an exchange's speech: each Write and Drain
// runs under both the voice's context and the exchange's authority (its
// context, with the recorder's meeting, or a hand's words' context, with its
// membership), so the authority's end, read at each check, stops a write even
// while it waits for room in the speaker's queue, and commits nothing. With
// joins set, as Begin sets it, the frames written under one context share
// one join, so a frame allocates nothing: an allocating goroutine on the
// audio path is drafted into the garbage collector's assist, and the speaker
// underruns.
type sayPlayback struct {
	Playback
	ctx   context.Context
	joins *frameJoin
}

// frameJoin keeps the last context a playback was written under, joined with
// its authority. Contexts are compared with ==, as every context the voices
// pass is a pointer or an empty struct.
type frameJoin struct {
	mu     sync.Mutex
	caller context.Context
	joined context.Context
	stop   func()
}

// keepJoin is the release of a join frameJoin keeps: it is released when the
// next context replaces it, or ends with its contexts.
var keepJoin = func() {}

// under is ctx joined with the playback's authority, and its release.
func (p sayPlayback) under(ctx context.Context) (context.Context, func()) {
	j := p.joins
	if j == nil {
		return joinContexts(ctx, p.ctx)
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.joined == nil || j.caller != ctx {
		if j.stop != nil {
			j.stop()
		}
		j.joined, j.stop = joinContexts(ctx, p.ctx)
		j.caller = ctx
	}
	return j.joined, keepJoin
}

func (p sayPlayback) Write(ctx context.Context, frame []byte, format audio.AudioFormat) error {
	both, release := p.under(ctx)
	defer release()
	if err := both.Err(); err != nil {
		return err
	}
	return p.Playback.Write(both, frame, format)
}

func (p sayPlayback) Drain(ctx context.Context) error {
	both, release := p.under(ctx)
	defer release()
	if err := both.Err(); err != nil {
		return err
	}
	return p.Playback.Drain(both)
}

// joinedContext is done when either of two contexts is. Its Err reads both
// at once, so a context whose own Err reads live state (a joined agent's
// membership, which ends the moment the recorder ends its meeting) stops a
// check at that very moment; Done closes once either is done, or once Err
// has seen it.
type joinedContext struct {
	context.Context // the first: its values, and its deadline with the other's
	other           context.Context
	done            chan struct{}
	once            sync.Once
}

// joinContexts joins a and b; stop releases the join once it is no longer
// used.
func joinContexts(a, b context.Context) (joined context.Context, stop func()) {
	c := &joinedContext{Context: a, other: b, done: make(chan struct{})}
	stopA := context.AfterFunc(a, c.close)
	stopB := context.AfterFunc(b, c.close)
	return c, func() { stopA(); stopB() }
}

func (c *joinedContext) close() { c.once.Do(func() { close(c.done) }) }

func (c *joinedContext) Done() <-chan struct{} { return c.done }

func (c *joinedContext) Err() error {
	err := c.other.Err()
	if err == nil {
		err = c.Context.Err()
	}
	if err != nil {
		c.close()
	}
	return err
}

func (c *joinedContext) Deadline() (time.Time, bool) {
	deadline, ok := c.Context.Deadline()
	if other, otherOK := c.other.Deadline(); otherOK && (!ok || other.Before(deadline)) {
		return other, true
	}
	return deadline, ok
}

// soundContext is a notification sound's context: done when the Supervisor
// ends the sound, when the recorder ends the meeting it sounds in, or, for
// the hand sound, once the membership of every hand it sounds for has ended.
// Its Err reads them at each check, with no lock, so the sound writes no
// further frame the moment its last owner is gone, before any cleanup runs;
// Done closes once any of them is done.
type soundContext struct {
	context.Context // the sound's own: its Done and Value
	cancel          context.CancelFunc
	meeting         context.Context // nil: none
	mu              sync.Mutex
	members         []context.Context // its hands' membership contexts
	unowned         bool              // it sounds for an answer, or a hand with no context: owners never end it
}

func newSoundContext(parent, meeting context.Context, owners []*pendingAnswer) *soundContext {
	ctx, cancel := context.WithCancel(parent)
	c := &soundContext{Context: ctx, cancel: cancel, meeting: meeting}
	if meeting != nil {
		stop := context.AfterFunc(meeting, cancel)
		context.AfterFunc(ctx, func() { stop() })
	}
	c.own(owners)
	return c
}

// own adds owners the sound now sounds for too.
func (c *soundContext) own(owners []*pendingAnswer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range owners {
		if p.hand == nil || p.hand.Context == nil {
			c.unowned = true
			continue
		}
		c.members = append(c.members, p.hand.Context)
		stop := context.AfterFunc(p.hand.Context, func() { _ = c.Err() })
		context.AfterFunc(c.Context, func() { stop() })
	}
}

func (c *soundContext) Err() error {
	if err := c.Context.Err(); err != nil {
		return err
	}
	if c.meeting != nil && c.meeting.Err() != nil {
		c.cancel()
		return context.Canceled
	}
	c.mu.Lock()
	ended := !c.unowned && len(c.members) > 0 && !slices.ContainsFunc(c.members, func(m context.Context) bool { return m.Err() == nil })
	c.mu.Unlock()
	if ended {
		c.cancel()
		return context.Canceled
	}
	return nil
}

// exchangeTools runs the Concierge's tools for ex, and the answer tool
// through Concierge.Answer.
type exchangeTools struct {
	s  *Supervisor
	ex *exchange
}

// Run runs the answer tool for the exchange's voice, and keeps the exchange
// open while it runs: the Concierge's Ack lines said before any other line
// (its acknowledgement) are spoken at once through the session; the rest is
// the result, in order, for the voice to speak word for word. When the answer
// fails, the Supervisor speaks the Concierge's own lines for it, or one
// sorry, and plays the error sound: the voice says nothing of its own. Any
// other tool is refused (errNoSuchTool): the Concierge's model chooses the
// tools (R5).
func (t exchangeTools) Run(ctx context.Context, c ToolCall) (json.RawMessage, error) {
	if c.Name != AnswerTool {
		return nil, fmt.Errorf("%w: %q", errNoSuchTool, c.Name)
	}
	s := t.s
	// The Concierge's calls end with the exchange, whatever context the
	// vendor's call came with: a stop ends them at once (R10).
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(t.ex.ctx, cancel)()
	s.mu.Lock()
	s.sessionLocked(t.ex)
	t.ex.toolCalls++
	s.disarmFollowUpLocked(t.ex)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		t.ex.toolCalls--
		// The voice speaks the result next: a follow-up window that a line
		// said during the call opened closes, or it could end the exchange
		// before that speech starts. The idle wait covers a voice that then
		// says nothing.
		s.disarmFollowUpLocked(t.ex)
		s.touchLocked(t.ex)
	}()
	var args AnswerArgs
	if err := json.Unmarshal(c.Args, &args); err != nil {
		return nil, errors.New("answer tool: arguments are not an AnswerArgs object")
	}
	// Whether the turn is a follow-up or a reply to the voice's own question
	// rests on the voice's speeches before it: those whose transcript was not
	// read yet are judged first (judgeSpokenLocked). A stop or the
	// exchange's end ends the wait.
	if err := t.awaitSpokenJudged(ctx); err != nil {
		return nil, err
	}
	// A follow-up said with no wake phrase goes to the Concierge as said,
	// question or not: its model ends it in silence when it was not for
	// Wispr (R5).
	turn, err := t.followUpTurn(ctx)
	if err != nil {
		return nil, err
	}
	// A reply to Wispr's own question goes to the Concierge in the room's
	// words, as Deepgram's final heard them, never the vendor's: a vendor
	// that wrapped a question or dropped its "?" would change what the
	// Concierge's model reads (Sol's fifth review of #191). A reply with no
	// final by followUpTurnWait has no words to read: the room said nothing
	// to Wispr. The room's whole reply goes with it (Exchange.Reply): an
	// endpoint inside a statement leaves the turn only its end, "can wait" of
	// "okay, ABC-12 can wait", and the Concierge's model reads the whole
	// reply.
	vendor := args.Question // the vendor's wording, for the question log
	reply, askedBack, err := t.replyTurn(ctx)
	switch {
	case err != nil:
		return nil, err
	case askedBack && reply == "":
		// No words after Wispr's question, which the question log keeps.
		s.mu.Lock()
		if t.ex.ended {
			s.mu.Unlock()
			return nil, errExchangeEnded
		}
		heard, taken := s.pastTakeBack(turn)
		if taken {
			vendor = ""
		}
		x := t.ex.x
		x.Asked = heard
		s.answeredLocked(t.ex, s.openQuestionLocked(t.ex, heard, vendor, time.Now(), time.Time{}, time.Time{}), &x, ErrSideTalk, true)
		s.endLocked(t.ex, false, "no words after Wispr's question")
		s.mu.Unlock()
		return json.Marshal(AnswerResult{})
	case askedBack:
		args.Question = reply
	case strings.TrimSpace(args.Question) == "":
		// A vendor may delegate before its own transcript of the turn.
		args.Question = turn
	}
	// The turn as heard by now: a follow-up's final may have come while
	// followUpTurn waited for it.
	s.mu.Lock()
	// A stop, a never mind or the exchange's end before now answers nothing
	// more: the call gets no question, its words go nowhere, and the
	// Concierge is not called. Read with the question's opening, under one
	// lock, after every wait for the room's words (Sol's review of #195).
	if t.ex.ended {
		s.mu.Unlock()
		return nil, errExchangeEnded
	}
	x := t.ex.x
	// The room's recent words as they are now, aged, and cut by the one
	// parse over the retained segments (modelViewLocked): the exchange's
	// copy is as old as the exchange (Sol's eleventh review of #191).
	x.Recent = s.recentLocked()
	x = s.modelViewLocked(t.ex, &x)
	var span [2]time.Time // when the words of a claimed request were said
	claimed := false
	if n := t.ex.claimedWords[args.Question]; n > 0 && !askedBack {
		// A claimed request (Exchange.Claim): the words it committed are the
		// turn the Concierge answers. The room's current turn can be a later
		// one that came between the claim and this call, and its take-back
		// must not replace them (Sol's TestSol191R21CommittedConsumerIsolation).
		// The committed words are past every take-back already.
		x.AskerTurn, x.Finals = args.Question, args.Question
		if n == 1 {
			delete(t.ex.claimedWords, args.Question)
		} else {
			t.ex.claimedWords[args.Question] = n - 1
		}
		claimed = true
		if spans := t.ex.claimedSpans[args.Question]; len(spans) > 0 {
			span, t.ex.claimedSpans[args.Question] = spans[0], spans[1:]
			if len(spans) == 1 {
				delete(t.ex.claimedSpans, args.Question)
			}
		}
	}
	// The question log's row of the turn: the room's words the Concierge
	// answers, never those the room took back, and when they were said: a
	// claimed request's committed words, with the span the claim kept (a
	// later turn's words may have come since); the reply to Wispr's
	// question; the turn (AskerTurn, past its last take-back); else the
	// turn heard. A turn that took words back keeps no vendor's wording,
	// which may hold them. The Concierge tells the words it read
	// (Exchange.Asked).
	heard := turn
	switch {
	case claimed:
		heard = args.Question
	case askedBack:
		if cut, taken := s.pastTakeBack(replyOf(t.ex)); taken {
			heard, vendor = cut, ""
		} else {
			heard = reply
		}
	default:
		if _, taken := s.pastTakeBack(finalsOf(t.ex)); taken {
			heard, vendor = x.AskerTurn, ""
		} else if strings.TrimSpace(x.AskerTurn) != "" {
			heard = x.AskerTurn
		}
	}
	x.Asked = heard
	q := s.openQuestionLocked(t.ex, heard, vendor, time.Now(), span[0], span[1])
	// A handed turn's words are no later answer's: a vendor that asks again
	// before the room's next words would get them, and a take-back in them
	// would cut its new question (Sol's tenth review of #191). They stay
	// clear while that turn is current (handedTurn).
	t.ex.x.AskerTurn, t.ex.x.Finals, t.ex.handedTurn = "", "", t.ex.x.Turn+1
	x.FollowUpTurn = t.ex.followUpTurn
	if askedBack {
		x.Reply = replyOf(t.ex)
		if t.ex.voiceAsked {
			x.VoiceAsked = t.ex.voiceAskedAbout
		}
	}
	s.mu.Unlock()
	var (
		said   []string      // the result's lines, in order
		spoken bool          // a line was spoken at once
		lead   *leadLine     // that line, while its Say may not have played
		factAt time.Time     // when the result's first fact was said
		held   []*heldSpeech // the held answers the Concierge took and said in it (TakeHeld)
	)
	err = s.cfg.Concierge.Answer(ctx, &x, args.Question, func(sayCtx context.Context, text string, mode SayMode) error {
		if mode == Answer {
			s.mu.Lock()
			h := t.ex.heldTextLocked(text)
			s.mu.Unlock()
			if h != nil {
				t.ex.saidMu.Lock()
				held = append(held, h)
				t.ex.saidMu.Unlock()
			}
		}
		t.ex.saidMu.Lock()
		first := (mode == Ack || mode == Lead) && len(said) == 0 && lead == nil
		t.ex.saidMu.Unlock()
		if first {
			// Spoken at once, and not waited for: a vendor such as
			// Deepgram's Voice Agent plays a line said during a call only
			// after the call's own reply, which this answer is. If it has
			// not played when the answer is ready, it leads the answer.
			l := t.speakLead(text, mode)
			t.ex.saidMu.Lock()
			spoken, lead = true, l
			t.ex.saidMu.Unlock()
			return nil
		}
		t.ex.saidMu.Lock()
		defer t.ex.saidMu.Unlock()
		said = append(said, text)
		if (mode == Fact || mode == Answer) && factAt.IsZero() {
			factAt = time.Now()
		}
		return nil
	})
	t.ex.saidMu.Lock()
	lines, anySaid, l, firstFact, took := append([]string(nil), said...), spoken || len(said) > 0, lead, factAt, held
	t.ex.saidMu.Unlock()
	// heldGiven tells the held answers said in the result whether the voice
	// was given them to speak now: its audio after this is theirs
	// (driverSpeechLocked). Those it was not given wait again.
	heldGiven := func(given bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, h := range took {
			if given && slices.Contains(lines, h.text) {
				h.given = time.Now()
			} else {
				s.unsaidHeldLocked(t.ex, h)
			}
		}
	}
	leadPlayed := l != nil && t.played(l)
	// answered gives the question log the Concierge's answer, and the lines
	// the voice was given for it: the line spoken at once first, then
	// spoken; silent says the voice was given nothing more to say.
	answered := func(err error, spoken []string, silent bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if leadPlayed {
			q.said = append(q.said, l.text)
		}
		q.said = append(q.said, spoken...)
		s.answeredLocked(t.ex, q, &x, err, silent)
	}
	if l != nil && !leadPlayed {
		// Main's rule on gap H: R5's line naming the issue a search chose
		// (Lead) always leads; a routing line that never played is dropped
		// when the answer's first fact was ready within leadLineDropWithin of
		// t0, the end of the asker's turn as the asker said it, not as its
		// result came, and else leads the answer. The fact's time counts, not
		// the answer's return, which can wait on more, as an agent's send.
		s.mu.Lock()
		t0 := t.ex.turnSaidAt
		s.mu.Unlock()
		if t0.IsZero() {
			t0 = l.called
		}
		if !l.named && err == nil && !firstFact.IsZero() && firstFact.Sub(t0) <= leadLineDropWithin {
			s.logf("voice: the routing line had not played, and the fact came in time: dropped")
		} else {
			s.logf("voice: the %s line had not played, so it leads the answer", l.mode)
			lines = append([]string{l.text}, lines...)
		}
	}
	if errors.Is(err, ErrSideTalk) {
		heldGiven(false)
		answered(err, nil, true)
		// The Concierge's model took the turn for words not meant for
		// Wispr: no voice answers it, and the window closes (R5, R10). The
		// vendor gets no words to say.
		s.mu.Lock()
		s.endLocked(t.ex, false, "side talk")
		s.mu.Unlock()
		return json.Marshal(AnswerResult{})
	}
	if err != nil {
		if ctx.Err() == nil && t.ex.ctx.Err() == nil {
			s.logf("voice: the Concierge did not answer: %v", err)
			s.mu.Lock()
			s.errorLocked(x.SessionID)
			s.mu.Unlock()
			if !anySaid {
				lines = []string{sorryLine}
			}
			answered(err, lines, false)
			heldGiven(true)
			for _, line := range lines {
				if sayErr := t.speak(ctx, line, Ack); sayErr != nil {
					s.logf("voice: speak the Concierge's line for a failed answer: %v", sayErr)
					break
				}
			}
		} else {
			heldGiven(false)
			answered(err, nil, true)
		}
		return nil, err
	}
	answered(nil, lines, len(lines) == 0)
	heldGiven(true)
	if len(lines) > 0 {
		s.mu.Lock()
		t.ex.askedBack, t.ex.voiceAsked = isQuestion(lines[len(lines)-1]), false
		t.ex.unspokenAnswer, t.ex.unspokenSince = true, time.Now() // until the voice's audio plays after it
		s.mu.Unlock()
	}
	return json.Marshal(AnswerResult{Say: strings.Join(lines, " "), IssueKey: x.IssueKey})
}

// leadLine is the first line an answer tool speaks at once, in the
// background: the routing line, or R5's line naming the issue a search chose
// (named, mode Lead), which is never dropped.
type leadLine struct {
	text   string
	mode   SayMode
	named  bool
	called time.Time // when its Say was called
	cancel context.CancelFunc
	done   chan struct{}
	ok     bool // its Say returned with no error; read once done is closed
}

// leadLineWait bounds how long after its call a lead line may take to
// start, and how long played waits for a cancelled Say to return.
const leadLineWait = 500 * time.Millisecond

// leadLineDropWithin: a routing line that never played is dropped when the
// answer is a fact ready this soon after t0, and else leads it (Main's rule
// on gap H); a test shortens it.
var leadLineDropWithin = 3 * time.Second

// speakLead speaks text at once in the background, through the exchange's
// session.
func (t exchangeTools) speakLead(text string, mode SayMode) *leadLine {
	ctx, cancel := context.WithCancel(t.ex.ctx)
	l := &leadLine{text: text, mode: mode, named: mode == Lead, called: time.Now(), cancel: cancel, done: make(chan struct{})}
	t.s.spawn(func() {
		defer close(l.done)
		err := t.speak(ctx, text, mode)
		l.ok = err == nil
		if err != nil && ctx.Err() == nil {
			t.s.logf("voice: the %s line was not spoken: %v", mode, err)
		}
	})
	return l
}

// played reports whether the line was heard. A routing line was heard once
// its Say returned with no error, or the voice began to speak after it was
// called, also when a barge-in or a stop then cut it: said again, it would
// lead the answer with words the room heard. R5's line naming the issue a
// search chose was heard once its Say returned with no error, and, from the
// line's call until the voice was quiet once the answer's fact was ready, the
// Supervisor cut none of the exchange's speech (heard): a cut can end it
// before the issue's name, which the room must hear. Every Cancel of the
// voice input is the Supervisor's own (cutDriverLocked, and endLocked and
// takeFloorLocked, which end the exchange), so it sees every cut without the
// speaker's help. Three limits are accepted, and the answer still states the
// facts: a voice that drops the line's end on its own, with no cut, counts as
// having said it; audio the speaker or its device loses by itself, as a
// stream that fails, counts as heard; and any cut in that time counts, also
// one of a later speech of the exchange, which makes the line lead the
// answer again: the room hears the issue's name twice. A line whose speech
// did not begin within leadLineWait, with the voice silent, as Deepgram's
// Voice Agent holds a line behind the model's muted reply, is cancelled, and
// goes with the answer instead.
func (t exchangeTools) played(l *leadLine) bool {
	deadline := l.called.Add(leadLineWait) // a line held for long is cancelled at once
	for {
		select {
		case <-l.done:
			return t.heard(l)
		default:
		}
		began, speaking := t.speech(l)
		if began && !l.named {
			return true
		}
		if l.named && (began || speaking) {
			// It plays, maybe as more of a speech already under way.
			select {
			case <-l.done:
				return t.heard(l)
			case <-time.After(leadLineHold):
				l.cancel()
				return false
			}
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	l.cancel()
	select {
	case <-l.done:
		return t.heard(l)
	case <-time.After(leadLineWait):
		return false
	}
}

// heard reports whether l, whose Say returned, was heard (played): a
// routing line once its Say succeeded or the voice began to speak after it
// was called; R5's line once its Say succeeded and no cut of the
// Supervisor's came after its call by the time the voice is quiet, up to
// leadLineHold. Each look first takes in the speaker's queued speech events
// (speech), so a start or an end the speaker has had counts though its
// delivery waits.
func (t exchangeTools) heard(l *leadLine) bool {
	if !l.named {
		began, _ := t.speech(l)
		return l.ok || began
	}
	if !l.ok {
		return false
	}
	for deadline := time.Now().Add(leadLineHold); ; time.Sleep(10 * time.Millisecond) {
		_, speaking := t.speech(l)
		t.s.mu.Lock()
		cut := t.ex.cutAt.After(l.called)
		t.s.mu.Unlock()
		switch {
		case cut:
			return false
		case !speaking:
			return true
		case time.Now().After(deadline):
			return false
		}
	}
}

// leadLineHold bounds how long played waits for R5's line, once it plays,
// to end: a line takes a few seconds.
const leadLineHold = 10 * time.Second

// speech reports whether the voice began to speak after l was called, and
// whether it speaks now, once the speaker's queued speech events are in.
func (t exchangeTools) speech(l *leadLine) (began, speaking bool) {
	t.s.cfg.Speaker.FlushSpeech()
	t.s.mu.Lock()
	defer t.s.mu.Unlock()
	return !t.s.voiceStarted.Before(l.called), t.s.voiceSpeaking
}

// speak says text through the exchange's session at once, in mode.
func (t exchangeTools) speak(ctx context.Context, text string, mode SayMode) error {
	s := t.s
	s.mu.Lock()
	sess := t.ex.session
	s.addOwnLocked(text, time.Now())
	s.mu.Unlock()
	if sess == nil {
		return errors.New("the voice is not open")
	}
	if err := sess.Say(ctx, text, mode); err != nil {
		return err
	}
	s.mu.Lock()
	t.ex.askedBack, t.ex.voiceAsked = isQuestion(text), false
	s.mu.Unlock()
	return nil
}
