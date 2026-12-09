package main

import (
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestARecoveredSessionsHeldResultsAreCleared fails if a session the
// start-up recovery (recoverStaleSessions, as main runs it) ends keeps a
// result held: it would be announced in a later meeting.
func TestARecoveredSessionsHeldResultsAreCleared(t *testing.T) {
	runParallel(t)
	store := voiceStore(t)
	at := time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC)
	if err := store.CreateSession("recovered", at); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.AddVoiceItem(storage.VoiceItem{SessionID: "recovered", At: at, Kind: "reply", Name: "agent-7", Text: "The tap is merged.", EventID: "event-1", Held: true}); err != nil {
		t.Fatal(err)
	}
	held := func() bool {
		items, err := store.VoiceItems("recovered")
		if err != nil {
			t.Fatal(err)
		}
		return len(items) == 1 && items[0].Held
	}
	if !held() {
		t.Fatal("control: the active session's reply is not held before the recovery")
	}
	if ids := recoverStaleSessions(store, &config.Config{AudioDir: t.TempDir()}); !slices.Equal(ids, []string{"recovered"}) {
		t.Fatalf("control: the recovery ended %v, want [recovered]", ids)
	}
	if held() {
		t.Error("the recovered session's reply is still held")
	}
}
