package gptlive_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

func TestCloseStopsOrdinaryWritesBeforeAcknowledgement(t *testing.T) {
	gptlive.RunParallel(t)
	fixture := newFixture(t)
	audioIn := make(chan audio.Frame, 32)
	conversation, conn, _ := openWithStart(t, fixture, &voice.Start{Out: fixture.output, Audio: audioIn, Functions: []tools.Function{function("dispatch_read")}})
	conn.DelegationCreated("delegation", "response")
	conn.FunctionCall("delegation", "call", "dispatch_read", []byte(`{"ref":"dispatch://ABC-1"}`))
	waitEvent(t, conversation, voice.Call)
	done := make(chan error, 1)
	go func() { done <- conversation.Close() }()
	conn.Expect(t, gptlivetest.SessionClose)
	// The server deliberately withholds its acknowledgement. Cancellation, not
	// the eventual closed flag, must stop every ordinary writer in this window.
	for range 32 {
		audioIn <- audio.Frame{PCM: []int16{100, 200}, Rate: 16000, Channels: 1}
	}
	for _, muted := range []bool{true, false} {
		if err := conversation.Mute(muted); !errors.Is(err, gptlive.ErrClosed) {
			t.Errorf("Mute(%t) during Close = %v, want ErrClosed", muted, err)
		}
	}
	if err := conversation.Context(context.Background(), "private context"); !errors.Is(err, gptlive.ErrClosed) {
		t.Errorf("Context during Close = %v, want ErrClosed", err)
	}
	if err := conversation.Answer(context.Background(), "call", tools.Result{Output: "private result"}); !errors.Is(err, gptlive.ErrClosed) {
		t.Errorf("Answer during Close = %v, want ErrClosed", err)
	}
	conn.RequireQuiet(t, 50*time.Millisecond)
	conn.SessionClosed()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(testWait):
		t.Fatal("Close did not accept its acknowledgement")
	}
}

func TestUnsolicitedSessionClosedIsTerminal(t *testing.T) {
	gptlive.RunParallel(t)
	conversation, conn, _, _ := open(t)
	conn.SessionClosed()
	waitEvent(t, conversation, voice.Closed)
	select {
	case _, ok := <-conversation.Events():
		if ok {
			t.Fatal("event after terminal Closed")
		}
	case <-time.After(testWait):
		t.Fatal("Events did not close")
	}
	select {
	case <-conn.Done():
	case <-time.After(testWait):
		t.Fatal("session.closed left the socket open")
	}
	if err := conversation.Mute(false); !errors.Is(err, gptlive.ErrClosed) {
		t.Fatalf("Mute after remote close = %v, want ErrClosed", err)
	}
	closeConversation(t, conversation)
}

// TestHeldQuestionsRemainBeforeTheirAnswers runs on GPT-Live's stream. Its
// "audio gap" boundary is held loud audio followed by 2.1 s with no loud
// frame, which ends the held speech (D1); it was quiet held audio followed by
// a 150 ms pause under the removed 100 ms arrival-gap rule, and D1 never
// counts quiet audio as speech.
func TestHeldQuestionsRemainBeforeTheirAnswers(t *testing.T) {
	gptlive.RunParallel(t)
	for _, boundary := range []string{"release", "audio gap", "close"} {
		t.Run(boundary, func(t *testing.T) {
			conversation, conn, _, _ := open(t, function("dispatch_search"))
			defer closeConversation(t, conversation)
			conn.Stream(t)
			conversation.HoldAudio(true)
			conn.InputTranscript("first question?")
			firstQuestion := waitEvent(t, conversation, voice.Heard)
			conn.OutputTranscriptAt("first answer.", 0, 100, "first")
			firstAnswer := waitEvent(t, conversation, voice.Said)
			if firstAnswer.At.Before(firstQuestion.At) {
				t.Fatalf("answer arrived before its question: %+v / %+v", firstAnswer, firstQuestion)
			}
			switch boundary {
			case "audio gap":
				conn.QueueAudio([]int16{1000, 1000})
				conn.QueueAudio(make([]int16, 2100*gptlive.SampleRate/1000))
				conn.WaitSent(t)
				conn.DelegationCreated("barrier-delegation", "barrier-response")
				conn.FunctionCall("barrier-delegation", "barrier-call", "dispatch_search", []byte(`{"query":"barrier"}`))
				waitEvent(t, conversation, voice.Call)
			case "close":
				closeConversation(t, conversation)
				assertSavedTexts(t, conversation, []string{"user:first question?"})
				return
			case "release":
				conversation.HoldAudio(false)
				conversation.HoldAudio(true)
			}
			conn.InputTranscript("second question?")
			secondQuestion := waitEvent(t, conversation, voice.Heard)
			conn.OutputTranscriptAt("second answer.", 2200, 2300, "second")
			secondAnswer := waitEvent(t, conversation, voice.Said)
			if secondAnswer.At.Before(secondQuestion.At) {
				t.Fatalf("second answer arrived before its question: %+v / %+v", secondAnswer, secondQuestion)
			}
			conversation.HoldAudio(false)
			assertSavedTexts(t, conversation, []string{"user:first question?", "user:second question?"})
			closeConversation(t, conversation)
			assertSavedTexts(t, conversation, []string{"user:first question?", "user:second question?"})
		})
	}
}

