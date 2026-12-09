// Package voice runs Wispr's spoken exchanges in a meeting: a person says the
// wake phrase, a realtime voice opens and answers, calling the function set,
// and the exchange loop (Loop) closes it on a pause, a light hold, the Jabra
// button, the voice turned off or shutdown.
//
// These types are the contract every voice engine builds on: voice B
// (internal/voice/gptlive, speech-to-speech) and voice C
// (internal/voice/dgagent, a voice agent).
package voice

import "time"

// TurnText is one final transcript segment.
type TurnText struct {
	Speaker int // Deepgram's speaker label; -1 when it gave none
	Text    string
	At      time.Time // when the segment arrived
}

// WaitingLight shows the room that something waits for a person: a held
// answer waiting for "Wispr, go ahead" (the blink(1)'s LED 2, which flashes
// green while the unit records). On and Off must return at once.
type WaitingLight interface {
	On()
	Off()
}
