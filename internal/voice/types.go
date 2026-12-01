// Package voice runs Wispr's spoken exchanges in a meeting: a person says the
// wake phrase, a voice opens, the Concierge answers, and the Supervisor stops
// it all on a pause, a light hold, the Jabra button, shutdown or barge-in.
//
// These types are the contract every voice engine builds on: voice A
// (internal/voice/tts, text-to-speech), voice B (internal/voice/gptlive,
// speech-to-speech) and voice C (internal/voice/dgagent, a voice agent).
package voice

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

// Exchange is one conversation with Wispr, from the wake phrase to its end.
type Exchange struct {
	SessionID string
	WakeAt    time.Time
	// AskerTurn is the asker's words after the wake phrase, so far; the
	// Supervisor clears it, and Finals, once it hands the turn to an answer.
	AskerTurn string
	// IssueKey is the canonical resolved Dispatch key for the answer this
	// exchange speaks, or empty when no issue was resolved. Held answers set
	// it directly; voices never reconstruct it from speech.
	IssueKey string
	// FollowUpTurn: AskerTurn was said in the follow-up window with no wake
	// phrase, question or not (R5): it may be side talk, which the
	// Concierge's model ends in silence.
	FollowUpTurn bool
	// Continued: the asker went on with the turn across a pause after the
	// voice had said only its acknowledgement, and the answer begun on the
	// first part was cancelled; AskerTurn is the whole request. The voice
	// acknowledged it already, so the Concierge says no acknowledgement again.
	Continued bool
	// Recent is up to the last 2 minutes of labelled final segments, with
	// the words a take-back cancelled left out (Config.TakeBack).
	Recent []TurnText
	// Room is the room's words as a model may read them now, with the
	// current turn's take-back applied (RoomView). A voice reads AskerTurn
	// and Recent once as it opens; every send after that calls Room, never a
	// copy it kept (Main, after Sol's fifteenth review of #191). Room locks
	// the Supervisor: call it with no lock of the voice's own held. Once the
	// exchange ended or its context was cancelled, it returns an empty view:
	// an unpublished Open and its workers send nothing after the capture
	// gate closed (Sol's sixteenth review of #191). nil, outside a
	// Supervisor, means AskerTurn and Recent as they are.
	Room func() RoomView
	// Claim commits a request a voice read from Room (RoomView.Request) to
	// the backend: it reports whether the view of turn at revision is still
	// the room's current request, and if so marks the exact spans of the
	// finals it holds as sent. A voice sends a request only after Claim
	// returned true, so two delegations waiting on one final ask it once, and
	// a snapshot overtaken by a final, a take-back or a new turn is read again
	// rather than sent (Main, after Sol's nineteenth and twentieth reviews of
	// #191). nil, outside a Supervisor, claims every request.
	Claim func(turn, revision uint64) bool
	// Answered tells the Supervisor the voice answered by itself what the
	// room said before at: its speech began then with no delegation open and
	// nothing the voice's client sent to explain it. Every final whose words
	// ended before at leaves the request, and stays in the history (Main,
	// after Sol's twenty-first review of #191). nil, outside a Supervisor,
	// does nothing.
	Answered func(at time.Time)
	Tap      <-chan audio.Frame // room audio from the wake on, 16 kHz mono, only while the capture gate is open
	Out      Output             // the speaker output's "voice" input
	Tools    ToolRunner         // the answer tool (AnswerTool), for a voice that drives its own turn
	// DrivesTurn: the exchange's voice drives its own turn (voices B and C)
	// and acknowledges the asker itself.
	DrivesTurn bool
	// Floor reads what waits on the floor now, and what the light shows
	// (Floor). It locks the Supervisor: call it with no lock of the
	// caller's own held. nil, outside a Supervisor, reads nothing waiting.
	Floor func() Floor
	// TakeHeld takes the held answer of task answer.TaskID, of meeting
	// answer.SessionID, about answer.IssueKey, for the Concierge to speak in
	// its own answer, which then says its text with mode Answer; each
	// TakeHeld is followed by one such text, in order. The answer is off the
	// floor while it plays: it no longer waits, sounds or lights LED 2, its
	// announcement is not held again, and "Wispr, go ahead" speaks it no
	// more. As an invitation's, it is recorded spoken (Concierge.Spoken) once
	// its speech played to its end, or a stop came past ReplayWindow; a stop
	// within ReplayWindow, or a voice that did not say it, puts it back on
	// the floor, unspoken, as answer when its announcement had not come yet.
	// An answer with no Text is one the room heard already: it never goes
	// back on the floor. It reports whether the answer waited. It locks the
	// Supervisor, as Floor does. nil, outside a Supervisor, takes nothing.
	TakeHeld func(answer PendingAnswer) bool
	// DropHeld takes the held answer of task taskID off the floor for good,
	// unheard, as the Concierge drops it; it reports whether it waited. It
	// locks the Supervisor, as Floor does. nil, outside a Supervisor, drops
	// nothing.
	DropHeld func(taskID string) bool
	// Turn numbers the asker's turns in the exchange: the Heard calls of a
	// turn and its Answer carry one number, and a later turn a greater one.
	// Once the Concierge begins to answer a turn, a Heard of that turn or an
	// earlier one, which the Supervisor makes apart from the answer and can
	// deliver after it, reads nothing.
	Turn uint64
	// Reply is, after Wispr asked the room a question, the room's own words
	// since that question ended: every final since then, in order, one a
	// line, as Deepgram wrote it, keys unwritten, through the turn answered
	// (AskerTurn, Answer's turn). The Concierge's model reads it, never a
	// vendor's text, and the Concierge cuts it at its last take-back. An
	// endpoint inside the reply ("okay, ABC-12" … "can wait") leaves the
	// turn only its end. Empty when Wispr asked nothing.
	Reply string
	// VoiceAsked is the room's question that the voice's own last question
	// followed, when the voice asked one by itself (GPT-Live's own "What is
	// its key?"), not a line of the Concierge's; empty otherwise. The reply is
	// addressed to the voice, as a reply to Wispr's own question is (Main,
	// after Sol's twenty-second review of #191); the Concierge's model reads
	// it as such.
	VoiceAsked string
	// Finals is the turn's own words (AskerTurn) as Deepgram wrote them,
	// each final, and the interim after them, one a line, keys unwritten.
	// The Concierge finds a take-back on them in the turn they are of: a
	// take-back a final's end closed ("what about ABC-42? never mind" /
	// "what about ABC-12?") is no clause of AskerTurn, which joins the finals
	// with spaces, and nothing said before it is read, searched or sent. A
	// question other than AskerTurn, a vendor's new one, is not cut by them.
	Finals string
	// Outcome is how the Concierge's answer to the turn ended, as it saw it,
	// which Answer sets before it returns, as it sets IssueKey:
	// OutcomeAnswered, OutcomeAskedBack or OutcomeAskedAgent. Side talk and
	// an outage are told by Answer's error. The Supervisor keeps it in the
	// question log (Question).
	Outcome QuestionOutcome
	// Asked is the room's words of the turn as the question log keeps them,
	// never words the room took back. The Supervisor sets it to the turn
	// past its last take-back before it calls Answer; when Answer reads the
	// room's words otherwise, past a take-back of its own finding or the
	// whole reply to Wispr's question, it sets the words it read, "" when the
	// turn took itself back whole.
	Asked string
}

