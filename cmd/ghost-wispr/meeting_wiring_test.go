package main

import (
	"context"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// openingVoice is a voice whose Open hands the test its session's context
// and holds until that context ends.
type openingVoice struct{ opened chan context.Context }

func (openingVoice) Engine() string     { return "gptlive" }
func (openingVoice) KeepsSession() bool { return true }
func (v openingVoice) Open(ctx context.Context, _ *voice.Start) (voice.Conversation, error) {
	v.opened <- ctx
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestTheVoiceEndsWithTheRecordersMeeting fails if, with the voice as
// startVoice builds it and the session hooks as main wires them, the
// recorder's end of its meeting leaves the voice's session open.
func TestTheVoiceEndsWithTheRecordersMeeting(t *testing.T) {
	runParallel(t)
	output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return nil, 0, context.Canceled }})
	t.Cleanup(func() { _ = output.Close() })
	opened := make(chan context.Context, 1)
	var link voiceLink
	manager := &sessionHookHolder{}
	wireVoiceSessionHooks(manager, &link)
	if err := startVoice(&voiceDeps{
		output: output, tap: voice.NewTap(), link: &link,
		live:    func() (voice.Voice, error) { return openingVoice{opened: opened}, nil },
		enabled: func() bool { return true }, wakePhrases: []string{"Wispr"},
		session: func() string { return "meeting" },
		mark:    func() (string, uint64) { return "meeting", 1 },
		red:     func() bool { return true }, notify: func(string, string) {},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(link.Close)
	link.OnTranscript(roomResult("Wispr, what is the status of the release?"))
	var session context.Context
	select {
	case session = <-opened:
	case <-time.After(2 * time.Second):
		t.Fatal("control: the wake opened no session of the voice")
	}
	select {
	case <-session.Done():
		t.Fatal("control: the voice's session ended while its meeting records on")
	case <-time.After(200 * time.Millisecond):
	}
	manager.ended("meeting")
	select {
	case <-session.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the voice's session outlived the recorder's end of its meeting")
	}
}
