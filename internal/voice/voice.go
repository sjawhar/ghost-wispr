package voice

import (
	"context"
	"math"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// The /ws events the voice sends. Each carries a session id and never words,
// and none is stored.
const (
	EventWakeHeard       = "voice_wake"
	EventExchangeStarted = "voice_exchange_started"
	EventAnswerReady     = "voice_answer_ready"
	EventSpoken          = "voice_spoken"
	EventRecordUpdated   = "voice_record_updated"
)

const (
	// finalMoves is how far, in seconds, Deepgram's final may move a word
	// from where an interim put it, edge included.
	finalMoves = 0.3
	// finalMovesDuration is finalMoves as a duration, with the slack
	// sameStart allows.
	finalMovesDuration = time.Duration(finalMoves*float64(time.Second)) + time.Microsecond
	// echoHold is how long after the voice's speech ends its own words, heard
	// back, still count as its own.
	echoHold = 1500 * time.Millisecond
)

// ownWordsKept is how long Wispr's spoken words are kept for the own-speech
// match.
var ownWordsKept = 30 * time.Second

// recentKept is how much of the transcript a conversation gets as
// Seed.Recent.
var recentKept = 2 * time.Minute

// Transcript is one Deepgram result, as the loop reads it.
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
	// Placement, when set, is where the session manager stores the words:
	// the loop keeps a final's words, and binds the exchange a wake opens,
	// with the meeting that stores them, rather than with the one the
	// manager's current session names, which still names a meeting whose end
	// is being written after its recording closed.
	Placement *Placement
}

