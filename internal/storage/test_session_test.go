package storage

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// testSessionPair makes two sessions ended the same way, with words and a
// recording, their session_ended event queued as the manager's end queues it:
// ordinary, a session as any meeting makes it, and test, a test session
// (CreateTestSession). Each check below takes both, so the ordinary one is
// the check's control: a pass that took neither, or a query that broke, does
// not pass it.
func testSessionPair(t *testing.T, store *SQLiteStore) (ordinary, test string) {
	t.Helper()
	ordinary, test = "20261204100000", "20261204100100"
	started := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	for id, create := range map[string]func(string, time.Time) error{ordinary: store.CreateSession, test: store.CreateTestSession} {
		if err := create(id, started); err != nil {
			t.Fatalf("create session %s: %v", id, err)
		}
		if err := store.AppendSegment(id, transcribe.Segment{Text: "the words of " + id, Timestamp: started}); err != nil {
			t.Fatalf("append a segment to %s: %v", id, err)
		}
		if err := store.EndSession(id, started.Add(time.Minute), "/audio/"+id+".mp3", "session_ended"); err != nil {
			t.Fatalf("end session %s: %v", id, err)
		}
	}
	return ordinary, test
}

// expectOrdinaryOnly fails unless ids, a pass's sessions, hold ordinary and
// not test.
func expectOrdinaryOnly(t *testing.T, pass string, ids []string, ordinary, test string) {
	t.Helper()
	if !slices.Contains(ids, ordinary) {
		t.Errorf("%s: %v lacks the ordinary session %s: the check reads nothing", pass, ids, ordinary)
	}
	if slices.Contains(ids, test) {
		t.Errorf("%s: %v holds the test session %s", pass, ids, test)
	}
}

func setColumns(t *testing.T, store *SQLiteStore, set string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if _, err := store.DB().Exec(`UPDATE sessions SET `+set+` WHERE id = ?`, id); err != nil {
			t.Fatalf("set %s on %s: %v", set, id, err)
		}
	}
}

