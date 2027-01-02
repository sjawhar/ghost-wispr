package session

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/storage/storagetest"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// pendingUnmarked runs the query for the state no refinement may be left in
// on a unit with batch transcription on: an ended session with a recording,
// not a test session, whose refinement is pending, not running, and not
// marked for the next start (refinement_resume empty). No start runs such a
// refinement, and the page offers no Retry for a pending one. It returns the
// ids it finds; every test of a write that can fail between a session's end
// and its refinement's claim runs it after the fault.
func pendingUnmarked(t *testing.T, store *storage.SQLiteStore) []string {
	t.Helper()
	rows, err := store.DB().Query(`SELECT id FROM sessions
		WHERE status = ? AND test_session = 0 AND audio_path != ''
			AND refinement_status = ? AND refinement_resume = ''
		ORDER BY id`, storage.SessionEnded, storage.RefinementPending)
	if err != nil {
		t.Fatalf("the query for a refinement pending, not running and not marked: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("the query for a refinement pending, not running and not marked: %v", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("the query for a refinement pending, not running and not marked: %v", err)
	}
	return ids
}

// expectNonePendingUnmarked fails the test if the query finds a refinement
// pending, not running and not marked (pendingUnmarked).
func expectNonePendingUnmarked(t *testing.T, store *storage.SQLiteStore, after string) {
	t.Helper()
	if got := pendingUnmarked(t, store); len(got) != 0 {
		t.Errorf("after %s the refinement of %v is pending, not running and not marked: no start runs it, and the page offers no Retry", after, got)
	}
}

// owedAtNextStart runs the next start's recovery (RecoverStaleRefinements) on
// store, and reports the refinement's status after it, and whether the start
// owes session id's refinement one automatic retry.
func owedAtNextStart(t *testing.T, store *storage.SQLiteStore, id string) (status string, owed bool) {
	t.Helper()
	if err := store.RecoverStaleRefinements(); err != nil {
		t.Fatalf("RecoverStaleRefinements: %v", err)
	}
	pending, _, err := store.RefinementResumes()
	if err != nil {
		t.Fatalf("RefinementResumes: %v", err)
	}
	session, err := store.GetSession(id)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	return session.RefinementStatus, slices.Contains(pending, id)
}

// writeFaultStore is a SQLite store whose session ends, refinement starts
// (StartRefinement, the one statement that takes an attempt's number and
// writes its mark), records of a failed refinement (FailRefinement) and
// refinement claims fail while their counts last, with the store still open,
// as on a database that errors once (a full disk, an I/O error). It counts
// the starts, the claims and the failure records.
type writeFaultStore struct {
	*storage.SQLiteStore
	endFailures, markFailures, claimFailures, failedFailures atomic.Int32
	marks, claims, faileds                                   atomic.Int32
}

func (s *writeFaultStore) FailRefinement(claim storage.RefinementClaim, reason string) (storage.SummaryClaim, bool, error) {
	s.faileds.Add(1)
	if s.failedFailures.Add(-1) >= 0 {
		return storage.SummaryClaim{}, false, errors.New("synthetic failure of the write that records the refinement failed")
	}
	return s.SQLiteStore.FailRefinement(claim, reason)
}

func (s *writeFaultStore) EndSession(id string, endedAt time.Time, audioPath, queueEvent string, opts ...storage.EndOption) error {
	if s.endFailures.Add(-1) >= 0 {
		return errors.New("synthetic failure of the end's write")
	}
	return s.SQLiteStore.EndSession(id, endedAt, audioPath, queueEvent, opts...)
}

func (s *writeFaultStore) StartRefinement(id string, opts ...storage.EndOption) (storage.RefinementClaim, error) {
	s.marks.Add(1)
	if s.markFailures.Add(-1) >= 0 {
		return storage.RefinementClaim{}, errors.New("synthetic failure of the start's write")
	}
	return s.SQLiteStore.StartRefinement(id, opts...)
}

func (s *writeFaultStore) ClaimRefinement(claim storage.RefinementClaim, audioPath string) (storage.RefinementClaim, bool, error) {
	s.claims.Add(1)
	if s.claimFailures.Add(-1) >= 0 {
		return storage.RefinementClaim{}, false, errors.New("synthetic failure of the claim's write")
	}
	return s.SQLiteStore.ClaimRefinement(claim, audioPath)
}

// openStore opens a new SQLite store in a test directory, closed when the
// test ends.
func openStore(t *testing.T, name string) *storage.SQLiteStore {
	t.Helper()
	return openStoreAt(t, filepath.Join(t.TempDir(), name))
}

// endedWithRecording stores session id, ended with a saved recording and
// its refinement pending, as one RefineSession refines, and returns the
// recording's path. Its live lines hold no words. opts are the end's
// options: with storage.OwesRefinement the end is one a unit with batch
// transcription on makes, and its own write marks the refinement it owes.
func endedWithRecording(t *testing.T, store *storage.SQLiteStore, id string, opts ...storage.EndOption) string {
	t.Helper()
	return endedWithWords(t, store, id, "", opts...)
}

// endedWithWords is endedWithRecording for a session whose live line holds
// words; none when words is empty.
func endedWithWords(t *testing.T, store *storage.SQLiteStore, id, words string, opts ...storage.EndOption) string {
	t.Helper()
	audio := filepath.Join(t.TempDir(), id+".mp3")
	if err := os.WriteFile(audio, []byte("recorded audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	started := time.Date(2026, 11, 20, 8, 1, 31, 0, time.UTC)
	if err := store.CreateSession(id, started); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if words != "" {
		if err := store.AppendSegment(id, transcribe.Segment{Text: words, StartTime: 0, EndTime: 1, Timestamp: started}); err != nil {
			t.Fatalf("AppendSegment: %v", err)
		}
	}
	if err := store.EndSession(id, started.Add(time.Minute), audio, "", opts...); err != nil {
		t.Fatalf("EndSession: %v", err)
	}
	return audio
}

// TestAnEndTheStopRefusedIsOwedThoughItsFirstWriteFailed fails if a session
// whose end's write failed once, and whose retried end the stop then refused
// the refinement of, is not owed the next start's automatic retry. The mark
// that the end owes a refinement is written in the end's own write
// (storage.OwesRefinement): a write that fails writes neither, and the retry
// writes both. Every refinement start fails here (StartRefinement, which
// writes the attempt's own mark): an end that marked its refinement only in
// its start would leave it pending, not running and not marked.
func TestAnEndTheStopRefusedIsOwedThoughItsFirstWriteFailed(t *testing.T) {
	runParallel(t)
	db := openStore(t, "refused.db")
	store := &writeFaultStore{SQLiteStore: db}
	store.endFailures.Store(1)
	store.markFailures.Store(1 << 20)
	manager := NewManager(store, &recorderMock{recordingPath: filepath.Join(t.TempDir(), "meeting.mp3")}, nil, nil, NewDetector(time.Hour), 0)
	manager.SetBatchTranscriber(batchTranscriberMock{transcript: "the refined line", model: "model"})
	manager.SetSessionSealedHook(func(string) error { return nil })
	id, err := manager.ManualStartSession(context.Background(), "")
	if err != nil {
		t.Fatalf("start session: %v", err)
	}
	if err := manager.StopBackground(context.Background()); err != nil {
		t.Fatalf("stop the background work: %v", err)
	}
	if err := manager.ForceEndSession(context.Background()); err == nil {
		t.Fatal("control: the end whose write failed reported no error")
	}
	expectNonePendingUnmarked(t, db, "the end's failed write")
	if err := manager.ForceEndSession(context.Background()); err != nil {
		t.Fatalf("the retried end: %v", err)
	}
	expectNonePendingUnmarked(t, db, "the retried end, whose refinement the stop refused,")
	if status, owed := owedAtNextStart(t, db, id); !owed || status != storage.RefinementFailed {
		t.Fatalf("after the next start's recovery the refinement is %q, owed a retry %t; want %q and owed", status, owed, storage.RefinementFailed)
	}
}

// crashChildEnv names the variable that makes
// TestACrashBetweenTheEndsWriteAndTheClaimLeavesTheRefinementOwed run as the
// child process that exits; its value is the store's path.
const crashChildEnv = "GHOST_WISPR_REFINEMENT_CRASH_STORE"

// crashAtClaimExit is the exit code of that child at the refinement's claim.
const crashAtClaimExit = 23

// TestACrashBetweenTheEndsWriteAndTheClaimLeavesTheRefinementOwed fails if
// a process that exits after a meeting's end committed and before its
// refinement's claim leaves the refinement pending, not running and not
// marked: no start would run it. A child process ends a meeting with batch
// transcription on and exits where the refinement claims its recording; the
// next start must owe it one automatic retry.
func TestACrashBetweenTheEndsWriteAndTheClaimLeavesTheRefinementOwed(t *testing.T) {
	runParallel(t)
	if path := os.Getenv(crashChildEnv); path != "" {
		endThenExitAtTheClaim(t, path)
		return
	}
	path := filepath.Join(t.TempDir(), "crash.db")
	child := exec.Command(os.Args[0], "-test.run=^TestACrashBetweenTheEndsWriteAndTheClaimLeavesTheRefinementOwed$")
	child.Env = append(os.Environ(), crashChildEnv+"="+path)
	out, err := child.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != crashAtClaimExit {
		t.Fatalf("control: the child ended with %v, want exit %d at the refinement's claim; its output:\n%s", err, crashAtClaimExit, out)
	}
	db := openStoreAt(t, path)
	var id string
	if err := db.DB().QueryRow(`SELECT id FROM sessions`).Scan(&id); err != nil {
		t.Fatalf("read the session the child ended: %v", err)
	}
	expectNonePendingUnmarked(t, db, "the exit at the claim")
	if status, owed := owedAtNextStart(t, db, id); !owed || status != storage.RefinementFailed {
		t.Fatalf("after the next start's recovery the refinement is %q, owed a retry %t; want %q and owed", status, owed, storage.RefinementFailed)
	}
}

// openStoreAt opens the SQLite store at path, closed when the test ends.
func openStoreAt(t *testing.T, path string) *storage.SQLiteStore {
	t.Helper()
	store, err := storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// exitAtClaim exits the process where the refinement claims its recording.
type exitAtClaim struct{ *storage.SQLiteStore }

func (*exitAtClaim) ClaimRefinement(storage.RefinementClaim, string) (storage.RefinementClaim, bool, error) {
	os.Exit(crashAtClaimExit)
	return storage.RefinementClaim{}, false, nil
}

// endThenExitAtTheClaim is the child: it ends a meeting on the store at path,
// with batch transcription on, and exits at the refinement's claim.
func endThenExitAtTheClaim(t *testing.T, path string) {
	db, err := storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	manager := NewManager(&exitAtClaim{db}, &recorderMock{recordingPath: filepath.Join(filepath.Dir(path), "meeting.mp3")}, nil, nil, NewDetector(time.Hour), 0)
	manager.SetBatchTranscriber(batchTranscriberMock{transcript: "the refined line", model: "model"})
	manager.SetSessionSealedHook(func(string) error { return nil })
	if _, err := manager.ManualStartSession(context.Background(), ""); err != nil {
		t.Fatalf("start session: %v", err)
	}
	if err := manager.ForceEndSession(context.Background()); err != nil {
		t.Fatalf("end session: %v", err)
	}
	time.Sleep(30 * time.Second)
	t.Fatal("the refinement never claimed its recording")
}

// TestAClaimThatFailsLeavesTheRefinementOwed fails if a refinement whose
// claim fails, with the store open, is left pending, running, or marked
// with nothing to end the mark, at a meeting's end or in RefineSession,
// whether it waited for the sealed hook first or not. Its row-level form
// (R9 N3): the attempt's start holds the row, so a claim refused by a store
// error is the attempt's failure, which its one commit records
// (FailRefinement) with the claim's error as its reason; the page then
// offers a Retry for it, and the next start owes no automatic retry for a
// failure that is recorded. RefineSession returns ErrRefinementFailed.
func TestAClaimThatFailsLeavesTheRefinementOwed(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name  string
		later bool // RefineSession, not the end's refinement
		waits bool // the sealed hook reports the lines unsealed once
	}{
		{name: "end waits", waits: true},
		{name: "end sealed at once"},
		{name: "later refinement waits", later: true, waits: true},
		{name: "later refinement sealed at once", later: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openStore(t, "claim.db")
			store := &writeFaultStore{SQLiteStore: db}
			store.claimFailures.Store(1)
			manager := NewManager(store, &recorderMock{recordingPath: filepath.Join(t.TempDir(), "meeting.mp3")}, nil, nil, NewDetector(time.Hour), 0)
			t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
			manager.SetBatchTranscriber(batchTranscriberMock{transcript: "the refined line", model: "model"})
			var calls atomic.Int32
			manager.SetSessionSealedHook(func(string) error {
				if tc.waits && calls.Add(1) == 1 {
					return errors.New("the last ranges could not be fixed")
				}
				return nil
			})
			var id string
			if tc.later {
				id = "20261120080131"
				audio := endedWithRecording(t, db, id)
				if err := manager.RefineSession(context.Background(), id, audio, time.Time{}); !errors.Is(err, ErrRefinementFailed) || !strings.Contains(err.Error(), "synthetic failure of the claim's write") {
					t.Fatalf("RefineSession = %v; want ErrRefinementFailed with the claim's error", err)
				}
			} else {
				var err error
				if id, err = manager.ManualStartSession(context.Background(), ""); err != nil {
					t.Fatalf("start session: %v", err)
				}
				if err := manager.ForceEndSession(context.Background()); err != nil {
					t.Fatalf("end session: %v", err)
				}
				deadline := time.Now().Add(30 * time.Second)
				for store.faileds.Load() == 0 {
					if time.Now().After(deadline) {
						t.Fatalf("control: the end's refinement recorded no failure (claims %d)", store.claims.Load())
					}
					time.Sleep(10 * time.Millisecond)
				}
				if err := manager.StopBackground(context.Background()); err != nil {
					t.Fatalf("stop the background work: %v", err)
				}
			}
			if got := store.claims.Load(); got != 1 {
				t.Fatalf("control: the refinement claimed %d times, want once, the claim that failed", got)
			}
			var row string
			if err := db.DB().QueryRow(`SELECT refinement_status || '|' || refinement_resume || '|' || refinement_error FROM sessions WHERE id = ?`, id).Scan(&row); err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(row, storage.RefinementFailed+"||") || !strings.Contains(row, "synthetic failure of the claim's write") {
				t.Errorf("after the failed claim the refinement reads %q; want failed, no mark, and the claim's error as its reason", row)
			}
			expectNonePendingUnmarked(t, db, "the failed claim")
			if status, owed := owedAtNextStart(t, db, id); owed || status != storage.RefinementFailed {
				t.Fatalf("after the next start's recovery the refinement is %q, owed a retry %t; want %q, its failure recorded, and no automatic retry", status, owed, storage.RefinementFailed)
			}
		})
	}
}

// TestARefinementWhoseMarkCannotBeWrittenWritesNothing fails if RefineSession,
// whose start cannot be written (storage's StartRefinement, the one statement
// that takes the attempt's number and writes its mark), changes the
// session's row, does not return the start's error, or calls the sealed hook
// or runs the refinement. Its row-level form: the mark was a write of its
// own, after which the attempt recorded the refinement failed so the page
// offered a Retry; it is now part of the start, and a start that fails holds
// nothing, so it writes nothing (R9: a failed start supersedes nothing) and
// the press gets the error (the Retry route answers with it, D2). A session
// with an earlier deletion, whose generation is not 0 and whose refinement
// had completed, keeps its row too.
func TestARefinementWhoseMarkCannotBeWrittenWritesNothing(t *testing.T) {
	runParallel(t)
	for _, deleted := range []bool{false, true} {
		name := "pending"
		if deleted {
			name = "after an earlier deletion"
		}
		t.Run(name, func(t *testing.T) {
			const id = "20261112100000"
			var db *storage.SQLiteStore
			var recording string
			started := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
			if deleted {
				db, recording, started = deletedTextSession(t, id, "audio")
				if generation, err := db.DeletionGeneration(id); err != nil || generation == 0 {
					t.Fatalf("control: the session's transcript generation is %d (%v), want one an earlier deletion moved", generation, err)
				}
			} else {
				db = openStore(t, "pending.db")
				recording = endedWithRecording(t, db, id)
			}
			store := &writeFaultStore{SQLiteStore: db}
			store.markFailures.Store(1 << 20)
			hub := &hubMock{}
			manager := NewManager(store, nil, nil, hub, NewDetector(time.Hour), 0)
			t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
			transcriber := &recordingTranscriber{results: map[string]transcribe.BatchResult{recording: deletedTextWords()}}
			manager.SetBatchTranscriber(transcriber)
			var hookCalls atomic.Int32
			manager.SetSessionSealedHook(func(string) error { hookCalls.Add(1); return nil })
			row := func() string {
				var got string
				if err := db.DB().QueryRow(`SELECT refinement_status || '|' || refinement_attempt || '|' || refinement_resume || '|' || refinement_error || '|' || summary_status || '|' || summary_attempt FROM sessions WHERE id = ?`, id).Scan(&got); err != nil {
					t.Fatal(err)
				}
				return got
			}
			before := row()
			err := manager.RefineSession(context.Background(), id, recording, started)
			if err == nil || !strings.Contains(err.Error(), "synthetic failure of the start's write") {
				t.Errorf("RefineSession returned %v, want the start's error", err)
			}
			if after := row(); after != before {
				t.Errorf("the failed start changed the row: %q -> %q", before, after)
			}
			if store.marks.Load() == 0 {
				t.Error("control: RefineSession never started the refinement")
			}
			if got := store.faileds.Load(); got != 0 {
				t.Errorf("the attempt whose start failed recorded a failure %d times; it holds nothing to record", got)
			}
			if got := hookCalls.Load(); got != 0 {
				t.Errorf("the sealed hook ran %d times for a refinement whose start failed", got)
			}
			if len(transcriber.asked) != 0 {
				t.Errorf("the refinement ran on %v while its start failed", transcriber.asked)
			}
			hub.mu.Lock()
			components := slices.Clone(hub.componentStatuses)
			hub.mu.Unlock()
			if len(components) != 0 {
				t.Errorf("the page was told %+v for a start that changed nothing", components)
			}
		})
	}
}

// TestAMergeLeavesTheRefinementItMakesPendingOwed fails if the write that
// gives a merged session the sources' recordings leaves its refinement
// pending, not running and not marked. The app claims that refinement after
// the merge's write commits (cmd/ghost-wispr, onSessionMerged), so a stop
// between the two leaves it with nothing to run it. An ordinary shutdown is
// enough: that work runs inside Manager.Run, which admits none once
// StopBackground has run, and the stop calls StopBackground before it waits
// for the retries (cmd/ghost-wispr, stopRecovery.stop). The next start's
// recovery lists no merely pending refinement
// (storage.SQLiteStore.RecoverStaleRefinements), and the page offers no
// Retry for one (web/src/components/SessionCard.svelte). The merge's own
// write must mark it, as an end that owes a refinement does
// (storage.OwesRefinement).
func TestAMergeLeavesTheRefinementItMakesPendingOwed(t *testing.T) {
	runParallel(t)
	store := openStore(t, "merged.db")
	const merged = "20261120090000"
	sources := []string{"20261120080131", "20261120081500"}
	for _, id := range sources {
		endedWithRecording(t, store, id, storage.OwesRefinement)
	}
	expectNonePendingUnmarked(t, store, "the ends that owe the sources' refinements")

	started := time.Date(2026, 11, 20, 8, 1, 31, 0, time.UTC)
	if err := store.MergeSessions(merged, sources, started, started.Add(time.Hour), storage.OwesRefinement); err != nil {
		t.Fatalf("MergeSessions: %v", err)
	}

	expectNonePendingUnmarked(t, store, "the merge")
	if status, owed := owedAtNextStart(t, store, merged); !owed || status != storage.RefinementFailed {
		t.Fatalf("after the next start's recovery the merged session's refinement is %q, owed a retry %t; want %q and owed", status, owed, storage.RefinementFailed)
	}
}

// TestAKeptRecordingLeavesTheRefinementItMakesPendingOwed fails if the write
// that gives a session which ended with no recording the one saved from its
// kept raw recording (storage.SQLiteStore.RecordKeptRecording) leaves its
// refinement pending, not running and not marked. The refinement was
// no_audio, which keeps its own Retry; pending and unmarked it has none, and
// no start runs it. The app starts what an end starts after it saves a
// recording once that write commits (cmd/ghost-wispr, keptRecordings.adopt
// and keptRecordings.save), so a stop between the two leaves the refinement
// with nothing to run it: an ordinary shutdown is enough, since that work
// runs inside Manager.Run, which admits none once StopBackground has run.
func TestAKeptRecordingLeavesTheRefinementItMakesPendingOwed(t *testing.T) {
	runParallel(t)
	store := openStore(t, "kept.db")
	const id = "20261120081500"
	started := time.Date(2026, 11, 20, 8, 15, 0, 0, time.UTC)
	if err := store.CreateSession(id, started); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	// The end saved no recording, so nothing could refine the session.
	if err := store.EndSession(id, started.Add(time.Minute), "", "", storage.OwesRefinement); err != nil {
		t.Fatalf("EndSession: %v", err)
	}
	audio := filepath.Join(t.TempDir(), id+".mp3")
	if err := os.WriteFile(audio, []byte("recorded audio"), 0o600); err != nil {
		t.Fatal(err)
	}

	claim, recorded, err := store.RecordKeptRecording(id, audio, nil, storage.OwesRefinement)
	if err != nil || !recorded || claim == nil {
		t.Fatalf("RecordKeptRecording = claim %v, %t, %v; want the recording recorded and its refinement started", claim, recorded, err)
	}

	expectNonePendingUnmarked(t, store, "the recording kept for a session that ended without one")
	if status, owed := owedAtNextStart(t, store, id); !owed || status != storage.RefinementFailed {
		t.Fatalf("after the next start's recovery the refinement is %q, owed a retry %t; want %q and owed", status, owed, storage.RefinementFailed)
	}
}

// TestAWriteOwesARefinementOnlyWhenTheUnitRefinesRecordings fails if a write
// that leaves a session's refinement pending owes it to the next start on a
// unit that refines no recording, or owes it nothing on a unit that does.
// It is TestAnEndOwesTheNextStartARefinementOnlyWhenItHasOne's rule (an
// ordinary end of a unit with no batch transcriber leaves its refinement
// pending for good, and the start must not make it failed with a Retry that
// cannot run) for the two other writes that leave one pending: a merge and
// the recording kept for a session that ended without one. Only the caller
// knows whether this unit refines a recording
// (Manager.RefinesRecordings), so only the caller can say whether the
// refinement is owed (storage.OwesRefinement): the merge route reads it
// (server.ControlHooks.RefinesRecordings) and so does the kept recordings
// pass (cmd/ghost-wispr, keptRecordings.owed). It breaks if either write
// marks what the caller did not ask it to, or leaves unmarked a refinement
// the caller owes.
func TestAWriteOwesARefinementOnlyWhenTheUnitRefinesRecordings(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name    string
		refines bool   // the unit refines a recording it keeps
		status  string // the refinement's status after the next start's recovery
	}{
		{name: "the unit refines recordings", refines: true, status: storage.RefinementFailed},
		{name: "no batch transcription", status: storage.RefinementPending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opts []storage.EndOption
			if tc.refines {
				opts = append(opts, storage.OwesRefinement)
			}
			store := openStore(t, "refines.db")
			const merged = "20261120090000"
			sources := []string{"20261120080131", "20261120081500"}
			for _, id := range sources {
				endedWithRecording(t, store, id, opts...)
			}
			started := time.Date(2026, 11, 20, 8, 1, 31, 0, time.UTC)
			if err := store.MergeSessions(merged, sources, started, started.Add(time.Hour), opts...); err != nil {
				t.Fatalf("MergeSessions: %v", err)
			}

			const kept = "20261120083000"
			keptStart := time.Date(2026, 11, 20, 8, 30, 0, 0, time.UTC)
			if err := store.CreateSession(kept, keptStart); err != nil {
				t.Fatalf("CreateSession: %v", err)
			}
			if err := store.EndSession(kept, keptStart.Add(time.Minute), "", "", opts...); err != nil {
				t.Fatalf("EndSession: %v", err)
			}
			audio := filepath.Join(t.TempDir(), kept+".mp3")
			if err := os.WriteFile(audio, []byte("recorded audio"), 0o600); err != nil {
				t.Fatal(err)
			}
			if claim, recorded, err := store.RecordKeptRecording(kept, audio, nil, opts...); err != nil || !recorded || (claim != nil) != tc.refines {
				t.Fatalf("RecordKeptRecording = claim %v, %t, %v; want the recording recorded, and its refinement started %t", claim, recorded, err, tc.refines)
			}

			var unmarked []string
			if !tc.refines {
				// A unit that refines nothing leaves both refinements
				// pending and unmarked: nothing is owed, and the next
				// start must leave them as they are.
				unmarked = []string{kept, merged}
			}
			if got := pendingUnmarked(t, store); !slices.Equal(got, unmarked) {
				t.Errorf("after the merge and the recording kept on a unit that refines recordings %t, the query for a refinement pending, not running and not marked returns %v; want %v", tc.refines, got, unmarked)
			}
			for _, id := range []string{merged, kept} {
				status, owed := owedAtNextStart(t, store, id)
				if status != tc.status || owed != tc.refines {
					t.Errorf("after the next start's recovery the refinement of %s is %q, owed a retry %t; want %q, owed %t", id, status, owed, tc.status, tc.refines)
				}
			}
		})
	}
}

