package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// rawRecorder is a recorder that makes the session's raw recording at its
// start, then fails the start if failStart, as the real recorder does when
// it cannot write the preroll it opens the recording with
// (audio.Recorder.StartSession): the raw file stays on disk either way.
type rawRecorder struct {
	recordingAt
	failStart bool
}

func (r *rawRecorder) StartSession(id string) error {
	if err := os.WriteFile(filepath.Join(r.dir, id+".pcm"), make([]byte, 3200), 0o600); err != nil {
		return err
	}
	if r.failStart {
		return errors.New("flush preroll buffer: synthetic: no space left on device")
	}
	return nil
}

func (r *rawRecorder) StartTestSession(id string) error { return r.StartSession(id) }

// TestAStartThatFailedTwiceLeavesNoMeetingAJoinListensTo fails if a session
// whose start failed is offered to a join
// (storage.SQLiteStore.FirstSessionNotEndedBy) after the next start: the
// recorder's start failed after it left a raw recording on disk, and the
// store refused the discard of the session (session.Manager.startSession),
// so the session is still active when the app next starts. A join waits in
// the store across a restart (storage.JoinedAgent), so one made before that
// start and still waiting would listen to a session that never recorded,
// end at once with no line, and miss the meeting it waits for. The control:
// a session whose recording started, which the app stopped inside before it
// stored a line, with its raw recording on disk, is still ended as a meeting
// and offered to that join; its recording, saved by the kept recordings
// pass and refined, gives it lines.
func TestAStartThatFailedTwiceLeavesNoMeetingAJoinListensTo(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failStart bool
		want      string
	}{
		{name: "its start failed and its discard was refused", failStart: true, want: storage.SessionDiscarded},
		{name: "the app stopped inside it before its first line", want: storage.SessionEnded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runParallel(t)
			store := openKeptStore(t)
			audioDir := t.TempDir()
			joinedAt := time.Now().UTC().Add(-time.Minute)
			if _, err := store.DB().Exec(`CREATE TRIGGER refuse_discard BEFORE UPDATE OF status ON sessions WHEN NEW.status = 'discarded'
				BEGIN SELECT RAISE(ABORT, 'synthetic: the store refuses the discard'); END`); err != nil {
				t.Fatal(err)
			}
			manager := session.NewManager(store, &rawRecorder{recordingAt: recordingAt{dir: audioDir}, failStart: tc.failStart}, nil, nil, session.NewDetector(time.Hour), 0)
			if id, err := manager.ManualStartSession(t.Context(), ""); (err == nil) == tc.failStart {
				t.Fatalf("control: the start returned %q, %v; want it to fail %t", id, err, tc.failStart)
			}
			var id, status string
			if err := store.DB().QueryRow(`SELECT id, status FROM sessions`).Scan(&id, &status); err != nil {
				t.Fatal(err)
			}
			if status != storage.SessionActive {
				t.Fatalf("control: the session is %q when the app stops, want active", status)
			}
			if _, err := os.Stat(filepath.Join(audioDir, id+".pcm")); err != nil {
				t.Fatalf("control: the start left no raw recording: %v", err)
			}

			// The next start, with a store that writes again.
			if _, err := store.DB().Exec(`DROP TRIGGER refuse_discard`); err != nil {
				t.Fatal(err)
			}
			recoverStaleSessions(store, &config.Config{AudioDir: audioDir})
			sess, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			if sess.Status != tc.want {
				t.Errorf("the next start retired the session as %q; want %q", sess.Status, tc.want)
			}
			offered, found, err := store.FirstSessionNotEndedBy(joinedAt, "")
			if err != nil {
				t.Fatal(err)
			}
			if want := tc.want == storage.SessionEnded; found != want || (found && offered.ID != id) {
				t.Errorf("after the next start a join made before the start listens to %q (found %t); want the session offered %t", offered.ID, found, want)
			}
		})
	}
}