// Placement is where the session manager stores a result's words, in the
// order of Words, or one word for a result with none: the first Gone in no
// meeting; the next, up to Split, in recorder session Session, or in none
// when its end comes before the manager stores them; and the rest in the
// session the start after Starts settles on, as the manager's one read
// (LoopConfig.SessionMarkAndStarts) names it. With Session "", that start
// takes every word past Gone.
type Placement struct {
	Gone, Split int
	Session     string
	Starts      uint64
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
// or when t came with no words.
func (t *Transcript) endsAt() time.Time {
	if len(t.Words) == 0 {
		return t.At
	}
	last := &t.Words[len(t.Words)-1]
	return t.heardAt(last).Add(time.Duration(math.Round((last.End - last.Start) * float64(time.Second))))
}

// ownWords are words Wispr said at at, for the own-speech filter; speech
// names the playback that said them.
type ownWords struct {
	words  map[string]bool
	at     time.Time
	speech uint64 // zero for application speech
}

// normWord is w as the own-speech filter compares it: lower case, without
// the punctuation around it.
func normWord(w string) string {
	return strings.ToLower(strings.Trim(w, ".,!?;:\"'()[]"))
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
	return &t.Words[wakeIndex(t, m)]
}

// wakeIndex is the index in t.Words of its wake word (wakeWord), or 0 when t
// has no words.
func wakeIndex(t *Transcript, m transcript.Match) int {
	rest := len(strings.Fields(m.Rest))
	phrase := len(strings.Fields(m.Phrase))
	i := len(t.Words) - rest - phrase
	if i < 0 || i >= len(t.Words) {
		i = 0
	}
	return i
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

// wakeSaidAt is when the wake phrase's first word in t was captured, or zero
// when it was untimed.
func wakeSaidAt(t *Transcript, m transcript.Match) time.Time {
	if w := wakeWord(t, m); w != nil {
		return w.At
	}
	return time.Time{}
}

// sameStart reports whether two results' wake words, at stream times a and
// b, are one word: Deepgram's final may move it by up to finalMoves, edge
// included. The times are binary fractions, so 10.3 - 10 is a little over
// 0.3, and a nanosecond's slack keeps the edge.
func sameStart(a, b float64) bool {
	return math.Abs(a-b) <= finalMoves+1e-9
}

// Voice opens a realtime conversation for the meeting.
// A new conversation holds playback until its owner installs it and calls
// HoldAudio with the current exchange's state.
type Voice interface {
	Engine() string
	KeepsSession() bool
	Open(context.Context, *Start) (Conversation, error)
}

// WholeTurns is a Voice that can say when the person's turn ends. A voice
// that implements it, and returns true, emits one Heard for each whole turn
// of the person's speech, and emits UserSpeechStarted when the person begins
// to speak, before that turn's Heard. A voice that gives the person's words
// in pieces, with no end of the turn, does not implement it.
type WholeTurns interface {
	WholeTurns() bool
}

// Start supplies a conversation's meeting context.
type Start struct {
	SessionID string
	Seed      Seed
	// Unfinished says that the voice may have been in the middle of the last of
	// its own answers in Seed.Held: the wake that opens this session, or the
	// close of the session that said it, came first.
	Unfinished bool
	Functions  []tools.Function
	Audio      <-chan audio.Frame
	Out        *audio.Output
}

// Seed is the saved context of a conversation.
type Seed struct {
	Turns  []SeedTurn
	Held   []storage.HeldResultRows
	Recent []TurnText
}

// SeedTurn is one saved conversation turn.
type SeedTurn struct {
	Role string
	Text string
	At   time.Time
}

// Conversation is an open voice conversation.
type Conversation interface {
	Mute(bool) error
	Context(context.Context, string) error
	Answer(context.Context, string, tools.Result) error
	HoldAudio(bool)
	Events() <-chan TalkEvent
	Pending() int
	Saved() []SeedTurn
	Close() error
}

// TalkEventKind identifies one event emitted by a Conversation.
type TalkEventKind int

const (
	Heard TalkEventKind = iota + 1
	Said
	SpeechStarted
	SpeechEnded
	Call
	Cancelled
	Err
	Closed
	Delivered
	// MidAnswerGap says that a voice's audio resumed after a quiet of 2 s or
	// more in the middle of an answer, after all of the answer's text had
	// come, while words of it were confirmed during the quiet: those words
	// can be recorded as heard before they played. Gap is the quiet,
	// Speech the speech that resumed, Fragment the answer's last text
	// fragment. A count of these, not a fault: GPT-Live reports it.
	MidAnswerGap
	// UserSpeechStarted says that the person began to speak. A voice that
	// implements WholeTurns emits it before the Heard of the turn. At is
	// when the voice's engine reported it, on the program's clock. It comes
	// after the Delivered of each fragment that had played to its end when
	// the person began, so the order of the events tells whether the turn
	// began after the voice finished.
	UserSpeechStarted
)

// Outcome describes the final disposition of a speech fragment.
type Outcome int

const (
	OutcomeConfirmed Outcome = iota + 1
	OutcomeHeld
	OutcomeUnknown
)

// TalkEvent is one event emitted by a Conversation. Said's speech is the
// provisional owner at text arrival; Delivered's speech is its final owner.
// Fragment is the stable key across that change.
type TalkEvent struct {
	Kind      TalkEventKind
	Text      string
	Speech    uint64
	Fragment  string
	Fragments []string
	Outcome   Outcome
	AtClose   bool // a Delivered is unknown because the session's close came before its decision
	Call      tools.Call
	HandedAt  time.Time
	CallID    string
	Err       error
	Gap       time.Duration // a MidAnswerGap's quiet, on the voice's stream
	At        time.Time
	// Continues is, on a Said, the speech whose reply this one continues,
	// or 0 for none: a call's answer began it while that reply was under
	// way (dgagent's speech.cont), and the Output joins its audio to the
	// speech playing, so it may have no SpeechStarted of its own.
	Continues uint64
}

// Recorder persists the meeting voice record.
type Recorder interface {
	AddVoiceItem(storage.VoiceItem) (int64, bool, error)
	SetVoiceItem(int64, *storage.VoiceItemUpdate) error
	SetVoiceItemText(int64, string) error
	VoiceItems(string) ([]storage.VoiceItem, error)
	SetVoiceDelivery(int64, string, string, bool, int, uint64, time.Time, time.Time) (bool, error)
	ClearHeld(string) error
	ClearHeldResult([]int64) error
	VoiceItemByEvent(string) (storage.VoiceItem, bool, error)
	MarkVoiceReplyAnnounced(int64, time.Time) (bool, error)
	VoiceReplyByEvent(string) (storage.VoiceItem, bool, error)
}
