package voice

import (
	"context"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// Voice opens a realtime conversation for the meeting.
// A new conversation holds playback until its owner installs it and calls
// HoldAudio with the current exchange's state.
type Voice interface {
	Engine() string
	KeepsSession() bool
	Open(context.Context, *Start) (Conversation, error)
}

// Start supplies a conversation's meeting context.
type Start struct {
	SessionID string
	Seed      Seed
	Functions []tools.Function
	Audio     <-chan audio.Frame
	Out       *audio.Output
}

// Seed is the saved context of a conversation.
type Seed struct {
	Turns  []SeedTurn
	Held   []storage.VoiceItem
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

// AudioHoldMode distinguishes discarded act audio from a pending late answer.
type AudioHoldMode interface {
	HoldAudioMode(held, discard bool)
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
	Call      tools.Call
	HandedAt  time.Time
	CallID    string
	Err       error
	Gap       time.Duration // a MidAnswerGap's quiet, on the voice's stream
	At        time.Time
}

// Recorder persists the meeting voice record.
type Recorder interface {
	AddVoiceItem(storage.VoiceItem) (int64, bool, error)
	SetVoiceItem(int64, *storage.VoiceItemUpdate) error
	SetVoiceItemText(int64, string) error
	VoiceItems(string) ([]storage.VoiceItem, error)
	SetVoiceDelivery(int64, string, string, bool, int, time.Time, time.Time) (bool, error)
	ClearHeld(string) error
	VoiceItemByEvent(string) (storage.VoiceItem, bool, error)
	MarkVoiceReplyAnnounced(int64, time.Time) (bool, error)
	VoiceReplyByEvent(string) (storage.VoiceItem, bool, error)
}
