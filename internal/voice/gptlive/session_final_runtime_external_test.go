package gptlive_test

import (
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

func TestStreamingDelegationsShareCarrierWhenCompletionFollowsAudio(t *testing.T) {
	for _, hold := range []bool{false, true} {
		name := "natural end"
		if hold {
			name = "held"
		}
		t.Run(name, func(t *testing.T) {
			conversation, conn, _, _ := open(t)
			defer closeConversation(t, conversation)
			conn.DelegationCreated("delegation-1", "response-1")
			conn.ResponseCreated("delegation-1", "response-1")
			conn.ResponseCompleted("delegation-1")
			first := make([]int16, 24000)
			first[0] = 1000
			conn.OutputAudio(first)
			started := waitEvent(t, conversation, voice.SpeechStarted)
			conn.DelegationCreated("delegation-2", "response-2")
			conn.ResponseCreated("delegation-2", "response-2")
			// All of the second response's audio arrives before its completion.
			conn.OutputAudio([]int16{2000, 2000})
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