// TestARestoreForARetryLeavesTheRefinementItMakesPendingOwed fails if the
// write that gives a session the recordings restored for a retry of its
// refinement (storage.SQLiteStore.RestoreAudioForRefinement) leaves that
// refinement pending, not running and not marked. A Retry starts its
// attempt (storage's StartRefinement, which marks the session held), then
// restores the recordings this unit lacks under the attempt's claim, then
// refines (cmd/ghost-wispr, retryRefinement): a stop between the restore's
// write and the refinement's claim must leave the attempt's mark, so the
// next start owes the refinement a retry, where failed, which the restore
// replaced, offered a Retry.
func TestARestoreForARetryLeavesTheRefinementItMakesPendingOwed(t *testing.T) {
	runParallel(t)
	store := openStore(t, "restored.db")
	const id = "20261120080131"
	recording := endedWithRecording(t, store, id, storage.OwesRefinement)
	storagetest.FailRefinement(t, store, id, "the transcription failed")
	restored := filepath.Join(filepath.Dir(recording), id+"-restored.mp3")
	if err := os.WriteFile(restored, []byte("recorded audio"), 0o600); err != nil {
		t.Fatal(err)
	}

	// The Retry's start, then its restore: Drive's copies come back under
	// their own names.
	claim, err := store.StartRefinement(id, storage.OwesRefinement)
	if err != nil {
		t.Fatalf("the Retry's start: %v", err)
	}
	ok, err := store.RestoreAudioForRefinement(claim, recording, restored)
	if err != nil || !ok {
		t.Fatalf("RestoreAudioForRefinement = %t, %v; want the recordings recorded", ok, err)
	}

	expectNonePendingUnmarked(t, store, "the recordings restored for a Retry")
	if status, owed := owedAtNextStart(t, store, id); !owed || status != storage.RefinementFailed {
		t.Fatalf("after the next start's recovery the refinement is %q, owed a retry %t; want %q and owed", status, owed, storage.RefinementFailed)
	}
}

