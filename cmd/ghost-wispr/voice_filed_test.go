package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestTheVoiceHearsWhichSessionAFinalsWordsAreFiledIn fails if the transcript
// callback hands a final to the voice without the session the session
// manager files its words in (session.Manager.MessageKeptOn): the meeting's
// own while it takes words, and none ("", the next meeting) for words heard
// while the meeting's end seals it, which the next meeting takes. Without it
// the voice keeps the next meeting's first words under the old meeting, whose
// end drops them.
func TestTheVoiceHearsWhichSessionAFinalsWordsAreFiledIn(t *testing.T) {
	runParallel(t)
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	heard := &heardTranscripts{}
	callback := transcriptCallback{manager: manager, voice: heard, stamp: func() (int, bool) { return 1, true }}
	id, err := manager.ManualStartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	final := func(text string) string {
		return `{"type":"Results","is_final":true,"speech_final":true,"channel":{"alternatives":[{"transcript":"` + text +
			`","words":[{"word":"x","punctuated_word":"` + text + `","start":1.0,"end":1.5}]}]}}`
	}
	if err := callback.Message(deepgramResult(t, final("During."))); err != nil {
		t.Fatal(err)
	}
	manager.SetBeforeSessionEndHook(func(string) {
		if err := callback.Message(deepgramResult(t, final("Sealed."))); err != nil {
			t.Error(err)
		}
	})
	if err := manager.ForceEndSession(context.Background()); err != nil {
		t.Fatal(err)
	}
	heard.mu.Lock()
	got := heard.got
	heard.mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("the voice heard %d results, want 2: %+v", len(got), got)
	}
	if !got[0].Filed || got[0].FiledIn != id {
		t.Errorf("the final heard during the meeting reached the voice filed %v in %q, want filed in the meeting %s", got[0].Filed, got[0].FiledIn, id)
	}
	if !got[1].Filed || got[1].FiledIn != "" {
		t.Errorf("the final heard while the meeting's end sealed it reached the voice filed %v in %q, want filed in the next meeting (\"\")", got[1].Filed, got[1].FiledIn)
	}
}
