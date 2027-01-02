package main

// The round-12 red baseline of outcome ownership in #353 (INFRA-9984): the
// Sol and red-team probes of findings R1-R12 that run in this package. Each
// is red before the change, for the reason its finding states; each control
// passes. Warnings are read only as the text of GET /api/status. The harness
// is outcome_harness_test.go; the calls of APIs the change deletes or changes
// are in outcome_probe_seams_test.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// warningsNaming is the warnings, of GET /api/status's text, that name
// session id.
func warningsNaming(warnings []string, id string) []string {
	var naming []string
	for _, warning := range warnings {
		if strings.Contains(warning, id) {
			naming = append(naming, warning)
		}
	}
	return naming
}

// sol2HeldResumes is a store whose retries' read of the automatic retries
// the start owes (StartRetries) closes read, then waits until release is
// closed.
type sol2HeldResumes struct {
	*storage.SQLiteStore
	read, release chan struct{}
}

func (s *sol2HeldResumes) StartRetries() []string {
	retries := s.SQLiteStore.StartRetries()
	close(s.read)
	<-s.release
	return retries
}

// R2. A refinement whose automatic retry a stop cut off is exhausted, and
// warns. The start reads the exhausted retries; /api/status is read while
// the session warns; a Retry then succeeds before the start acts on what it
// read. The session is refined, so /api/status must not tell of it, neither
// before the start acts nor after: a warning list kept from a read made
// while the session warned (the start's, or the page's first) would. The
// control is the exhausted session with no Retry, which still warns.
func TestSol2ExhaustedWarningCannotLandAfterSuccessfulRetry(t *testing.T) {
	runParallel(t)
	exhausted := func(t *testing.T) *supersededRefinement {
		t.Helper()
		s := newRefinedSession(t, func(db *storage.SQLiteStore) session.Store { return db })
		if _, err := s.db.DB().Exec(`UPDATE sessions SET refinement_status = ?, refinement_resume = 'exhausted', refinement_resume_generation = deletion_generation WHERE id = ?`, storage.RefinementFailed, s.id); err != nil {
			t.Fatal(err)
		}
		return s
	}
	t.Run("control-a-really-exhausted-session-still-warns", func(t *testing.T) {
		s := exhausted(t)
		w := newWarningsRegistry()
		recovery := probeRecoverAtStart(s.db, w)
		probeRetryAtStart(context.Background(), recovery, w, func(context.Context, string) error {
			t.Error("an exhausted refinement must not be retried")
			return nil
		})
		recovery.retries.Wait()
		got := probeStatusWarnings(s.db, w)
		t.Logf("exhausted, after the start: /api/status=%q", got)
		if len(warningsNaming(got, s.id)) == 0 {
			t.Error("the exhausted session does not warn on /api/status")
		}
	})
	t.Run("after-a-successful-retry", func(t *testing.T) {
		s := exhausted(t)
		w := newWarningsRegistry()
		probeWireRefinementWarnings(s.manager, w)
		store := &sol2HeldResumes{SQLiteStore: s.db, read: make(chan struct{}), release: make(chan struct{})}
		recovery := probeRecoverAtStart(store, w)
		probeRetryAtStart(context.Background(), recovery, w, func(context.Context, string) error { return errors.New("unexpected retry") })
		released := false
		release := func() {
			if !released {
				released = true
				close(store.release)
			}
			recovery.retries.Wait()
		}
		t.Cleanup(release)
		rtEntered(t, "the start's read of the retries it owes", store.read)
		warned := probeStatusWarnings(s.db, w)
		t.Logf("exhausted, before the Retry: /api/status=%q", warned)
		if len(warningsNaming(warned, s.id)) == 0 {
			t.Fatalf("control: before the Retry the exhausted session does not warn on /api/status=%q", warned)
		}
		if err := s.manager.RefineSession(context.Background(), s.id, s.audio, s.started); err != nil {
			t.Fatal(err)
		}
		if got := probeStatusWarnings(s.db, w); len(got) != 0 {
			t.Errorf("FAULT: after the successful Retry, before the start acts on its read, /api/status=%q", got)
		}
		release()
		status, text := s.refinement(t)
		got := probeStatusWarnings(s.db, w)
		t.Logf("completed retry=%s %q; /api/status after the start's read is used=%q", status, text, got)
		if status != storage.RefinementCompleted {
			t.Fatal("control: not completed")
		}
		if len(warningsNaming(got, s.id)) != 0 {
			t.Error("startup's exhausted snapshot restored a stale Retry warning after success")
		}
	})
}

// R3. A person's Retry of a session whose recording disk pressure took fails
// in its restore from Drive. Its warning is on /api/status; it must still be
// there after a restart, while the refinement is still not done.
func TestSol2RestoreFailureRetryWarningSurvivesRestart(t *testing.T) {
	runParallel(t)
	s := newRefinedSession(t, func(db *storage.SQLiteStore) session.Store { return db })
	if _, err := s.db.DB().Exec(`UPDATE sessions SET audio_removed_at = ?, gdrive_folder_id = 'drive-folder', sync_status = ?, refinement_status = ? WHERE id = ?`, "2026-11-20T09:00:00Z", storage.SyncSynced, storage.RefinementNoAudio, s.id); err != nil {
		t.Fatal(err)
	}
	w := newWarningsRegistry()
	r := probeRetryRunner(s.db, func() string { return s.dir }, func(context.Context, storage.Session) (deletionRecordingSet, error) {
		return deletionRecordingSet{}, errors.New("Drive temporarily unavailable; press Retry refinement")
	}, s.manager.RefineSession, w)
	r.background = s.manager
	if err := r.checkRefinementRecording(context.Background(), s.id); err != nil {
		t.Fatalf("control: route refuses: %v", err)
	}
	if err := r.retryRefinement(context.Background(), s.id); err == nil {
		t.Fatal("control: restore succeeded")
	}
	before := probeStatusWarnings(s.db, w)
	if len(warningsNaming(before, s.id)) != 1 {
		t.Fatalf("control: no failure warning: %q", before)
	}
	row, err := s.db.GetSession(s.id)
	if err != nil {
		t.Fatal(err)
	}
	restarted := newWarningsRegistry()
	probeRecoverAtStart(s.db, restarted)
	after := probeStatusWarnings(s.db, restarted)
	t.Logf("restore failed: refinement=%s before=%q after restart=%q", row.RefinementStatus, before, after)
	if len(warningsNaming(after, s.id)) != 1 {
		t.Error("Retry restore failure warning vanished at restart")
	}
}

