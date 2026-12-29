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

// writeFaultStore is a SQLite store whose session ends, marks of an owed
// refinement and refinement claims fail while their counts last, with the
// store still open, as on a database that errors once (a full disk, an I/O
// error). It counts the marks and the claims.
type writeFaultStore struct {
	*storage.SQLiteStore
	endFailures, markFailures, claimFailures atomic.Int32
	marks, claims                            atomic.Int32
}

func (s *writeFaultStore) EndSession(id string, endedAt time.Time, audioPath, queueEvent string, opts ...storage.EndOption) error {
	if s.endFailures.Add(-1) >= 0 {
		return errors.New("synthetic failure of the end's write")
	}
	return s.SQLiteStore.EndSession(id, endedAt, audioPath, queueEvent, opts...)
}

func (s *writeFaultStore) MarkRefinementSealWait(id string) error {
	s.marks.Add(1)
	if s.markFailures.Add(-1) >= 0 {
		return errors.New("synthetic failure of the mark's write")
	}
	return s.SQLiteStore.MarkRefinementSealWait(id)
}

func (s *writeFaultStore) ClaimRefinement(id, audioPath string) (int, bool, error) {
	s.claims.Add(1)
	if s.claimFailures.Add(-1) >= 0 {
		return 0, false, errors.New("synthetic failure of the claim's write")
	}
	return s.SQLiteStore.ClaimRefinement(id, audioPath)
}

// openStore opens a new SQLite store in a test directory, closed when the
// test ends.
func openStore(t *testing.T, name string) *storage.SQLiteStore {
	t.Helper()
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), name))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// endedWithRecording stores session id, ended with a saved recording and
// its refinement pending, as one RefineSession refines, and returns the
// recording's path.
func endedWithRecording(t *testing.T, store *storage.SQLiteStore, id string) string {
	t.Helper()
	audio := filepath.Join(t.TempDir(), id+".mp3")
	if err := os.WriteFile(audio, []byte("recorded audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	started := time.Date(2026, 11, 20, 8, 1, 31, 0, time.UTC)
	if err := store.CreateSession(id, started); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := store.EndSession(id, started.Add(time.Minute), audio, ""); err != nil {
		t.Fatalf("EndSession: %v", err)
	}
	return audio
}

// TestAnEndTheStopRefusedIsOwedThoughItsFirstWriteFailed fails if a session
// whose end's write failed once, and whose retried end the stop then refused
// the refinement of, is not owed the next start's automatic retry. The mark
// that the end owes a refinement is written in the end's own write
// (storage.OwesRefinement): a write that fails writes neither, and the retry
// writes both. Every later write of the mark fails here: an end that marks
// its refinement in a write of its own leaves it pending, not running and not
// marked.
func TestAnEndTheStopRefusedIsOwedThoughItsFirstWriteFailed(t *testing.T) {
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
	if path := os.Getenv(crashChildEnv); path != "" {
		endThenExitAtTheClaim(t, path)
		return
	}
	path := filepath.Join(t.TempDir(), "crash.db")
	db, err := storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	child := exec.Command(os.Args[0], "-test.run=^TestACrashBetweenTheEndsWriteAndTheClaimLeavesTheRefinementOwed$")
	child.Env = append(os.Environ(), crashChildEnv+"="+path)
	out, err := child.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != crashAtClaimExit {
		t.Fatalf("control: the child ended with %v, want exit %d at the refinement's claim; its output:\n%s", err, crashAtClaimExit, out)
	}
	db = openStoreAt(t, path)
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

func (*exitAtClaim) ClaimRefinement(string, string) (int, bool, error) {
	os.Exit(crashAtClaimExit)
	return 0, false, nil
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
// claim fails, with the store open, is left pending, not running and not
// marked, at a meeting's end or in RefineSession, whether it waited for the
// sealed hook first or not. Only the claim's own write clears the mark
// (storage.SQLiteStore.ClaimRefinement): a mark cleared when the wait ends,
// or never written for a refinement sealed at once, is lost with the claim.
func TestAClaimThatFailsLeavesTheRefinementOwed(t *testing.T) {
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
				if err := manager.RefineSession(context.Background(), id, audio, time.Time{}); err != nil {
					t.Fatalf("RefineSession: %v", err)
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
				for store.claims.Load() == 0 {
					if time.Now().After(deadline) {
						t.Fatal("control: the end's refinement never claimed its recording")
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
			expectNonePendingUnmarked(t, db, "the failed claim")
			if status, owed := owedAtNextStart(t, db, id); !owed || status != storage.RefinementFailed {
				t.Fatalf("after the next start's recovery the refinement is %q, owed a retry %t; want %q and owed", status, owed, storage.RefinementFailed)
			}
		})
	}
}

// TestARefinementWhoseMarkCannotBeWrittenIsFailed fails if RefineSession,
// whose mark that the refinement is owed cannot be written, returns with the
// refinement pending: no start runs it, and the page offers no Retry for a
// pending refinement (web/src/components/SessionCard.svelte). It must record
// the refinement failed, which the page offers Retry for, return the error,
// and neither call the sealed hook nor run the refinement. The failed write
// is fenced by the transcript generation, so a session with an earlier
// deletion, whose generation is not 0, must be failed too; that session's
// refinement had completed, and a refinement that never ran must not keep
// reading completed either.
func TestARefinementWhoseMarkCannotBeWrittenIsFailed(t *testing.T) {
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
			manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0)
			t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
			transcriber := &recordingTranscriber{results: map[string]transcribe.BatchResult{recording: deletedTextWords()}}
			manager.SetBatchTranscriber(transcriber)
			var hookCalls atomic.Int32
			manager.SetSessionSealedHook(func(string) error { hookCalls.Add(1); return nil })
			err := manager.RefineSession(context.Background(), id, recording, started)
			if err == nil || !strings.Contains(err.Error(), "synthetic failure of the mark's write") {
				t.Errorf("RefineSession returned %v, want the mark's error", err)
			}
			session, getErr := db.GetSession(id)
			if getErr != nil {
				t.Fatal(getErr)
			}
			if session.RefinementStatus != storage.RefinementFailed {
				t.Errorf("the refinement is %q, want %q, which the page offers Retry for", session.RefinementStatus, storage.RefinementFailed)
			}
			expectNonePendingUnmarked(t, db, "the failed mark")
			if store.marks.Load() == 0 {
				t.Error("control: RefineSession never wrote the mark")
			}
			if got := hookCalls.Load(); got != 0 {
				t.Errorf("the sealed hook ran %d times for a refinement that could not be marked owed", got)
			}
			if len(transcriber.asked) != 0 {
				t.Errorf("the refinement ran on %v while it could not be marked owed", transcriber.asked)
			}
		})
	}
}
