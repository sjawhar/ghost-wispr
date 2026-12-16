package storage

import (
	"database/sql"
	"strings"
	"testing"
	"time"
)

// TestR7CanonicalizeKeepsTheDeleteOutUntilItWrites holds Canonicalize between
// its read and write, then waits for refined deletion to block on the only
// connection. The transaction must write before the delete can commit;
// otherwise the stale canonical text would land after the delete.
func TestR7CanonicalizeKeepsTheDeleteOutUntilItWrites(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	_, _ = segmentTestSession(t, store, "s")
	revision, segments := publishRefinedSegmentTestSession(t, store, "s", "recording.mp3", "b")

	read := make(chan struct{})
	allowWrite := make(chan struct{})
	type canonicalized struct {
		transcript string
		generation int
		err        error
	}
	canonicalizedResult := make(chan canonicalized, 1)
	go func() {
		transcript, _, generation, err := store.canonicalize("s", false, func() {
			close(read)
			<-allowWrite
		})
		canonicalizedResult <- canonicalized{transcript: transcript, generation: generation, err: err}
	}()
	<-read

	deleteStarted := make(chan struct{})
	deleteDone := make(chan error, 1)
	go func() {
		close(deleteStarted)
		span := DeletedSpan{AudioPath: "recording.mp3", Start: 2, End: 4, SHA256Before: "b", SHA256After: "a"}
		deleteDone <- store.DeleteRefinedSegmentAudio("s", segments[1].ID, revision, &span)
	}()
	<-deleteStarted
	waitForConnectionWait(t, store.DB(), allowWrite)
	close(allowWrite)

	result := <-canonicalizedResult
	if result.err != nil {
		t.Fatalf("canonicalize: %v", result.err)
	}
	if result.generation != 0 || !strings.Contains(result.transcript, "private deletion token") {
		t.Fatalf("canonicalize = (%q, generation %d), want the pre-delete transcript at generation 0", result.transcript, result.generation)
	}
	if err := <-deleteDone; err != nil {
		t.Fatalf("delete segment: %v", err)
	}

	transcript, _, generation, err := store.GetCanonicalTranscriptWithGeneration("s")
	if err != nil {
		t.Fatal(err)
	}
	if generation != 1 || strings.Contains(transcript, "private deletion token") {
		t.Fatalf("canonical transcript=%q at generation %d, want the deleted text absent at generation 1", transcript, generation)
	}
}

func waitForConnectionWait(t *testing.T, db *sql.DB, release chan<- struct{}) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		if db.Stats().WaitCount > 0 {
			return
		}
		select {
		case <-deadline.C:
			close(release)
			t.Fatal("refined deletion did not block on Canonicalize's transaction")
		case <-ticker.C:
		}
	}
}
