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

func TestHeldQuestionsRemainBeforeTheirAnswers(t *testing.T) {
	for _, boundary := range []string{"release", "audio gap", "close"} {
		t.Run(boundary, func(t *testing.T) {
			conversation, conn, _, _ := open(t, function("dispatch_search"))
			defer closeConversation(t, conversation)
			conversation.HoldAudio(true)
			conn.InputTranscript("first question?")
			waitEvent(t, conversation, voice.Heard)
			conn.OutputTranscript("first answer.")
			waitEvent(t, conversation, voice.Said)
			switch boundary {
			case "audio gap":
				conn.OutputAudio([]int16{100, 100})
				conn.DelegationCreated("barrier-delegation", "barrier-response")
				conn.FunctionCall("barrier-delegation", "barrier-call", "dispatch_search", []byte(`{"query":"barrier"}`))
				waitEvent(t, conversation, voice.Call)
				time.Sleep(150 * time.Millisecond)
			case "close":
				closeConversation(t, conversation)
				assertSavedTexts(t, conversation, []string{"user:first question?", "assistant:first answer."})
				return
			case "release":
				conversation.HoldAudio(false)
				conversation.HoldAudio(true)
			}
			conn.InputTranscript("second question?")
			waitEvent(t, conversation, voice.Heard)
			conn.OutputTranscript("second answer.")
			waitEvent(t, conversation, voice.Said)
			conversation.HoldAudio(false)
			assertSavedTexts(t, conversation, []string{"user:first question?", "assistant:first answer.", "user:second question?", "assistant:second answer."})
			closeConversation(t, conversation)
			assertSavedTexts(t, conversation, []string{"user:first question?", "assistant:first answer.", "user:second question?", "assistant:second answer."})
		})
	}
}

func TestTranscriptAfterAudioEndStaysWithItsSpeech(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, late string
		hold               bool
	}{
		{"late suffix", "The answer ", "finishes late.", false},
		{"entire transcript late", "", "The answer finishes late.", false},
		{"hold after audio end", "The answer ", "finishes late.", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conversation, conn, _, _ := open(t)
			defer closeConversation(t, conversation)
			conn.InputTranscript("question?")
			waitEvent(t, conversation, voice.Heard)
			conn.OutputTranscript(tc.prefix)
			conn.OutputAudio([]int16{1000, 1000})
			started := waitEvent(t, conversation, voice.SpeechStarted)
			if tc.prefix != "" {
				waitEvent(t, conversation, voice.Said)
			}
			ended := waitEvent(t, conversation, voice.SpeechEnded)
			if tc.hold {
				conversation.HoldAudio(true)
			}
			conn.OutputTranscript(tc.late)
			said := waitEvent(t, conversation, voice.Said)
			if said.Text != tc.late || said.Speech != started.Speech || ended.Speech != started.Speech {
				t.Fatalf("late Said = %+v, start/end = %d/%d", said, started.Speech, ended.Speech)
			}
			assertSavedTexts(t, conversation, []string{"user:question?", "assistant:The answer finishes late."})
			conn.InputTranscript("next question?")
			waitEvent(t, conversation, voice.Heard)
			conversation.HoldAudio(false)
			conn.OutputTranscript("Next answer.")
			conn.OutputAudio([]int16{2000, 2000})
			next := waitEvent(t, conversation, voice.SpeechStarted)
			nextSaid := waitEvent(t, conversation, voice.Said)
			if next.Speech == started.Speech || nextSaid.Speech != next.Speech || nextSaid.Text != "Next answer." {
				t.Fatalf("next speech inherited the late transcript: %+v, %+v", next, nextSaid)
			}
			waitEvent(t, conversation, voice.SpeechEnded)
			closeConversation(t, conversation)
			assertSavedTexts(t, conversation, []string{"user:question?", "assistant:The answer finishes late.", "user:next question?", "assistant:Next answer."})
		})
	}
}

func assertSavedTexts(t *testing.T, conversation voice.Conversation, want []string) {
	t.Helper()
	var got []string
	for _, turn := range conversation.Saved() {
		got = append(got, turn.Role+":"+turn.Text)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Saved = %q, want %q", got, want)
	}
}

func TestRejectedStartReturnsTheCodeAndClosesWithoutAudio(t *testing.T) {
	assertRejectedStart(t, func(conn *gptlivetest.Conn) { conn.Error("invalid_backend_model") }, "invalid_backend_model")
}

func TestSessionClosedBeforeStartedFailsOpenPromptly(t *testing.T) {
	assertRejectedStart(t, func(conn *gptlivetest.Conn) { conn.SessionClosed() }, "conversation closed")
}

func assertRejectedStart(t *testing.T, reject func(*gptlivetest.Conn), wantError string) {
	t.Helper()
	fixture := newFixture(t)
	v, err := gptlive.New(gptlive.Config{URL: fixture.server.URL(), BackendModel: "backend", Token: func(context.Context) (string, error) { return "access-token", nil }})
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

func TestReopenedConversationsUseDistinctSpeechOwners(t *testing.T) {
	fixture := newFixture(t)
	first, firstConn, _ := openWithStart(t, fixture, &voice.Start{Out: fixture.output})
	firstConn.OutputAudio([]int16{1000, 1000})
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