// TestTheStartTakesTheRetryItOwesAfterARetrysRestore fails if the start
// throws away the automatic retry it owes a refinement whose recording a
// person's Retry restored before a stop. The sequence: an end owes the
// refinement (storage.OwesRefinement); a stop leaves it owed one automatic
// retry (RecoverStaleRefinements, refinement_resume pending); the person's
// Retry starts its attempt (StartRefinement, which replaces the owed mark
// with its own, seal_wait) and restores the recording
// (RestoreAudioForRefinement), which makes the refinement pending again;
// the process ends before the Retry's claim. The next start owes the
// refinement one automatic retry again, for the Retry the stop cut off, and
// must run it: the start of the owed retry (ClaimRefinementResume) takes
// only a failed or no_audio refinement, and the mark is the only sign the
// refinement is owed: dropped, the refinement is pending, not running and
// not marked, which no start runs and the page offers no Retry for.
func TestTheStartTakesTheRetryItOwesAfterARetrysRestore(t *testing.T) {
	runParallel(t)
	store := openStore(t, "retry-restore.db")
	const id = "20261120080131"
	recording := endedWithRecording(t, store, id, storage.OwesRefinement)
	if status, owed := owedAtNextStart(t, store, id); !owed || status != storage.RefinementFailed {
		t.Fatalf("control: after the stop the refinement is %q, owed a retry %t; want %q and owed", status, owed, storage.RefinementFailed)
	}
	restored := filepath.Join(filepath.Dir(recording), id+"-restored.mp3")
	if err := os.WriteFile(restored, []byte("recorded audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	press, err := store.StartRefinement(id, storage.OwesRefinement)
	if err != nil {
		t.Fatalf("the Retry's start: %v", err)
	}
	ok, err := store.RestoreAudioForRefinement(press, recording, restored)
	if err != nil || !ok {
		t.Fatalf("the Retry's restore: restored=%t, %v", ok, err)
	}
	expectNonePendingUnmarked(t, store, "the restore of a session the start owes a retry")

	// The next start: its recovery, the retries it owes, and the claim.
	if err := store.RecoverStaleRefinements(); err != nil {
		t.Fatalf("RecoverStaleRefinements: %v", err)
	}
	owed, _, err := store.RefinementResumes()
	if err != nil {
		t.Fatalf("RefinementResumes: %v", err)
	}
	_, claimed, err := store.ClaimRefinementResume(id)
	if err != nil {
		t.Fatalf("ClaimRefinementResume: %v", err)
	}
	session, err := store.GetSession(id)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if !claimed {
		t.Errorf("after the restore and the start's claim: claimed=%t, refinement %q, the start owes %v, the invariant query returns %v",
			claimed, session.RefinementStatus, owed, pendingUnmarked(t, store))
	}
	expectNonePendingUnmarked(t, store, "the start's claim of the retry it owed")
}

// TestTheEndOfARetryKeepsTheMarkOfAPressThatOvertookIt fails if the record
// that the start's automatic retry ended (storage.SQLiteStore.
// FinishRefinementResume) throws away the mark of a person's Retry that
// overtook it. The sequence: an end owes the refinement
// (storage.OwesRefinement); a stop leaves the next start owing one automatic
// retry; the start takes it (ClaimRefinementResume, refinement_resume
// attempted); a person's Retry starts its own attempt (StartRefinement),
// which takes a newer attempt number and replaces the mark with its own
// (seal_wait), and restores the recording (RestoreAudioForRefinement), which
// makes the refinement pending; the Retry's refinement never claims the
// restored recording; and the start then records its retry finished under
// the retry's claim (cmd/ghost-wispr, resumeStoppedRefinements). That write
// changes only a session the retry still holds: the press holds this one,
// so its mark stays, and the refinement is never pending, not running and
// not marked, which no start runs and the page offers no Retry for. The
// next start owes the press's refinement, which a stop cut off before its
// claim, one automatic retry, as it owes any other.
func TestTheEndOfARetryKeepsTheMarkOfAPressThatOvertookIt(t *testing.T) {
	runParallel(t)
	store := openStore(t, "retry-end.db")
	const id = "20261120080131"
	recording := endedWithRecording(t, store, id, storage.OwesRefinement)
	if status, owed := owedAtNextStart(t, store, id); !owed || status != storage.RefinementFailed {
		t.Fatalf("control: after the stop the refinement is %q, owed a retry %t; want %q and owed", status, owed, storage.RefinementFailed)
	}
	retry, claimed, err := store.ClaimRefinementResume(id)
	if err != nil || !claimed {
		t.Fatalf("the start's claim of the retry it owed = %t, %v; want claimed", claimed, err)
	}
	restored := filepath.Join(filepath.Dir(recording), id+"-restored.mp3")
	if err := os.WriteFile(restored, []byte("recorded audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The person's Retry starts and restores the recording, and its
	// refinement does not claim it: a stop, or a failure before the claim.
	press, err := store.StartRefinement(id, storage.OwesRefinement)
	if err != nil {
		t.Fatalf("the Retry's start: %v", err)
	}
	ok, err := store.RestoreAudioForRefinement(press, recording, restored)
	if err != nil || !ok {
		t.Fatalf("the Retry's restore: restored=%t, %v", ok, err)
	}
	expectNonePendingUnmarked(t, store, "the restore made during the retry")

	if err := store.FinishRefinementResume(retry); err != nil {
		t.Fatalf("FinishRefinementResume: %v", err)
	}

	var resume string
	if err := store.DB().QueryRow(`SELECT refinement_resume FROM sessions WHERE id = ?`, id).Scan(&resume); err != nil {
		t.Fatalf("read refinement_resume: %v", err)
	}
	if resume != "seal_wait" {
		t.Errorf("after the end of the automatic retry the press's mark is %q; want seal_wait, the press's own", resume)
	}
	expectNonePendingUnmarked(t, store, "the end of the start's automatic retry")
	status, owed := owedAtNextStart(t, store, id)
	if !owed || status != storage.RefinementFailed {
		t.Fatalf("after the next start's recovery the refinement is %q, owed a retry %t; want %q, owed one retry for the press a stop cut off", status, owed, storage.RefinementFailed)
	}
}

// TestTheEndOfARetryClearsTheRecordOfARefinementThatRan fails if the record
// of the start's automatic retry outlives a retry whose refinement ran: the
// control in the other direction for the end of the retry
// (storage.SQLiteStore.FinishRefinementResume, and the retry's publication,
// storage.SQLiteStore.PublishRefinement). A record left on a refinement
// that completed makes the next start read the retry as one a stop cut off,
// and tell a person it was lost (RecoverStaleRefinements, exhausted), for a
// refinement that is done.
func TestTheEndOfARetryClearsTheRecordOfARefinementThatRan(t *testing.T) {
	runParallel(t)
	store := openStore(t, "retry-ran.db")
	const id = "20261120080131"
	recording := endedWithRecording(t, store, id, storage.OwesRefinement)
	if status, owed := owedAtNextStart(t, store, id); !owed || status != storage.RefinementFailed {
		t.Fatalf("control: after the stop the refinement is %q, owed a retry %t; want %q and owed", status, owed, storage.RefinementFailed)
	}
	retry, claimed, err := store.ClaimRefinementResume(id)
	if err != nil || !claimed {
		t.Fatalf("the start's claim of the retry it owed = %t, %v; want claimed", claimed, err)
	}

	// The retry runs the refinement, which completes.
	retry, taken, err := store.ClaimRefinement(retry, recording)
	if err != nil || !taken {
		t.Fatalf("ClaimRefinement = %t, %v; want claimed", taken, err)
	}
	if _, _, err := store.PublishRefinement(retry, "the refined line", "model", nil, nil); err != nil {
		t.Fatalf("record the refinement completed: %v", err)
	}
	if err := store.FinishRefinementResume(retry); err != nil {
		t.Fatalf("FinishRefinementResume: %v", err)
	}

	var resume string
	if err := store.DB().QueryRow(`SELECT refinement_resume FROM sessions WHERE id = ?`, id).Scan(&resume); err != nil {
		t.Fatalf("read refinement_resume: %v", err)
	}
	if resume != "" {
		t.Errorf("after the end of a retry whose refinement completed the record is %q; want it cleared", resume)
	}
	status, owed := owedAtNextStart(t, store, id)
	if owed || status != storage.RefinementCompleted {
		t.Errorf("after the next start's recovery the refinement is %q, owed a retry %t; want %q and nothing owed", status, owed, storage.RefinementCompleted)
	}
	_, exhausted, err := store.RefinementResumes()
	if err != nil {
		t.Fatalf("RefinementResumes: %v", err)
	}
	if len(exhausted) != 0 {
		t.Errorf("after the next start the retry of a refinement that completed reads as one a stop cut off: %v", exhausted)
	}
}
