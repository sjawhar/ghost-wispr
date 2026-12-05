package envoy

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestATestSessionIsNeverAnnounced fails if the publisher sends Envoy a test
// session's session_started or session_ended (storage's CreateTestSession),
// whoever asks it to, or reports the store's refusal as a failed publish;
// the ordinary session beside it is sent, the check's control. It breaks if
// publishSession goes on past the refused enqueue, or treats it as an error.
func TestATestSessionIsNeverAnnounced(t *testing.T) {
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	defer func() { _ = store.Close() }()
	started := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	const ordinary, test = "20261204100000", "20261204100100"
	if err := store.CreateSession(ordinary, started); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := store.CreateTestSession(test, started); err != nil {
		t.Fatalf("CreateTestSession: %v", err)
	}
	listener := newHubListener(t)
	publisher := testPublisher(t, listener, store)

	ctx := context.Background()
	for _, publish := range []func(context.Context, string) error{publisher.PublishSessionStarted, publisher.PublishSessionEnded} {
		if err := publish(ctx, test); err != nil {
			t.Errorf("publish an event of the test session: %v, want nothing sent and no error", err)
		}
	}
	if got := len(listener.requests()); got != 0 {
		t.Fatalf("the hub got %d publishes of the test session, want none", got)
	}

	if err := publisher.PublishSessionStarted(ctx, ordinary); err != nil {
		t.Fatalf("publish the ordinary session's start: %v", err)
	}
	if got := len(listener.requests()); got != 1 {
		t.Fatalf("the hub got %d publishes of the ordinary session's start, want 1", got)
	}
}