// RoomView is the room's words a vendor may read now (Exchange.Room). Asker
// is the current turn's words after its last take-back; Recent is the cut
// recent view. Live is true for a live exchange and false only for the ended
// or cancelled view, so revision zero on a live view is a normal opening
// before the first final, not an end (Main, after Sol's eighteenth review of
// #191). Revision increments at each final, solely to order concurrent
// vendor delegations. TakeBacks increments once per take-back, counted on the
// final with its obsolete interim removed.
//
// Request is the room's current request, owned by final and by span rather
// than by text: the words of the exchange's finals that survive the
// take-back rule and that no claimed request sent (Exchange.Claim) and the
// voice did not answer by itself (Exchange.Answered), in order and keys
// written. The take-back and quotation rule runs once over every final the
// exchange holds, turn endpoints being final boundaries, so a quotation
// spanning turns keeps its words quoted and a take-back in a later turn
// withdraws every earlier word no request asked, from the request and from
// the history alike; the history (Recent) is a view derived from that same
// parse each time it is read, never a deletion, so words a closing quote
// restores come back to both. A turn's unsent words stay pending when a new
// turn begins, each turn whole; an earlier turn made only of backchannel
// words ("okay") is left out. A request holds no interim, which is not yet
// the room's word, and never words a claim already sent, while words a
// closing quote restores from a provisional take-back were never sent and are
// asked (Main, after Sol's nineteenth to twenty-second reviews of #191).
// Changed closes at the next change to the view: a final, a claim, a direct
// answer, a new turn or the exchange's end. A view and its Changed are read
// together, so no change falls between them.
type RoomView struct {
	Live      bool
	Asker     string
	Recent    []TurnText
	Revision  uint64
	TakeBacks uint64
	Turn      uint64
	Request   string
	Changed   <-chan struct{}
}

