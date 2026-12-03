package gptlive_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

func serverBarrier(t *testing.T, conversation voice.Conversation, conn *gptlivetest.Conn) {
	t.Helper()
	conn.InputTranscript("server barrier")
	waitEvent(t, conversation, voice.Heard)
}

func TestAContinuationCanFinishDuringItsDelegationsPlayingAcknowledgement(t *testing.T) {
	conversation, conn, _, _ := open(t, function("dispatch_search"))
	defer closeConversation(t, conversation)
	conn.DelegationCreated("delegation-1", "response-1")
	conn.ResponseCreated("delegation-1", "response-1")
	acknowledgement := make([]int16, 24000)
	acknowledgement[0] = 1000
	conn.OutputAudio(acknowledgement)
	started := waitEvent(t, conversation, voice.SpeechStarted)
	conn.FunctionCall("delegation-1", "call-1", "dispatch_search", json.RawMessage(`{"query":"work"}`))
	call := waitEvent(t, conversation, voice.Call)
	if err := conversation.Answer(context.Background(), call.Call.ID, tools.Result{Output: "result"}); err != nil {
		t.Fatal(err)
	}
	conn.Expect(t, gptlivetest.ResponseItemCreate)
	conn.ResponseCompleted("delegation-1")
	conn.Expect(t, gptlivetest.ResponseCreate)
	conn.ResponseCreated("delegation-1", "response-2")
	conn.ResponseCompleted("delegation-1")
	conn.OutputAudio([]int16{2000, 2000})
	serverBarrier(t, conversation, conn)
	if got := conversation.Pending(); got != 1 {
		t.Fatalf("Pending during its own acknowledgement and answer = %d, want 1", got)
	}
	ended := waitEvent(t, conversation, voice.SpeechEnded)
	if ended.Speech != started.Speech {
		t.Fatalf("answer speech = %d, want the still-playing acknowledgement speech %d", ended.Speech, started.Speech)
	}
	if got := conversation.Pending(); got != 0 {
		t.Fatalf("Pending after the continuation's answer ended in its own speech = %d, want 0", got)
	}
}

func TestHeldTailDeltasCannotReleaseTheNextDelegation(t *testing.T) {
	for _, playing := range []bool{false, true} {
		name := "held from the first frame"
		if playing {
			name = "hold cuts playing speech"
		}
		t.Run(name, func(t *testing.T) {
			conversation, conn, _, _ := open(t)
			defer closeConversation(t, conversation)
			if !playing {
				conversation.HoldAudio(true)
			}
			conn.DelegationCreated("delegation-1", "response-1")
			conn.ResponseCreated("delegation-1", "response-1")
			conn.ResponseCompleted("delegation-1")
			firstAudio := make([]int16, 4800)
			firstAudio[0] = 1000
			conn.OutputAudio(firstAudio)
			var carrier uint64
			if playing {
				carrier = waitEvent(t, conversation, voice.SpeechStarted).Speech
			} else {
				serverBarrier(t, conversation, conn)
				if got := conversation.Pending(); got != 0 {
					t.Fatalf("Pending after delegation-1's first held frame = %d, want 0", got)
				}
			}
			conn.DelegationCreated("delegation-2", "response-2")
			conn.ResponseCreated("delegation-2", "response-2")
			conn.ResponseCompleted("delegation-2")
			serverBarrier(t, conversation, conn)
			if playing {
				conversation.HoldAudio(true)
				waitEvent(t, conversation, voice.SpeechEnded)
			}
			if got := conversation.Pending(); got != 1 {
				t.Fatalf("Pending after delegation-1 released = %d, want delegation-2", got)
			}
			conn.OutputTranscript("first answer tail")
			first := waitEvent(t, conversation, voice.Said)
			for frame := range 3 {
				conversation.HoldAudio(true)
				conn.OutputAudio([]int16{1000, 1000})
				serverBarrier(t, conversation, conn)
				if got := conversation.Pending(); got != 1 {
					t.Fatalf("Pending after contiguous held tail frame %d = %d, want delegation-2 until its own answer", frame+1, got)
				}
			}
			// The hold stays taken; an audio gap starts the next held speech.
			time.Sleep(150 * time.Millisecond)
			conn.OutputAudio([]int16{2000, 2000})
			conn.OutputTranscript("second answer")
			second := waitEvent(t, conversation, voice.Said)
			previous := first.Speech
			if playing {
				previous = carrier
			}
			if second.Speech == 0 || second.Speech == previous {
				t.Fatalf("held answer after the audio gap kept owner %d; want an owner other than %d", second.Speech, previous)
			}
			if playing && second.Speech != first.Speech {
				t.Fatalf("fresh text-only held owner changed from %d to %d at its first audio", first.Speech, second.Speech)
			}
			serverBarrier(t, conversation, conn)
			if got := conversation.Pending(); got != 0 {
				t.Fatalf("Pending after delegation-2's new held speech = %d, want 0", got)
			}
		})
	}
}

