package gptlive_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
)

func waitFragmentDelivery(t *testing.T, conversation voice.Conversation, key string) voice.TalkEvent {
	t.Helper()
	deadline := time.After(testWait)
	for {
		select {
		case event, ok := <-conversation.Events():
			if !ok {
				t.Fatalf("events closed before delivery of %s", key)
			}
			if event.Kind == voice.Delivered {
				for _, fragment := range event.Fragments {
					if fragment == key {
						return event
					}
				}
			}
		case <-deadline:
			t.Fatalf("no delivery of %s", key)
		}
	}
}

func collectUntil(t *testing.T, conversation voice.Conversation, terminal voice.TalkEventKind, outcomes map[string]voice.Outcome) {
	t.Helper()
	deadline := time.After(testWait)
	for {
		select {
		case event, ok := <-conversation.Events():
			if !ok {
				t.Fatalf("events closed before %d", terminal)
			}
			if event.Kind == voice.Delivered {
				for _, key := range event.Fragments {
					outcomes[key] = event.Outcome
				}
			}
			if event.Kind == terminal {
				return
			}
		case <-deadline:
			t.Fatalf("no event %d", terminal)
		}
	}
}

func closeAndCollectDeliveries(t *testing.T, conversation voice.Conversation) map[string]voice.Outcome {
	t.Helper()
	closeConversation(t, conversation)
	outcomes := map[string]voice.Outcome{}
	collectUntil(t, conversation, voice.Closed, outcomes)
	return outcomes
}

// The decisions follow each fragment's audio window, not hold state when the
// text arrived.
func TestActSuppressionAndNextWakeBoundDeliveryAttribution(t *testing.T) {
	conversation, conn, _, _ := open(t)
	defer closeConversation(t, conversation)
	loud := make([]int16, 2400)
	for i := range loud {
		loud[i] = 2000
	}
	// 1.5 s of audio, within G-b's 1,860 ms of the text, then quiet for H2.
	send := func() {
		for range 15 {
			conn.OutputAudio(loud)
		}
		for range 35 {
			conn.OutputAudio(make([]int16, 2400))
		}
	}
	conn.OutputTranscriptAt("Before.", 0, 100, "before")
	before := waitEvent(t, conversation, voice.Said)
	send()
	if event := waitFragmentDelivery(t, conversation, "before"); event.Outcome != voice.OutcomeConfirmed {
		t.Fatalf("before outcome = %+v", event)
	}
	mode := conversation.(voice.AudioHoldMode)
	mode.HoldAudioMode(true, true)
	conn.OutputTranscriptAt(" Suppressed.", 2200, 2300, "suppressed")
	suppressed := waitEvent(t, conversation, voice.Said)
	send()
	if event := waitFragmentDelivery(t, conversation, "suppressed"); event.Outcome != voice.OutcomeUnknown {
		t.Fatalf("act-held outcome = %+v", event)
	}
	mode.HoldAudioMode(false, false)
	// Its window, which starts up to 540 ms before its audio and 320 ms
	// before its text, must not reach back into the act hold.
	for range 4 {
		conn.OutputAudio(make([]int16, 2400))
	}
	conn.OutputTranscriptAt(" After wake.", 4400, 4500, "after")
	after := waitEvent(t, conversation, voice.Said)
	for range 2 {
		conn.OutputAudio(make([]int16, 2400))
	}
	send()
	if event := waitFragmentDelivery(t, conversation, "after"); event.Outcome != voice.OutcomeConfirmed {
		t.Fatalf("released outcome = %+v", event)
	}
	if before.Fragment == "" || suppressed.Fragment == "" || after.Fragment == "" {
		t.Fatalf("missing fragment keys: %+v / %+v / %+v", before, suppressed, after)
	}
	var savedBefore, savedAfter bool
	for _, turn := range conversation.Saved() {
		if turn.Text == "Suppressed." {
			t.Errorf("act-held text entered saved history: %+v", turn)
		}
		savedBefore = savedBefore || turn.Text == "Before."
		savedAfter = savedAfter || turn.Text == " After wake."
	}
	if !savedBefore || !savedAfter {
		t.Fatalf("confirmed controls missing from Saved: %+v", conversation.Saved())
	}
}