// QuestionOutcome is how one turn the Concierge handled ended, as the
// question log keeps it (Question).
type QuestionOutcome string

const (
	// OutcomeAnswered: Wispr answered.
	OutcomeAnswered QuestionOutcome = "answered"
	// OutcomeAskedBack: Wispr's answer ended with a question to the room.
	OutcomeAskedBack QuestionOutcome = "asked_back"
	// OutcomeSideTalk: a turn the Concierge's model ended in silence, as
	// not for Wispr (ErrSideTalk); no voice answered it.
	OutcomeSideTalk QuestionOutcome = "side_talk"
	// OutcomeOutage: Dispatch or Envoy did not answer (ErrUnreachable).
	OutcomeOutage QuestionOutcome = "outage"
	// OutcomeAskedAgent: the Concierge's model sent a question to an agent.
	OutcomeAskedAgent QuestionOutcome = "asked_agent"
	// OutcomeToldAgent: the Concierge's model sent an agent a notice
	// (tell_agent), and asked it nothing.
	OutcomeToldAgent QuestionOutcome = "told_agent"
	// OutcomeStopped: a stop, a barge-in or the end of the meeting cut the
	// answer before it played to its end.
	OutcomeStopped QuestionOutcome = "stopped"
	// OutcomeNeverMind: "Wispr, never mind" cut the answer.
	OutcomeNeverMind QuestionOutcome = "never_mind"
	// OutcomeFailed: the Concierge's model or the voice failed, or the voice
	// played nothing after it got the answer.
	OutcomeFailed QuestionOutcome = "failed"
	// OutcomeUnconfirmed: nothing failed, and nothing confirms the answer
	// played: voice B or C went on with a speech it began before the answer
	// came, and began none after, so its audio cannot be told from the
	// acknowledgement's tail (answerSpeechLocked).
	OutcomeUnconfirmed QuestionOutcome = "unconfirmed"
)

// QuestionOutcomes are every QuestionOutcome.
var QuestionOutcomes = []QuestionOutcome{
	OutcomeAnswered, OutcomeAskedBack, OutcomeSideTalk, OutcomeOutage,
	OutcomeAskedAgent, OutcomeToldAgent, OutcomeStopped, OutcomeNeverMind, OutcomeFailed, OutcomeUnconfirmed,
}

// Question is one turn the Concierge handled, as the question log keeps it
// once its outcome is known (SupervisorConfig.Question). It holds the room's
// words.
type Question struct {
	SessionID string
	// AskedAt is when the turn was handed to the Concierge; FirstAudio and
	// Took count from it.
	AskedAt time.Time
	// HeardFrom and HeardTo are when the turn's words were said, by their
	// capture times: from the first word of the results that held the turn,
	// the wake phrase's included, to the end of the last.
	HeardFrom, HeardTo time.Time
	// Heard is the turn as the Supervisor handed it to the Concierge, after
	// the wake phrase, in Deepgram's words.
	Heard string
	// VendorWording is a driving voice's own wording of the turn, the
	// question its vendor asked the answer tool, when it differs from Heard.
	VendorWording string
	// Engine is the voice, as voice.engine names it (NamedEngine); "" for a
	// voice that names none.
	Engine   string
	IssueKey string // the issue the Concierge took, or ""
	Outcome  QuestionOutcome
	// Answer is the lines the voice was given to say for the turn, in order.
	Answer string
	// FirstAudio is how long after AskedAt the turn's first audio played;
	// nil when none did.
	FirstAudio *time.Duration
	Took       time.Duration // how long after AskedAt the outcome was known
}

