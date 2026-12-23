package gptlive_test

import (
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
)

// TestStreamingDelegationsShareCarrierWhenCompletionFollowsAudio fails if a
// delegation whose answer audio all comes in another delegation's speech
// before its completion is not released with that speech when it ends, by D1
// or by a hold's cut. The audio comes on GPT-Live's stream: the second
// answer's loud frame comes 1 s after the first's, within D1's 2 s, so one
// speech holds both, and its natural end is D1's close, not the Output's.
func TestStreamingDelegationsShareCarrierWhenCompletionFollowsAudio(t *testing.T) {
	gptlive.RunParallel(t)
	for _, hold := range []bool{false, true} {
		name := "natural end"
		if hold {
			name = "held"
		}
		t.Run(name, func(t *testing.T) {
			conversation, conn, _, _ := open(t)
			defer closeConversation(t, conversation)
			conn.Stream(t)
			conn.DelegationCreated("delegation-1", "response-1")
			conn.ResponseCreated("delegation-1", "response-1")
			conn.ResponseCompleted("delegation-1")
			first := make([]int16, 24000)
			first[0] = 1000
			conn.QueueAudio(first)
			started := waitEvent(t, conversation, voice.SpeechStarted)
			conn.DelegationCreated("delegation-2", "response-2")
			conn.ResponseCreated("delegation-2", "response-2")
			// All of the second response's audio arrives before its completion.
			conn.QueueAudio([]int16{2000, 2000})
			conn.WaitSent(t)
			conn.ResponseCompleted("delegation-2")
			serverBarrier(t, conversation, conn)
			if got := conversation.Pending(); got != 2 {
				t.Fatalf("Pending while shared audio plays = %d, want 2", got)
			}
			if hold {
				conversation.HoldAudio(true)
			}
			if ended := waitEvent(t, conversation, voice.SpeechEnded); ended.Speech != started.Speech {
				t.Fatalf("shared carrier ended as %d, want %d", ended.Speech, started.Speech)
			}
			if got := conversation.Pending(); got != 0 {
				t.Fatalf("Pending after streaming shared carrier ended = %d, want 0", got)
			}
		})
	}
}