// sol2HeldReportedSummary is a summarizer whose call closes entered, then
// waits until release is closed.
type sol2HeldReportedSummary struct{ entered, release chan struct{} }

func (s *sol2HeldReportedSummary) SummarizeReported(context.Context, string, string) (string, string, string, string, string, error) {
	close(s.entered)
	<-s.release
	return "old title", "old summary", "", "", "", nil
}

// R1, merge form. A merge's own attempt makes the merged session's summary,
// which is at its model; a newer attempt at the refinement begins and waits
// for the session's lines to be sealed. The merge's summary, superseded, must
// leave the summary status the newer attempt owns as it is.
func TestSol2MergedSummaryReleaseAfterNewerAttempt(t *testing.T) {
	runParallel(t)
	s := newRefinedSession(t, func(db *storage.SQLiteStore) session.Store { return db })
	if err := s.manager.RefineSession(context.Background(), s.id, s.audio, s.started); err != nil {
		t.Fatal(err)
	}
	// A merged row's refinement is pending (MergeSessions sets it so on the
	// row it inserts); the merge's summary starts under the merge's
	// refinement claim only while that refinement is pending or running.
	if _, err := s.db.DB().Exec(`UPDATE sessions SET refinement_status = ? WHERE id = ?`, storage.RefinementPending, s.id); err != nil {
		t.Fatal(err)
	}
	sums := &sol2HeldReportedSummary{entered: make(chan struct{}), release: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		probeSummarizeMergedSession(context.Background(), s.manager, s.db, sums, s.id)
	}()
	rtEntered(t, "the merge's summary call", sums.entered)
	asked := make(chan struct{}, 1)
	s.manager.SetSessionSealedHook(func(string) error {
		select {
		case asked <- struct{}{}:
		default:
		}
		return errors.New("still unsealed")
	})
	newerCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	newer := make(chan error, 1)
	go func() { newer <- s.manager.RefineSession(newerCtx, s.id, s.audio, s.started) }()
	rtEntered(t, "the newer attempt's wait for sealed lines", asked)
	before, err := s.db.GetSession(s.id)
	if err != nil {
		t.Fatal(err)
	}
	close(sums.release)
	<-done
	after, err := s.db.GetSession(s.id)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("merge lost to newer sealed wait: summary before=%s after=%s", before.SummaryStatus, after.SummaryStatus)
	cancel()
	t.Logf("the newer attempt, cancelled in its wait, returned %v", <-newer)
	if before.SummaryStatus != storage.SummaryRunning {
		t.Fatal("control: merge summary not running")
	}
	if after.SummaryStatus != before.SummaryStatus {
		t.Error("superseded merge wrote pending after another attempt began")
	}
}

// R5a. A person's "Retry summary" is at its model; the person presses Retry
// refinement, which completes with its own summary; the older model call then
// fails. The session must keep the Retry's completed summary.
func TestRTRegenerateFailureAfterACompletedRetry(t *testing.T) {
	runParallel(t)
	dir, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "rt.db")
	rtSession(t, dbPath, dir, rtID, false)
	old := newRTOnce()
	u := rtStart(t, dbPath, dir, &rtOptions{
		tr: func(context.Context, string) (transcribe.BatchResult, error) { return rtWords("refined words") },
		sum: func(ctx context.Context, transcript, _ string) (string, error) {
			if held, err := old.hold(ctx); held {
				return "", errors.Join(errRTModel, err)
			}
			return rtTitle(transcript), nil
		},
	})
	u.post(rtPath(rtID, "retry-summary"), "")
	rtEntered(t, "the older summary's model call", old.entered)
	u.post(rtPath(rtID, "retry-refinement"), "")
	rtMust(t, "the Retry's completion", func() bool {
		s := u.state(rtID)
		return s.Refinement == storage.RefinementCompleted && s.SummaryStatus == storage.SummaryCompleted && s.Title == "refined title"
	})
	before := u.state(rtID)
	close(old.release)
	changed := within(2*time.Second, func() bool { return u.state(rtID).SummaryStatus != storage.SummaryCompleted })
	after := u.state(rtID)
	t.Logf("before the older call ends: %+v", before)
	t.Logf("after it:                   %+v", after)
	if changed {
		t.Errorf("FAULT: the Retry's completed summary reads %q (%q), the outcome of a call older than the Retry", after.SummaryStatus, after.SummaryError)
	}
}