// TurnText is one final transcript segment.
type TurnText struct {
	Speaker int // Deepgram's speaker label; -1 when it gave none
	Text    string
	At      time.Time // when the segment arrived
	seq     uint64    // the Supervisor's id of it, so a take-back can cut it
}

// ToolCall is a voice's request to run a tool: the answer tool
// (AnswerTool), the one tool a voice calls.
type ToolCall struct {
	ID, Name string
	Args     json.RawMessage
}

// ToolRunner runs the answer tool for a voice that drives its own turn
// (voices B and C): Exchange.Tools hands the turn to Concierge.Answer, whose
// model chooses every other tool (R5). It returns an error for any other
// tool, or a stop.
type ToolRunner interface {
	Run(ctx context.Context, c ToolCall) (json.RawMessage, error)
}

// Floor is what waits on the Supervisor's floor for a person, and what the
// light shows, as Exchange.Floor reads it.
type Floor struct {
	// Recording: LED 1 reads red, and the room's words reach the voice.
	Recording bool
	// Engine is the voice in use, as voice.engine names it (NamedEngine);
	// "" for a voice that names none, or none built.
	Engine string
	// Waiting lists the held answers and raised hands, oldest first. While
	// one waits and the light reads red, LED 2 flashes green.
	Waiting []Waiting
	// AnswerSoundHeld and HandSoundHeld: the Supervisor holds back the answer
	// sound, or the hand sound, now: an exchange holds the floor, another
	// sound plays, the voice speaks, a word was heard within SoundGap, or
	// (for the answer sound) a "Wispr, never mind" waits for the Concierge.
	// The sound of an item not yet sounded plays once none holds.
	AnswerSoundHeld, HandSoundHeld bool
}

// Waiting is one held answer or raised hand on the floor.
type Waiting struct {
	// TaskID is a held answer's task; "" for a hand.
	TaskID string
	// IssueKey is the answer's issue, or the hand's agent's.
	IssueKey string
	// Hand: a joined agent's raised hand, which Agent names.
	Hand  bool
	Agent string
	// Arrived is when it began to wait, and Expires when it drops unspoken.
	Arrived, Expires time.Time
	// NeedsInvite: only "Wispr, go ahead" speaks it, as a room word or a
	// stop came after its question, or it is a hand. Else it speaks by
	// itself once the floor is free.
	NeedsInvite bool
	// Sounded: its sound has played for it, or plays now; it does not sound
	// again.
	Sounded bool
}

// AnswerTool is the tool a voice calls when its vendor hands the whole turn
// to us, as GPT-Live's client delegation does: "answer the asker". Its Args
// are AnswerArgs and its result an AnswerResult. x.Tools runs it through
// Concierge.Answer.
const AnswerTool = "answer"

// AnswerArgs are AnswerTool's arguments.
type AnswerArgs struct {
	Question   string `json:"question"`
	Transcript string `json:"transcript,omitempty"` // what the voice heard, labelled by speaker
}

// AnswerResult is AnswerTool's result, and the shape Deliver takes for a
// holder's late answer.
type AnswerResult struct {
	Say      string `json:"say"`                 // for the ear
	Context  string `json:"context,omitempty"`   // silent facts for the voice's model
	IssueKey string `json:"issue_key,omitempty"` // canonical resolved key; no speech parsing
}

// Voice opens a Session for an Exchange. Each call gets an Exchange of its own,
// which the Supervisor does not change afterwards. ctx is the exchange's: a
// Session may end when ctx ends, after Open has returned too, so a caller must
// not pass a context that ends with the call alone.
type Voice interface {
	Open(ctx context.Context, x *Exchange) (Session, error)
}

// SayMode says what a spoken text is, for the voice's style and the log.
type SayMode int

const (
	Ack    SayMode = iota + 1 // an acknowledgement or a routing line
	Fact                      // a fact from the record
	Answer                    // a holder's answer
	// Lead names the issue a search chose (R5, "I took KEY."): it leads the
	// answer and is never dropped, and it holds no fact to time.
	Lead
)

