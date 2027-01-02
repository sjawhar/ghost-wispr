package main

import (
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/session"
)

// countingManager is the session manager, counting the results it reads.
type countingManager struct {
	*session.Manager
	messages atomic.Int32
}

func (m *countingManager) MessageKeptOn(stream session.LiveStream, mr *api.MessageResponse, carry any) (*api.MessageResponse, error) {
	m.messages.Add(1)
	return m.Manager.MessageKeptOn(stream, mr, carry)
}

func deepgramResult(t *testing.T, raw string) *api.MessageResponse {
	t.Helper()
	var mr api.MessageResponse
	if err := json.Unmarshal([]byte(raw), &mr); err != nil {
		t.Fatal(err)
	}
	return &mr
}

// TestTheVoiceReadsOnlyWhatTheTranscriptKeeps fails if the voice reads a
// result, or the words of one, that the session manager's transcript drops as
// coming from before the latest pause: a late result from before a pause must
// never wake the voice after the resume. The manager keeps, of each result,
// only the words after the floor the resume raised (10 s into the live
// stream), and drops a result from before it whole.
func TestTheVoiceReadsOnlyWhatTheTranscriptKeeps(t *testing.T) {
	heard := &heardTranscripts{}
	manager := &countingManager{Manager: voiceThroughAManager(t, heard)}
	manager.SetLiveStream(steadyStream{captured: 10 * time.Second})
	manager.PauseCapture()
	manager.ResumeCapture()
	cb := transcriptCallback{manager: manager, voice: heard, stamp: func() (int, bool) { return 1, true }}

	late := deepgramResult(t, `{"is_final":true,"speech_final":true,"channel":{"alternatives":[{"transcript":"Wispr, what is happening?","words":[
		{"word":"wispr","punctuated_word":"Wispr,","start":7.0,"end":7.3},
		{"word":"what","punctuated_word":"what","start":7.4,"end":7.6},
		{"word":"is","punctuated_word":"is","start":7.6,"end":7.7},
		{"word":"happening","punctuated_word":"happening?","start":7.7,"end":8.1}]}]}}`)
	if err := cb.Message(late); err != nil {
		t.Fatal(err)
	}
	straddling := deepgramResult(t, `{"is_final":true,"channel":{"alternatives":[{"transcript":"Wispr, stop. Wispr, hello","words":[
		{"word":"wispr","punctuated_word":"Wispr,","start":9.0,"end":9.3},
		{"word":"stop","punctuated_word":"stop.","start":9.4,"end":9.6},
		{"word":"wispr","punctuated_word":"Wispr,","start":10.2,"end":10.5},
		{"word":"hello","punctuated_word":"hello","start":10.6,"end":10.9}]}]}}`)
	if err := cb.Message(straddling); err != nil {
		t.Fatal(err)
	}
	// Every fact appended before the barrier has reached the voice once it
	// runs.
	reached := make(chan struct{})
	manager.Barrier(func() { close(reached) })
	select {
	case <-reached:
	case <-time.After(testWait):
		t.Fatal("the stream of meeting facts did not reach the barrier")
	}

	heard.mu.Lock()
	defer heard.mu.Unlock()
	if n := manager.messages.Load(); n != 2 {
		t.Fatalf("the manager read %d results, want 2", n)
	}
	if len(heard.got) != 1 {
		t.Fatalf("the voice read %d results, want 1: the late result from before the pause must not reach it", len(heard.got))
	}
	got := heard.got[0]
	if got.Text != "Wispr, hello" || len(got.Words) != 2 || got.Words[0].Start != 10.2 {
		t.Fatalf("the voice read %q with %d words, want only the kept \"Wispr, hello\"", got.Text, len(got.Words))
	}
}