// R5b. A stop cut off a meeting's refinement. At the next start a person's
// backfill (POST /api/sessions/backfill) runs beside the automatic retry: the
// backfill's model call over the live words outlasts the retry, then fails.
// The start's own backfill leaves the session to the retry (storage's
// GetSessionsForStartBackfill); a person's lists it.
func TestRTStartBackfillFailureAfterTheAutomaticRetry(t *testing.T) {
	runParallel(t)
	dir, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "rt.db")
	rtSession(t, dbPath, dir, rtID, true)
	old := newRTOnce()
	u := rtStart(t, dbPath, dir, &rtOptions{
		tr: func(ctx context.Context, _ string) (transcribe.BatchResult, error) {
			select {
			case <-old.entered:
			case <-ctx.Done():
			}
			return rtWords("refined words")
		},
		sum: func(ctx context.Context, transcript, _ string) (string, error) {
			if strings.Contains(transcript, "live words") {
				if held, err := old.hold(ctx); held {
					return "", errors.Join(errRTModel, err)
				}
			}
			return rtTitle(transcript), nil
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The person's backfill reaches its model call before the automatic
	// retry starts, so its call outlasts the retry. (The other order refuses
	// the backfill's start: the retry's mark takes the session out of the
	// backlog.)
	u.post("/api/sessions/backfill", "")
	rtEntered(t, "the person's backfill's summary call of the live words", old.entered)
	u.retryAtStart(ctx)
	rtMust(t, "the automatic retry's completion", func() bool {
		s := u.state(rtID)
		return s.Refinement == storage.RefinementCompleted && s.SummaryStatus == storage.SummaryCompleted && s.Title == "refined title"
	})
	before := u.state(rtID)
	close(old.release)
	changed := within(2*time.Second, func() bool { return u.state(rtID).SummaryStatus != storage.SummaryCompleted })
	after := u.state(rtID)
	t.Logf("before the backfill's call ends: %+v", before)
	t.Logf("after it:                        %+v", after)
	if changed {
		t.Errorf("FAULT: the automatic retry's completed summary reads %q (%q), the outcome of the person's backfill", after.SummaryStatus, after.SummaryError)
	}
}

// R5c. A stop cut off a meeting's refinement; at the next start a person's
// backfill (POST /api/sessions/backfill) runs beside the automatic retry,
// with the app's own context and stop cause (newAppContext), as main's
// shutdown. The backfill's older summary of the live words lands while the
// automatic retry's summary is at its model, and a stop then cuts that one
// off. The next start owes the refined words a summary. The control leaves
// the backfill's call held, so the stop cuts it off too. The start's own
// backfill leaves the session to the retry (storage's
// GetSessionsForStartBackfill); a person's lists it.
func TestRTOlderSummaryLandsThenARealStop(t *testing.T) {
	runParallel(t)
	for _, lands := range []bool{false, true} {
		name := "control-the-older-summary-is-cut-off-too"
		if lands {
			name = "the-older-summary-lands"
		}
		t.Run(name, func(t *testing.T) {
			dir, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "rt.db")
			rtSession(t, dbPath, dir, rtID, true)
			old, newer := newRTOnce(), newRTOnce()
			u := rtStart(t, dbPath, dir, &rtOptions{
				tr: func(ctx context.Context, _ string) (transcribe.BatchResult, error) {
					select {
					case <-old.entered:
					case <-ctx.Done():
					}
					return rtWords("refined words")
				},
				sum: func(ctx context.Context, transcript, _ string) (string, error) {
					if strings.Contains(transcript, "live words") {
						_, err := old.hold(ctx)
						return rtTitle(transcript), err
					}
					_, err := newer.hold(ctx)
					return rtTitle(transcript), err
				},
			})
			ctx, stopApp := newAppContext()
			defer stopApp()
			// The person's backfill reaches its model call before the
			// automatic retry starts: the interleaving in which its older
			// summary could land. (The other order refuses the backfill's
			// start: the retry's mark takes the session out of the backlog.)
			u.post("/api/sessions/backfill", "")
			rtEntered(t, "the person's backfill's summary call of the live words", old.entered)
			u.retryAtStart(ctx)
			rtEntered(t, "the automatic retry's summary call", newer.entered)
			if lands {
				close(old.release)
				landed := within(2*time.Second, func() bool { return u.state(rtID).Title == "live title" })
				t.Logf("the older summary landed: %t", landed)
			}
			t.Logf("as the stop comes: %+v", u.state(rtID))
			stopApp()
			u.waitRetries()
			u.stop()

			var calls atomic.Int32
			next := rtStart(t, dbPath, dir, &rtOptions{
				tr: func(context.Context, string) (transcribe.BatchResult, error) { return rtWords("refined words") },
				sum: func(_ context.Context, transcript, _ string) (string, error) {
					calls.Add(1)
					return rtTitle(transcript), nil
				},
			})
			nextCtx, stopNext := newAppContext()
			defer stopNext()
			next.passes(nextCtx)
			remade := within(3*time.Second, func() bool {
				s := next.state(rtID)
				return s.SummaryStatus == storage.SummaryCompleted && s.Title == "refined title"
			})
			t.Logf("after the next start: %+v; summarizer calls in it: %d; warnings %q", next.state(rtID), calls.Load(), next.statusWarnings())
			if !remade {
				t.Errorf("FAULT: refined words %q keep the summary of the live words (%q, %s), and the start makes no other", next.state(rtID).Transcript, next.state(rtID).Title, next.state(rtID).SummaryStatus)
			}
		})
	}
}

// R5d. The person's "resummarize" with a preset, pressed while a Retry's own
// summary is at its model, completes; the Retry's older summary then lands, or
// fails, over it.
func TestRTRetrySummaryReplacesALaterRequestedOne(t *testing.T) {
	runParallel(t)
	for _, fails := range []bool{false, true} {
		name := "older-lands"
		if fails {
			name = "older-fails"
		}
		t.Run(name, func(t *testing.T) {
			dir, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "rt.db")
			rtSession(t, dbPath, dir, rtID, false)
			old := newRTOnce()
			u := rtStart(t, dbPath, dir, &rtOptions{
				tr: func(context.Context, string) (transcribe.BatchResult, error) { return rtWords("refined words") },
				sum: func(ctx context.Context, transcript, preset string) (string, error) {
					if preset == "" {
						_, err := old.hold(ctx)
						if fails {
							err = errors.Join(errRTModel, err)
						}
						return rtTitle(transcript), err
					}
					return "requested " + preset + " title", nil
				},
			})
			u.post(rtPath(rtID, "retry-refinement"), "")
			rtEntered(t, "the Retry's summary call", old.entered)
			u.post(rtPath(rtID, "resummarize"), `{"preset":"minutes"}`)
			rtMust(t, "the requested summary", func() bool {
				s := u.state(rtID)
				return s.SummaryStatus == storage.SummaryCompleted && s.Title == "requested minutes title"
			})
			close(old.release)
			changed := within(2*time.Second, func() bool {
				s := u.state(rtID)
				return s.SummaryStatus != storage.SummaryCompleted || s.Title != "requested minutes title"
			})
			t.Logf("after the older summary ends: %+v", u.state(rtID))
			if changed {
				t.Errorf("FAULT: the summary the person requested last is replaced by the older one: %+v", u.state(rtID))
			}
		})
	}
}