func (m SayMode) String() string {
	switch m {
	case Ack:
		return "ack"
	case Fact:
		return "fact"
	case Answer:
		return "answer"
	case Lead:
		return "lead"
	default:
		return "unknown"
	}
}

// Session is one open voice.
type Session interface {
	// Say speaks text. It returns no sooner than its speech is queued to the
	// Output (voice A returns then; a vendor voice may return once it has
	// played), and an error means the text was not heard: the Supervisor
	// keeps a held answer whose Say failed for the next invitation. ctx must
	// be the exchange's own context: voice A plays the text on under it after
	// Say returns, so a context that ends sooner cuts the text.
	Say(ctx context.Context, text string, mode SayMode) error
	// Deliver hands a late tool result to the voice, such as GPT-Live's
	// delegation id.
	Deliver(ctx context.Context, callID string, result json.RawMessage) error
	// Interrupt stops speaking now; the Supervisor also cancels Out.
	Interrupt()
	// Events reports what the voice does. The channel closes after Close.
	Events() <-chan Event
	Close() error
}

// EventKind names a Session event.
type EventKind int

const (
	EventSpeechStarted EventKind = iota + 1
	EventSpeechEnded
	EventUserTurn  // Text holds the turn the vendor heard
	EventToolCall  // Call holds the request
	EventErr       // Err holds the failure
	EventAgentText // Text holds words the voice speaks or is about to, for the own-speech filter
	// EventFactCheck reports how many issue keys, pull request numbers and
	// figures GPT-Live changed or dropped while speaking a written fact.
	// Count holds no words, so the room test can record it safely.
	EventFactCheck
	// EventTextAudio: Text, one Say's text, begins to play (its first frame
	// is queued to the Output). A voice that synthesises a Say while the one
	// before plays (voice A) reports it, so the first fact's audio is timed
	// right; a voice that does not report it is timed by its speech. Playback
	// is the playback the frame went to, and Offset how much audio that
	// playback held before it: the frame has played once the playback's
	// stream took more than Offset of it (audio.Playback.Played).
	EventTextAudio
	// EventTextWritten: Text's last frame is queued to the Output, as voice
	// A reports it: Playback holds its audio up to Offset, so its last frame
	// has played once the playback's stream took Offset of it
	// (audio.Playback.Played).
	EventTextWritten
)

// TextAudioReporter is a Session that reports EventTextAudio for each Say's
// text, as voice A does: its Say returns before the text plays.
type TextAudioReporter interface {
	ReportsTextAudio() bool
}

// SpeechWaiter is a Session whose Say returns before its text has played, as
// voice A's does. WaitSpoken returns nil once every Say called before it has
// played its last frame, else why one did not: an Interrupt, a failed
// synthesis or write, or a playback the Output ended.
type SpeechWaiter interface {
	WaitSpoken(ctx context.Context) error
}

// EventCounter is a Session that counts the events it has queued for Events,
// each handed on in order. The Supervisor reads Events on a goroutine of its
// own, so when the speaker reports the end of the voice's speech, the
// transcript of that speech (EventAgentText) may still wait in the queue: the
// Supervisor judges the speech once it has read as many events as were
// queued at its end (voiceSpokeLocked). A voice that does not count its
// events has its speech judged at once, on what was read.
type EventCounter interface {
	EventsQueued() uint64
}

// Event is one thing a Session reports.
type Event struct {
	Kind  EventKind
	Text  string
	Call  ToolCall
	Err   error
	Count int
	// Playback and Offset, on EventTextAudio: where the text's first frame
	// went, and how much of that playback's audio was queued before it; on
	// EventTextWritten: where its last frame went, and how much of that
	// playback's audio was queued with it.
	Playback Playback
	Offset   time.Duration
}

// Output is the speaker output's "voice" input as a voice plays through it.
// The integrator adapts *audio.Output to it; a voice never cancels the input
// itself (Interrupt stops its writes, and the Supervisor cancels the input).
type Output interface {
	// Begin starts one speech.
	Begin() Playback
}

