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
	SpeechUncertain
)

// TalkEvent is one event emitted by a Conversation.
type TalkEvent struct {
	Kind      TalkEventKind
	Text      string
	Speech    uint64
	Uncertain bool // playback of this text cannot be confirmed
	Call      tools.Call
	HandedAt  time.Time
	CallID    string
	Err       error
	At        time.Time
}

// Recorder persists the meeting voice record.
type Recorder interface {
	AddVoiceItem(storage.VoiceItem) (int64, bool, error)
	SetVoiceItem(int64, *storage.VoiceItemUpdate) error
	SetVoiceItemText(int64, string) error
	VoiceItems(string) ([]storage.VoiceItem, error)
	ClearHeld(string) error
	VoiceItemByEvent(string) (storage.VoiceItem, bool, error)
	MarkVoiceReplyAnnounced(int64, time.Time) (bool, error)
	VoiceReplyByEvent(string) (storage.VoiceItem, bool, error)
}