// R6a, in its row form (plan part 6, R6). A Retry whose transcription fails
// commits Failed with its reason on the row, which the status warning is
// read from (step 5). The person presses Retry again: the recording is there,
// and the transcription fails again. The row must stay failed and keep this
// failure's reason, so the warning stays. Under decision D2 a press whose
// start fails is answered before any work, so both failures here come after
// a start. Control (plan R6 (2)): a Failed commit that stores no reason.
func TestRTFailedRetryClearsTheFailureWarning(t *testing.T) {
	runParallel(t)
	dir, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "rt.db")
	rtSession(t, dbPath, dir, rtID, false)
	var transcriptions atomic.Int32
	u := rtStart(t, dbPath, dir, &rtOptions{
		tr: func(context.Context, string) (transcribe.BatchResult, error) {
			n := transcriptions.Add(1)
			return transcribe.BatchResult{}, fmt.Errorf("the transcription provider is down (press %d)", n)
		},
		sum: func(_ context.Context, transcript, _ string) (string, error) { return rtTitle(transcript), nil },
	})
	t.Logf("at the start: %+v %q", u.state(rtID), u.statusWarnings())
	for press := int32(1); press <= 2; press++ {
		u.post(rtPath(rtID, "retry-refinement"), "")
		rtMust(t, fmt.Sprintf("Retry %d's end", press), func() bool {
			s := u.state(rtID)
			return transcriptions.Load() == press && s.Refinement == storage.RefinementFailed && s.Resume == "" && s.SummaryStatus == storage.SummaryCompleted
		})
		s := u.state(rtID)
		t.Logf("after Retry %d fails: %+v %q", press, s, u.statusWarnings())
		if !strings.Contains(s.RefinementError, fmt.Sprintf("press %d", press)) {
			t.Errorf("FAULT: after Retry %d failed, the row keeps no reason of this failure (refinement_error %q): the status warning read from the row cannot tell of it", press, s.RefinementError)
		}
	}
}

// R6b, in its row form (plan part 6, R6). The start warns of a failed
// refinement; the person presses Retry, which fails at its transcription.
// While the Retry's attempt holds the row, the page shows no warning (plan
// 2.7). When the attempt has ended failed, the row must warn again, exactly
// once, with this failure's reason. Controls: a Failed commit that stores no
// reason (plan R6 (2)), and one that leaves the attempt's mark on the row, so
// the failed Retry takes the warning off while the refinement stays failed.
func TestRTFailedRetryClearsTheStartsWarning(t *testing.T) {
	runParallel(t)
	const reason = "the transcription provider is down"
	dir, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "rt.db")
	rtSession(t, dbPath, dir, rtID, false)
	var transcriptions atomic.Int32
	u := rtStart(t, dbPath, dir, &rtOptions{
		tr: func(context.Context, string) (transcribe.BatchResult, error) {
			transcriptions.Add(1)
			return transcribe.BatchResult{}, errors.New(reason)
		},
		sum: func(_ context.Context, transcript, _ string) (string, error) { return rtTitle(transcript), nil },
	})
	before := u.statusWarnings()
	t.Logf("at the start: %+v %q", u.state(rtID), before)
	if len(before) == 0 {
		t.Fatal("control: the start warns of no failed refinement")
	}
	u.post(rtPath(rtID, "retry-refinement"), "")
	rtMust(t, "the Retry's end", func() bool {
		s := u.state(rtID)
		return transcriptions.Load() == 1 && s.Refinement == storage.RefinementFailed && s.SummaryStatus == storage.SummaryCompleted
	})
	after := u.statusWarnings()
	t.Logf("after the Retry fails: %+v %q", u.state(rtID), after)
	var mine []string
	for _, w := range after {
		if strings.Contains(w, rtID) {
			mine = append(mine, w)
		}
	}
	switch {
	case len(mine) == 0:
		t.Errorf("FAULT: the refinement is still failed, and the failed Retry took the start's warning off /api/status: %q", after)
	case len(mine) > 1:
		t.Errorf("FAULT: %d warnings of one failed refinement, want one: %q", len(mine), mine)
	case !strings.Contains(mine[0], reason):
		t.Errorf("FAULT: the warning does not name the failed Retry's reason %q: %q", reason, mine[0])
	}
}