// TestATestSessionIsLeftOutOfEveryPassThatSendsItsWordsOffTheUnit fails if a
// test session is taken by any pass that would send its words or recording
// off the unit, while the ordinary session beside it is: the summary
// backfill and its claims, the summary's read of the transcript, the
// recovery of an interrupted summary, a refinement's claim, the Drive sweeps,
// claim and recovery, the Envoy lifecycle queue (a session's end, a stale
// session's recovered end, and the publisher's enqueue) and summary_ready
// sweep, the embedding backfill, and a merge. It breaks if any one of those
// queries or claims loses its test_session condition.
func TestATestSessionIsLeftOutOfEveryPassThatSendsItsWordsOffTheUnit(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	ordinary, test := testSessionPair(t, store)

	if got, err := store.TestSession(test); err != nil || !got {
		t.Fatalf("TestSession(%s) = %t, %v; want true", test, got, err)
	}
	if got, err := store.TestSession(ordinary); err != nil || got {
		t.Fatalf("TestSession(%s) = %t, %v; want false", ordinary, got, err)
	}

	// Envoy: the end queued session_ended for the ordinary session alone, and
	// the publisher's own enqueue refuses the test session.
	events, err := store.PendingEnvoyLifecycleEvents()
	if err != nil {
		t.Fatalf("PendingEnvoyLifecycleEvents: %v", err)
	}
	var queued []string
	for _, event := range events {
		queued = append(queued, event.SessionID)
	}
	expectOrdinaryOnly(t, "the session_ended events EndSession queued", queued, ordinary, test)
	if err := store.EnqueueEnvoyLifecycleEvent("session_started", test); !errors.Is(err, ErrTestSession) {
		t.Errorf("EnqueueEnvoyLifecycleEvent of the test session = %v, want ErrTestSession", err)
	}
	if err := store.EnqueueEnvoyLifecycleEvent("session_started", ordinary); err != nil {
		t.Errorf("EnqueueEnvoyLifecycleEvent of the ordinary session: %v", err)
	}

	// The summary: the backfill's list and claim, the transcript every
	// summary reads (CanonicalizeForSummaryAt), and the one a preset's test
	// reads (CanonicalizeForSummary).
	ids, err := store.GetSessionsForBackfill()
	if err != nil {
		t.Fatalf("GetSessionsForBackfill: %v", err)
	}
	expectOrdinaryOnly(t, "GetSessionsForBackfill", ids, ordinary, test)
	if _, err := store.StartBackfillSummary(test); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("StartBackfillSummary of the test session = %v, want sql.ErrNoRows", err)
	}
	if _, _, _, err := store.CanonicalizeForSummary(test); !errors.Is(err, ErrTestSession) {
		t.Errorf("CanonicalizeForSummary of the test session = %v, want ErrTestSession", err)
	}
	if _, _, _, err := store.CanonicalizeForSummaryAt(test); !errors.Is(err, ErrTestSession) {
		t.Errorf("CanonicalizeForSummaryAt of the test session = %v, want ErrTestSession", err)
	}
	if _, labeled, _, err := store.CanonicalizeForSummary(ordinary); err != nil || !strings.Contains(labeled, "the words of "+ordinary) {
		t.Errorf("CanonicalizeForSummary of the ordinary session = %q, %v; want its words", labeled, err)
	}

	// A refinement's claim, which every refinement makes before it sends the
	// recording to the batch transcriber.
	if _, claimed, err := store.ClaimRefinement(test, "/audio/"+test+".mp3"); err != nil || claimed {
		t.Errorf("ClaimRefinement of the test session = %t, %v; want refused", claimed, err)
	}
	if _, claimed, err := store.ClaimRefinement(ordinary, "/audio/"+ordinary+".mp3"); err != nil || !claimed {
		t.Errorf("ClaimRefinement of the ordinary session = %t, %v; want claimed", claimed, err)
	}

	// Drive: the sweep, the scheduled retries, the claim every sync makes.
	if ids, err = store.GetSessionsNeedingSync(); err != nil {
		t.Fatalf("GetSessionsNeedingSync: %v", err)
	}
	expectOrdinaryOnly(t, "GetSessionsNeedingSync", ids, ordinary, test)
	setColumns(t, store, `sync_state = '`+SyncStateRetryScheduled+`'`, ordinary, test)
	scheduled, err := store.GetSessionsBySyncState(SyncStateRetryScheduled)
	if err != nil {
		t.Fatalf("GetSessionsBySyncState: %v", err)
	}
	ids = nil
	for i := range scheduled {
		ids = append(ids, scheduled[i].ID)
	}
	expectOrdinaryOnly(t, "GetSessionsBySyncState", ids, ordinary, test)
	at := time.Date(2026, 12, 4, 11, 0, 0, 0, time.UTC)
	if _, claimed, err := store.ClaimSync(test, SyncStateRetryScheduled, "sync-test", at); !errors.Is(err, ErrTestSession) || claimed {
		t.Errorf("ClaimSync of the test session = %t, %v; want refused with ErrTestSession", claimed, err)
	}
	if _, claimed, err := store.ClaimSync(ordinary, SyncStateRetryScheduled, "sync-ordinary", at); err != nil || !claimed {
		t.Errorf("ClaimSync of the ordinary session = %t, %v; want claimed", claimed, err)
	}
	setColumns(t, store, `sync_state = '`+SyncStateSyncing+`'`, test)
	if ids, err = store.RecoverInterruptedSyncs(3, at); err != nil {
		t.Fatalf("RecoverInterruptedSyncs: %v", err)
	}
	expectOrdinaryOnly(t, "RecoverInterruptedSyncs", ids, ordinary, test)

	// The summary a stop cut off, made pending again for the backlog.
	setColumns(t, store, `summary_status = '`+SummaryRunning+`'`, ordinary, test)
	if ids, err = store.RecoverInterruptedSummaries(); err != nil {
		t.Fatalf("RecoverInterruptedSummaries: %v", err)
	}
	expectOrdinaryOnly(t, "RecoverInterruptedSummaries", ids, ordinary, test)

	// Envoy's summary_ready sweep, and the embedding backfill, which sends
	// the transcript to the embedding model.
	setColumns(t, store, `summary_status = '`+SummaryCompleted+`', summary = 'a summary', canonical_transcript = 'the words'`, ordinary, test)
	if ids, err = store.GetSessionsNeedingEnvoyPublish(); err != nil {
		t.Fatalf("GetSessionsNeedingEnvoyPublish: %v", err)
	}
	expectOrdinaryOnly(t, "GetSessionsNeedingEnvoyPublish", ids, ordinary, test)
	if ids, err = store.GetSessionsWithoutEmbeddings(); err != nil {
		t.Fatalf("GetSessionsWithoutEmbeddings: %v", err)
	}
	expectOrdinaryOnly(t, "GetSessionsWithoutEmbeddings", ids, ordinary, test)

	// A merge would make the test session's words part of a session that is
	// summarized and synced.
	err = store.MergeSessions("20261204100000-merged", []string{ordinary, test}, at.Add(-time.Hour), at)
	if !errors.Is(err, ErrMergeSourceUnavailable) || !strings.Contains(err.Error(), test) {
		t.Errorf("MergeSessions with the test session = %v, want a refusal naming %s", err, test)
	}
}

// TestARecoveredTestSessionQueuesNoEnvoyEvent fails if the start's recovery
// of a test session the app stopped inside queues its session_ended for
// Envoy, as it does for the ordinary session beside it (the control).
func TestARecoveredTestSessionQueuesNoEnvoyEvent(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	started := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	const ordinary, test = "20261204120000", "20261204120100"
	if err := store.CreateSession(ordinary, started); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateTestSession(test, started); err != nil {
		t.Fatal(err)
	}
	ended, err := store.RecoverStaleSessions(t.TempDir(), "session_ended")
	if err != nil {
		t.Fatalf("RecoverStaleSessions: %v", err)
	}
	if !slices.Contains(ended, ordinary) || !slices.Contains(ended, test) {
		t.Fatalf("RecoverStaleSessions ended %v, want both sessions", ended)
	}
	events, err := store.PendingEnvoyLifecycleEvents()
	if err != nil {
		t.Fatalf("PendingEnvoyLifecycleEvents: %v", err)
	}
	var queued []string
	for _, event := range events {
		queued = append(queued, event.SessionID)
	}
	expectOrdinaryOnly(t, "the session_ended events RecoverStaleSessions queued", queued, ordinary, test)
}

// TestATestSessionIsDeletedAsAnyOther fails if a test session, which its
// acceptance step deletes, cannot be deleted.
func TestATestSessionIsDeletedAsAnyOther(t *testing.T) {
	runParallel(t)
	store := newTestSQLiteStore(t)
	_, test := testSessionPair(t, store)
	if _, err := store.DeleteSession(test, t.TempDir()); err != nil {
		t.Fatalf("DeleteSession of the test session: %v", err)
	}
	if _, err := store.TestSession(test); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("TestSession after the delete = %v, want sql.ErrNoRows", err)
	}
}
