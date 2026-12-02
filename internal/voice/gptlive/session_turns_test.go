package gptlive_test

import (
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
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

func pendingAnswer(t *testing.T) (voice.Conversation, *gptlivetest.Conn, uint64) {
	t.Helper()
	conversation, conn, _, _ := open(t, function("dispatch_read"))
	t.Cleanup(func() { closeConversation(t, conversation) })
	conn.InputTranscript("question?")
	waitEvent(t, conversation, voice.Heard)
	conn.DelegationCreated("work", "response")
	conn.OutputTranscript("Let me look.")
	conn.OutputAudio([]int16{1000, 1000})
	ack := waitEvent(t, conversation, voice.SpeechStarted)
	waitEvent(t, conversation, voice.Said)
	waitEvent(t, conversation, voice.SpeechEnded)
	conn.ResponseCompleted("work")
	return conversation, conn, ack.Speech
}

func pendingBarrier(t *testing.T, conversation voice.Conversation, conn *gptlivetest.Conn) {
	t.Helper()
	conn.DelegationCreated("barrier", "barrier-response")
	conn.FunctionCall("barrier", "barrier-call", "dispatch_read", []byte(`{"ref":"dispatch://ABC-1"}`))
	waitEvent(t, conversation, voice.Call)
}

func closeAndCollectSaid(t *testing.T, conversation voice.Conversation) []voice.TalkEvent {
	t.Helper()
	closeConversation(t, conversation)
	var said []voice.TalkEvent
	closed := false
	deadline := time.After(testWait)
	for {
		select {
		case event, ok := <-conversation.Events():
			if !ok {
				if !closed {
					t.Error("event stream ended without Closed")
				}
				return said
			}
			switch event.Kind {
			case voice.Said:
				if closed {
					t.Error("Said arrived after Closed")
				}
				said = append(said, event)
			case voice.Closed:
				closed = true
			case voice.Err:
				t.Errorf("close emitted an error: %v", event.Err)
			}
		case <-deadline:
			t.Fatal("event stream did not end after Close")
			return nil
		}
	}
}

func requirePendingSaid(t *testing.T, said []voice.TalkEvent, ack uint64) {
	t.Helper()
	if len(said) != 2 || said[0].Text != "The pending " || said[1].Text != "answer." ||
		said[0].Speech == 0 || said[0].Speech == ack || said[1].Speech != said[0].Speech {
		t.Fatalf("pending Said events = %+v, want both fragments once on a new nonzero owner after %d", said, ack)
	}
}

func TestPendingTranscriptIsSavedAndReportedBeforeClose(t *testing.T) {
	for _, phase := range []string{"snapshot", "teardown"} {
		t.Run(phase, func(t *testing.T) {
			conversation, conn, ack := pendingAnswer(t)
			conn.OutputTranscript("The pending ")
			conn.OutputTranscript("answer.")
			pendingBarrier(t, conversation, conn)
			want := []string{"user:question?", "assistant:Let me look.", "assistant:The pending answer."}
			if phase == "snapshot" {
				assertSavedTexts(t, conversation, want)
				return
			}
			said := closeAndCollectSaid(t, conversation)
			requirePendingSaid(t, said, ack)
			assertSavedTexts(t, conversation, want)
		})
	}
}

func TestPendingTranscriptStaysBeforeNewerRoomText(t *testing.T) {
	for _, mode := range []string{"close", "audio", "hold"} {
		t.Run(mode, func(t *testing.T) {
			conversation, conn, ack := pendingAnswer(t)
			conn.OutputTranscript("The pending ")
			conn.InputTranscript("newer room text")
			newer := waitEvent(t, conversation, voice.Heard)
			conn.OutputTranscript("answer.")
			pendingBarrier(t, conversation, conn)
			want := []string{"user:question?", "assistant:Let me look.", "assistant:The pending answer.", "user:newer room text"}
			assertSavedTexts(t, conversation, want)
			pendingAt := conversation.Saved()[2].At
			if pendingAt.IsZero() || !pendingAt.Before(newer.At) {
				t.Fatalf("pending transcript at %v, want before newer room text at %v", pendingAt, newer.At)
			}
			var said []voice.TalkEvent
			switch mode {
			case "audio":
				conn.OutputAudio([]int16{2000, 2000})
				waitEvent(t, conversation, voice.SpeechStarted)
				said = append(said, waitEvent(t, conversation, voice.Said), waitEvent(t, conversation, voice.Said))
				waitEvent(t, conversation, voice.SpeechEnded)
			case "hold":
				conversation.HoldAudio(true)
				said = append(said, waitEvent(t, conversation, voice.Said), waitEvent(t, conversation, voice.Said))
			}
			assertSavedTexts(t, conversation, want)
			if got := conversation.Saved()[2].At; !got.Equal(pendingAt) {
				t.Fatalf("pending transcript time changed from %v to %v", pendingAt, got)
			}
			said = append(said, closeAndCollectSaid(t, conversation)...)
			requirePendingSaid(t, said, ack)
			assertSavedTexts(t, conversation, want)
		})
	}
}