func TestActDiscardDoesNotEraseAnEarlierPendingAnswer(t *testing.T) {
	conversation, conn, _, _ := open(t)
	defer closeConversation(t, conversation)
	conversation.HoldAudio(true)
	conn.OutputTranscriptAt("Earlier pending answer.", 0, 100, "earlier")
	waitEvent(t, conversation, voice.Said)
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
	if event := waitFragmentDelivery(t, conversation, "earlier"); event.Outcome != voice.OutcomeHeld {
		t.Fatalf("earlier answer = %+v, want held", event)
	}
	mode := conversation.(voice.AudioHoldMode)
	mode.HoldAudioMode(true, true)
	conn.OutputTranscriptAt("Suppressed act speech.", 2200, 2300, "act")
	waitEvent(t, conversation, voice.Said)
	for range 15 {
		conn.OutputAudio(loud)
	}
	for range 35 {
		conn.OutputAudio(make([]int16, 2400))
	}
	if event := waitFragmentDelivery(t, conversation, "act"); event.Outcome != voice.OutcomeUnknown {
		t.Fatalf("act speech = %+v, want unknown", event)
	}
	for _, turn := range conversation.Saved() {
		if turn.Role == "assistant" {
			t.Fatalf("held or unknown speech entered Saved: %+v", turn)
		}
	}
}

// A late held answer has a different owner from the ended acknowledgement.
func TestAHeldAnswerDoesNotReuseItsEndedAcknowledgement(t *testing.T) {
	conversation, conn, _, _ := open(t)
	defer closeConversation(t, conversation)
	conn.InputTranscript("question?")
	waitEvent(t, conversation, voice.Heard)
	conn.DelegationCreated("work", "response")
	conn.OutputTranscriptAt("Let me look.", 0, 100, "ack")
	ackText := waitEvent(t, conversation, voice.Said)
	loud := make([]int16, 2400)
	for i := range loud {
		loud[i] = 2000
	}
	conn.OutputAudio(loud)
	for range 21 {
		conn.OutputAudio(make([]int16, 2400))
	}
	ack := waitEvent(t, conversation, voice.SpeechStarted)
	waitEvent(t, conversation, voice.SpeechEnded)
	if ackText.Speech != ack.Speech {
		t.Fatalf("acknowledgement text owner=%d, playback owner=%d", ackText.Speech, ack.Speech)
	}
	conversation.HoldAudio(true)
	conn.OutputTranscriptAt(" The answer is ready.", 2200, 2300, "answer")
	answer := waitEvent(t, conversation, voice.Said)
	if answer.Speech == 0 || answer.Speech == ack.Speech {
		t.Fatalf("held answer reused acknowledgement owner %d: %+v", ack.Speech, answer)
	}
	for range 15 {
		conn.OutputAudio(loud)
	}
	for range 35 {
		conn.OutputAudio(make([]int16, 2400))
	}
	conn.ResponseCompleted("work")
	delivered := waitFragmentDelivery(t, conversation, "answer")
	if delivered.Outcome != voice.OutcomeHeld || delivered.Speech != answer.Speech {
		t.Fatalf("held answer delivery = %+v", delivered)
	}
	eventually(t, "held answer completion", func() bool { return conversation.Pending() == 0 })
	conversation.HoldAudio(false)
	// The acknowledgement played and went quiet before the answer came: it
	// is confirmed, and the held answer is not saved.
	for _, turn := range conversation.Saved() {
		if turn.Role == "assistant" && turn.Text != "Let me look." {
			t.Fatalf("unconfirmed or held answer entered Saved: %+v", turn)
		}
	}
}