// TestTranscriptAfterAudioEndStaysWithItsSpeech runs on GPT-Live's stream:
// each speech ends 2 s after its last loud frame (D1).
func TestTranscriptAfterAudioEndStaysWithItsSpeech(t *testing.T) {
	gptlive.RunParallel(t)
	for _, tc := range []struct {
		name, prefix, late string
	}{
		{"late suffix", "The answer ", "finishes late."},
		{"entire transcript late", "", "The answer finishes late."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conversation, conn, _, _ := open(t)
			defer closeConversation(t, conversation)
			conn.Stream(t)
			conn.InputTranscript("question?")
			waitEvent(t, conversation, voice.Heard)
			if tc.prefix != "" {
				conn.OutputTranscriptAt(tc.prefix, 0, 100, "prefix")
				waitEvent(t, conversation, voice.Said)
			}
			conn.QueueAudio([]int16{1000, 1000})
			started := waitEvent(t, conversation, voice.SpeechStarted)
			ended := waitEvent(t, conversation, voice.SpeechEnded)
			conn.OutputTranscriptAt(tc.late, 100, 200, "late")
			said := waitEvent(t, conversation, voice.Said)
			if said.Text != tc.late || said.Speech != started.Speech || ended.Speech != started.Speech {
				t.Fatalf("late Said = %+v, start/end = %d/%d", said, started.Speech, ended.Speech)
			}
			// Its window ends 1,860 ms or more after it came, and H2 waits 2 s
			// past that: it cannot be confirmed yet.
			assertNotSaved(t, conversation, tc.late)
			conn.InputTranscript("next question?")
			waitEvent(t, conversation, voice.Heard)
			conn.OutputTranscriptAt("Next answer.", 2200, 2300, "next")
			nextSaid := waitEvent(t, conversation, voice.Said)
			conn.QueueAudio([]int16{2000, 2000})
			next := waitEvent(t, conversation, voice.SpeechStarted)
			if next.Speech == started.Speech || nextSaid.Speech != next.Speech || nextSaid.Text != "Next answer." {
				t.Fatalf("next speech inherited the late transcript: %+v, %+v", next, nextSaid)
			}
			waitEvent(t, conversation, voice.SpeechEnded)
			closeConversation(t, conversation)
			assertSavedRoles(t, conversation, "user", []string{"user:question?", "user:next question?"})
			if tc.prefix == "" {
				// A run whose audio ended before its first text has no anchor.
				assertNotSaved(t, conversation, tc.late)
			}
		})
	}
}

func assertSavedTexts(t *testing.T, conversation voice.Conversation, want []string) {
	t.Helper()
	got := make([]string, 0)
	for _, turn := range conversation.Saved() {
		got = append(got, turn.Role+":"+turn.Text)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Saved = %q, want %q", got, want)
	}
}

