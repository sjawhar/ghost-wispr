package gptlive_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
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
	gptlive.RunParallel(t)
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
	gptlive.RunParallel(t)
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
	gptlive.RunParallel(t)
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
	gptlive.RunParallel(t)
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
	gptlive.RunParallel(t)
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

// TestInstructAppendsToTheSessionsInstructions fails if Instruct sends
// anything but one session.instructions.append with the text and an explicit
// null delegation_id, which the session's context takes under Responses
// delegation.
func TestInstructAppendsToTheSessionsInstructions(t *testing.T) {
	gptlive.RunParallel(t)
	conversation, conn, _, _ := open(t)
	defer closeConversation(t, conversation)

	instructs, ok := conversation.(voice.Instructs)
	if !ok {
		t.Fatal("the conversation takes no instructions")
	}
	const text = "Read the following exactly: <say>Nothing was filed.</say>"
	if err := instructs.Instruct(context.Background(), text); err != nil {
		t.Fatalf("Instruct: %v", err)
	}
	event := conn.Expect(t, gptlivetest.SessionInstructions)
	if event.DelegationID != nil || event.Content != text {
		t.Fatalf("instructions %q, delegation %v; want the text, null", event.Content, event.DelegationID)
	}
}

func TestFirstMicrophoneFrameUsesTheLiveSampleRate(t *testing.T) {
	gptlive.RunParallel(t)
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
	gptlive.RunParallel(t)
	fixture := newFixture(t)
	audioIn := make(chan audio.Frame, 1)
	start := &voice.Start{SessionID: "recording-1", Audio: audioIn, Out: fixture.output}
	conversation, conn, _ := openWithStart(t, fixture, start)
	defer closeConversation(t, conversation)
	conversation.HoldAudio(true)
	conn.OutputTranscriptAt("Held answer text.", 0, 100, "held")
	said := waitEvent(t, conversation, voice.Said)
	audioIn <- audio.Frame{PCM: []int16{1, 2, 3, 4}, Rate: 24000, Channels: 1}
	conn.Expect(t, gptlivetest.SessionAudioAppend)
	loud := make([]int16, 2400)
	for i := range loud {
		loud[i] = 2000
	}
	// 1.5 s of audio, within G-b's 1,860 ms of the text, then quiet for H2.
	for range 15 {
		conn.OutputAudio(loud)
	}
	for range 35 {
		conn.OutputAudio(make([]int16, 2400))
	}
	if event := waitFragmentDelivery(t, conversation, "held"); event.Outcome != voice.OutcomeHeld || event.Speech != said.Speech {
		t.Fatalf("held delivery = %+v", event)
	}
	select {
	case frame := <-fixture.stream.frames:
		t.Fatalf("held audio reached output: %v", frame)
	case <-time.After(50 * time.Millisecond):
	}
	for _, turn := range conversation.Saved() {
		if turn.Text == "Held answer text." {
			t.Fatal("held text entered Saved")
		}
	}
}

func TestHoldingBeforeAudioKeepsAndReportsThePendingTranscript(t *testing.T) {
	gptlive.RunParallel(t)
	for _, withAudio := range []bool{false, true} {
		t.Run(fmt.Sprintf("held-audio=%t", withAudio), func(t *testing.T) {
			conversation, conn, _, _ := open(t)
			defer closeConversation(t, conversation)
			conn.OutputTranscriptAt("The pending ", 0, 100, "prefix")
			first := waitEvent(t, conversation, voice.Said)
			conn.InputTranscript("before hold")
			waitEvent(t, conversation, voice.Heard)
			conversation.HoldAudio(true)
			conn.OutputTranscriptAt("answer.", 100, 200, "suffix")
			second := waitEvent(t, conversation, voice.Said)
			if first.Text != "The pending " || second.Text != "answer." || first.Speech == 0 || second.Speech != first.Speech {
				t.Fatalf("provisional fragments = %+v / %+v", first, second)
			}
			if withAudio {
				loud := make([]int16, 2400)
				for i := range loud {
					loud[i] = 2000
				}
				for range 15 {
					conn.OutputAudio(loud)
				}
				for range 35 {
					conn.OutputAudio(make([]int16, 2400))
				}
				for range 2 {
					event := waitEvent(t, conversation, voice.Delivered)
					if event.Outcome != voice.OutcomeHeld {
						t.Fatalf("held fragment outcome = %+v", event)
					}
				}
			} else {
				outcomes := closeAndCollectDeliveries(t, conversation)
				if outcomes["prefix"] != voice.OutcomeUnknown || outcomes["suffix"] != voice.OutcomeUnknown {
					t.Fatalf("unplayed fragment outcomes = %v", outcomes)
				}
			}
			for _, turn := range conversation.Saved() {
				if turn.Role == "assistant" {
					t.Fatalf("held or unplayed text entered Saved: %+v", turn)
				}
			}
		})
	}
}

