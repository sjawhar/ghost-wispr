package gptlive_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// TestResponsesLifecycleKeepsDelegationPendingThroughContinuationAndSpeech
// runs on GPT-Live's stream: the delegated speech stays open until 2 s after
// its last loud frame (D1), and Pending falls at that end. The speech that
// starts during the chained call's phase is that phase's; the continuation's
// answer is its own loud audio after it is created, in the same speech. Only
// voiced audio of the continuation's phase can be its answer (Sol's review of
// #271, finding 2: TestAPlayingToolTailCarriesNoContinuation), so a
// continuation with none keeps the delegation pending.
func TestResponsesLifecycleKeepsDelegationPendingThroughContinuationAndSpeech(t *testing.T) {
	conversation, conn, _, _ := open(t, function("dispatch_search"))
	defer closeConversation(t, conversation)
	conn.Stream(t)

	conn.DelegationCreated("delegation-1", "response-1")
	conn.ResponseCreated("delegation-1", "response-1")
	conn.FunctionCall("delegation-1", "call-1", "dispatch_search", json.RawMessage(`{"query":"INFRA-7459"}`))
	call := waitEvent(t, conversation, voice.Call)
	if err := conversation.Answer(context.Background(), call.Call.ID, tools.Result{Status: tools.StatusOK, Output: "search result"}); err != nil {
		t.Fatalf("Answer: %v", err)
	}
	conn.Expect(t, gptlivetest.ResponseItemCreate)
	conn.ResponseCompleted("delegation-1")
	conn.Expect(t, gptlivetest.ResponseCreate)
	if got := conversation.Pending(); got != 1 {
		t.Fatalf("Pending after response.create = %d, want 1 until its continuation completes", got)
	}

	conn.ResponseCreated("delegation-1", "response-2")
	conn.FunctionCall("delegation-1", "call-2", "dispatch_search", json.RawMessage(`{"query":"INFRA-7460"}`))
	chained := waitEvent(t, conversation, voice.Call)
	if chained.Call.ID != "call-2" {
		t.Fatalf("chained call = %q, want call-2", chained.Call.ID)
	}
	if err := conversation.Answer(context.Background(), chained.Call.ID, tools.Result{Status: tools.StatusOK, Output: "chained result"}); err != nil {
		t.Fatalf("chained Answer: %v", err)
	}
	conn.Expect(t, gptlivetest.ResponseItemCreate)
	conn.QueueAudio([]int16{1000, 1000, 1000, 1000})
	waitEvent(t, conversation, voice.SpeechStarted)
	conn.ResponseCompleted("delegation-1")
	conn.Expect(t, gptlivetest.ResponseCreate)
	conn.ResponseCreated("delegation-1", "response-3")
	conn.QueueAudio([]int16{3000, 3000, 3000, 3000})
	conn.WaitSent(t)
	conn.ResponseCompleted("delegation-1")
	if got := conversation.Pending(); got != 1 {
		t.Fatalf("Pending during delegated speech = %d, want 1", got)
	}
	waitEvent(t, conversation, voice.SpeechEnded)
	eventually(t, "delegation completion after speech", func() bool { return conversation.Pending() == 0 })
}

func TestHoldDropsAwaitingDelegationBeforeSpeechStarts(t *testing.T) {
	conversation, conn, _, _ := open(t, function("dispatch_search"))
	defer closeConversation(t, conversation)

	conn.DelegationCreated("delegation-1", "response-1")
	conn.ResponseCreated("delegation-1", "response-1")
	conn.FunctionCall("delegation-1", "call-1", "dispatch_search", json.RawMessage(`{"query":"INFRA-7459"}`))
	call := waitEvent(t, conversation, voice.Call)
	if err := conversation.Answer(context.Background(), call.Call.ID, tools.Result{Status: tools.StatusOK, Output: "result"}); err != nil {
		t.Fatalf("Answer: %v", err)
	}
	conn.Expect(t, gptlivetest.ResponseItemCreate)
	conn.ResponseCompleted("delegation-1")
	conn.Expect(t, gptlivetest.ResponseCreate)
	conn.ResponseCreated("delegation-1", "response-2")
	conn.ResponseCompleted("delegation-1")
	if got := conversation.Pending(); got != 1 {
		t.Fatalf("Pending before held output = %d, want 1", got)
	}
	conversation.HoldAudio(true)
	if got := conversation.Pending(); got != 1 {
		t.Fatalf("Pending after hold before answer audio = %d, want 1", got)
	}
	conn.OutputAudio([]int16{1000, 1000})
	eventually(t, "held answer frame release", func() bool { return conversation.Pending() == 0 })
	conversation.HoldAudio(false)
}