// TestAnAnswersTranscriptBeforeItsAudioDoesNotExtendTheAcknowledgement runs
// on GPT-Live's stream: each speech ends 2 s after its last loud frame (D1).
func TestAnAnswersTranscriptBeforeItsAudioDoesNotExtendTheAcknowledgement(t *testing.T) {
	conversation, conn, _, _ := open(t)
	defer closeConversation(t, conversation)
	conn.Stream(t)
	conn.InputTranscript("question?")
	waitEvent(t, conversation, voice.Heard)
	conn.DelegationCreated("work", "response")
	conn.OutputTranscriptAt("Let me look.", 0, 100, "ack")
	ackText := waitEvent(t, conversation, voice.Said)
	conn.QueueAudio([]int16{1000, 1000})
	ack := waitEvent(t, conversation, voice.SpeechStarted)
	waitEvent(t, conversation, voice.SpeechEnded)
	if ackText.Speech != ack.Speech {
		t.Fatalf("acknowledgement owner mismatch: %+v / %+v", ackText, ack)
	}
	conn.ResponseCompleted("work")
	conn.OutputTranscriptAt(" The answer is ready.", 2200, 2300, "answer")
	said := waitEvent(t, conversation, voice.Said)
	if said.Text != " The answer is ready." || said.Speech == ack.Speech {
		t.Fatalf("provisional answer = %+v, acknowledgement owner %d", said, ack.Speech)
	}
	conn.QueueAudio([]int16{2000, 2000})
	answer := waitEvent(t, conversation, voice.SpeechStarted)
	if answer.Speech != said.Speech {
		t.Fatalf("answer playback owner %d, provisional owner %d", answer.Speech, said.Speech)
	}
	waitEvent(t, conversation, voice.SpeechEnded)
}

func TestRoomSpeechAfterAHeldAnswerStartsStaysAfterTheAnswer(t *testing.T) {
	for _, audioFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("audio-first=%t", audioFirst), func(t *testing.T) {
			conversation, conn, _, _ := open(t)
			defer closeConversation(t, conversation)
			conversation.HoldAudio(true)
			conn.InputTranscript("first question?")
			waitEvent(t, conversation, voice.Heard)
			loud := make([]int16, 2400)
			for i := range loud {
				loud[i] = 2000
			}
			if audioFirst {
				conn.OutputAudio(loud)
			} else {
				conn.OutputTranscriptAt("Answer ", 0, 100, "first")
				waitEvent(t, conversation, voice.Said)
			}
			conn.InputTranscript("next question?")
			waitEvent(t, conversation, voice.Heard)
			if audioFirst {
				conn.OutputTranscriptAt("Answer complete.", 0, 100, "second")
			} else {
				conn.OutputTranscriptAt("complete.", 100, 200, "second")
			}
			waitEvent(t, conversation, voice.Said)
			for range 15 {
				conn.OutputAudio(loud)
			}
			for range 35 {
				conn.OutputAudio(make([]int16, 2400))
			}
			// Audio before its text gives the run no anchor (D18): unknown.
			wantCount, want := 2, voice.OutcomeHeld
			if audioFirst {
				wantCount, want = 1, voice.OutcomeUnknown
			}
			held := 0
			for held < wantCount {
				event := waitEvent(t, conversation, voice.Delivered)
				if event.Outcome != want {
					t.Fatalf("held answer outcome = %+v, want %d", event, want)
				}
				held += len(event.Fragments)
			}
			assertSavedTexts(t, conversation, []string{"user:first question?", "user:next question?"})
			conversation.HoldAudio(false)
			assertSavedTexts(t, conversation, []string{"user:first question?", "user:next question?"})
		})
	}
}

// pendingAnswer opens a conversation on GPT-Live's stream whose
// acknowledgement ended (D1: 2 s after its last loud frame) and was
// confirmed (D18's H2: 2 s quiet after its window) before its response
// completed.
func pendingAnswer(t *testing.T) (voice.Conversation, *gptlivetest.Conn, uint64) {
	t.Helper()
	conversation, conn, _, _ := open(t, function("dispatch_read"))
	t.Cleanup(func() { closeConversation(t, conversation) })
	conn.Stream(t)
	conn.InputTranscript("question?")
	waitEvent(t, conversation, voice.Heard)
	conn.DelegationCreated("work", "response")
	conn.OutputTranscriptAt("Let me look.", 0, 100, "ack")
	waitEvent(t, conversation, voice.Said)
	conn.QueueAudio([]int16{1000, 1000})
	ack := waitEvent(t, conversation, voice.SpeechStarted)
	if delivered := waitFragmentDelivery(t, conversation, "ack"); delivered.Outcome != voice.OutcomeConfirmed {
		t.Fatalf("control: the acknowledgement's delivery = %+v, want confirmed", delivered)
	}
	conn.ResponseCompleted("work")
	return conversation, conn, ack.Speech
}

