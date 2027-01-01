package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestAFailedRefinementStillAsksForARetryAfterARestart fails if a
// refinement that failed, and that only a person's Retry runs now, has no
// warning on /api/status after the app restarts. The warning is read from
// the session's row on each request (refinementWarnings), so the restart
// keeps it. A refinement whose automatic retry a stop cut off (exhausted)
// warns with that reason. The controls: a completed refinement, one the
// start retries on its own (pending), a merged and a discarded session and a
// test session, all failed but the completed one, have no warning; and a
// refinement of the warned session that publishes clears its warning, and
// only its.
func TestAFailedRefinementStillAsksForARetryAfterARestart(t *testing.T) {
	runParallel(t)
	db := openTestStore(t, filepath.Join(t.TempDir(), "restart.db"))
	dir := t.TempDir()
	started := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	rows := []struct {
		name, status, resume, sessionStatus string
		test                                bool
	}{
		{name: "failed", status: storage.RefinementFailed},
		{name: "completed", status: storage.RefinementCompleted},
		{name: "retried on its own", status: storage.RefinementFailed, resume: "pending"},
		{name: "retry cut off", status: storage.RefinementFailed, resume: "exhausted"},
		{name: "merged", status: storage.RefinementFailed, sessionStatus: storage.SessionMerged},
		{name: "discarded", status: storage.RefinementFailed, sessionStatus: storage.SessionDiscarded},
		{name: "test session", status: storage.RefinementFailed, test: true},
	}
	ids := make([]string, len(rows))
	for i, row := range rows {
		at := started.Add(time.Duration(i) * time.Hour)
		ids[i] = at.Format("20060102150405")
		audio := filepath.Join(dir, ids[i]+".mp3")
		if err := os.WriteFile(audio, []byte("recorded audio"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateSession(ids[i], at); err != nil {
			t.Fatal(err)
		}
		if err := db.EndSession(ids[i], at.Add(time.Minute), audio, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := db.DB().Exec(`UPDATE sessions SET refinement_status = ?, refinement_resume = ?, refinement_resume_generation = deletion_generation WHERE id = ?`, row.status, row.resume, ids[i]); err != nil {
			t.Fatal(err)
		}
		if row.sessionStatus != "" {
			if _, err := db.DB().Exec(`UPDATE sessions SET status = ? WHERE id = ?`, row.sessionStatus, ids[i]); err != nil {
				t.Fatal(err)
			}
		}
		if row.test {
			if _, err := db.DB().Exec(`UPDATE sessions SET test_session = 1 WHERE id = ?`, ids[i]); err != nil {
				t.Fatal(err)
			}
		}
	}

	// The restart: the start's recovery, a new registry, GET /api/status.
	recoverAtStart(db)
	status := apiStatusWarnings(newWarningsRegistry(), newRefusedCuts(db), func() string { return dir })
	failed := "Session " + ids[0] + " is not refined: its refinement failed. Press Retry refinement."
	cutOff := "Session " + ids[3] + " is not refined: its automatic retry was cut off. Press Retry refinement."
	if got, want := status(), []string{failed, cutOff}; !slices.Equal(got, want) {
		t.Fatalf("after the restart GET /api/status warns %q; want %q, the failed refinement and the one whose automatic retry was cut off, which only a Retry runs", got, want)
	}

	// A refinement of that session that publishes clears it.
	manager := session.NewManager(db, nil, nil, nil, session.NewDetector(time.Hour), 0)
	manager.SetBatchTranscriber(oneLineTranscriber(supersededLine))
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	sess, err := db.GetSession(ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.RefineSession(context.Background(), ids[0], sess.AudioPath, sess.StartedAt); err != nil {
		t.Fatal(err)
	}
	if sess, err = db.GetSession(ids[0]); err != nil || sess.RefinementStatus != storage.RefinementCompleted {
		t.Fatalf("control: the refinement is %q (%v); want completed", sess.RefinementStatus, err)
	}
	if got, want := status(), []string{cutOff}; !slices.Equal(got, want) {
		t.Errorf("after session %s was refined GET /api/status warns %q; want %q", ids[0], got, want)
	}
}