func TestHeldTailDeltasCannotBecomeAContinuationAnswer(t *testing.T) {
	conversation, conn, _, _ := open(t, function("dispatch_search"))
	defer closeConversation(t, conversation)
	conversation.HoldAudio(true)
	conn.DelegationCreated("delegation-1", "response-1")
	conn.ResponseCreated("delegation-1", "response-1")
	conn.OutputAudio([]int16{1000, 1000})
	conn.FunctionCall("delegation-1", "call-1", "dispatch_search", json.RawMessage(`{"query":"work"}`))
	call := waitEvent(t, conversation, voice.Call)
	if err := conversation.Answer(context.Background(), call.Call.ID, tools.Result{Output: "result"}); err != nil {
		t.Fatal(err)
	}
	conn.Expect(t, gptlivetest.ResponseItemCreate)
	conn.ResponseCompleted("delegation-1")
	conn.Expect(t, gptlivetest.ResponseCreate)
	conn.ResponseCreated("delegation-1", "response-2")
	conn.ResponseCompleted("delegation-1")
	serverBarrier(t, conversation, conn)
	for frame := range 3 {
		conn.OutputAudio([]int16{1000, 1000})
		serverBarrier(t, conversation, conn)
		if got := conversation.Pending(); got != 1 {
			t.Fatalf("Pending after old response's held tail frame %d = %d, want the continuation until its own answer", frame+1, got)
		}
	}
	time.Sleep(150 * time.Millisecond)
	conn.OutputAudio([]int16{2000, 2000})
	serverBarrier(t, conversation, conn)
	if got := conversation.Pending(); got != 0 {
		t.Fatalf("Pending after the continuation's new held speech = %d, want 0", got)
	}
}

func TestAnAcknowledgementBeforeCompletionCannotFinishTheAnswer(t *testing.T) {
	conversation, conn, _, _ := open(t)
	defer closeConversation(t, conversation)
	conn.DelegationCreated("delegation-1", "response-1")
	conn.ResponseCreated("delegation-1", "response-1")
	conn.OutputAudio([]int16{1000, 1000})
	waitEvent(t, conversation, voice.SpeechStarted)
	waitEvent(t, conversation, voice.SpeechEnded)
	conn.ResponseCompleted("delegation-1")
	serverBarrier(t, conversation, conn)
	if got := conversation.Pending(); got != 1 {
		t.Fatalf("Pending after an acknowledgement ended before completion = %d, want 1 until the answer", got)
	}
	conn.OutputAudio([]int16{1000, 1000})
	waitEvent(t, conversation, voice.SpeechStarted)
	waitEvent(t, conversation, voice.SpeechEnded)
	if got := conversation.Pending(); got != 0 {
		t.Fatalf("Pending after the later answer ended = %d, want 0", got)
	}
}

func TestAPlayingAnswerDroppedBeforeCompletionStillFinishesTheDelegation(t *testing.T) {
	conversation, conn, _, _ := open(t)
	defer closeConversation(t, conversation)
	conn.DelegationCreated("delegation-1", "response-1")
	conn.ResponseCreated("delegation-1", "response-1")
	conn.OutputAudio([]int16{1000, 1000})
	waitEvent(t, conversation, voice.SpeechStarted)
	conversation.HoldAudio(true)
	waitEvent(t, conversation, voice.SpeechEnded)
	conn.ResponseCompleted("delegation-1")
	serverBarrier(t, conversation, conn)
	if got := conversation.Pending(); got != 0 {
		t.Fatalf("Pending after the playing answer was dropped before completion = %d, want 0", got)
	}
}

