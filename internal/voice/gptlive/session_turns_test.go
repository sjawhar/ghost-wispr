package gptlive_test

import (
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
)

// TestActSuppressionAndNextWakeBoundDeliveryAttribution runs on GPT-Live's
// stream (one 100 ms delta every 100 ms, silence as zeros): each speech ends
// 2 s after its last loud frame (D1), and the suppressed audio is all sent
// before the hold barrier.
func TestActSuppressionAndNextWakeBoundDeliveryAttribution(t *testing.T) {
	conversation, conn, _, _ := open(t)
	defer closeConversation(t, conversation)
	conn.Stream(t)
	conn.InputTranscript("question?")
	waitEvent(t, conversation, voice.Heard)

	conn.OutputTranscript("Before.")
	conn.QueueAudio([]int16{1000, 1000})
	waitEvent(t, conversation, voice.SpeechStarted)
	before := waitEvent(t, conversation, voice.Said)
	waitEvent(t, conversation, voice.SpeechEnded)
	mode, ok := conversation.(voice.AudioHoldMode)
	if !ok {
		t.Fatal("GPT-Live does not implement the act hold mode")
	}
	mode.HoldAudioMode(true, true)
	conn.OutputTranscript("Suppressed.")
	conn.QueueAudio([]int16{1000, 1000})
	conn.WaitSent(t)
	conn.InputTranscript("hold barrier")
	deadline := time.After(time.Second)
barrier:
	for {
		select {
		case event := <-conversation.Events():
			if event.Kind == voice.Said && event.Text == "Suppressed." {
				t.Fatal("act-suppressed text was emitted")
			}
			if event.Kind == voice.Heard && event.Text == "hold barrier" {
				break barrier
			}
		case <-deadline:
			t.Fatal("hold barrier was not received")
		}
	}
	mode.HoldAudioMode(false, false)
	conn.RequireQuiet(t, 150*time.Millisecond)
	conn.OutputTranscript("Uncertain after hold.")
	conn.QueueAudio([]int16{1000, 1000})
	waitEvent(t, conversation, voice.SpeechStarted)
	unknown := waitEvent(t, conversation, voice.Said)
	waitEvent(t, conversation, voice.SpeechEnded)
	mode.HoldAudioMode(true, false)
	mode.HoldAudioMode(false, false)
	conn.OutputTranscript("After wake.")
	conn.QueueAudio([]int16{1000, 1000})
	waitEvent(t, conversation, voice.SpeechStarted)
	after := waitEvent(t, conversation, voice.Said)
	waitEvent(t, conversation, voice.SpeechEnded)
	if before.Uncertain || !unknown.Uncertain || after.Uncertain {
		t.Fatalf("delivery attribution before=%+v unknown=%+v after=%+v", before, unknown, after)
	}
	var savedBefore, savedAfter bool
	for _, turn := range conversation.Saved() {
		if turn.Text == "Suppressed." || turn.Text == "Uncertain after hold." {
			t.Errorf("unconfirmed text entered saved history: %+v", turn)
		}
		savedBefore = savedBefore || turn.Text == "Before."
		savedAfter = savedAfter || turn.Text == "After wake."
	}
	if !savedBefore || !savedAfter {
		t.Fatalf("heard controls missing from saved history: before=%t after=%t", savedBefore, savedAfter)
	}
}

func TestActDiscardDoesNotEraseAnEarlierPendingAnswer(t *testing.T) {
	conversation, conn, _, _ := open(t)
	defer closeConversation(t, conversation)
	conversation.HoldAudio(true)
	conn.OutputTranscript("Earlier pending answer.")
	pending := waitEvent(t, conversation, voice.Said)
	if pending.Uncertain {
		t.Fatalf("earlier pending answer = %+v", pending)
	}
	mode := conversation.(voice.AudioHoldMode)
	mode.HoldAudioMode(true, true)
	conn.OutputTranscript("Suppressed act speech.")
	conn.InputTranscript("act barrier")
	for {
		event := waitEvent(t, conversation, voice.Heard)
		if event.Text == "act barrier" {
			break
		}
	}
	mode.HoldAudioMode(false, false)
	conn.RequireQuiet(t, 150*time.Millisecond)
	var pendingSaved bool
	for _, turn := range conversation.Saved() {
		pendingSaved = pendingSaved || turn.Text == "Earlier pending answer."
		if turn.Text == "Suppressed act speech." {
			t.Fatal("act-suppressed text entered saved history")
		}
	}
	if !pendingSaved {
		t.Fatalf("earlier pending answer was lost: %+v", conversation.Saved())
	}
}