// R6c. The start's automatic retry fails at its transcription.
func TestRTFailedAutomaticRetryWarnsOfNothing(t *testing.T) {
	runParallel(t)
	dir, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "rt.db")
	rtSession(t, dbPath, dir, rtID, true)
	o := rtOptions{
		tr: func(context.Context, string) (transcribe.BatchResult, error) {
			return transcribe.BatchResult{}, errors.New("the transcription provider is down")
		},
		sum: func(_ context.Context, transcript, _ string) (string, error) { return rtTitle(transcript), nil },
	}
	u := rtStart(t, dbPath, dir, &o)
	u.passes(context.Background())
	rtMust(t, "the automatic retry's end", func() bool {
		s := u.state(rtID)
		return s.Refinement == storage.RefinementFailed && s.Resume == ""
	})
	warned := within(time.Second, func() bool { return len(u.statusWarnings()) > 0 })
	t.Logf("after the automatic retry fails: %+v %q", u.state(rtID), u.statusWarnings())
	u.stop()
	next := rtStart(t, dbPath, dir, &o)
	t.Logf("after another start:             %+v %q", next.state(rtID), next.statusWarnings())
	if !warned {
		t.Errorf("FAULT: the automatic retry failed and is not run again, and this run's /api/status says nothing of it")
	}
}

// R7a, in its form under decision D2 (a press while an attempt transcribes
// is refused). No sealed hook, as production has none before #348. The
// start's automatic retry transcribes; the person presses Retry. The
// automatic retry holds the row, so the press must be refused with 409, and
// once a stop cuts the automatic retry off, the next start warns of it once.
// The control is the same press with no automatic retry before it, which the
// API accepts and the next start runs.
func TestRTPressDuringTheAutomaticRetrysTranscription(t *testing.T) {
	runParallel(t)
	for _, automatic := range []bool{false, true} {
		name := "control-no-automatic-retry"
		if automatic {
			name = "during-the-automatic-retry"
		}
		t.Run(name, func(t *testing.T) {
			dir, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "rt.db")
			rtSession(t, dbPath, dir, rtID, automatic)
			var transcribing atomic.Int32
			u := rtStart(t, dbPath, dir, &rtOptions{
				tr: func(ctx context.Context, _ string) (transcribe.BatchResult, error) {
					transcribing.Add(1)
					<-ctx.Done()
					return transcribe.BatchResult{}, context.Cause(ctx)
				},
				sum: func(_ context.Context, transcript, _ string) (string, error) { return rtTitle(transcript), nil },
			})
			ctx, stopApp := newAppContext()
			defer stopApp()
			if automatic {
				u.retryAtStart(ctx)
				rtMust(t, "the automatic retry's transcription", func() bool { return transcribing.Load() == 1 })
			}
			code, answer := u.request(http.MethodPost, rtPath(rtID, "retry-refinement"), "")
			if automatic {
				if code != http.StatusConflict {
					t.Errorf("FAULT: the press during the automatic retry's transcription is accepted (%d %s); want 409, and the automatic retry's outcome stands", code, strings.TrimSpace(answer))
				}
			} else {
				if code/100 != 2 {
					t.Fatalf("harness: POST retry-refinement = %d %s", code, answer)
				}
				rtMust(t, "the press's transcription", func() bool { return transcribing.Load() == 1 })
			}
			t.Logf("as the stop comes: %+v; transcriptions %d", u.state(rtID), transcribing.Load())
			stopApp()
			u.waitRetries()
			u.stop()

			var transcriptions atomic.Int32
			next := rtStart(t, dbPath, dir, &rtOptions{
				tr: func(context.Context, string) (transcribe.BatchResult, error) {
					transcriptions.Add(1)
					return rtWords("refined words")
				},
				sum: func(_ context.Context, transcript, _ string) (string, error) { return rtTitle(transcript), nil },
			})
			t.Logf("as the next start recovers: %+v", next.state(rtID))
			nextCtx, stopNext := newAppContext()
			defer stopNext()
			next.passes(nextCtx)
			refined := within(3*time.Second, func() bool { return next.state(rtID).Refinement == storage.RefinementCompleted })
			warnings := warningsNaming(next.statusWarnings(), rtID)
			t.Logf("after the next start: %+v; transcriptions %d; warnings %q", next.state(rtID), transcriptions.Load(), warnings)
			if !automatic && !refined {
				t.Errorf("FAULT: the person's Retry, cut off by the stop while it transcribed, is not run by the next start")
			}
			if automatic && len(warnings) != 1 {
				t.Errorf("FAULT: after the next start, /api/status does not warn once of the automatic retry the stop cut off: %q", warnings)
			}
		})
	}
}

