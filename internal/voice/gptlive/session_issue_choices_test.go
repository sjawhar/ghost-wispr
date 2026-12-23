package gptlive_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// These tests exercise how the session handles choices supplied by a fake
// model. They do not test whether a real model makes either choice.
//
// The question runs on GPT-Live's stream: its transcript comes after its
// audio, while the speech is open, and the speech ends 2 s after its last
// loud frame (D1).
func TestSimulatedMissingProjectQuestionReachesRoomWithoutCall(t *testing.T) {
	gptlive.RunParallel(t)
	fixture := newFixture(t)
	input := make(chan audio.Frame, 1)
	conversation, conn, _ := openWithStart(t, fixture, &voice.Start{
		SessionID: "synthetic-meeting",
		Functions: []tools.Function{function("file_issue")},
		Audio:     input,
		Out:       fixture.output,
	})
	defer closeConversation(t, conversation)
	conn.Stream(t)

	// The frame is a wire marker, not synthesized speech. The input transcript
	// and the question are both supplied by the simulated model.
	input <- audio.Frame{PCM: []int16{1, 2, 3, 4}, Rate: 24000, Channels: 1}
	if got := conn.Expect(t, gptlivetest.SessionAudioAppend).Audio; got != base64.StdEncoding.EncodeToString([]byte{1, 0, 2, 0, 3, 0, 4, 0}) {
		t.Fatalf("input audio = %q, want the microphone frame", got)
	}
	conn.InputTranscript("File an issue titled Lantern about the missing sign.")
	if event := waitEvent(t, conversation, voice.Heard); event.Text != "File an issue titled Lantern about the missing sign." {
		t.Fatalf("heard = %q", event.Text)
	}

	conn.QueueAudio([]int16{1000, 1000, 1000, 1000})
	conn.WaitSent(t)
	conn.OutputTranscriptAt("Which project should I file it in?", 0, 100, "clarification")
	// The barrier is ordered after the model's output on the socket. Playback
	// callbacks are asynchronous, so wait for both the barrier and speech end.
	conn.InputTranscript("end of simulated response")
	var said, ended, barrier bool
	deadline := time.After(testWait)
	for !said || !ended || !barrier {
		select {
		case event, ok := <-conversation.Events():
			if !ok {
				t.Fatal("conversation closed before the simulated question finished")
			}
			switch event.Kind {
			case voice.Call:
				t.Fatalf("unexpected call while the fake asked for a project: %+v", event.Call)
			case voice.Said:
				if event.Text != "Which project should I file it in?" || event.Speech == 0 {
					t.Fatalf("said event = %+v", event)
				}
				said = true
			case voice.SpeechEnded:
				ended = true
			case voice.Heard:
				barrier = event.Text == "end of simulated response"
			case voice.Err:
				t.Fatalf("conversation error: %v", event.Err)
			}
		case <-deadline:
			t.Fatalf("incomplete simulated question: said=%t ended=%t barrier=%t", said, ended, barrier)
		}
	}
	for {
		select {
		case frame := <-fixture.stream.frames:
			if slices.ContainsFunc(frame, func(sample int16) bool { return sample != 0 }) {
				return
			}
		default:
			t.Fatal("question's audio did not reach the output")
		}
	}
}

func TestSimulatedCompleteIssueCallReachesConversation(t *testing.T) {
	gptlive.RunParallel(t)
	conversation, conn, _, _ := open(t, function("file_issue"))
	defer closeConversation(t, conversation)

	conn.InputTranscript("File an issue in ABC titled Lantern about the missing sign.")
	if event := waitEvent(t, conversation, voice.Heard); event.Text != "File an issue in ABC titled Lantern about the missing sign." {
		t.Fatalf("heard = %q", event.Text)
	}
	conn.DelegationCreated("issue-delegation", "issue-response")
	conn.FunctionCall("issue-delegation", "issue-call", "file_issue", json.RawMessage(`{"project":"ABC","title":"Lantern","body":"The sign is missing."}`))
	call := waitEvent(t, conversation, voice.Call).Call
	if call.ID != "issue-call" || call.Name != "file_issue" || string(call.Args) != `{"project":"ABC","title":"Lantern","body":"The sign is missing."}` {
		t.Fatalf("call = %+v, want the simulated complete issue", call)
	}
	if err := conversation.Answer(context.Background(), call.ID, tools.Result{Status: tools.StatusOK, Output: "Recorded for read-back."}); err != nil {
		t.Fatalf("Answer: %v", err)
	}
	output := conn.Expect(t, gptlivetest.ResponseItemCreate)
	if output.Item.CallID != "issue-call" || output.Item.Output != "Recorded for read-back." {
		t.Fatalf("function output = %+v", output.Item)
	}
	conn.ResponseCompleted("issue-delegation")
	conn.Expect(t, gptlivetest.ResponseCreate)
}