func pendingBarrier(t *testing.T, conversation voice.Conversation, conn *gptlivetest.Conn) {
	t.Helper()
	conn.DelegationCreated("barrier", "barrier-response")
	conn.FunctionCall("barrier", "barrier-call", "dispatch_read", []byte(`{"ref":"dispatch://ABC-1"}`))
	waitEvent(t, conversation, voice.Call)
}

func requirePendingSaid(t *testing.T, said []voice.TalkEvent, ack uint64) {
	t.Helper()
	if len(said) != 2 || said[0].Text != " The pending " || said[1].Text != "answer." ||
		said[0].Speech == 0 || said[0].Speech == ack || said[1].Speech != said[0].Speech {
		t.Fatalf("pending Said events = %+v, want both fragments once on a new nonzero owner after %d", said, ack)
	}
}

func TestPendingTranscriptIsProvisionalUntilClose(t *testing.T) {
	for _, phase := range []string{"snapshot", "teardown"} {
		t.Run(phase, func(t *testing.T) {
			conversation, conn, ack := pendingAnswer(t)
			conn.OutputTranscriptAt(" The pending ", 2200, 2300, "pending-1")
			first := waitEvent(t, conversation, voice.Said)
			conn.OutputTranscriptAt("answer.", 2300, 2400, "pending-2")
			second := waitEvent(t, conversation, voice.Said)
			requirePendingSaid(t, []voice.TalkEvent{first, second}, ack)
			pendingBarrier(t, conversation, conn)
			assertSavedTexts(t, conversation, []string{"user:question?", "assistant:Let me look."})
			if phase == "snapshot" {
				return
			}
			outcomes := closeAndCollectDeliveries(t, conversation)
			if outcomes["pending-1"] != voice.OutcomeUnknown || outcomes["pending-2"] != voice.OutcomeUnknown {
				t.Fatalf("unplayed fragment outcomes after close = %v", outcomes)
			}
			assertSavedTexts(t, conversation, []string{"user:question?", "assistant:Let me look."})
		})
	}
}