// TestAHeldAnswerDoesNotReuseItsEndedAcknowledgement runs on GPT-Live's
// stream: the acknowledgement ends 2 s after its last loud frame (D1), and
// the held answer's audio is sent before its response completes.
func TestAHeldAnswerDoesNotReuseItsEndedAcknowledgement(t *testing.T) {
	conversation, conn, _, _ := open(t)
	defer closeConversation(t, conversation)
	conn.Stream(t)
	conn.InputTranscript("question?")
	waitEvent(t, conversation, voice.Heard)
	conn.DelegationCreated("work", "response")
	conn.OutputTranscript("Let me look.")
	conn.QueueAudio([]int16{1000, 1000})
	ack := waitEvent(t, conversation, voice.SpeechStarted)
	waitEvent(t, conversation, voice.Said)
	waitEvent(t, conversation, voice.SpeechEnded)
	conversation.HoldAudio(true)
	conn.OutputTranscript("The answer is ready.")
	answer := waitEvent(t, conversation, voice.Said)
	if answer.Speech == 0 || answer.Speech == ack.Speech {
		t.Fatalf("held answer reused acknowledgement owner %d: %+v", ack.Speech, answer)
	}
	if answer.Uncertain {
		t.Fatal("a pending late answer was marked dropped")
	}
	conn.QueueAudio([]int16{2000, 2000})
	conn.WaitSent(t)
	conn.ResponseCompleted("work")
	eventually(t, "held answer completion", func() bool { return conversation.Pending() == 0 })
	conversation.HoldAudio(false)
	assertSavedTexts(t, conversation, []string{"user:question?", "assistant:Let me look.", "assistant:The answer is ready."})
	closeConversation(t, conversation)
	assertSavedTexts(t, conversation, []string{"user:question?", "assistant:Let me look.", "assistant:The answer is ready."})
}

