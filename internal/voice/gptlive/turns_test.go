package gptlive_test

import (
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
)

// TestGPTLiveGivesNoWholeTurns fails if the GPT-Live voice says it gives
// whole turns (voice.WholeTurns): it gives the room's words as transcript
// pieces (session.input_transcript.delta, one Heard each) and has no event
// that ends a turn, so the phone offers it no write (round 6 of
// sjawhar/ghost-wispr #361, Sol's Blocker at feaff15). A pin.
func TestGPTLiveGivesNoWholeTurns(t *testing.T) {
	if _, ok := any(&gptlive.Voice{}).(voice.WholeTurns); ok {
		t.Fatal("the GPT-Live voice says it gives whole turns: a piece of Sami's answer could commit a write")
	}
}