func TestPendingTranscriptStaysBeforeNewerRoomText(t *testing.T) {
	for _, mode := range []string{"close", "audio", "hold"} {
		t.Run(mode, func(t *testing.T) {
			conversation, conn, ack := pendingAnswer(t)
			conn.OutputTranscriptAt(" The pending ", 2200, 2300, "pending-1")
			first := waitEvent(t, conversation, voice.Said)
			conn.InputTranscript("newer room text")
			newer := waitEvent(t, conversation, voice.Heard)
			conn.OutputTranscriptAt("answer.", 2300, 2400, "pending-2")
			second := waitEvent(t, conversation, voice.Said)
			requirePendingSaid(t, []voice.TalkEvent{first, second}, ack)
			if first.At.IsZero() || !first.At.Before(newer.At) {
				t.Fatalf("provisional transcript at %v, want before newer room text at %v", first.At, newer.At)
			}
			pendingBarrier(t, conversation, conn)
			outcomes := map[string]voice.Outcome{}
			want, saved := voice.OutcomeUnknown, []string{"user:question?", "assistant:Let me look.", "user:newer room text"}
			switch mode {
			case "audio":
				// Its audio plays: once the answer goes quiet, it is confirmed,
				// each fragment in its place around the newer room text.
				conn.QueueAudio([]int16{2000, 2000})
				waitEvent(t, conversation, voice.SpeechStarted)
				collectDeliveries(t, conversation, outcomes, "pending-1", "pending-2")
				want = voice.OutcomeConfirmed
				saved = []string{"user:question?", "assistant:Let me look.", "assistant: The pending ", "user:newer room text", "assistant:answer."}
			case "hold":
				conversation.HoldAudio(true)
			}
			assertSavedTexts(t, conversation, saved)
			for key, outcome := range closeAndCollectDeliveries(t, conversation) {
				outcomes[key] = outcome
			}
			if outcomes["pending-1"] != want || outcomes["pending-2"] != want {
				t.Fatalf("pending fragment outcomes after close = %v, want %d", outcomes, want)
			}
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
			conn.OutputTranscriptAt("The answer ", 0, 100, "answer")
			waitEvent(t, conversation, voice.Said)
			conn.QueueAudio([]int16{1000, 1000})
			started := waitEvent(t, conversation, voice.SpeechStarted)
			waitEvent(t, conversation, voice.SpeechEnded)
			if creation == "delegation" {
				conn.DelegationCreated("work", "response")
			} else {
				conn.ResponseCreated("work", "response")
			}
			conn.OutputTranscriptAt("finishes late.", 100, 200, "suffix")
			said := waitEvent(t, conversation, voice.Said)
			if said.Speech != started.Speech || said.Text != "finishes late." {
				t.Fatalf("creation event changed the late suffix owner: %+v, want %d", said, started.Speech)
			}
			// The suffix came after the speech ended: H2 cannot have decided it.
			assertNotSaved(t, conversation, "finishes late.")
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
	conn.OutputTranscriptAt("Let me look.", 0, 100, "ack")
	waitEvent(t, conversation, voice.Said)
	ackAudio := make([]int16, 48000)
	ackAudio[0] = 1000
	conn.QueueAudio(ackAudio)
	ack := waitEvent(t, conversation, voice.SpeechStarted)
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
	conn.OutputTranscriptAt(" The answer is ready.", 2200, 2300, "answer")
	said := waitEvent(t, conversation, voice.Said)
	if said.Speech == ack.Speech {
		t.Fatalf("ended acknowledgement adopted the new answer: %+v", said)
	}
	conn.QueueAudio([]int16{2000, 2000})
	answer := waitEvent(t, conversation, voice.SpeechStarted)
	if answer.Speech == ack.Speech || said.Speech != answer.Speech || said.Text != " The answer is ready." {
		t.Fatalf("answer start/Said = %+v / %+v, acknowledgement owner = %d", answer, said, ack.Speech)
	}
	waitEvent(t, conversation, voice.SpeechEnded)
	// Each played and went quiet: once H2 passes, each is confirmed as its
	// own speech's turn.
	eventuallySaved(t, conversation, []string{"assistant:Let me look.", "assistant: The answer is ready."})
}

// collectDeliveries reads events until each key has its Delivered outcome.
func collectDeliveries(t *testing.T, conversation voice.Conversation, outcomes map[string]voice.Outcome, keys ...string) {
	t.Helper()
	deadline := time.After(testWait)
	for {
		missing := false
		for _, key := range keys {
			_, ok := outcomes[key]
			missing = missing || !ok
		}
		if !missing {
			return
		}
		select {
		case event, ok := <-conversation.Events():
			if !ok {
				t.Fatalf("events closed before deliveries of %v: %v", keys, outcomes)
			}
			if event.Kind == voice.Delivered {
				for _, key := range event.Fragments {
					outcomes[key] = event.Outcome
				}
			}
		case <-deadline:
			t.Fatalf("no deliveries of %v: %v", keys, outcomes)
		}
	}
}

// eventuallySaved waits until Saved holds want.
func eventuallySaved(t *testing.T, conversation voice.Conversation, want []string) {
	t.Helper()
	var got []string
	for deadline := time.Now().Add(testWait); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		got = got[:0]
		for _, turn := range conversation.Saved() {
			got = append(got, turn.Role+":"+turn.Text)
		}
		if slices.Equal(got, want) {
			return
		}
	}
	t.Fatalf("Saved = %q, want %q", got, want)
}

// playingBoundedAcknowledgement opens a conversation on GPT-Live's stream
// whose acknowledgement, 2.2 s of audio loud only in its first frame, is still
// open (D1) when its response completes. It returns once the stream sent at
// least two more deltas of the acknowledgement's quiet tail, as the wire does
// between a response's end and the next text or audio: those deltas are no
// answer's audio. It returns the stream's count of samples sent before the
// acknowledgement's audio.
func playingBoundedAcknowledgement(t *testing.T) (voice.Conversation, *gptlivetest.Conn, uint64, int64) {
	t.Helper()
	conversation, conn, _, _ := open(t, function("dispatch_read"))
	t.Cleanup(func() { closeConversation(t, conversation) })
	conn.Stream(t)
	conn.DelegationCreated("work", "response")
	conn.OutputTranscriptAt("Let me look.", 0, 100, "ack")
	waitEvent(t, conversation, voice.Said)
	audio := make([]int16, 52800)
	audio[0] = 1000
	ackStart := conn.PrimarySamples()
	conn.QueueAudio(audio)
	ack := waitEvent(t, conversation, voice.SpeechStarted)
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
				return conversation, conn, ack.Speech, ackStart
			}
		case <-deadline:
			t.Fatal("terminal barrier was not delivered")
			return nil, nil, 0, 0
		}
	}
}