// TestAnAnswersTranscriptBeforeItsAudioDoesNotExtendTheAcknowledgement runs
// on GPT-Live's stream: each speech ends 2 s after its last loud frame (D1).
func TestAnAnswersTranscriptBeforeItsAudioDoesNotExtendTheAcknowledgement(t *testing.T) {
	conversation, conn, _, _ := open(t, function("dispatch_read"))
	defer closeConversation(t, conversation)
	conn.Stream(t)
	conn.InputTranscript("question?")
	waitEvent(t, conversation, voice.Heard)
	conn.DelegationCreated("work", "response")
	conn.OutputTranscript("Let me look.")
	conn.QueueAudio([]int16{1000, 1000})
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
	conn.QueueAudio([]int16{2000, 2000})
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

// pendingAnswer opens a conversation on GPT-Live's stream whose
// acknowledgement ended (D1: 2 s after its last loud frame) before its
// response completed.
func pendingAnswer(t *testing.T) (voice.Conversation, *gptlivetest.Conn, uint64) {
	t.Helper()
	conversation, conn, _, _ := open(t, function("dispatch_read"))
	t.Cleanup(func() { closeConversation(t, conversation) })
	conn.Stream(t)
	conn.InputTranscript("question?")
	waitEvent(t, conversation, voice.Heard)
	conn.DelegationCreated("work", "response")
	conn.OutputTranscript("Let me look.")
	conn.QueueAudio([]int16{1000, 1000})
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
				conn.QueueAudio([]int16{2000, 2000})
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

// TestCreationEventsDoNotBoundAnEndedSpeech runs on GPT-Live's stream: the
// speech ends 2 s after its last loud frame (D1).
func TestCreationEventsDoNotBoundAnEndedSpeech(t *testing.T) {
	for _, creation := range []string{"delegation", "response"} {
		t.Run(creation, func(t *testing.T) {
			conversation, conn, _, _ := open(t)
			defer closeConversation(t, conversation)
			conn.Stream(t)
			if creation == "response" {
				conn.DelegationCreated("work", "response")
			}
			conn.OutputTranscript("The answer ")
			conn.QueueAudio([]int16{1000, 1000})
			started := waitEvent(t, conversation, voice.SpeechStarted)
			waitEvent(t, conversation, voice.Said)
			waitEvent(t, conversation, voice.SpeechEnded)
			if creation == "delegation" {
				conn.DelegationCreated("work", "response")
			} else {
				conn.ResponseCreated("work", "response")
			}
			conn.OutputTranscript("finishes late.")
			said := waitEvent(t, conversation, voice.Said)
			if said.Speech != started.Speech || said.Text != "finishes late." {
				t.Fatalf("creation event changed the late suffix owner: %+v, want %d", said, started.Speech)
			}
			assertSavedTexts(t, conversation, []string{"assistant:The answer finishes late."})
		})
	}
}

// TestTerminalDuringAcknowledgementCannotReopenItsTranscriptAtSpeechEnd runs
// on GPT-Live's stream: the acknowledgement's 2 s of audio, loud only in its
// first frame, plays while its response completes, and it ends 2 s after that
// frame (D1); the answer ends 2 s after its own last loud frame.
func TestTerminalDuringAcknowledgementCannotReopenItsTranscriptAtSpeechEnd(t *testing.T) {
	conversation, conn, _, _ := open(t, function("dispatch_read"))
	defer closeConversation(t, conversation)
	conn.Stream(t)
	conn.DelegationCreated("work", "response")
	conn.OutputTranscript("Let me look.")
	ackAudio := make([]int16, 48000)
	ackAudio[0] = 1000
	conn.QueueAudio(ackAudio)
	ack := waitEvent(t, conversation, voice.SpeechStarted)
	waitEvent(t, conversation, voice.Said)
	conn.ResponseCompleted("work")
	conn.DelegationCreated("barrier", "barrier-response")
	conn.FunctionCall("barrier", "terminal-barrier", "dispatch_read", []byte(`{"ref":"dispatch://ABC-1"}`))
	deadline := time.After(testWait)
terminalHandled:
	for {
		select {
		case event := <-conversation.Events():
			if event.Kind == voice.SpeechEnded && event.Speech == ack.Speech {
				t.Fatal("control: acknowledgement ended before the terminal event was handled")
			}
			if event.Kind == voice.Call && event.Call.ID == "terminal-barrier" {
				break terminalHandled
			}
		case <-deadline:
			t.Fatal("terminal barrier was not delivered")
		}
	}
	waitEvent(t, conversation, voice.SpeechEnded)
	conn.OutputTranscript("The answer is ready.")
	conn.FunctionCall("barrier", "answer-barrier", "dispatch_read", []byte(`{"ref":"dispatch://ABC-1"}`))
	deadline = time.After(testWait)
answerQueued:
	for {
		select {
		case event := <-conversation.Events():
			if event.Kind == voice.Said {
				t.Fatalf("ended acknowledgement adopted the new answer prefix: %+v", event)
			}
			if event.Kind == voice.Call && event.Call.ID == "answer-barrier" {
				break answerQueued
			}
		case <-deadline:
			t.Fatal("answer barrier was not delivered")
		}
	}
	conn.QueueAudio([]int16{2000, 2000})
	answer := waitEvent(t, conversation, voice.SpeechStarted)
	said := waitEvent(t, conversation, voice.Said)
	if answer.Speech == ack.Speech || said.Speech != answer.Speech || said.Text != "The answer is ready." {
		t.Fatalf("answer start/Said = %+v / %+v, acknowledgement owner = %d", answer, said, ack.Speech)
	}
	waitEvent(t, conversation, voice.SpeechEnded)
	assertSavedTexts(t, conversation, []string{"assistant:Let me look.", "assistant:The answer is ready."})
}

// playingBoundedAcknowledgement opens a conversation on GPT-Live's stream
// whose acknowledgement, 2 s of audio loud only in its first frame, is still
// open (D1) when its response completes. It returns once the stream sent at
// least two more deltas of the acknowledgement's quiet tail, as the wire does
// between a response's end and the next text or audio: those deltas are no
// answer's audio.
func playingBoundedAcknowledgement(t *testing.T) (voice.Conversation, *gptlivetest.Conn, uint64) {
	t.Helper()
	conversation, conn, _, _ := open(t, function("dispatch_read"))
	t.Cleanup(func() { closeConversation(t, conversation) })
	conn.Stream(t)
	conn.DelegationCreated("work", "response")
	conn.OutputTranscript("Let me look.")
	audio := make([]int16, 48000)
	audio[0] = 1000
	conn.QueueAudio(audio)
	ack := waitEvent(t, conversation, voice.SpeechStarted)
	waitEvent(t, conversation, voice.Said)
	conn.ResponseCompleted("work")
	conn.DelegationCreated("barrier", "barrier-response")
	conn.FunctionCall("barrier", "terminal-barrier", "dispatch_read", []byte(`{"ref":"dispatch://ABC-1"}`))
	deadline := time.After(testWait)
	for {
		select {
		case event := <-conversation.Events():
			if event.Kind == voice.SpeechEnded && event.Speech == ack.Speech {
				t.Fatal("control: acknowledgement ended before its terminal event was handled")
			}
			if event.Kind == voice.Call && event.Call.ID == "terminal-barrier" {
				time.Sleep(2*gptlivetest.StreamDelta + gptlivetest.StreamDelta/2)
				return conversation, conn, ack.Speech
			}
		case <-deadline:
			t.Fatal("terminal barrier was not delivered")
			return nil, nil, 0
		}
	}
}

func requireAnswerPrefixQueued(t *testing.T, conversation voice.Conversation, conn *gptlivetest.Conn) {
	t.Helper()
	conn.FunctionCall("barrier", "prefix-barrier", "dispatch_read", []byte(`{"ref":"dispatch://ABC-1"}`))
	deadline := time.After(testWait)
	for {
		select {
		case event := <-conversation.Events():
			if event.Kind == voice.Said {
				t.Fatalf("bounded acknowledgement reported answer text before answer audio: %+v", event)
			}
			if event.Kind == voice.SpeechEnded {
				t.Fatal("control: acknowledgement ended before the answer handoff")
			}
			if event.Kind == voice.Call && event.Call.ID == "prefix-barrier" {
				return
			}
		case <-deadline:
			t.Fatal("answer prefix barrier was not delivered")
		}
	}
}

func TestBoundedPlayingAcknowledgementQueuesTextUntilAnswerAudio(t *testing.T) {
	conversation, conn, ack := playingBoundedAcknowledgement(t)
	conn.OutputTranscript("The answer ")
	requireAnswerPrefixQueued(t, conversation, conn)
	assertSavedTexts(t, conversation, []string{"assistant:Let me look.", "assistant:The answer "})
	conn.QueueAudio([]int16{2000, 2000})
	prefix := waitEvent(t, conversation, voice.Said)
	if prefix.Speech != ack || prefix.Text != "The answer " {
		t.Fatalf("answer prefix = %+v, want the actual carrying speech %d", prefix, ack)
	}
	conn.OutputTranscript("is ready.")
	suffix := waitEvent(t, conversation, voice.Said)
	if suffix.Speech != ack || suffix.Text != "is ready." {
		t.Fatalf("answer suffix = %+v, want carrying speech %d", suffix, ack)
	}
	waitEvent(t, conversation, voice.SpeechEnded)
	assertSavedTexts(t, conversation, []string{"assistant:Let me look.", "assistant:The answer is ready."})
	if extra := closeAndCollectSaid(t, conversation); len(extra) != 0 {
		t.Fatalf("answer was reported again at Close: %+v", extra)
	}
}

func TestHoldAfterBoundedPlayingAcknowledgementUsesFreshAnswerOwner(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		prefixBeforeHold, delayedAudio bool
	}{
		{"prefix after hold", false, false},
		{"prefix before hold", true, false},
		{"delayed audio after held prefix", false, true},
		{"delayed audio after queued prefix", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefixBeforeHold := tc.prefixBeforeHold
			conversation, conn, ack := playingBoundedAcknowledgement(t)
			if prefixBeforeHold {
				conn.OutputTranscript("The answer ")
				requireAnswerPrefixQueued(t, conversation, conn)
			}
			conversation.HoldAudio(true)
			if !prefixBeforeHold {
				conn.OutputTranscript("The answer ")
			}
			var answer uint64
			ended := false
			deadline := time.After(testWait)
			for answer == 0 || !ended {
				select {
				case event := <-conversation.Events():
					switch event.Kind {
					case voice.Said:
						if event.Text != "The answer " || event.Speech == 0 || event.Speech == ack {
							t.Fatalf("held answer = %+v, want a fresh owner after %d", event, ack)
						}
						if answer != 0 {
							t.Fatal("held prefix was reported twice")
						}
						answer = event.Speech
					case voice.SpeechEnded:
						ended = event.Speech == ack
					case voice.SpeechStarted:
						t.Fatal("held answer started playback")
					case voice.Err:
						t.Fatalf("hold emitted error: %v", event.Err)
					}
				case <-deadline:
					t.Fatalf("held answer owner=%d, acknowledgement ended=%t", answer, ended)
				}
			}
			if tc.delayedAudio {
				time.Sleep(150 * time.Millisecond)
			}
			conn.QueueAudio([]int16{2000, 2000})
			conn.WaitSent(t)
			conn.OutputTranscript("is ready.")
			suffix := waitEvent(t, conversation, voice.Said)
			if suffix.Speech != answer || suffix.Text != "is ready." {
				t.Fatalf("held suffix = %+v, want owner %d", suffix, answer)
			}
			conversation.HoldAudio(false)
			assertSavedTexts(t, conversation, []string{"assistant:Let me look.", "assistant:The answer is ready."})
			if extra := closeAndCollectSaid(t, conversation); len(extra) != 0 {
				t.Fatalf("held answer reported again at Close: %+v", extra)
			}
		})
	}
}
