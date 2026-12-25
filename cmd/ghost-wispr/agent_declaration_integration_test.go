package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
)

func TestNoDispatchOrEnvoyDeclaresLocalFunctionsAndBackendRefusals(t *testing.T) {
	runParallel(t)
	set := voiceFunctions(nil, voiceStore(t), nil, unitState{}, nil)
	server := gptlivetest.NewServer(t)
	v, err := gptlive.New(&gptlive.Config{URL: server.URL(), Model: "gpt-live-1.1", BackendModel: "gpt-5.2", OpenBound: gptlivetest.NoOpenBound, Token: func(context.Context) (string, error) { return "access-token", nil }})
	if err != nil {
		t.Fatal(err)
	}
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return nil, 0, context.Canceled }})
	defer func() { _ = out.Close() }()
	type result struct {
		c   voice.Conversation
		err error
	}
	opened := make(chan result, 1)
	go func() {
		c, err := v.Open(context.Background(), &voice.Start{SessionID: "meeting", Functions: set.Functions(), Audio: make(chan audio.Frame), Out: out})
		opened <- result{c, err}
	}()
	conn := server.Connection(t)
	start := conn.Start(t)
	select {
	case got := <-opened:
		if got.err != nil {
			t.Fatal(got.err)
		}
		defer func() { _ = got.c.Close() }()
	case <-time.After(3 * time.Second):
		t.Fatal("voice did not open")
	}
	instructions := start.Session.Delegation.Responses.Instructions
	for _, text := range []string{"Wispr cannot yet write to Dispatch.", "Wispr cannot yet message an agent."} {
		if !strings.Contains(instructions, text) {
			t.Errorf("backend lacks %q: %s", text, instructions)
		}
	}
	got := map[string]bool{}
	for _, fn := range start.Session.Delegation.Responses.Tools {
		if fn.Type == "function" {
			got[fn.Name] = true
		}
	}
	if len(got) != 3 || !got["transcript"] || !got["past_meetings"] || !got["wispr_state"] {
		t.Fatalf("backend functions = %v", got)
	}
}
