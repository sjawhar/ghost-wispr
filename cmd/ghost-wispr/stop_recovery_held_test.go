package main

import (
	"context"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// The real shutdown closes voice before forcing the recorder session to end:
// the end still reaches the closed loop through the session manager's stream
// of meeting facts, which the stop waits for, and clears its held results.
func TestShutdownClearsHeldAfterTheVoiceLoopCloses(t *testing.T) {
	runParallel(t)
	store := openResumeStore(t, t.TempDir()+"/voice.db")
	manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0)
	loop := voice.NewLoop(&voice.LoopConfig{Recorder: store})
	var link voiceLink
	link.set(loop)
	wireVoiceMeetingFacts(manager, &link)()
	id, err := manager.ManualStartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	_, inserted, err := store.AddVoiceItem(storage.VoiceItem{SessionID: id, At: time.Now(), Kind: "reply", Text: "held", Held: true})
	if err != nil || !inserted {
		t.Fatalf("store held reply: inserted=%v, %v", inserted, err)
	}
	loop.Close()
	if err := manager.ForceEndSession(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := manager.StopBackground(context.Background()); err != nil {
		t.Fatal(err)
	}
	items, err := store.VoiceItems(id)
	if err != nil || len(items) != 1 || items[0].Held {
		t.Fatalf("record after shutdown = %+v, %v; want one unheld reply", items, err)
	}
}