func TestACompletedDelegationCannotAdoptAnotherDelegationsCurrentSpeech(t *testing.T) {
	conversation, conn, _, _ := open(t)
	defer closeConversation(t, conversation)
	conn.DelegationCreated("delegation-1", "response-1")
	conn.ResponseCreated("delegation-1", "response-1")
	conn.ResponseCompleted("delegation-1")
	firstAudio := make([]int16, 4800)
	firstAudio[0] = 1000
	conn.OutputAudio(firstAudio)
	waitEvent(t, conversation, voice.SpeechStarted)
	conn.DelegationCreated("delegation-2", "response-2")
	conn.ResponseCreated("delegation-2", "response-2")
	conn.ResponseCompleted("delegation-2")
	// A further frame of the current speech must not assign it to response-2.
	conn.OutputAudio([]int16{1000, 1000})
	serverBarrier(t, conversation, conn)
	if got := conversation.Pending(); got != 2 {
		t.Fatalf("Pending while the first answer plays = %d, want 2", got)
	}
	conversation.HoldAudio(true)
	waitEvent(t, conversation, voice.SpeechEnded)
	if got := conversation.Pending(); got != 1 {
		t.Fatalf("Pending after only delegation-1's current speech was dropped = %d, want delegation-2 until its own answer", got)
	}
	// The hold stays taken while the first speech's audio gap ends.
	time.Sleep(150 * time.Millisecond)
	conn.OutputAudio([]int16{1000, 1000})
	serverBarrier(t, conversation, conn)
	if got := conversation.Pending(); got != 0 {
		t.Fatalf("Pending after delegation-2's own answer was dropped = %d, want 0", got)
	}
}

func TestHoldBeforeCompletionReleasesDroppedAnswer(t *testing.T) {
	conversation, conn, _, fixture := open(t)
	defer closeConversation(t, conversation)
	conversation.HoldAudio(true)
	conn.DelegationCreated("delegation-1", "response-1")
	conn.ResponseCreated("delegation-1", "response-1")
	conn.OutputAudio([]int16{1000, 1000})
	serverBarrier(t, conversation, conn)
	if got := conversation.Pending(); got != 1 {
		t.Fatalf("Pending before response completion = %d, want 1", got)
	}
	conn.ResponseCompleted("delegation-1")
	serverBarrier(t, conversation, conn)
	if got := conversation.Pending(); got != 0 {
		t.Fatalf("Pending after completion of an already dropped answer = %d, want 0", got)
	}
	select {
	case frame := <-fixture.stream.frames:
		t.Fatalf("held answer reached the Output: %v", frame)
	default:
	}
}

func TestDroppedIntermediateSpeechCannotReleaseAContinuation(t *testing.T) {
	conversation, conn, _, _ := open(t, function("dispatch_search"))
	defer closeConversation(t, conversation)
	conversation.HoldAudio(true)
	conn.DelegationCreated("delegation-1", "response-1")
	conn.ResponseCreated("delegation-1", "response-1")
	conn.FunctionCall("delegation-1", "call-1", "dispatch_search", json.RawMessage(`{"query":"work"}`))
	call := waitEvent(t, conversation, voice.Call)
	if err := conversation.Answer(context.Background(), call.Call.ID, tools.Result{Output: "result"}); err != nil {
		t.Fatal(err)
	}
	conn.Expect(t, gptlivetest.ResponseItemCreate)
	conn.ResponseCompleted("delegation-1")
	conn.Expect(t, gptlivetest.ResponseCreate)
	conn.OutputAudio([]int16{1000, 1000})
	conn.ResponseCreated("delegation-1", "response-2")
	conn.ResponseCompleted("delegation-1")
	serverBarrier(t, conversation, conn)
	conversation.HoldAudio(false)
	if got := conversation.Pending(); got != 1 {
		t.Fatalf("Pending before the continuation's answer arrives = %d, want 1", got)
	}
	conn.OutputAudio([]int16{1000, 1000})
	waitEvent(t, conversation, voice.SpeechStarted)
	waitEvent(t, conversation, voice.SpeechEnded)
	eventually(t, "the continuation's own speech to release pending", func() bool { return conversation.Pending() == 0 })
}

func TestNoCallDelegationWaitsForItsOwnSpeech(t *testing.T) {
	for _, web := range []bool{false, true} {
		name := "no call"
		if web {
			name = "web only"
		}
		t.Run(name, func(t *testing.T) {
			conversation, conn, _, _ := open(t)
			defer closeConversation(t, conversation)
			conn.DelegationCreated("delegation-1", "response-1")
			conn.ResponseCreated("delegation-1", "response-1")
			if web {
				conn.WebSearch("delegation-1")
			}
			conn.ResponseCompleted("delegation-1")
			serverBarrier(t, conversation, conn)
			conversation.HoldAudio(true)
			if got := conversation.Pending(); got != 1 {
				t.Fatalf("Pending before any answer audio = %d, want 1", got)
			}
			conn.OutputAudio([]int16{1000, 1000})
			serverBarrier(t, conversation, conn)
			if got := conversation.Pending(); got != 0 {
				t.Fatalf("Pending after its answer was dropped = %d, want 0", got)
			}
		})
	}
}