func TestHeldSpeechEndsWithoutErrorAndKeepsItsText(t *testing.T) {
	gptlive.RunParallel(t)
	conversation, conn, _, _ := open(t)
	defer closeConversation(t, conversation)

	conn.OutputAudio([]int16{1000, 1000, 1000, 1000})
	started := waitEvent(t, conversation, voice.SpeechStarted)
	conversation.HoldAudio(true)
	conn.OutputTranscriptAt("Speech cut by hold.", 0, 100, "held")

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

// Confirmed fragments join the complete room turn in Saved.
func TestConversationSavesWholeHeardAndSaidTurns(t *testing.T) {
	gptlive.RunParallel(t)
	conversation, conn, _, _ := open(t)
	defer closeConversation(t, conversation)
	conn.InputTranscript("Wispr, ")
	conn.InputTranscript("what changed?")
	waitEvent(t, conversation, voice.Heard)
	waitEvent(t, conversation, voice.Heard)
	conn.OutputTranscriptAt("The answer ", 0, 100, "prefix")
	waitEvent(t, conversation, voice.Said)
	conn.OutputTranscriptAt("is ready.", 100, 200, "suffix")
	waitEvent(t, conversation, voice.Said)
	loud := make([]int16, 2400)
	for i := range loud {
		loud[i] = 2000
	}
	// 1.5 s of audio, within G-b's 1,860 ms of the text, then quiet for H2.
	for range 15 {
		conn.OutputAudio(loud)
	}
	for range 40 {
		conn.OutputAudio(make([]int16, 2400))
	}
	outcomes := map[string]voice.Outcome{}
	var started, ended bool
	deadline := time.After(10 * time.Second)
	for len(outcomes) < 2 || !started || !ended {
		select {
		case event := <-conversation.Events():
			switch event.Kind {
			case voice.Delivered:
				for _, key := range event.Fragments {
					outcomes[key] = event.Outcome
				}
			case voice.SpeechStarted:
				started = true
			case voice.SpeechEnded:
				ended = true
			}
		case <-deadline:
			t.Fatalf("speech events started=%t ended=%t outcomes=%v", started, ended, outcomes)
		}
	}
	if outcomes["prefix"] != voice.OutcomeConfirmed || outcomes["suffix"] != voice.OutcomeConfirmed {
		t.Fatalf("played outcomes = %v", outcomes)
	}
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
	gptlive.RunParallel(t)
	fixture := newFixture(t)
	start := &voice.Start{
		SessionID: "recording-1",
		Out:       fixture.output,
		Seed: voice.Seed{
			Turns:  []voice.SeedTurn{{Role: "user", Text: "Saved turn."}},
			Held:   []storage.HeldResultRows{{Text: "Held result."}},
			Recent: []voice.TurnText{{Text: "Recent room text."}},
		},
	}
	conversation, _, _ := openWithStart(t, fixture, start)
	defer closeConversation(t, conversation)
	if got := conversation.Saved(); len(got) != 1 || got[0].Text != "Saved turn." {
		t.Fatalf("Saved() = %#v, want only Seed.Turns", got)
	}
}

// TestCloseWaitsForTheServerCloseWithoutBlockingEvents fails if Close returns
// before the server confirms the close (session.closed), waits on a reader of
// the session's events, 300 of them unread, or takes longer than K1's 500 ms
// once the server has confirmed. It runs in a testing/synctest bubble on an
// in-memory server, so Close's 400 ms budget runs on the bubble's clock: on
// the wall clock a host that ran the test late let the budget end before the
// test confirmed the close, and Close returned at it.
func TestCloseWaitsForTheServerCloseWithoutBlockingEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newFixtureOn(t, gptlivetest.NewMemServer)
		conversation, conn, _ := openWithStart(t, fixture, &voice.Start{SessionID: "recording-1", Audio: make(chan audio.Frame), Out: fixture.output})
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
		for range conversation.Events() {
		}
	})
}

func TestOpeningContextCancellationClosesEvents(t *testing.T) {
	gptlive.RunParallel(t)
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