// Playback is one speech on the voice input. *audio.Playback implements it.
type Playback interface {
	// Write queues frame, PCM16 in format, of at most audio.MaxWriteFrame. It
	// waits while the input holds 200 ms, so a voice that synthesises faster
	// than real time is held back, never dropped.
	Write(ctx context.Context, frame []byte, format audio.AudioFormat) error
	// Drain waits until the speech has played, or was cancelled.
	Drain(ctx context.Context) error
}

// Concierge answers every turn a voice hands it (R5): voice A's at
// Deepgram's end of turn, and a driving voice's through the answer tool. Its
// model decides what to do, and the Supervisor speaks what it says.
type Concierge interface {
	// Heard tells it the asker's turn so far, on each result after the wake,
	// so it can read the records of the issue keys said while the asker
	// speaks. It returns at once; the read ends with ctx, the exchange's,
	// which every stop cancels. x carries the SessionID and WakeAt the later
	// Answer call carries.
	Heard(ctx context.Context, x *Exchange, words string)
	// Holds reports whether the ledger still holds taskID's answer for the
	// room: not dropped ("Wispr, never mind", drop_held). The invitation
	// reads it before it speaks a held answer. A ledger it cannot read holds
	// it, so no answer is lost to a failed read.
	Holds(ctx context.Context, taskID string) bool
	// Answer answers one turn of x. It speaks through say as it goes (an
	// acknowledgement, then the facts) and returns once the turn is done. The
	// Supervisor cancels ctx to stop its model and tool calls. When Dispatch or
	// Envoy cannot be reached, it says so and returns an error that wraps
	// ErrUnreachable; the Supervisor then plays the error sound. When the turn
	// is side talk, it says nothing and returns an error that wraps
	// ErrSideTalk; the Supervisor then closes the exchange.
	Answer(ctx context.Context, x *Exchange, turn string, say SayFunc) error
	// Answers reports each holder's answer once it lands. The Supervisor
	// plays the answer sound and speaks it on invitation.
	Answers() <-chan PendingAnswer
	// Spoken records that a pending answer was spoken.
	Spoken(ctx context.Context, taskID string) error
	// Dropped records that "Wispr, never mind" dropped a pending answer
	// unheard, as the Concierge's own drop_held records it.
	Dropped(ctx context.Context, taskID string) error
	// QuestionsAsked is the number of the last question the Concierge asked:
	// a mark, read when "Wispr, never mind" is said, that orders the never
	// mind among the questions whatever the wall clock does. It returns at
	// once.
	QuestionsAsked() uint64
	// NeverMind cancels the newest working question of sessionID, by number,
	// among those numbered at most asked (QuestionsAsked when "Wispr, never
	// mind" was said), and tells its holder so. cancelled reports that there
	// was one; with none, the Supervisor drops its newest held answer
	// instead.
	NeverMind(ctx context.Context, sessionID string, asked uint64) (cancelled bool, err error)
}

// WaitingLight shows the room that something waits for a person: a held
// answer waiting for "Wispr, go ahead" (the blink(1)'s LED 2, which flashes
// green while the unit records). On and Off must return at once.
type WaitingLight interface {
	On()
	Off()
}

// ErrUnreachable marks a Concierge answer that could not reach Dispatch or
// Envoy.
var ErrUnreachable = errors.New("the Concierge cannot reach Dispatch or Envoy")

// ErrSideTalk marks a turn the Concierge's model took for words not meant
// for Wispr: people talking to each other in the follow-up window, or after
// Wispr's own question. Nothing was said, and the exchange closes with no
// word, no sorry and no error sound (R5, R10).
var ErrSideTalk = errors.New("the turn was not for Wispr")

// SayFunc speaks text in the open exchange. Its ctx reaches the voice's Say
// (Session.Say), so it must be the exchange's own context, the one Answer
// was given, never one that ends when Answer returns.
type SayFunc func(ctx context.Context, text string, mode SayMode) error

// PendingAnswer is a holder's answer to a question an exchange sent.
type PendingAnswer struct {
	TaskID    string
	SessionID string
	IssueKey  string
	Text      string    // rewritten for the ear
	AskedAt   time.Time // when the question was sent; a room word or a stop since then makes it wait for "Wispr, go ahead"
}