func TestCompletionDuringCurrentSpeechReleasesAtItsEnd(t *testing.T) {
	conversation, conn, _, _ := open(t)
	defer closeConversation(t, conversation)
	conn.DelegationCreated("delegation-1", "response-1")
	conn.ResponseCreated("delegation-1", "response-1")
	conn.OutputAudio([]int16{1000, 1000})
	waitEvent(t, conversation, voice.SpeechStarted)
	conn.ResponseCompleted("delegation-1")
	serverBarrier(t, conversation, conn)
	if got := conversation.Pending(); got != 1 {
		t.Fatalf("Pending during current answer speech = %d, want 1", got)
	}
	waitEvent(t, conversation, voice.SpeechEnded)
	eventually(t, "completion during current speech", func() bool { return conversation.Pending() == 0 })
}

func TestOneDelegationsSpeechDoesNotReleaseAnother(t *testing.T) {
	for _, beforeAudio := range []bool{true, false} {
		name := "created during speech"
		if beforeAudio {
			name = "created before speech"
		}
		t.Run(name, func(t *testing.T) {
			conversation, conn, _, _ := open(t)
			defer closeConversation(t, conversation)
			conn.DelegationCreated("delegation-1", "response-1")
			conn.ResponseCreated("delegation-1", "response-1")
			createSecond := func() {
				conn.DelegationCreated("delegation-2", "response-2")
				conn.ResponseCreated("delegation-2", "response-2")
			}
			if beforeAudio {
				createSecond()
			}
			conn.ResponseCompleted("delegation-1")
			conn.OutputAudio([]int16{1000, 1000})
			waitEvent(t, conversation, voice.SpeechStarted)
			if !beforeAudio {
				createSecond()
			}
			serverBarrier(t, conversation, conn)
			conversation.HoldAudio(true)
			waitEvent(t, conversation, voice.SpeechEnded)
			if got := conversation.Pending(); got != 1 {
				t.Fatalf("Pending after only delegation-1's speech was dropped = %d, want delegation-2", got)
			}
			conn.ResponseCompleted("delegation-2")
			serverBarrier(t, conversation, conn)
			if got := conversation.Pending(); got != 1 {
				t.Fatalf("Pending before delegation-2's answer = %d, want 1", got)
			}
			time.Sleep(150 * time.Millisecond)
			conn.OutputAudio([]int16{1000, 1000})
			serverBarrier(t, conversation, conn)
			if got := conversation.Pending(); got != 0 {
				t.Fatalf("Pending after delegation-2's answer drop = %d, want 0", got)
			}
		})
	}
}

func TestContextUsesAByteSafeBoundWithoutSplittingRunes(t *testing.T) {
	conversation, conn, _, _ := open(t)
	defer closeConversation(t, conversation)
	text := strings.Repeat("x", 499) + "界" + strings.Repeat("🙂", 250) + "\n  end"
	if err := conversation.Context(context.Background(), text); err != nil {
		t.Fatal(err)
	}
	var joined strings.Builder
	for joined.Len() < len(text) {
		event := conn.Expect(t, gptlivetest.SessionThinking)
		if event.DelegationID != nil || event.Content == "" || len(event.Content) > 500 || !utf8.ValidString(event.Content) {
			t.Fatalf("context chunk has %d bytes, valid UTF-8=%t, delegation=%v; want 1..500 bytes on rune boundaries and null delegation", len(event.Content), utf8.ValidString(event.Content), event.DelegationID)
		}
		joined.WriteString(event.Content)
	}
	if joined.String() != text {
		t.Fatal("Context changed the text while splitting it")
	}
}

func TestSeedUsesAByteSafeBoundAndKeepsNewestHeldResults(t *testing.T) {
	fixture := newFixture(t)
	start := &voice.Start{SessionID: "recording-1", Out: fixture.output, Seed: voice.Seed{
		Held:  []storage.VoiceItem{{Text: "Older held result."}, {Text: strings.Repeat("🙂", 2100) + "newest held result"}},
		Turns: []voice.SeedTurn{{Role: "user", Text: "Older room turn."}},
	}}
	conversation, _, sent := openWithStart(t, fixture, start)
	defer closeConversation(t, conversation)
	if len(sent.Session.Input) == 0 {
		t.Fatal("Seed discarded the newest held result instead of bounding it")
	}
	total := 0
	for _, item := range sent.Session.Input {
		total += len(item.Text)
		if !utf8.ValidString(item.Text) {
			t.Fatal("Seed split a Unicode rune")
		}
	}
	if total > 8192 {
		t.Fatalf("Seed has %d UTF-8 bytes, want at most 8192 conservative tokens", total)
	}
	last := sent.Session.Input[len(sent.Session.Input)-1]
	if !strings.HasSuffix(last.Text, "newest held result") || last.Role != "assistant" || last.ContentType != "output_text" {
		t.Fatalf("newest bounded held result = %+v", last)
	}
}