func TestResponseFailureAndIncompleteReportErrorsToTheLoop(t *testing.T) {
	for _, terminal := range []string{"failed", "incomplete"} {
		t.Run(terminal, func(t *testing.T) {
			conversation, conn, _, _ := open(t)
			defer closeConversation(t, conversation)

			conn.DelegationCreated("delegation-1", "response-1")
			conn.ResponseCreated("delegation-1", "response-1")
			if terminal == "failed" {
				conn.ResponseFailed("delegation-1", "backend_failed")
			} else {
				conn.ResponseIncomplete("delegation-1", "backend_incomplete")
			}
			event := waitEvent(t, conversation, voice.Err)
			if event.Err == nil || !strings.Contains(event.Err.Error(), "backend_"+terminal) {
				t.Fatalf("response %s error = %v", terminal, event.Err)
			}
		})
	}
}

func TestMuteUsesTheDocumentedWireEvents(t *testing.T) {
	conversation, conn, _, _ := open(t)
	defer closeConversation(t, conversation)

	if err := conversation.Mute(true); err != nil {
		t.Fatalf("Mute(true): %v", err)
	}
	conn.Expect(t, gptlivetest.SessionMute)
	if err := conversation.Mute(false); err != nil {
		t.Fatalf("Mute(false): %v", err)
	}
	conn.Expect(t, gptlivetest.SessionUnmute)
}

func TestContextKeepsFormattingWithinTheConservativeTokenBound(t *testing.T) {
	conversation, conn, _, _ := open(t)
	defer closeConversation(t, conversation)

	text := strings.Repeat("x", 500) + "\n  y"
	if err := conversation.Context(context.Background(), text); err != nil {
		t.Fatalf("Context: %v", err)
	}
	first := conn.Expect(t, gptlivetest.SessionThinking)
	second := conn.Expect(t, gptlivetest.SessionThinking)
	if first.DelegationID != nil || second.DelegationID != nil {
		t.Fatalf("context delegation ids = %v and %v, want null", first.DelegationID, second.DelegationID)
	}
	if first.Content+second.Content != text || len([]rune(first.Content)) > 500 || len([]rune(second.Content)) > 500 {
		t.Fatalf("context chunks %q and %q do not preserve %q within 500 tokens", first.Content, second.Content, text)
	}
}

func TestFirstMicrophoneFrameUsesTheLiveSampleRate(t *testing.T) {
	fixture := newFixture(t)
	audioIn := make(chan audio.Frame, 1)
	conversation, conn, _ := openWithStart(t, fixture, &voice.Start{SessionID: "recording-1", Audio: audioIn, Out: fixture.output})
	defer closeConversation(t, conversation)

	audioIn <- audio.Frame{PCM: []int16{1, 2, 3, 4}, Rate: 24000, Channels: 1}
	if event := conn.Expect(t, gptlivetest.SessionAudioAppend); event.Audio == "" {
		t.Fatal("the first microphone frame produced no Live audio")
	}
}

func TestHeldOutputDoesNotDropMicrophoneFramesOrTranscript(t *testing.T) {
	fixture := newFixture(t)
	audioIn := make(chan audio.Frame, 1)
	start := &voice.Start{SessionID: "recording-1", Audio: audioIn, Out: fixture.output}
	conversation, conn, _ := openWithStart(t, fixture, start)
	defer closeConversation(t, conversation)

	conversation.HoldAudio(true)
	conn.OutputTranscript("Held answer text.")
	audioIn <- audio.Frame{PCM: []int16{1, 2, 3, 4}, Rate: 24000, Channels: 1}
	conn.Expect(t, gptlivetest.SessionAudioAppend)
	conn.OutputAudio([]int16{1000, 1000, 1000, 1000})
	select {
	case frame := <-fixture.stream.frames:
		t.Fatalf("held audio reached output: %v", frame)
	case <-time.After(50 * time.Millisecond):
	}
	for _, turn := range conversation.Saved() {
		if turn.Text == "Held answer text." {
			return
		}
	}
	t.Fatal("Saved omitted transcript text received while output was held")
}

func TestHoldingBeforeAudioKeepsAndReportsThePendingTranscript(t *testing.T) {
	for _, withAudio := range []bool{false, true} {
		name := "closed before audio"
		if withAudio {
			name = "held audio"
		}
		t.Run(name, func(t *testing.T) {
			conversation, conn, _, _ := open(t)
			defer closeConversation(t, conversation)
			conn.OutputTranscript("The pending ")
			conn.InputTranscript("before hold")
			waitEvent(t, conversation, voice.Heard)
			conversation.HoldAudio(true)
			conn.OutputTranscript("answer.")
			if withAudio {
				conn.OutputAudio([]int16{1000, 1000})
			}
			conn.InputTranscript("after held output")
			var said []voice.TalkEvent
			deadline := time.After(testWait)
		handled:
			for {
				select {
				case event := <-conversation.Events():
					switch event.Kind {
					case voice.Said:
						said = append(said, event)
					case voice.Heard:
						if event.Text == "after held output" {
							break handled
						}
					}
				case <-deadline:
					t.Fatal("the held transcript events were not handled")
				}
			}
			closeConversation(t, conversation)
			if len(said) != 2 || said[0].Text != "The pending " || said[1].Text != "answer." || said[0].Speech == 0 || said[1].Speech != said[0].Speech {
				t.Errorf("Said events = %+v, want both fragments in order on the same nonzero held speech", said)
			}
			var answers []string
			for _, turn := range conversation.Saved() {
				if turn.Role == "assistant" {
					answers = append(answers, turn.Text)
				}
			}
			if len(answers) != 1 || answers[0] != "The pending answer." {
				t.Errorf("Saved after Close = %q, want the whole held answer once", answers)
			}
		})
	}
}