// assertSavedRoles checks Saved's turns of role.
func assertSavedRoles(t *testing.T, conversation voice.Conversation, role string, want []string) {
	t.Helper()
	got := make([]string, 0)
	for _, turn := range conversation.Saved() {
		if turn.Role == role {
			got = append(got, turn.Role+":"+turn.Text)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Saved's %s turns = %q, want %q", role, got, want)
	}
}

// assertNotSaved fails if any assistant turn of Saved holds text.
func assertNotSaved(t *testing.T, conversation voice.Conversation, text string) {
	t.Helper()
	for _, turn := range conversation.Saved() {
		if turn.Role == "assistant" && strings.Contains(turn.Text, text) {
			t.Fatalf("Saved holds %q, not yet confirmed: %+v", text, conversation.Saved())
		}
	}
}

func TestRejectedStartReturnsTheCodeAndClosesWithoutAudio(t *testing.T) {
	assertRejectedStart(t, func(conn *gptlivetest.Conn) { conn.Error("invalid_backend_model") }, "invalid_backend_model")
}

func TestRejectedStartWithoutACodeUsesTheBackendErrorFallback(t *testing.T) {
	assertRejectedStart(t, func(conn *gptlivetest.Conn) { conn.Error("") }, "backend_error")
}

func TestSessionClosedBeforeStartedFailsOpenPromptly(t *testing.T) {
	assertRejectedStart(t, func(conn *gptlivetest.Conn) { conn.SessionClosed() }, "conversation closed")
}

func assertRejectedStart(t *testing.T, reject func(*gptlivetest.Conn), wantError string) {
	t.Helper()
	fixture := newFixture(t)
	v, err := gptlive.New(&gptlive.Config{URL: fixture.server.URL(), BackendModel: "backend", OpenBound: gptlivetest.NoOpenBound, Token: func(context.Context) (string, error) { return "access-token", nil }})
	if err != nil {
		t.Fatal(err)
	}
	audioIn := make(chan audio.Frame, 1)
	audioIn <- audio.Frame{PCM: []int16{100, 200}, Rate: 16000, Channels: 1}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opened := make(chan error, 1)
	go func() {
		conversation, openErr := v.Open(ctx, &voice.Start{Out: fixture.output, Audio: audioIn})
		if conversation != nil {
			_ = conversation.Close()
		}
		opened <- openErr
	}()
	conn := fixture.server.Connection(t)
	conn.Expect(t, gptlivetest.SessionStart)
	at := time.Now()
	reject(conn)
	select {
	case err := <-opened:
		if err == nil || !strings.Contains(err.Error(), wantError) {
			t.Fatalf("Open rejection = %v", err)
		}
		if time.Since(at) > time.Second {
			t.Fatalf("Open rejection took %v", time.Since(at))
		}
	case <-time.After(time.Second):
		t.Fatal("Open did not promptly report the start rejection")
	}
	select {
	case <-conn.Done():
	case <-time.After(testWait):
		t.Fatal("rejected start left the connection open")
	}
	conn.RequireQuiet(t, 20*time.Millisecond)
}

func TestMicrophoneResamplesSixteenKilohertzAcrossFrames(t *testing.T) {
	gptlive.RunParallel(t)
	fixture := newFixture(t)
	audioIn := make(chan audio.Frame, 2)
	conversation, conn, _ := openWithStart(t, fixture, &voice.Start{Out: fixture.output, Audio: audioIn})
	defer closeConversation(t, conversation)
	// At 24 kHz, a 16 kHz ramp at intervals of 300 yields intervals of 200.
	// The second frame must interpolate through the previous frame's last sample.
	for _, frame := range [][]int16{{0, 300, 600, 900}, {1200, 1500, 1800, 2100}} {
		audioIn <- audio.Frame{PCM: frame, Rate: 16000, Channels: 1}
	}
	for i, want := range [][]int16{{0, 200, 400, 600, 800}, {1000, 1200, 1400, 1600, 1800, 2000}} {
		event := conn.Expect(t, gptlivetest.SessionAudioAppend)
		pcm, err := base64.StdEncoding.DecodeString(event.Audio)
		if err != nil || len(pcm)%2 != 0 {
			t.Fatalf("PCM frame %d = %q, %v", i, event.Audio, err)
		}
		got := make([]int16, len(pcm)/2)
		for j := range got {
			got[j] = int16(binary.LittleEndian.Uint16(pcm[2*j:]))
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("resampled frame %d = %v, want %v", i, got, want)
		}
	}
}

// TestReopenedConversationsUseDistinctSpeechOwners runs the first
// conversation on GPT-Live's stream: its speech ends 2 s after its last loud
// frame (D1).
func TestReopenedConversationsUseDistinctSpeechOwners(t *testing.T) {
	gptlive.RunParallel(t)
	fixture := newFixture(t)
	first, firstConn, _ := openWithStart(t, fixture, &voice.Start{Out: fixture.output})
	firstConn.Stream(t)
	firstConn.QueueAudio([]int16{1000, 1000})
	firstSpeech := waitEvent(t, first, voice.SpeechStarted)
	waitEvent(t, first, voice.SpeechEnded)
	closeConversation(t, first)
	second, secondConn, _ := openWithStart(t, fixture, &voice.Start{Out: fixture.output})
	defer closeConversation(t, second)
	secondConn.OutputAudio([]int16{2000, 2000})
	secondSpeech := waitEvent(t, second, voice.SpeechStarted)
	if firstSpeech.Speech == secondSpeech.Speech {
		t.Fatalf("replacement conversation reused speech owner %d", firstSpeech.Speech)
	}
}