// R7b. The start's automatic retry waits for the session's lines to be
// sealed; the person presses Retry, which takes its place in the wait; a stop
// comes before the lines are sealed. RefineSession promises the next start's
// automatic retry. The control is the same press with no automatic retry
// before it.
func TestRTPressDuringTheAutomaticRetrysSealWaitIsLost(t *testing.T) {
	runParallel(t)
	for _, automatic := range []bool{false, true} {
		name := "control-no-automatic-retry"
		if automatic {
			name = "during-the-automatic-retry"
		}
		t.Run(name, func(t *testing.T) {
			dir, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "rt.db")
			rtSession(t, dbPath, dir, rtID, automatic)
			var asked atomic.Int32
			u := rtStart(t, dbPath, dir, &rtOptions{
				tr:     func(context.Context, string) (transcribe.BatchResult, error) { return rtWords("refined words") },
				sum:    func(_ context.Context, transcript, _ string) (string, error) { return rtTitle(transcript), nil },
				sealed: func(string) error { asked.Add(1); return errors.New("the roster is not fixed yet") },
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if automatic {
				u.retryAtStart(ctx)
				rtMust(t, "the automatic retry's wait", func() bool { return asked.Load() > 0 })
				t.Logf("the automatic retry waits: %+v", u.state(rtID))
			}
			was := asked.Load()
			u.post(rtPath(rtID, "retry-refinement"), "")
			rtMust(t, "the press's wait", func() bool { return asked.Load() > was })
			// The older attempt gives way at its next check of the lines, and
			// the automatic retry ends with it (the control starts none).
			if !u.retriesEnded(20 * time.Second) {
				t.Errorf("FAULT: the automatic retry still runs 20 s after the press took its place in the wait")
			}
			t.Logf("the press waits, the older attempt has given way: %+v", u.state(rtID))
			cancel()
			u.stop()

			var transcriptions atomic.Int32
			next := rtStart(t, dbPath, dir, &rtOptions{
				tr: func(context.Context, string) (transcribe.BatchResult, error) {
					transcriptions.Add(1)
					return rtWords("refined words")
				},
				sum: func(_ context.Context, transcript, _ string) (string, error) { return rtTitle(transcript), nil },
			})
			t.Logf("as the next start recovers: %+v", next.state(rtID))
			next.passes(context.Background())
			refined := within(3*time.Second, func() bool { return next.state(rtID).Refinement == storage.RefinementCompleted })
			t.Logf("after the next start: %+v; transcriptions %d; warnings %q", next.state(rtID), transcriptions.Load(), next.statusWarnings())
			if !refined {
				t.Errorf("FAULT: the person's Retry, cut off by the stop while it waited, is not run by the next start")
			}
		})
	}
}

// R8. A Retry's transcription failed and its summary is at the model; disk
// pressure takes the synced recording (storage.MarkAudioRemoved, GC's own
// write, which looks only for a running refinement); the person presses Retry,
// which restores it from Drive.
func TestRTRetryDuringAnOlderAttemptsSummaryIsDropped(t *testing.T) {
	runParallel(t)
	dir, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "rt.db")
	rtSession(t, dbPath, dir, rtID, false)
	restored := filepath.Join(t.TempDir(), rtID+".mp3")
	old := newRTOnce()
	var transcriptions, restores, summaries atomic.Int32
	u := rtStart(t, dbPath, dir, &rtOptions{
		tr: func(context.Context, string) (transcribe.BatchResult, error) {
			if transcriptions.Add(1) == 1 {
				return transcribe.BatchResult{}, errors.New("the transcription provider is down")
			}
			return rtWords("refined words")
		},
		sum: func(ctx context.Context, transcript, _ string) (string, error) {
			if summaries.Add(1) == 1 {
				return rtTitle(transcript), nil
			}
			_, err := old.hold(ctx)
			return rtTitle(transcript), err
		},
		ensure: func(context.Context, storage.Session) (deletionRecordingSet, error) {
			restores.Add(1)
			return deletionRecordingSet{Paths: []string{restored}, Downloaded: []string{restored}}, os.WriteFile(restored, []byte("synthetic fixture; no room audio"), 0o600)
		},
	})
	// The session as an ordinary synced one is: summarized, then synced.
	u.post(rtPath(rtID, "retry-summary"), "")
	rtMust(t, "the session's first summary", func() bool { return u.state(rtID).SummaryStatus == storage.SummaryCompleted })
	if _, err := u.db.DB().Exec(`UPDATE sessions SET sync_status = ?, sync_state = ?, gdrive_folder_id = 'folder' WHERE id = ?`, storage.SyncSynced, storage.SyncStateSynced, rtID); err != nil {
		t.Fatal(err)
	}
	u.post(rtPath(rtID, "retry-refinement"), "")
	rtEntered(t, "the older attempt's summary", old.entered)
	path := filepath.Join(dir, rtID+".mp3")
	if _, marked, err := u.db.MarkAudioRemoved(rtID, path, path, false, time.Now()); err != nil || !marked {
		t.Fatalf("harness: UNKNOWN: GC's mark: marked=%t err=%v", marked, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	t.Logf("GC took the recording: %+v", u.state(rtID))
	u.post(rtPath(rtID, "retry-refinement"), "")
	rtMust(t, "the Retry's restore", func() bool { return restores.Load() == 1 })
	refined := within(2*time.Second, func() bool { return u.state(rtID).Refinement == storage.RefinementCompleted })
	close(old.release)
	if !refined {
		refined = within(2*time.Second, func() bool { return u.state(rtID).Refinement == storage.RefinementCompleted })
	}
	_, statErr := os.Stat(restored)
	t.Logf("after the Retry: %+v; transcriptions %d; restored file kept: %t; warnings %q", u.state(rtID), transcriptions.Load(), statErr == nil, u.statusWarnings())
	if !refined {
		t.Errorf("FAULT: the API accepted the Retry, which restored the recording, then dropped it and refined nothing; /api/status says %q", u.statusWarnings())
	}
}

// R9a, in its form under decision D2 (plan part 6, rows R7 and R9). An
// attempt (the person's Retry) transcribes; the person presses Retry again.
// The older attempt holds the row (running), so the press is refused with
// 409 before any start or claim, and the older attempt's good transcript
// stands. The fault seam still fails the second claim, as R9 had it: a press
// that were accepted would start, supersede the older attempt, and fail its
// claim. Control: a start that does not refuse a running refinement.
func TestRTNewerClaimFailsAndTheOlderTranscriptIsDropped(t *testing.T) {
	runParallel(t)
	dir, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "rt.db")
	rtSession(t, dbPath, dir, rtID, false)
	old := newRTOnce()
	claims := probeClaimFails(2)
	u := rtStart(t, dbPath, dir, &rtOptions{
		tr: func(ctx context.Context, _ string) (transcribe.BatchResult, error) {
			if _, err := old.hold(ctx); err != nil {
				return transcribe.BatchResult{}, err
			}
			return rtWords("refined words")
		},
		sum:   func(_ context.Context, transcript, _ string) (string, error) { return rtTitle(transcript), nil },
		store: claims.store,
	})
	u.post(rtPath(rtID, "retry-refinement"), "")
	rtEntered(t, "the older attempt's transcription", old.entered)
	before := u.state(rtID)
	code, answer := u.request(http.MethodPost, rtPath(rtID, "retry-refinement"), "")
	t.Logf("the press during the transcription: %d %s; row %+v -> %+v; claims %d", code, strings.TrimSpace(answer), before, u.state(rtID), claims.calls.Load())
	if code != http.StatusConflict || !strings.Contains(answer, "is running") {
		t.Errorf("FAULT: the press while the older attempt transcribes is answered %d %s; want 409 with decision D2's text, and no start", code, strings.TrimSpace(answer))
	}
	close(old.release)
	completed := within(3*time.Second, func() bool { return u.state(rtID).Refinement == storage.RefinementCompleted })
	t.Logf("the older attempt has ended:  %+v %q", u.state(rtID), u.statusWarnings())
	if !completed {
		t.Errorf("FAULT: the older attempt's good transcript does not stand; the refinement reads %q", u.state(rtID).Refinement)
	}
}

// R9b, in its row form under decision D2 (plan part 6, R9). An attempt
// refined the session and its summary is at the model; the person presses
// Retry, whose start the store refuses once. The press is answered 500
// before any work, a failed start takes nothing (the row, its numbers
// included, is as it was), and the older attempt's summary then lands.
// Control: a start that takes the attempt and then reports the store error
// supersedes the older summary.
func TestRTNewerMarkFailsAndTheOlderSummaryIsDropped(t *testing.T) {
	runParallel(t)
	dir, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "rt.db")
	rtSession(t, dbPath, dir, rtID, false)
	old := newRTOnce()
	starts := probeStartFails(2)
	u := rtStart(t, dbPath, dir, &rtOptions{
		tr: func(context.Context, string) (transcribe.BatchResult, error) { return rtWords("refined words") },
		sum: func(ctx context.Context, transcript, _ string) (string, error) {
			_, err := old.hold(ctx)
			return rtTitle(transcript), err
		},
		store: starts.store,
	})
	numbers := func() string {
		var refinement, summary int
		if err := u.db.DB().QueryRow(`SELECT refinement_attempt, summary_attempt FROM sessions WHERE id = ?`, rtID).Scan(&refinement, &summary); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("refinement_attempt %d, summary_attempt %d", refinement, summary)
	}
	u.post(rtPath(rtID, "retry-refinement"), "")
	rtEntered(t, "the older attempt's summary", old.entered)
	before, beforeNumbers := u.state(rtID), numbers()
	code, answer := u.request(http.MethodPost, rtPath(rtID, "retry-refinement"), "")
	after, afterNumbers := u.state(rtID), numbers()
	t.Logf("the press whose start fails: %d %s; row %+v (%s) -> %+v (%s)", code, strings.TrimSpace(answer), before, beforeNumbers, after, afterNumbers)
	if code != http.StatusInternalServerError {
		t.Errorf("FAULT: the press whose start failed is answered %d %s; want 500 before any work (decision D2)", code, strings.TrimSpace(answer))
	}
	if starts.calls.Load() != 2 {
		t.Fatalf("UNKNOWN: %d refinement starts; the second press's start was not the one the seam failed", starts.calls.Load())
	}
	if after != before || afterNumbers != beforeNumbers {
		t.Errorf("FAULT: the failed start changed the row: %+v (%s) -> %+v (%s)", before, beforeNumbers, after, afterNumbers)
	}
	close(old.release)
	stored := within(3*time.Second, func() bool { return u.state(rtID).SummaryStatus == storage.SummaryCompleted })
	t.Logf("the older attempt has ended: %+v %q", u.state(rtID), u.statusWarnings())
	if !stored {
		t.Errorf("FAULT: the session has no summary (%s), and nothing in this run makes one", u.state(rtID).SummaryStatus)
	}
}

