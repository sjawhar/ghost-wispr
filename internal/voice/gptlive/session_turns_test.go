package gptlive_test

import (
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

func TestAHeldAnswerDoesNotReuseItsEndedAcknowledgement(t *testing.T) {
	conversation, conn, _, _ := open(t)
	defer closeConversation(t, conversation)
	conn.InputTranscript("question?")
	waitEvent(t, conversation, voice.Heard)
	conn.DelegationCreated("work", "response")
	conn.OutputTranscript("Let me look.")
	conn.OutputAudio([]int16{1000, 1000})
	ack := waitEvent(t, conversation, voice.SpeechStarted)
	waitEvent(t, conversation, voice.Said)
	waitEvent(t, conversation, voice.SpeechEnded)
	conversation.HoldAudio(true)
	conn.OutputTranscript("The answer is ready.")
	answer := waitEvent(t, conversation, voice.Said)
	if answer.Speech == 0 || answer.Speech == ack.Speech {
		t.Fatalf("held answer reused acknowledgement owner %d: %+v", ack.Speech, answer)
	}
	conn.OutputAudio([]int16{2000, 2000})
	conn.ResponseCompleted("work")
	eventually(t, "held answer completion", func() bool { return conversation.Pending() == 0 })
	conversation.HoldAudio(false)
	assertSavedTexts(t, conversation, []string{"user:question?", "assistant:Let me look.", "assistant:The answer is ready."})
	closeConversation(t, conversation)
	assertSavedTexts(t, conversation, []string{"user:question?", "assistant:Let me look.", "assistant:The answer is ready."})
}

func TestAnAnswersTranscriptBeforeItsAudioDoesNotExtendTheAcknowledgement(t *testing.T) {
	conversation, conn, _, _ := open(t, function("dispatch_read"))
	defer closeConversation(t, conversation)
	conn.InputTranscript("question?")
	waitEvent(t, conversation, voice.Heard)
	conn.DelegationCreated("work", "response")
	conn.OutputTranscript("Let me look.")
	conn.OutputAudio([]int16{1000, 1000})
	ack := waitEvent(t, conversation, voice.SpeechStarted)
	waitEvent(t, conversation, voice.Said)
	waitEvent(t, conversation, voice.SpeechEnded)
	conn.ResponseCompleted("work")
	conn.OutputTranscript("The answer is ready.")
	// A function-call event orders the server reads without inserting room text.
	conn.DelegationCreated("barrier", "barrier-response")
	conn.FunctionCall("barrier", "barrier-call", "dispatch_read", []byte(`{"ref":"dispatch://ABC-1"}`))
	deadline := time.After(testWait)
barrier:
	for {
		select {
		case event := <-conversation.Events():
			if event.Kind == voice.Said {
				t.Fatalf("answer transcript was reported before its audio: %+v", event)
			}
			if event.Kind == voice.Call && event.Call.ID == "barrier-call" {
				break barrier
			}
		case <-deadline:
			t.Fatal("answer transcript barrier was not delivered")
		}
	}
	conn.OutputAudio([]int16{2000, 2000})
	answer := waitEvent(t, conversation, voice.SpeechStarted)
	said := waitEvent(t, conversation, voice.Said)
	if answer.Speech == ack.Speech || said.Speech != answer.Speech || said.Text != "The answer is ready." {
		t.Fatalf("answer transcript/start owners = %+v / %+v; acknowledgement owner = %d", said, answer, ack.Speech)
	}
	waitEvent(t, conversation, voice.SpeechEnded)
	assertSavedTexts(t, conversation, []string{"user:question?", "assistant:Let me look.", "assistant:The answer is ready."})
}

func TestRoomSpeechAfterAHeldAnswerStartsStaysAfterTheAnswer(t *testing.T) {
	for _, audioFirst := range []bool{false, true} {
		name := "text first"
		if audioFirst {
			name = "audio first"
		}
		t.Run(name, func(t *testing.T) {
			conversation, conn, _, _ := open(t)
			defer closeConversation(t, conversation)
			conversation.HoldAudio(true)
			conn.InputTranscript("first question?")
			waitEvent(t, conversation, voice.Heard)
			if audioFirst {
				conn.OutputAudio([]int16{1000, 1000})
			} else {
				conn.OutputTranscript("Answer ")
				waitEvent(t, conversation, voice.Said)
			}
			conn.InputTranscript("next question?")
			waitEvent(t, conversation, voice.Heard)
			if audioFirst {
				conn.OutputTranscript("Answer complete.")
			} else {
				conn.OutputTranscript("complete.")
			}
			waitEvent(t, conversation, voice.Said)
			want := []string{"user:first question?", "assistant:Answer complete.", "user:next question?"}
			assertSavedTexts(t, conversation, want)
			conversation.HoldAudio(false)
			assertSavedTexts(t, conversation, want)
			closeConversation(t, conversation)
			assertSavedTexts(t, conversation, want)
		})
	}
}