func TestHeldSpeechEndsWithoutErrorAndKeepsItsText(t *testing.T) {
	conversation, conn, _, _ := open(t)
	defer closeConversation(t, conversation)

	conn.OutputAudio([]int16{1000, 1000, 1000, 1000})
	started := waitEvent(t, conversation, voice.SpeechStarted)
	conversation.HoldAudio(true)
	conn.OutputTranscript("Speech cut by hold.")

	var ended, said bool
	deadline := time.After(testWait)
	for !ended || !said {
		select {
		case event := <-conversation.Events():
			switch event.Kind {
			case voice.Err, voice.Cancelled:
				t.Fatalf("held output emitted %v", event.Kind)
			case voice.SpeechEnded:
				ended = event.Speech == started.Speech
			case voice.Said:
				said = event.Speech == started.Speech && event.Text == "Speech cut by hold."
			}
		case <-deadline:
			t.Fatalf("held output ended=%t said=%t", ended, said)
		}
	}
}

// TestConversationSavesWholeHeardAndSaidTurns runs on GPT-Live's stream: the
// transcript's suffix comes after the audio, while the speech is open, and
// the speech ends 2 s after its last loud frame (D1).
func TestConversationSavesWholeHeardAndSaidTurns(t *testing.T) {
	conversation, conn, _, _ := open(t)
	defer closeConversation(t, conversation)
	conn.Stream(t)

	conn.InputTranscript("Wispr, ")
	conn.InputTranscript("what changed?")
	conn.OutputTranscript("The answer ")
	conn.QueueAudio([]int16{1000, 1000, 1000, 1000})
	conn.WaitSent(t)
	conn.OutputTranscript("is ready.")
	waitEvent(t, conversation, voice.Heard)
	waitEvent(t, conversation, voice.SpeechStarted)
	waitEvent(t, conversation, voice.Said)
	waitEvent(t, conversation, voice.SpeechEnded)

	var heard, said int
	for _, turn := range conversation.Saved() {
		heard += map[bool]int{true: 1}[turn.Text == "Wispr, what changed?"]
		said += map[bool]int{true: 1}[turn.Text == "The answer is ready."]
	}
	if heard != 1 || said != 1 {
		t.Fatalf("Saved holds heard=%d and said=%d complete turns", heard, said)
	}
}

func TestSavedStartsWithSeedTurnsOnly(t *testing.T) {
	fixture := newFixture(t)
	start := &voice.Start{
		SessionID: "recording-1",
		Out:       fixture.output,
		Seed: voice.Seed{
			Turns:  []voice.SeedTurn{{Role: "user", Text: "Saved turn."}},
			Held:   []storage.VoiceItem{{Text: "Held result."}},
			Recent: []voice.TurnText{{Text: "Recent room text."}},
		},
	}
	conversation, _, _ := openWithStart(t, fixture, start)
	defer closeConversation(t, conversation)
	if got := conversation.Saved(); len(got) != 1 || got[0].Text != "Saved turn." {
		t.Fatalf("Saved() = %#v, want only Seed.Turns", got)
	}
}

func TestCloseWaitsForTheServerCloseWithoutBlockingEvents(t *testing.T) {
	conversation, conn, _, _ := open(t)
	for range 300 {
		conn.InputTranscript("queued transcript")
	}

	done := make(chan error, 1)
	started := time.Now()
	go func() { done <- conversation.Close() }()
	conn.Expect(t, gptlivetest.SessionClose)
	select {
	case err := <-done:
		t.Fatalf("Close returned before session.closed: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	conn.SessionClosed()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
		if took := time.Since(started); took > 500*time.Millisecond {
			t.Fatalf("Close took %v, want at most 500ms", took)
		}
	case <-time.After(testWait):
		t.Fatal("Close did not return")
	}
}

func TestOpeningContextCancellationClosesEvents(t *testing.T) {
	fixture := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	conversation, _, _ := openWithStartContext(t, fixture, ctx, &voice.Start{SessionID: "recording-1", Out: fixture.output})
	cancel()

	closed := make(chan bool, 1)
	go func() {
		sawClosed := false
		for event := range conversation.Events() {
			sawClosed = sawClosed || event.Kind == voice.Closed
		}
		closed <- sawClosed
	}()
	select {
	case sawClosed := <-closed:
		if !sawClosed {
			t.Fatal("Events closed without a Closed event after Open's context ended")
		}
	case <-time.After(testWait):
		t.Fatal("Events did not close after Open's context ended")
	}
}