// R10a. A session with a failed refinement warns; the person merges it into
// another. The page no longer shows it, and it can be refined no more. The
// Retry fails at its transcription, after its start: under decision D2 a
// press whose start fails is answered before any work and records nothing.
func TestRTMergedAwaySessionKeepsItsRetryWarning(t *testing.T) {
	runParallel(t)
	const other = "20261120090131"
	dir, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "rt.db")
	rtSession(t, dbPath, dir, rtID, false)
	rtSession(t, dbPath, dir, other, false)
	var transcriptions atomic.Int32
	u := rtStart(t, dbPath, dir, &rtOptions{
		tr: func(context.Context, string) (transcribe.BatchResult, error) {
			if transcriptions.Add(1) == 1 {
				return transcribe.BatchResult{}, errors.New("the transcription provider is down")
			}
			return rtWords("refined words")
		},
		sum: func(_ context.Context, transcript, _ string) (string, error) { return rtTitle(transcript), nil },
	})
	u.post(rtPath(rtID, "retry-refinement"), "")
	rtMust(t, "the Retry's failure on the row", func() bool {
		s := u.state(rtID)
		return s.Refinement == storage.RefinementFailed && s.RefinementError != "" && s.Resume == ""
	})
	t.Logf("before the merge: %+v %q", u.state(rtID), u.statusWarnings())
	u.post("/api/sessions/merge", `{"session_ids":["`+rtID+`","`+other+`"]}`)
	source, err := u.db.GetSession(rtID)
	if err != nil {
		t.Fatal(err)
	}
	merged := source.MergedInto
	if merged == "" {
		t.Fatal("harness: UNKNOWN: the merge recorded no merged session")
	}
	rtMust(t, "the merged session's refinement", func() bool { return u.state(merged).Refinement == storage.RefinementCompleted })
	// The merge's own attempt ends with the merged session's summary.
	rtMust(t, "the merged session's summary", func() bool { return u.state(merged).SummaryStatus == storage.SummaryCompleted })
	t.Logf("source status=%s merged_into=%s; merged refinement=%s; warnings %q", source.Status, merged, u.state(merged).Refinement, u.statusWarnings())
	for _, warning := range u.statusWarnings() {
		if strings.Contains(warning, rtID) || strings.Contains(warning, other) {
			t.Errorf("FAULT: /api/status still tells of a session merged away: %q", warning)
		}
	}
}