func TestBoundedPlayingAcknowledgementReportsTextProvisionally(t *testing.T) {
	conversation, conn, ack, _ := playingBoundedAcknowledgement(t)
	conn.OutputTranscriptAt(" The answer ", 100, 200, "prefix")
	prefix := waitEvent(t, conversation, voice.Said)
	if prefix.Speech != ack || prefix.Text != " The answer " {
		t.Fatalf("provisional answer prefix = %+v, want current speech %d", prefix, ack)
	}
	assertSavedTexts(t, conversation, []string{})
	conn.QueueAudio([]int16{2000, 2000})
	conn.OutputTranscriptAt("is ready.", 200, 300, "suffix")
	suffix := waitEvent(t, conversation, voice.Said)
	if suffix.Speech != ack || suffix.Text != "is ready." {
		t.Fatalf("provisional answer suffix = %+v, want current speech %d", suffix, ack)
	}
	waitEvent(t, conversation, voice.SpeechEnded)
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
			conversation, conn, ack, ackStart := playingBoundedAcknowledgement(t)
			// The answer's text comes 1.6 s into the acknowledgement, which is
			// still open (D1 closes it 2 s after its loud first frame), and its
			// audio follows the acknowledgement's 2.2 s: 500 to 700 ms after
			// its text, within D18's 820 ms lead.
			for conn.PrimarySamples() < ackStart+38400 {
				time.Sleep(5 * time.Millisecond)
			}
			var prefix voice.TalkEvent
			if tc.prefixBeforeHold {
				conn.OutputTranscriptAt(" The answer ", 2600, 2700, "prefix")
				prefix = waitEvent(t, conversation, voice.Said)
				if prefix.Speech != ack {
					t.Fatalf("pre-hold provisional owner = %d, want %d", prefix.Speech, ack)
				}
			}
			conversation.HoldAudio(true)
			if !tc.prefixBeforeHold {
				conn.OutputTranscriptAt(" The answer ", 2600, 2700, "prefix")
				prefix = waitEvent(t, conversation, voice.Said)
				if prefix.Speech == 0 || prefix.Speech == ack {
					t.Fatalf("held provisional owner = %d, want a new owner after %d", prefix.Speech, ack)
				}
			}
			if tc.delayedAudio {
				time.Sleep(150 * time.Millisecond)
			}
			conn.QueueAudio([]int16{2000, 2000})
			conn.OutputTranscriptAt("is ready.", 2700, 2800, "suffix")
			suffix := waitEvent(t, conversation, voice.Said)
			if suffix.Text != "is ready." || suffix.Speech == 0 || suffix.Speech == ack {
				t.Fatalf("held suffix = %+v, want a fresh owner after %d", suffix, ack)
			}
			got := map[string]voice.TalkEvent{}
			deadline := time.After(testWait)
			for len(got) < 2 {
				select {
				case event := <-conversation.Events():
					if event.Kind == voice.Delivered {
						for _, key := range event.Fragments {
							if key == "prefix" || key == "suffix" {
								got[key] = event
							}
						}
					}
				case <-deadline:
					t.Fatalf("held fragment decisions = %+v", got)
				}
			}
			for key, event := range got {
				if event.Outcome != voice.OutcomeHeld || event.Speech != suffix.Speech {
					t.Errorf("%s final delivery = %+v, want held owner %d", key, event, suffix.Speech)
				}
			}
			for _, turn := range conversation.Saved() {
				if turn.Role == "assistant" {
					t.Fatalf("held or unconfirmed text entered Saved: %+v", turn)
				}
			}
		})
	}
}
