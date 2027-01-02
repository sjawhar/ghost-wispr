package storage

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/recording"
)

// TestASessionWhoseRecordingNeverStartedIsDiscardedWhateverIsOnDisk fails if
// the start (RecoverStaleSessions) ends, as a meeting, a session created with
// RecordingToStart whose recording never started, when it has no line: the
// session manager's start whose recorder failed and whose discard the store
// refused leaves that row, and a raw or saved file named for it is one that
// start left or found. Ended, it is a meeting a join is bound to
// (FirstSessionNotEndedBy) that never recorded. The controls: the same
// session once its recording started (RecordingStarted, or an end that
// closed its recording, RecordSessionClose), or with a line, and a session
// created without the option, are ended as meetings, and the one whose
// recording started is offered to a join.
func TestASessionWhoseRecordingNeverStartedIsDiscardedWhateverIsOnDisk(t *testing.T) {
	for _, tc := range []struct {
		name string
		// toStart creates the session with RecordingToStart.
		toStart bool
		// started records that its recording started.
		started func(t *testing.T, store *SQLiteStore, id string)
		line    bool
		raw     bool
		saved   bool
		want    string
	}{
		{name: "its recording never started, a raw recording on disk", toStart: true, raw: true, want: SessionDiscarded},
		{name: "its recording never started, a saved recording on disk", toStart: true, saved: true, want: SessionDiscarded},
		{name: "its recording never started, a line", toStart: true, raw: true, line: true, want: SessionEnded},
		{name: "its recording started", toStart: true, raw: true, started: func(t *testing.T, store *SQLiteStore, id string) {
			t.Helper()
			if err := store.RecordingStarted(id); err != nil {
				t.Fatal(err)
			}
		}, want: SessionEnded},
		{name: "an end closed its recording", toStart: true, started: func(t *testing.T, store *SQLiteStore, id string) {
			t.Helper()
			if err := store.RecordSessionClose(id, time.Now().UTC().Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
		}, want: SessionEnded},
		{name: "created without the option", raw: true, want: SessionEnded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runParallel(t)
			store := newTestSQLiteStore(t)
			audioDir := t.TempDir()
			const id = "20261229090000"
			joinedAt := time.Now().UTC().Add(-2 * time.Hour)
			var opts []CreateOption
			if tc.toStart {
				opts = append(opts, RecordingToStart)
			}
			if err := store.CreateSession(id, time.Now().UTC().Add(-time.Hour), opts...); err != nil {
				t.Fatal(err)
			}
			if tc.started != nil {
				tc.started(t, store, id)
			}
			if tc.line {
				withALine(t, store, id)
			}
			if tc.raw {
				if err := os.WriteFile(recording.RawPath(audioDir, id), []byte("raw"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.saved {
				if err := os.WriteFile(filepath.Join(audioDir, id+".mp3"), []byte("saved"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ids, err := store.RecoverStaleSessions(audioDir, "")
			if err != nil {
				t.Fatalf("RecoverStaleSessions: %v", err)
			}
			session, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			if session.Status != tc.want || len(ids) != 1 || ids[0] != id {
				t.Fatalf("the start retired the session as %q, and reported %v; want %q, and the session", session.Status, ids, tc.want)
			}
			offered, found := listensTo(t, store, joinedAt, "")
			if want := tc.want == SessionEnded; found != want || (found && offered.ID != id) {
				t.Errorf("a join made before the session listens to %q (found %t); want the session offered %t", offered.ID, found, want)
			}
		})
	}
}

// TestARowFromBeforeTheMarkIsARecordingThatStarted fails if a session a
// build before recording_started wrote, still active when the app stopped
// inside it, reads after the upgrade as one whose recording never started:
// the next start would discard a meeting that recorded, with its raw
// recording on disk. The column's default, which the migration gives every
// old row, says it started.
func TestARowFromBeforeTheMarkIsARecordingThatStarted(t *testing.T) {
	runParallel(t)
	path, old := oldDatabase(t)
	const id = "20261130100000"
	oldExec(t, old, `INSERT INTO sessions(id, started_at, status) VALUES(?, ?, 'active')`, id, migratedStarted.Format(time.RFC3339Nano))
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatalf("the first start on the database of 78fc89d4: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	var started bool
	if err := store.db.QueryRow(`SELECT recording_started FROM sessions WHERE id = ?`, id).Scan(&started); err != nil {
		t.Fatal(err)
	}
	if !started {
		t.Errorf("the old row reads recording_started 0 after the upgrade; want 1, a recording that started")
	}
	audioDir := t.TempDir()
	if err := os.WriteFile(recording.RawPath(audioDir, id), []byte("raw"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecoverStaleSessions(audioDir, ""); err != nil {
		t.Fatalf("RecoverStaleSessions: %v", err)
	}
	session, err := store.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if session.Status != SessionEnded {
		t.Errorf("the start after the upgrade retired the old active session, with its raw recording on disk, as %q; want %q", session.Status, SessionEnded)
	}
}