// R10b. A session whose refinement failed and whose recording can be had
// nowhere: the API refuses its Retry with 409. /api/status must warn of it
// once, give the API's reason, and not ask for a Retry. The exact text is
// decision D3's.
func TestRTStartWarnsToPressARefusedRetry(t *testing.T) {
	runParallel(t)
	dir, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "rt.db")
	rtSession(t, dbPath, dir, rtID, false)
	if err := os.Remove(filepath.Join(dir, rtID+".mp3")); err != nil {
		t.Fatal(err)
	}
	u := rtStart(t, dbPath, dir, &rtOptions{
		tr:  func(context.Context, string) (transcribe.BatchResult, error) { return rtWords("refined words") },
		sum: func(_ context.Context, transcript, _ string) (string, error) { return rtTitle(transcript), nil },
	})
	before := warningsNaming(u.statusWarnings(), rtID)
	code, answer := u.request(http.MethodPost, rtPath(rtID, "retry-refinement"), "")
	var refusal struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal([]byte(answer), &refusal)
	after := warningsNaming(u.statusWarnings(), rtID)
	t.Logf("at the start %q; Retry answers %d %s; then %q", before, code, strings.TrimSpace(answer), after)
	if code != http.StatusConflict || refusal.Error == "" {
		t.Fatalf("control: the API does not refuse with 409 and a reason the Retry of a session whose recording is nowhere: %d %s", code, answer)
	}
	for _, warnings := range [][]string{before, after} {
		if len(warnings) != 1 {
			t.Errorf("FAULT: /api/status does not warn once of a failed refinement that cannot be refined again: %q", warnings)
			continue
		}
		if strings.Contains(strings.ToLower(warnings[0]), "press retry") {
			t.Errorf("FAULT: /api/status asks for a Retry the API refuses with %d: %q", code, warnings[0])
		}
		if !strings.Contains(warnings[0], refusal.Error) {
			t.Errorf("FAULT: /api/status does not give the API's reason (%q): %q", refusal.Error, warnings[0])
		}
	}
}

// R11. The API accepts a Retry of a session whose recording disk pressure
// took (no_audio); a stop comes while its recording downloads from Drive. The
// control's stop comes while it transcribes, which the next start retries.
func TestRTRetryCutOffInItsRestore(t *testing.T) {
	runParallel(t)
	for _, inRestore := range []bool{false, true} {
		name := "control-cut-off-in-its-transcription"
		if inRestore {
			name = "cut-off-in-its-restore"
		}
		t.Run(name, func(t *testing.T) {
			dir, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "rt.db")
			rtSession(t, dbPath, dir, rtID, false)
			path := filepath.Join(dir, rtID+".mp3")
			restored := filepath.Join(t.TempDir(), rtID+".mp3")
			held := newRTOnce()
			var transcriptions atomic.Int32
			ensure := func(ctx context.Context, _ storage.Session) (deletionRecordingSet, error) {
				if inRestore {
					if _, err := held.hold(ctx); err != nil {
						return deletionRecordingSet{}, err
					}
				}
				return deletionRecordingSet{Paths: []string{restored}}, os.WriteFile(restored, []byte("synthetic fixture; no room audio"), 0o600)
			}
			sum := func(_ context.Context, transcript, _ string) (string, error) { return rtTitle(transcript), nil }
			u := rtStart(t, dbPath, dir, &rtOptions{
				tr: func(ctx context.Context, _ string) (transcribe.BatchResult, error) {
					if _, err := held.hold(ctx); err != nil {
						return transcribe.BatchResult{}, err
					}
					return rtWords("refined words")
				},
				sum: sum, ensure: ensure,
			})
			if _, err := u.db.DB().Exec(`UPDATE sessions SET sync_status = ?, sync_state = ?, gdrive_folder_id = 'folder' WHERE id = ?`, storage.SyncSynced, storage.SyncStateSynced, rtID); err != nil {
				t.Fatal(err)
			}
			if _, marked, err := u.db.MarkAudioRemoved(rtID, path, path, false, time.Now()); err != nil || !marked {
				t.Fatalf("harness: UNKNOWN: GC's mark: marked=%t err=%v", marked, err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			u.post(rtPath(rtID, "retry-refinement"), "")
			rtEntered(t, "the Retry's held step", held.entered)
			t.Logf("as the stop comes: %+v", u.state(rtID))
			u.stop()

			next := rtStart(t, dbPath, dir, &rtOptions{
				tr: func(context.Context, string) (transcribe.BatchResult, error) {
					transcriptions.Add(1)
					return rtWords("refined words")
				},
				sum: sum,
				ensure: func(context.Context, storage.Session) (deletionRecordingSet, error) {
					return deletionRecordingSet{Paths: []string{restored}}, os.WriteFile(restored, []byte("synthetic fixture; no room audio"), 0o600)
				},
			})
			next.passes(context.Background())
			refined := within(3*time.Second, func() bool { return next.state(rtID).Refinement == storage.RefinementCompleted })
			t.Logf("after the next start: %+v; transcriptions %d; warnings %q", next.state(rtID), transcriptions.Load(), next.statusWarnings())
			if !refined {
				t.Errorf("FAULT: the accepted Retry, cut off by the stop, is not run by the next start; /api/status says %q", next.statusWarnings())
			}
		})
	}
}
