package gptlive_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

func serverBarrier(t *testing.T, conversation voice.Conversation, conn *gptlivetest.Conn) {
	t.Helper()
	conn.InputTranscript("server barrier")
	waitEvent(t, conversation, voice.Heard)
}

// streamQuiet lets the stream send 2.1 s with no loud frame, more than the
// 2 s that end a speech (D1), and waits until it has.
func streamQuiet(t *testing.T, conn *gptlivetest.Conn) {
	t.Helper()
	conn.QueueAudio(make([]int16, 21*gptlive.SampleRate/10))
	conn.WaitSent(t)
}

// TestAContinuationCanFinishDuringItsDelegationsPlayingAcknowledgement fails
// if a continuation's answer that comes in the speech of its delegation's
// acknowledgement does not release the delegation when that speech ends. The
// audio comes on GPT-Live's stream: the answer's loud frame comes within 2 s
// of the acknowledgement's, so one speech holds both, and it ends by D1, 2 s
// after the answer's last loud frame, not at the Output's natural end.
func TestAContinuationCanFinishDuringItsDelegationsPlayingAcknowledgement(t *testing.T) {
	gptlive.RunParallel(t)
	conversation, conn, _, _ := open(t, function("dispatch_search"))
	defer closeConversation(t, conversation)
	conn.Stream(t)
	conn.DelegationCreated("delegation-1", "response-1")
	conn.ResponseCreated("delegation-1", "response-1")
	acknowledgement := make([]int16, 24000)
	acknowledgement[0] = 1000
	conn.QueueAudio(acknowledgement)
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
	conn.QueueAudio([]int16{2000, 2000})
	conn.WaitSent(t)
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

// TestHeldTailDeltasCannotReleaseTheNextDelegation fails if held audio
// contiguous with delegation-1's speech releases delegation-2, or if
// delegation-2's held answer that follows does not. The audio comes on
// GPT-Live's stream, and held audio is cut into speeches only by D1: the
// answer is a new held speech after 2 s with no loud frame, where the removed
// rule cut at a 150 ms arrival gap.
func TestHeldTailDeltasCannotReleaseTheNextDelegation(t *testing.T) {
	gptlive.RunParallel(t)
	for _, playing := range []bool{false, true} {
		name := "held from the first frame"
		if playing {
			name = "hold cuts playing speech"
		}
		t.Run(name, func(t *testing.T) {
			conversation, conn, _, _ := open(t)
			defer closeConversation(t, conversation)
			conn.Stream(t)
			if !playing {
				conversation.HoldAudio(true)
			}
			conn.DelegationCreated("delegation-1", "response-1")
			conn.ResponseCreated("delegation-1", "response-1")
			conn.ResponseCompleted("delegation-1")
			firstAudio := make([]int16, 4800)
			firstAudio[0] = 1000
			conn.QueueAudio(firstAudio)
			var carrier uint64
			if playing {
				carrier = waitEvent(t, conversation, voice.SpeechStarted).Speech
			} else {
				conn.WaitSent(t)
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
			conn.OutputTranscriptAt("first answer tail", 0, 100, "tail")
			first := waitEvent(t, conversation, voice.Said)
			for frame := range 3 {
				conversation.HoldAudio(true)
				conn.QueueAudio([]int16{1000, 1000})
				conn.WaitSent(t)
				serverBarrier(t, conversation, conn)
				if got := conversation.Pending(); got != 1 {
					t.Fatalf("Pending after contiguous held tail frame %d = %d, want delegation-2 until its own answer", frame+1, got)
				}
			}
			// The hold stays taken; 2 s with no loud frame end the held speech
			// (D1), and the next loud delta starts the next one.
			streamQuiet(t, conn)
			conn.QueueAudio([]int16{2000, 2000})
			conn.WaitSent(t)
			conn.OutputTranscriptAt("second answer", 2200, 2300, "second")
			second := waitEvent(t, conversation, voice.Said)
			previous := first.Speech
			if playing {
				previous = carrier
			}
			if second.Speech == 0 || second.Speech == previous {
				t.Fatalf("held answer after 2 s with no loud frame kept owner %d; want an owner other than %d", second.Speech, previous)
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

// TestHeldTailDeltasCannotBecomeAContinuationAnswer fails if held audio
// contiguous with the speech of a delegation's first response becomes its
// continuation's answer, or if the continuation's held answer that follows
// does not release the delegation. The audio comes on GPT-Live's stream, and
// held audio is cut into speeches only by D1: the answer is a new held speech
// after 2 s with no loud frame, where the removed rule cut at a 150 ms
// arrival gap.
func TestHeldTailDeltasCannotBecomeAContinuationAnswer(t *testing.T) {
	gptlive.RunParallel(t)
	conversation, conn, _, _ := open(t, function("dispatch_search"))
	defer closeConversation(t, conversation)
	conn.Stream(t)
	conversation.HoldAudio(true)
	conn.DelegationCreated("delegation-1", "response-1")
	conn.ResponseCreated("delegation-1", "response-1")
	conn.QueueAudio([]int16{1000, 1000})
	conn.WaitSent(t)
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
		conn.QueueAudio([]int16{1000, 1000})
		conn.WaitSent(t)
		serverBarrier(t, conversation, conn)
		if got := conversation.Pending(); got != 1 {
			t.Fatalf("Pending after old response's held tail frame %d = %d, want the continuation until its own answer", frame+1, got)
		}
	}
	streamQuiet(t, conn)
	conn.QueueAudio([]int16{2000, 2000})
	conn.WaitSent(t)
	serverBarrier(t, conversation, conn)
	if got := conversation.Pending(); got != 0 {
		t.Fatalf("Pending after the continuation's new held speech = %d, want 0", got)
	}
}

// TestAnAcknowledgementBeforeCompletionCannotFinishTheAnswer fails if a
// speech that ended before its delegation's response completed releases the
// delegation, or if the later answer's speech does not when it ends. The
// audio comes on GPT-Live's stream: each speech ends by D1, 2 s after its
// last loud frame, not at the Output's natural end.
func TestAnAcknowledgementBeforeCompletionCannotFinishTheAnswer(t *testing.T) {
	gptlive.RunParallel(t)
	conversation, conn, _, _ := open(t)
	defer closeConversation(t, conversation)
	conn.Stream(t)
	conn.DelegationCreated("delegation-1", "response-1")
	conn.ResponseCreated("delegation-1", "response-1")
	conn.QueueAudio([]int16{1000, 1000})
	waitEvent(t, conversation, voice.SpeechStarted)
	waitEvent(t, conversation, voice.SpeechEnded)
	conn.ResponseCompleted("delegation-1")
	serverBarrier(t, conversation, conn)
	if got := conversation.Pending(); got != 1 {
		t.Fatalf("Pending after an acknowledgement ended before completion = %d, want 1 until the answer", got)
	}
	conn.QueueAudio([]int16{1000, 1000})
	waitEvent(t, conversation, voice.SpeechStarted)
	waitEvent(t, conversation, voice.SpeechEnded)
	if got := conversation.Pending(); got != 0 {
		t.Fatalf("Pending after the later answer ended = %d, want 0", got)
	}
}

func TestAPlayingAnswerDroppedBeforeCompletionStillFinishesTheDelegation(t *testing.T) {
	gptlive.RunParallel(t)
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

// TestCompletedDelegationsShareContiguousPlayback fails if two completed
// delegations whose answers play in one speech are not both released when
// that speech ends, by D1 or by a hold's cut. The audio comes on GPT-Live's
// stream: the second answer's loud frame comes 1 s after the first's, within
// D1's 2 s, so one speech holds both, and its natural end is D1's close, not
// the Output's.
func TestCompletedDelegationsShareContiguousPlayback(t *testing.T) {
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
			firstAudio := make([]int16, 24000)
			firstAudio[0] = 1000
			conn.QueueAudio(firstAudio)
			started := waitEvent(t, conversation, voice.SpeechStarted)
			conn.DelegationCreated("delegation-2", "response-2")
			conn.ResponseCreated("delegation-2", "response-2")
			conn.ResponseCompleted("delegation-2")
			// The second completed answer has audio on the same physical carrier.
			conn.QueueAudio([]int16{1000, 1000})
			conn.WaitSent(t)
			serverBarrier(t, conversation, conn)
			if got := conversation.Pending(); got != 2 {
				t.Fatalf("Pending during shared playback = %d, want 2", got)
			}
			if hold {
				conversation.HoldAudio(true)
			}
			if ended := waitEvent(t, conversation, voice.SpeechEnded); ended.Speech != started.Speech {
				t.Fatalf("shared playback ended owner %d, want %d", ended.Speech, started.Speech)
			}
			if got := conversation.Pending(); got != 0 {
				t.Fatalf("Pending after shared playback ended = %d, want 0", got)
			}
		})
	}
}

func TestHoldBeforeCompletionReleasesDroppedAnswer(t *testing.T) {
	gptlive.RunParallel(t)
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

// TestDroppedIntermediateSpeechCannotReleaseAContinuation fails if a held
// speech heard while a delegation waits for its tool answer releases the
// delegation's continuation, or if the continuation's own answer does not
// release it when its speech ends. The audio comes on GPT-Live's stream: the
// answer's speech ends by D1, 2 s after its last loud frame, not at the
// Output's natural end.
func TestDroppedIntermediateSpeechCannotReleaseAContinuation(t *testing.T) {
	gptlive.RunParallel(t)
	conversation, conn, _, _ := open(t, function("dispatch_search"))
	defer closeConversation(t, conversation)
	conn.Stream(t)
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
	conn.QueueAudio([]int16{1000, 1000})
	conn.WaitSent(t)
	conn.ResponseCreated("delegation-1", "response-2")
	conn.ResponseCompleted("delegation-1")
	serverBarrier(t, conversation, conn)
	conversation.HoldAudio(false)
	if got := conversation.Pending(); got != 1 {
		t.Fatalf("Pending before the continuation's answer arrives = %d, want 1", got)
	}
	conn.QueueAudio([]int16{1000, 1000})
	waitEvent(t, conversation, voice.SpeechStarted)
	waitEvent(t, conversation, voice.SpeechEnded)
	eventually(t, "the continuation's own speech to release pending", func() bool { return conversation.Pending() == 0 })
}

func TestNoCallDelegationWaitsForItsOwnSpeech(t *testing.T) {
	gptlive.RunParallel(t)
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

// TestCompletionDuringCurrentSpeechReleasesAtItsEnd fails if a delegation
// whose response completes while its answer's speech plays is released
// before that speech ends, or not when it ends. The audio comes on
// GPT-Live's stream: the speech ends by D1, 2 s after its last loud frame,
// not at the Output's natural end.
func TestCompletionDuringCurrentSpeechReleasesAtItsEnd(t *testing.T) {
	gptlive.RunParallel(t)
	conversation, conn, _, _ := open(t)
	defer closeConversation(t, conversation)
	conn.Stream(t)
	conn.DelegationCreated("delegation-1", "response-1")
	conn.ResponseCreated("delegation-1", "response-1")
	conn.QueueAudio([]int16{1000, 1000})
	waitEvent(t, conversation, voice.SpeechStarted)
	conn.ResponseCompleted("delegation-1")
	serverBarrier(t, conversation, conn)
	if got := conversation.Pending(); got != 1 {
		t.Fatalf("Pending during current answer speech = %d, want 1", got)
	}
	waitEvent(t, conversation, voice.SpeechEnded)
	eventually(t, "completion during current speech", func() bool { return conversation.Pending() == 0 })
}

// TestOneDelegationsSpeechDoesNotReleaseAnother fails if a hold's cut of
// delegation-1's speech releases delegation-2, or if delegation-2's held
// answer does not. The audio comes on GPT-Live's stream, and held audio is cut
// into speeches only by D1: the answer is a new held speech after 2 s with no
// loud frame, where the removed rule cut at a 150 ms arrival gap.
func TestOneDelegationsSpeechDoesNotReleaseAnother(t *testing.T) {
	gptlive.RunParallel(t)
	for _, beforeAudio := range []bool{true, false} {
		name := "created during speech"
		if beforeAudio {
			name = "created before speech"
		}
		t.Run(name, func(t *testing.T) {
			conversation, conn, _, _ := open(t)
			defer closeConversation(t, conversation)
			conn.Stream(t)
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
			conn.QueueAudio([]int16{1000, 1000})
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
			streamQuiet(t, conn)
			conn.QueueAudio([]int16{1000, 1000})
			conn.WaitSent(t)
			serverBarrier(t, conversation, conn)
			if got := conversation.Pending(); got != 0 {
				t.Fatalf("Pending after delegation-2's answer drop = %d, want 0", got)
			}
		})
	}
}

func TestContextUsesAByteSafeBoundWithoutSplittingRunes(t *testing.T) {
	gptlive.RunParallel(t)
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

func TestSeedUsesAByteSafeBoundAndKeepsTheNewestTurn(t *testing.T) {
	gptlive.RunParallel(t)
	fixture := newFixture(t)
	start := &voice.Start{SessionID: "recording-1", Out: fixture.output, Seed: voice.Seed{
		Turns: []voice.SeedTurn{{Role: "user", Text: "Older room turn."}, {Role: "user", Text: strings.Repeat("🙂", 2100) + "newest room turn"}},
	}}
	conversation, _, sent := openWithStart(t, fixture, start)
	defer closeConversation(t, conversation)
	if len(sent.Session.Input) == 0 {
		t.Fatal("Seed discarded the newest turn instead of bounding it")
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
	if !strings.HasSuffix(last.Text, "newest room turn") || last.Role != "user" || last.ContentType != "input_text" {
		t.Fatalf("newest bounded turn = %+v", last)
	}
}

// TestQuietDeltasInASpeechCarryNoAnswer fails if a delta with no loud frame
// inside a speech makes that speech the answer of a response none of whose
// audio came in it. GPT-Live's stream sends such a delta every 100 ms for the
// 2 s that D1 keeps a speech open after its last loud frame, so a response
// created then would be released with a speech that never voiced it. Held:
// the quiet tail of a held speech heard while the delegation waited for its
// tool answer must not release the continuation. Playing: the quiet tail of
// delegation-1's answer must not make delegation-2, created and completed in
// it, share that speech's release when a hold cuts it. In each, the response's
// own loud audio then releases it.
func TestQuietDeltasInASpeechCarryNoAnswer(t *testing.T) {
	gptlive.RunParallel(t)
	// quietDeltas lets the stream send three deltas with no loud frame,
	// inside the speech the last loud frame keeps open.
	quietDeltas := func(t *testing.T, conn *gptlivetest.Conn) {
		t.Helper()
		conn.QueueAudio(make([]int16, 3*gptlive.SampleRate/10))
		conn.WaitSent(t)
	}
	t.Run("held", func(t *testing.T) {
		conversation, conn, _, _ := open(t, function("dispatch_search"))
		defer closeConversation(t, conversation)
		conn.Stream(t)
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
		conn.QueueAudio([]int16{1000, 1000})
		conn.WaitSent(t)
		conn.ResponseCreated("delegation-1", "response-2")
		quietDeltas(t, conn)
		conn.ResponseCompleted("delegation-1")
		quietDeltas(t, conn)
		serverBarrier(t, conversation, conn)
		if got := conversation.Pending(); got != 1 {
			t.Fatalf("Pending after quiet held deltas of the tool phase's speech = %d, want the continuation until its own answer", got)
		}
		streamQuiet(t, conn)
		conn.QueueAudio([]int16{2000, 2000})
		conn.WaitSent(t)
		serverBarrier(t, conversation, conn)
		if got := conversation.Pending(); got != 0 {
			t.Fatalf("Pending after the continuation's own held answer = %d, want 0", got)
		}
	})
	t.Run("playing", func(t *testing.T) {
		conversation, conn, _, _ := open(t)
		defer closeConversation(t, conversation)
		conn.Stream(t)
		conn.DelegationCreated("delegation-1", "response-1")
		conn.ResponseCreated("delegation-1", "response-1")
		conn.ResponseCompleted("delegation-1")
		conn.QueueAudio([]int16{1000, 1000})
		waitEvent(t, conversation, voice.SpeechStarted)
		conn.DelegationCreated("delegation-2", "response-2")
		conn.ResponseCreated("delegation-2", "response-2")
		quietDeltas(t, conn)
		conn.ResponseCompleted("delegation-2")
		quietDeltas(t, conn)
		serverBarrier(t, conversation, conn)
		conversation.HoldAudio(true)
		waitEvent(t, conversation, voice.SpeechEnded)
		if got := conversation.Pending(); got != 1 {
			t.Fatalf("Pending after a hold cut delegation-1's speech, whose quiet tail delegation-2 came in = %d, want delegation-2", got)
		}
		streamQuiet(t, conn)
		conn.QueueAudio([]int16{2000, 2000})
		conn.WaitSent(t)
		serverBarrier(t, conversation, conn)
		if got := conversation.Pending(); got != 0 {
			t.Fatalf("Pending after delegation-2's own held answer = %d, want 0", got)
		}
	})
}
