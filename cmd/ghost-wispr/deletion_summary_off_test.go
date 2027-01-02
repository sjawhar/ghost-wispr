package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	recordingname "github.com/sjawhar/ghost-wispr/internal/recording"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// deletionOwingItsSummary leaves session id as a stop leaves "Delete text and
// audio" after its splice and before its summary: the words the deletion
// left, the refinement completed, the splice done, the Drive replacement owed
// and the summary pending. It returns the store and the audio directory.
func deletionOwingItsSummary(t *testing.T, id string) (*storage.SQLiteStore, string) {
	t.Helper()
	return deletionLeavingOwingItsSummary(t, id, "the words the deletion left")
}

// deletionLeavingOwingItsSummary is deletionOwingItsSummary with the words
// the deletion left, words; with none when words is empty.
func deletionLeavingOwingItsSummary(t *testing.T, id, words string) (*storage.SQLiteStore, string) {
	t.Helper()
	dir := t.TempDir()
	store := openResumeStore(t, filepath.Join(t.TempDir(), "deletion-summary.db"))
	at := time.Date(2026, 11, 20, 8, 1, 25, 0, time.UTC)
	recording := filepath.Join(dir, id+".mp3")
	if err := os.WriteFile(recording, []byte("synthetic fixture; no room audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateSession(id, at); err != nil {
		t.Fatal(err)
	}
	if words != "" {
		if err := store.AppendSegment(id, transcribe.Segment{Text: words, StartTime: 0, EndTime: 1, Timestamp: at}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.EndSession(id, at.Add(21*time.Second), recording, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET refinement_status = ?, summary_status = ?, refinement_resume = '',
		drive_replace_pending = 1, drive_replace_since = '2026-11-20T09:00:00Z', sync_status = ?, sync_state = ?, gdrive_folder_id = 'folder-1' WHERE id = ?`,
		storage.RefinementCompleted, storage.SummaryPending, storage.SyncSynced, storage.SyncStateSynced, id); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`INSERT INTO deleted_segments(session_id, audio_path, start, end, sha256_before, sha256_after, splice_complete, deleted_at)
		VALUES(?, ?, 1, 2, 'before', 'after', 1, '2026-11-20T09:00:00Z')`, id, recording); err != nil {
		t.Fatal(err)
	}
	_ = recoverAtStart(store) // the store's recovery, as main runs it first
	listed, err := store.DeletionsToRefine()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(listed, id) {
		t.Fatalf("UNKNOWN: DeletionsToRefine lists %v, not %s; the row is not the state under test", listed, id)
	}
	return store, dir
}

// deletionRunnerOf is the app's delete runner over store and manager, with
// audio directory dir.
func deletionRunnerOf(t *testing.T, store *storage.SQLiteStore, manager *session.Manager, dir string) *segmentDeleteRunner {
	t.Helper()
	cfgStore, _, err := config.NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfgStore.Update(func(c *config.Config) { c.AudioDir = dir }); err != nil {
		t.Fatal(err)
	}
	runner, err := newAppDeleteRunner(store, cfgStore, manager, newRefusedCuts(store), newWarningsRegistry(), discardLogger)
	if err != nil {
		t.Fatal(err)
	}
	// Whether the start runs the summary backfill, as main decides it: the
	// setting as the start begins.
	runner.backfillAtStart = manager.Summarizes()
	return runner
}

// summaryMade waits up to wait for session id's summary to be completed or
// failed, and returns the session as last read.
func summaryMade(t *testing.T, store *storage.SQLiteStore, id string, wait time.Duration) (storage.Session, bool) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for {
		got, err := store.GetSession(id)
		if err != nil {
			t.Fatal(err)
		}
		if got.SummaryStatus == storage.SummaryCompleted || got.SummaryStatus == storage.SummaryFailed {
			return got, true
		}
		if time.Now().After(deadline) {
			return got, false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestADeletionsSummaryIsMadeAfterARestartOnAUnitThatRefinesNothing: a stop
// came after a "Delete text and audio" spliced its recording and before its
// summary, so the summary is pending. The Drive replacement the deletion owes
// waits until the summary is completed or failed (gdrive's
// replacementReady): a summary pending for good keeps the deleted words and
// the unspliced recording on Drive. The app starts again with batch
// transcription and summaries off, so the start runs no summary backfill
// (main), and its deletion recovery, which
// lists the session (DeletionsToRefine), starts no refinement
// (ErrRefinementNotOwed). That recovery must make the summary, on both of
// its paths: a deletion whose splice was done (refineUnfinishedDeletion) and
// one whose splice the start finished (refineAfterDeletion); and with one
// summarizer call when summaries are turned on after that start; a deletion
// that left no words gets an empty summary with no summarizer call. On a unit
// that refines, the recovery refines the session again, and the
// refinement's commit makes the summary.
func TestADeletionsSummaryIsMadeAfterARestartOnAUnitThatRefinesNothing(t *testing.T) {
	runParallel(t)
	const id = "20261120080125"
	noBatch := func(t *testing.T, store *storage.SQLiteStore, summarizer session.Summarizer) *session.Manager {
		t.Helper()
		manager := session.NewManager(store, nil, summarizer, nil, session.NewDetector(time.Hour), 0) // no batch transcriber
		t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
		if manager.RefinesRecordings() {
			t.Fatal("UNKNOWN: the unit refines recordings; the case needs one that refines none")
		}
		return manager
	}

	t.Run("splice done before the stop", func(t *testing.T) {
		store, dir := deletionOwingItsSummary(t, id)
		runner := deletionRunnerOf(t, store, noBatch(t, store, nil), dir)
		runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
		got, made := summaryMade(t, store, id, 0)
		t.Logf("after the start: refinement %q, summary %q, drive_replace_pending %v", got.RefinementStatus, got.SummaryStatus, got.DriveReplacePending)
		if !made {
			t.Errorf("FAULT: after the start the summary is %q, so the Drive replacement (pending=%v) waits for good and Drive keeps the deleted words", got.SummaryStatus, got.DriveReplacePending)
		}
		if got.RefinementStatus != storage.RefinementCompleted {
			t.Errorf("FAULT: the start changed the refinement to %q; want it left completed", got.RefinementStatus)
		}
	})

	t.Run("splice finished by the start", func(t *testing.T) {
		store, dir := deletionOwingItsSummary(t, id)
		runner := deletionRunnerOf(t, store, noBatch(t, store, nil), dir)
		if err := runner.refineAfterDeletion(context.Background(), id, "", time.Time{}); err != nil {
			t.Fatalf("refineAfterDeletion: %v", err)
		}
		if got, made := summaryMade(t, store, id, 0); !made {
			t.Errorf("FAULT: after the start finished the splice the summary is %q, so the Drive replacement waits for good", got.SummaryStatus)
		}
	})

	t.Run("summaries turned on after a start that ran no backfill", func(t *testing.T) {
		store, dir := deletionOwingItsSummary(t, id)
		summarizer := &countingSummarizer{}
		runner := deletionRunnerOf(t, store, noBatch(t, store, summarizer), dir)
		runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
		got, made := summaryMade(t, store, id, 0)
		t.Logf("after the start's deletion recovery: summary %q %q, %d summarizer calls", got.SummaryStatus, got.Summary, summarizer.calls.Load())
		if !made || summarizer.calls.Load() != 1 {
			t.Errorf("FAULT: the recovery left the summary %q after %d summarizer calls; want it made by one", got.SummaryStatus, summarizer.calls.Load())
		}
	})

	t.Run("a deletion that left no words: an empty summary, with no summarizer call", func(t *testing.T) {
		store, dir := deletionLeavingOwingItsSummary(t, id, "")
		summarizer := &countingSummarizer{}
		runner := deletionRunnerOf(t, store, noBatch(t, store, summarizer), dir)
		runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
		got, made := summaryMade(t, store, id, 0)
		t.Logf("after the start's deletion recovery: summary %q %q, %d summarizer calls, drive_replace_pending %v", got.SummaryStatus, got.Summary, summarizer.calls.Load(), got.DriveReplacePending)
		if calls := summarizer.calls.Load(); calls != 0 {
			t.Errorf("FAULT: the summarizer was called %d times for a session the deletion left with no words; want none", calls)
		}
		if !made || got.SummaryStatus != storage.SummaryCompleted || got.Summary != "" {
			t.Errorf("FAULT: the summary is %q %q; want it completed and empty, so the Drive replacement goes on", got.SummaryStatus, got.Summary)
		}
	})

	t.Run("control: a unit that refines", func(t *testing.T) {
		store, dir := deletionOwingItsSummary(t, id)
		manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0) // no summarizer
		t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
		heard := &transcriptions{}
		manager.SetBatchTranscriber(heard)
		runner := deletionRunnerOf(t, store, manager, dir)
		runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
		got, made := summaryMade(t, store, id, 20*time.Second)
		t.Logf("after the start: refinement %q, summary %q, transcribed %v", got.RefinementStatus, got.SummaryStatus, heard.list())
		if len(heard.list()) == 0 {
			t.Errorf("control: the start did not refine the session on a unit that refines")
		}
		if !made {
			t.Errorf("FAULT: on a unit that refines, the summary is %q after the start's refinement", got.SummaryStatus)
		}
	})
}

// sessionSummaries answers every summary call and counts the calls per
// session, in phases: phase names the start's pass that runs now.
type sessionSummaries struct {
	mu    sync.Mutex
	phase string
	calls map[string]int // "phase/session" -> calls
}

func (s *sessionSummaries) setPhase(phase string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.phase = phase
}

func (s *sessionSummaries) count(phase, sessionID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[phase+"/"+sessionID]
}

func (s *sessionSummaries) total(sessionID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for key, calls := range s.calls {
		if _, id, _ := strings.Cut(key, "/"); id == sessionID {
			n += calls
		}
	}
	return n
}

func (s *sessionSummaries) called(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.calls == nil {
		s.calls = map[string]int{}
	}
	s.calls[s.phase+"/"+sessionID]++
}

func (s *sessionSummaries) Summarize(_ context.Context, sessionID, _ string) (string, string, string, string, error) {
	s.called(sessionID)
	return "title", "summary of " + sessionID, "general", "{}", nil
}

func (s *sessionSummaries) SummarizeWithPreset(_ context.Context, sessionID, _, _ string) (string, string, string, error) {
	s.called(sessionID)
	return "title", "summary of " + sessionID, "{}", nil
}

func (s *sessionSummaries) SummarizeReported(_ context.Context, sessionID, _ string) (string, string, string, string, string, error) {
	s.called(sessionID)
	return "title", "summary of " + sessionID, "general", "{}", "model", nil
}

// TestTheStartsDeletionRecoveryAloneMakesADeletionsOwedSummary: the session
// a stop left between a deletion's splice and its summary
// (deletionOwingItsSummary) starts with summaries on. The start's deletion
// recovery owns its summary (storage's deletionRecoveryOwns), and the start's
// backfill leaves it out (GetSessionsForStartBackfill) while it makes the
// other summaries pending: so the summary is made once, online, by the
// recovery, whatever the backfill does. The start's passes run here in the
// order main starts them, the backfill first.
func TestTheStartsDeletionRecoveryAloneMakesADeletionsOwedSummary(t *testing.T) {
	runParallel(t)
	const id = "20261120080125"
	type start struct {
		store      *storage.SQLiteStore
		summarizer *sessionSummaries
		runner     *segmentDeleteRunner
		others     []string
	}
	// begin opens the stopped unit's file with others more sessions whose
	// summary is pending, and a manager that refines when refines.
	begin := func(t *testing.T, others int, refines bool) *start {
		t.Helper()
		store, dir := deletionOwingItsSummary(t, id)
		s := &start{store: store, summarizer: &sessionSummaries{}}
		for i := range others {
			other := fmt.Sprintf("2026112009%04d", i)
			endedSessionWithWords(t, store, other, storage.SummaryPending)
			s.others = append(s.others, other)
		}
		manager := session.NewManager(store, nil, s.summarizer, nil, session.NewDetector(time.Hour), 0)
		t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
		if refines {
			manager.SetBatchTranscriber(&transcriptions{})
		}
		if manager.RefinesRecordings() != refines {
			t.Fatalf("UNKNOWN: the unit refines recordings: %v; the case needs %v", manager.RefinesRecordings(), refines)
		}
		s.runner = deletionRunnerOf(t, store, manager, dir)
		return s
	}
	online := func(s *start, listed *[]string) func(context.Context, []string) {
		summarize := newOnlineSummaries(s.store, fixedSummarizerOf(s.summarizer), &recordingBroadcaster{}, func(string) {})
		return func(ctx context.Context, ids []string) {
			*listed = append(*listed, ids...)
			summarize(ctx, ids)
		}
	}
	recoverAtTheStart := func(t *testing.T, s *start, within time.Duration) storage.Session {
		t.Helper()
		s.summarizer.setPhase("recovery")
		s.runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
		got, _ := summaryMade(t, s.store, id, within)
		return got
	}

	t.Run("summaries on, a unit that refines nothing", func(t *testing.T) {
		s := begin(t, 1, false)
		var listed []string
		s.summarizer.setPhase("backfill")
		summaryBackfill{store: s.store, online: online(s, &listed)}.run(context.Background())
		t.Logf("the backfill listed %v and called the summarizer %d times for the deletion's session, %d for %s",
			listed, s.summarizer.count("backfill", id), s.summarizer.count("backfill", s.others[0]), s.others[0])
		if !slices.Contains(listed, s.others[0]) || s.summarizer.count("backfill", s.others[0]) != 1 {
			t.Errorf("control: the backfill did not make the other pending summary (listed %v)", listed)
		}
		if n := s.summarizer.count("backfill", id); n != 0 || slices.Contains(listed, id) {
			t.Errorf("FAULT: the start's backfill listed %v and called the summarizer %d times for the session the deletion recovery owns; want none", listed, n)
		}
		got := recoverAtTheStart(t, s, 0)
		t.Logf("after the recovery: summary %q %q; summarizer calls for it %d", got.SummaryStatus, got.Summary, s.summarizer.total(id))
		if n := s.summarizer.count("recovery", id); got.SummaryStatus != storage.SummaryCompleted || n != 1 {
			t.Errorf("FAULT: after the recovery the summary is %q after %d calls of the recovery; want it made by its one call", got.SummaryStatus, n)
		}
	})

	t.Run("summary batch jobs on, with four more pending", func(t *testing.T) {
		s := begin(t, startupBatchMin, false)
		var batch, listed []string
		s.summarizer.setPhase("backfill")
		summaryBackfill{
			store: s.store, batchJobs: true,
			submit: func(_ context.Context, ids []string) (string, int, error) {
				batch = append(batch, ids...)
				return "batches/start", len(ids), nil
			},
			poll:   func(context.Context, string) (map[string]any, error) { return map[string]any{"abandoned": true}, nil },
			online: online(s, &listed), pollEvery: time.Millisecond,
		}.run(context.Background())
		t.Logf("the start's batch job took %v; online %v", batch, listed)
		if len(batch) != startupBatchMin {
			t.Errorf("control: the start's batch job took %v; want the %d other pending sessions", batch, startupBatchMin)
		}
		if slices.Contains(batch, id) || slices.Contains(listed, id) {
			t.Errorf("FAULT: the start's backfill put the session the deletion recovery owns in its batch job %v (online %v); its Drive replacement would wait for the job", batch, listed)
		}
		got := recoverAtTheStart(t, s, 0)
		t.Logf("after the recovery: summary %q %q; summarizer calls for it %d", got.SummaryStatus, got.Summary, s.summarizer.total(id))
		if n := s.summarizer.count("recovery", id); got.SummaryStatus != storage.SummaryCompleted || n != 1 {
			t.Errorf("FAULT: after the recovery the summary is %q after %d calls of the recovery; want it made online by one", got.SummaryStatus, n)
		}
	})

	t.Run("summaries on, a unit that refines", func(t *testing.T) {
		s := begin(t, 0, true)
		var listed []string
		s.summarizer.setPhase("backfill")
		summaryBackfill{store: s.store, online: online(s, &listed)}.run(context.Background())
		got := recoverAtTheStart(t, s, 20*time.Second)
		t.Logf("backfill listed %v; after the recovery: refinement %q, summary %q %q; summarizer calls for it: backfill %d, recovery %d",
			listed, got.RefinementStatus, got.SummaryStatus, got.Summary, s.summarizer.count("backfill", id), s.summarizer.count("recovery", id))
		if n := s.summarizer.count("backfill", id); n != 0 || slices.Contains(listed, id) {
			t.Errorf("FAULT: the start's backfill listed %v and called the summarizer %d times for the session the deletion recovery owns; want none", listed, n)
		}
		if got.SummaryStatus != storage.SummaryCompleted {
			t.Errorf("FAULT: after the recovery's refinement the summary is %q; want it made", got.SummaryStatus)
		}
		if n := s.summarizer.total(id); n != 1 {
			t.Errorf("FAULT: the session's summary took %d summarizer calls (backfill %d, recovery %d); want one, by the recovery's refinement",
				n, s.summarizer.count("backfill", id), s.summarizer.count("recovery", id))
		}
	})
}

// TestTheStartsBackfillAndTheDeletionRecoveryAgreeOnTheirSessions: the
// start's backfill (GetSessionsForStartBackfill) leaves out exactly the
// sessions whose summary the start's deletion recovery makes, by a
// refinement or by a summary of its own. The recovery visits the sessions
// of a splice still pending (PendingSplices) and of a lost cut
// (MissingCompletedSplices), and the rest it lists (DeletionsToRefine), and
// takes only those it owns (storage's DeletionRecoveryOwns): a pending or
// lost cut it cannot finish, of a session whose summary failed, is the
// backfill's. A person's backfill (GetSessionsForBackfill) still lists them
// all. Every other backfillable session is the start's backfill's. The
// recovery runs here with a refinement and a summary that only note the
// session they are called for.
func TestTheStartsBackfillAndTheDeletionRecoveryAgreeOnTheirSessions(t *testing.T) {
	runParallel(t)
	const (
		owedSummary         = "20261120080125" // spliced, summary pending: the recovery's
		pendingSplice       = "20261120080126" // splice pending, summary pending: the recovery's
		failedSummary       = "20261120080127" // spliced, summary failed: the backfill's
		plainPending        = "20261120080128" // no deletion, summary pending: the backfill's
		noAudio             = "20261120080129" // spliced, no audio to refine, summary pending: the backfill's
		cutOffRunning       = "20261120080130" // spliced, summary cut off running, made pending at the start: the recovery's
		pendingSpliceFailed = "20261120080131" // splice pending, summary failed: the backfill's
		lostCutFailed       = "20261120080132" // spliced, the cut recording lost, summary failed: the backfill's
	)
	store, dir := deletionOwingItsSummary(t, owedSummary)
	for _, id := range []string{pendingSplice, failedSummary, plainPending, noAudio, cutOffRunning, pendingSpliceFailed, lostCutFailed} {
		recording := endedResumeSession(t, store, dir, id)
		if _, err := store.DB().Exec(`UPDATE sessions SET refinement_status = ?, summary_status = ? WHERE id = ?`,
			storage.RefinementCompleted, storage.SummaryPending, id); err != nil {
			t.Fatal(err)
		}
		if id == plainPending {
			continue
		}
		spliced := 1
		if id == pendingSplice || id == pendingSpliceFailed {
			spliced = 0
		}
		if _, err := store.DB().Exec(`INSERT INTO deleted_segments(session_id, audio_path, start, end, sha256_before, sha256_after, splice_complete, deleted_at)
			VALUES(?, ?, 1, 2, 'before', 'after', ?, '2026-11-20T09:00:00Z')`, id, recording, spliced); err != nil {
			t.Fatal(err)
		}
	}
	for id, set := range map[string]string{
		failedSummary:       `summary_status = 'failed'`,
		noAudio:             `refinement_status = 'no_audio', audio_path = ''`,
		cutOffRunning:       `summary_status = 'running'`,
		pendingSpliceFailed: `summary_status = 'failed'`,
		lostCutFailed:       `summary_status = 'failed', drive_replace_pending = 1`,
	} {
		if _, err := store.DB().Exec(`UPDATE sessions SET `+set+` WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(filepath.Join(dir, lostCutFailed+".mp3")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecoverInterruptedSummaries(); err != nil { // as the start does, before either pass
		t.Fatal(err)
	}

	everyone, err := store.GetSessionsForBackfill()
	if err != nil {
		t.Fatal(err)
	}
	start, err := store.GetSessionsForStartBackfill()
	if err != nil {
		t.Fatal(err)
	}
	refine, err := store.DeletionsToRefine()
	if err != nil {
		t.Fatal(err)
	}
	pending, err := store.PendingSplices(dir)
	if err != nil {
		t.Fatal(err)
	}
	lost, err := store.MissingCompletedSplices(dir)
	if err != nil {
		t.Fatal(err)
	}
	visits := slices.Clone(refine)
	for _, span := range slices.Concat(pending, lost) {
		if !slices.Contains(visits, span.SessionID) {
			visits = append(visits, span.SessionID)
		}
	}
	var (
		mu    sync.Mutex
		takes []string
	)
	take := func(id string) error {
		mu.Lock()
		defer mu.Unlock()
		if !slices.Contains(takes, id) {
			takes = append(takes, id)
		}
		return nil
	}
	runner := testDeleteRunner(t, &segmentDeleteRunner{
		store:     store,
		audioDir:  func() string { return dir },
		refine:    func(_ context.Context, id, _ string, _ time.Time) error { return take(id) },
		summarize: func(_ context.Context, id string, _ time.Time) error { return take(id) },
	})
	if _, err := runner.recoverPendingSplices(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	t.Logf("a person's backfill %v; the start's backfill %v; the recovery visits %v (DeletionsToRefine %v) and takes %v", everyone, start, visits, refine, takes)

	for _, id := range []string{owedSummary, pendingSplice, cutOffRunning} {
		if !slices.Contains(everyone, id) || !slices.Contains(takes, id) {
			t.Errorf("control: session %s is not both backfillable (%v) and taken by the recovery (%v); the case does not test the skip", id, everyone, takes)
		}
	}
	for _, id := range []string{pendingSpliceFailed, lostCutFailed} {
		if !slices.Contains(start, id) || !slices.Contains(visits, id) {
			t.Errorf("control: session %s is not both in the start's backfill (%v) and visited by the recovery (%v); the case does not test the recovery's ownership", id, start, visits)
		}
	}
	for _, id := range everyone {
		if inStart, taken := slices.Contains(start, id), slices.Contains(takes, id); inStart == taken {
			t.Errorf("FAULT: session %s: in the start's backfill %v, taken by the start's deletion recovery %v; want exactly one", id, inStart, taken)
		}
	}
	for _, id := range takes {
		if !slices.Contains(visits, id) {
			t.Errorf("FAULT: the recovery took %s, which it does not visit", id)
		}
	}
	for _, id := range start {
		if !slices.Contains(everyone, id) {
			t.Errorf("FAULT: the start's backfill lists %s, which a person's backfill does not", id)
		}
	}
	for _, id := range []string{failedSummary, plainPending, noAudio, pendingSpliceFailed, lostCutFailed} {
		if !slices.Contains(start, id) {
			t.Errorf("FAULT: the start's backfill does not list %s, which no recovery makes", id)
		}
	}
}

// heldFirstSummarizer holds its first call until release is closed; later
// calls answer at once. It counts every call.
type heldFirstSummarizer struct {
	calls            atomic.Int32
	entered, release chan struct{}
	once             sync.Once
}

func newHeldFirstSummarizer() *heldFirstSummarizer {
	return &heldFirstSummarizer{entered: make(chan struct{}), release: make(chan struct{})}
}

func (s *heldFirstSummarizer) hold() {
	if s.calls.Add(1) == 1 {
		s.once.Do(func() { close(s.entered) })
		<-s.release
	}
}

func (s *heldFirstSummarizer) Summarize(context.Context, string, string) (string, string, string, string, error) {
	s.hold()
	return "new title", "new summary", "general", "{}", nil
}

func (s *heldFirstSummarizer) SummarizeWithPreset(_ context.Context, _, _, _ string) (string, string, string, error) {
	s.hold()
	return "new title", "new summary", "{}", nil
}

func (s *heldFirstSummarizer) SummarizeReported(context.Context, string, string) (string, string, string, string, string, error) {
	s.hold()
	return "new title", "new summary", "general", "{}", "model", nil
}

// TestTheDeletionRecoveryLeavesASummaryTheStartsBackfillRuns fails if the
// start's deletion recovery takes a session whose summary the start's
// backfill is making (review finding A). On a unit that refines, a
// deletion's session whose refinement completed and whose summary failed is
// the backfill's (storage's deletionRecoveryOwns does not hold it). The
// backfill's summary start makes it running, and main runs the recovery
// beside the backfill: a recovery that took a running summary's session
// refined the completed refinement again, and its commit made a second
// summary. The control: the recovery after the backfill ended refines
// nothing.
func TestTheDeletionRecoveryLeavesASummaryTheStartsBackfillRuns(t *testing.T) {
	runParallel(t)
	const id = "20261120080125"
	begin := func(t *testing.T, summarizer session.Summarizer) (*storage.SQLiteStore, *transcriptions, *segmentDeleteRunner) {
		t.Helper()
		store, dir := deletionOwingItsSummary(t, id)
		if _, err := store.DB().Exec(`UPDATE sessions SET summary_status = ? WHERE id = ?`, storage.SummaryFailed, id); err != nil {
			t.Fatal(err)
		}
		refine, err := store.DeletionsToRefine()
		if err != nil {
			t.Fatal(err)
		}
		atStart, err := store.GetSessionsForStartBackfill()
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(refine, id) || !slices.Contains(atStart, id) {
			t.Fatalf("UNKNOWN: DeletionsToRefine %v, the start's backfill %v; the case needs the session the backfill's alone", refine, atStart)
		}
		manager := session.NewManager(store, nil, summarizer, nil, session.NewDetector(time.Hour), 0)
		t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
		heard := &transcriptions{}
		manager.SetBatchTranscriber(heard)
		return store, heard, deletionRunnerOf(t, store, manager, dir)
	}

	for _, overlap := range []bool{false, true} {
		t.Run(map[bool]string{false: "control: the recovery after the backfill ended", true: "the recovery while the backfill's summary runs"}[overlap], func(t *testing.T) {
			summarizer := newHeldFirstSummarizer()
			store, heard, runner := begin(t, summarizer)
			backfilled := make(chan struct{})
			go func() {
				defer close(backfilled)
				summaryBackfill{store: store, online: newOnlineSummaries(store, fixedSummarizerOf(summarizer), &recordingBroadcaster{}, func(string) {})}.run(context.Background())
			}()
			select {
			case <-summarizer.entered:
			case <-time.After(10 * time.Second):
				t.Fatal("control: the start's backfill made no summarizer call")
			}
			if !overlap {
				close(summarizer.release)
				<-backfilled
			}
			during, err := store.DeletionsToRefine()
			if err != nil {
				t.Fatal(err)
			}
			runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
			if overlap {
				close(summarizer.release)
				<-backfilled
			}
			final, _ := summaryMade(t, store, id, 5*time.Second)
			t.Logf("DeletionsToRefine when the recovery ran %v; transcribed %v; refinement %q, summary %q %q; %d summarizer calls",
				during, heard.list(), final.RefinementStatus, final.SummaryStatus, final.Summary, summarizer.calls.Load())
			if final.SummaryStatus != storage.SummaryCompleted {
				t.Errorf("control: the summary is %q; want the backfill's, completed", final.SummaryStatus)
			}
			if len(heard.list()) != 0 || summarizer.calls.Load() != 1 {
				t.Errorf("FAULT: the recovery refined the session (transcribed %v) and it took %d summarizer calls; want no refinement and the backfill's one call", heard.list(), summarizer.calls.Load())
			}
		})
	}

	t.Run("the recovery while the start's batch job holds the summary", func(t *testing.T) {
		summarizer := &countingSummarizer{}
		store, heard, runner := begin(t, summarizer)
		batch, err := startBatchSummaries(store, []string{id})
		if err != nil || len(batch.claims) != 1 {
			t.Fatalf("control: the batch job's start took %d summaries (%v); want the session's", len(batch.claims), err)
		}
		during, err := store.DeletionsToRefine()
		if err != nil {
			t.Fatal(err)
		}
		runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
		final, err := store.GetSession(id)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("DeletionsToRefine with the batch job's summary running %v; transcribed %v; refinement %q, summary %q; %d online summarizer calls",
			during, heard.list(), final.RefinementStatus, final.SummaryStatus, summarizer.calls.Load())
		if slices.Contains(during, id) || len(heard.list()) != 0 || summarizer.calls.Load() != 0 {
			t.Errorf("FAULT: while the batch job holds the summary the recovery listed the session (%v), transcribed %v and made %d summaries; want none: the batch job makes it", during, heard.list(), summarizer.calls.Load())
		}
	})
}

// recoveredAfterTheBackfill runs the start's two passes over store as main
// starts them, the summary backfill first and then the deletion recovery,
// with a manager whose summarizer is summarizer (nil: summaries off, and no
// backfill runs) on a unit that refines nothing. It returns the sessions the
// backfill listed, the summarizer calls of each pass, and the session id as
// the recovery left it.
func recoveredAfterTheBackfill(t *testing.T, store *storage.SQLiteStore, dir, id string, summarizer *sessionSummaries) (listed []string, backfillCalls, recoveryCalls int, got storage.Session) {
	t.Helper()
	var sum session.Summarizer
	if summarizer != nil {
		sum = summarizer
	}
	manager := session.NewManager(store, nil, sum, nil, session.NewDetector(time.Hour), 0)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	runner := deletionRunnerOf(t, store, manager, dir)
	if summarizer != nil {
		summarizer.setPhase("backfill")
		online := newOnlineSummaries(store, fixedSummarizerOf(summarizer), &recordingBroadcaster{}, func(string) {})
		summaryBackfill{store: store, online: func(ctx context.Context, ids []string) {
			listed = append(listed, ids...)
			online(ctx, ids)
		}}.run(context.Background())
		summarizer.setPhase("recovery")
	}
	runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
	got, _ = summaryMade(t, store, id, 0)
	if summarizer != nil {
		backfillCalls, recoveryCalls = summarizer.count("backfill", id), summarizer.count("recovery", id)
	}
	return listed, backfillCalls, recoveryCalls, got
}

// TestTheStartsDeletionRecoveryMakesTheSummaryOfACutItCannotFinish fails if
// the start makes no summary for a deletion's session whose pending or lost
// cut the start's deletion recovery cannot finish (review finding B). The
// start's backfill leaves the session to the recovery
// (GetSessionsForStartBackfill), and the recovery, which refines nothing
// then, must make the summary itself; Drive's replacement still waits for the
// open splice. The controls: a cut the recovery finishes, or finds finished,
// makes the summary through its refinement's route.
func TestTheStartsDeletionRecoveryMakesTheSummaryOfACutItCannotFinish(t *testing.T) {
	runParallel(t)
	const id = "20261120080125"
	exec := func(t *testing.T, store *storage.SQLiteStore, q string, args ...any) {
		t.Helper()
		if _, err := store.DB().Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, store *storage.SQLiteStore, recording string)
	}{
		{"control: the splice done, the recording present", func(*testing.T, *storage.SQLiteStore, string) {}},
		{"control: the splice pending, the recording already cut", func(t *testing.T, store *storage.SQLiteStore, recording string) {
			hash, err := recordingname.SHA256(recording)
			if err != nil {
				t.Fatal(err)
			}
			exec(t, store, `UPDATE deleted_segments SET splice_complete = 0, sha256_after = ? WHERE session_id = ?`, hash, id)
		}},
		{"the splice pending, the recording neither before nor after the cut", func(t *testing.T, store *storage.SQLiteStore, _ string) {
			exec(t, store, `UPDATE deleted_segments SET splice_complete = 0 WHERE session_id = ?`, id)
		}},
		{"the splice pending, the recording missing, no Drive to restore it from", func(t *testing.T, store *storage.SQLiteStore, recording string) {
			exec(t, store, `UPDATE deleted_segments SET splice_complete = 0 WHERE session_id = ?`, id)
			if err := os.Remove(recording); err != nil {
				t.Fatal(err)
			}
		}},
		{"the splice done, the recording lost, no Drive to restore it from", func(t *testing.T, _ *storage.SQLiteStore, recording string) {
			if err := os.Remove(recording); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, dir := deletionOwingItsSummary(t, id)
			tc.setup(t, store, filepath.Join(dir, id+".mp3"))
			person, err := store.GetSessionsForBackfill()
			if err != nil {
				t.Fatal(err)
			}
			atStart, err := store.GetSessionsForStartBackfill()
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(person, id) || slices.Contains(atStart, id) {
				t.Fatalf("UNKNOWN: a person's backfill %v, the start's %v; the case needs the session the recovery's", person, atStart)
			}
			listed, backfill, recovery, got := recoveredAfterTheBackfill(t, store, dir, id, &sessionSummaries{})
			t.Logf("the start's backfill listed %v; summary %q after %d backfill and %d recovery summarizer calls; drive_replace_pending %v",
				listed, got.SummaryStatus, backfill, recovery, got.DriveReplacePending)
			if slices.Contains(listed, id) || backfill != 0 {
				t.Errorf("control: the start's backfill listed %v and called the summarizer %d times for the recovery's session; want none", listed, backfill)
			}
			if got.SummaryStatus != storage.SummaryCompleted || recovery != 1 {
				t.Errorf("FAULT: after the start the summary is %q after %d recovery summarizer calls; want it made by one", got.SummaryStatus, recovery)
			}
		})
	}
}

// TestTheDeletionRecoveryLeavesTheSummaryOfACutItDoesNotOwnToTheBackfill
// fails if the start's deletion recovery makes the summary of a session
// whose pending or lost cut it cannot finish when it does not own the
// session (storage's DeletionRecoveryOwns). A session whose refinement
// completed and whose summary failed is the start's backfill's
// (GetSessionsForStartBackfill), and main runs the backfill beside the
// recovery. Here the backfill runs inside the recovery's window: in the
// recovery's call of its summary, before that summary starts, or after the
// recovery when it makes none. A recovery that summarized the session made
// its second summary. The control: the same cut of a session whose summary
// is pending, which the recovery owns and the backfill does not list, is
// summarized once, by the recovery.
func TestTheDeletionRecoveryLeavesTheSummaryOfACutItDoesNotOwnToTheBackfill(t *testing.T) {
	runParallel(t)
	const id = "20261120080125"
	pendingSplice := func(t *testing.T, store *storage.SQLiteStore, _ string) {
		t.Helper()
		if _, err := store.DB().Exec(`UPDATE deleted_segments SET splice_complete = 0 WHERE session_id = ?`, id); err != nil {
			t.Fatal(err)
		}
	}
	lostCut := func(t *testing.T, _ *storage.SQLiteStore, recording string) {
		t.Helper()
		if err := os.Remove(recording); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		cut    func(t *testing.T, store *storage.SQLiteStore, recording string)
		failed bool
	}{
		{"a pending splice, the summary failed", pendingSplice, true},
		{"a lost cut, the summary failed", lostCut, true},
		{"control: a pending splice, the summary pending", pendingSplice, false},
		{"control: a lost cut, the summary pending", lostCut, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, dir := deletionOwingItsSummary(t, id)
			tc.cut(t, store, filepath.Join(dir, id+".mp3"))
			if tc.failed {
				if _, err := store.DB().Exec(`UPDATE sessions SET summary_status = ?, summary_error = 'an earlier failure' WHERE id = ?`, storage.SummaryFailed, id); err != nil {
					t.Fatal(err)
				}
			}
			atStart, err := store.GetSessionsForStartBackfill()
			if err != nil {
				t.Fatal(err)
			}
			if slices.Contains(atStart, id) != tc.failed {
				t.Fatalf("UNKNOWN: the start's backfill lists %v; the case needs the session in it only when its summary failed (%t)", atStart, tc.failed)
			}

			summarizer := &sessionSummaries{}
			manager := session.NewManager(store, nil, summarizer, nil, session.NewDetector(time.Hour), 0)
			t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
			runner := deletionRunnerOf(t, store, manager, dir)
			var listed []string
			var backfilled sync.Once
			backfill := func() {
				backfilled.Do(func() {
					summarizer.setPhase("backfill")
					defer summarizer.setPhase("recovery")
					online := newOnlineSummaries(store, fixedSummarizerOf(summarizer), &recordingBroadcaster{}, func(string) {})
					summaryBackfill{store: store, online: func(ctx context.Context, ids []string) {
						listed = append(listed, ids...)
						online(ctx, ids)
					}}.run(context.Background())
				})
			}
			summarize := runner.summarize
			runner.summarize = func(ctx context.Context, sessionID string, startedAt time.Time) error {
				backfill()
				return summarize(ctx, sessionID, startedAt)
			}
			summarizer.setPhase("recovery")
			runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
			backfill()

			got, _ := summaryMade(t, store, id, 5*time.Second)
			backfillCalls, recoveryCalls := summarizer.count("backfill", id), summarizer.count("recovery", id)
			t.Logf("the start's backfill listed %v; summary %q after %d backfill and %d recovery summarizer calls", listed, got.SummaryStatus, backfillCalls, recoveryCalls)
			if got.SummaryStatus != storage.SummaryCompleted {
				t.Errorf("FAULT: after the start the summary is %q; want it made", got.SummaryStatus)
			}
			if tc.failed {
				if backfillCalls != 1 || recoveryCalls != 0 {
					t.Errorf("FAULT: the session's summary took %d summarizer calls, %d by the start's backfill and %d by the deletion recovery; want the backfill's one", backfillCalls+recoveryCalls, backfillCalls, recoveryCalls)
				}
				return
			}
			if slices.Contains(listed, id) || backfillCalls != 0 || recoveryCalls != 1 {
				t.Errorf("control: the start's backfill listed %v; %d backfill and %d recovery summarizer calls; want the recovery's one", listed, backfillCalls, recoveryCalls)
			}
		})
	}
}

// TestWithSummariesOffTheDeletionRecoveryMakesThePendingSummaryOfACutItDoesNotOwn
// fails if, with summaries off, the start leaves pending the summary of a
// session whose cut the start's deletion recovery cannot finish and does
// not own (storage's DeletionRecoveryOwns), such as one with no audio to
// refine. The start runs no backfill with summaries off (main), so the
// recovery makes that summary, once. A session the start's automatic retry
// owes (storage's StartRetryOwns) is that retry's whatever the setting: the
// recovery leaves it, and the retry's end makes it
// (summarizeOwedAfterRetry). With summaries on the backfill makes such a
// summary (TestTheDeletionRecoveryLeavesTheSummaryOfACutItDoesNotOwnToTheBackfill).
// The control: with summaries off a failed summary is left as it is, as for
// a session the recovery owns.
func TestWithSummariesOffTheDeletionRecoveryMakesThePendingSummaryOfACutItDoesNotOwn(t *testing.T) {
	runParallel(t)
	const id = "20261120080125"
	lostCut := func(t *testing.T, _ *storage.SQLiteStore, dir string) {
		t.Helper()
		if err := os.Remove(filepath.Join(dir, id+".mp3")); err != nil {
			t.Fatal(err)
		}
	}
	pendingSplice := func(t *testing.T, store *storage.SQLiteStore, _ string) {
		t.Helper()
		if _, err := store.DB().Exec(`UPDATE deleted_segments SET splice_complete = 0 WHERE session_id = ?`, id); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name      string
		row       string // the session's change from deletionOwingItsSummary, of id
		cut       func(t *testing.T, store *storage.SQLiteStore, dir string)
		retryOwes bool   // the start's automatic retry owes the refinement
		want      string // the summary's status after the start
		recovery  int32  // the summaries the deletion recovery makes
	}{
		{"a lost cut of a session with no audio to refine", `UPDATE sessions SET refinement_status = 'no_audio', audio_path = '' WHERE id = ?`, lostCut, false, storage.SummaryCompleted, 1},
		{"a lost cut of a session whose refinement the start's retry owes", `UPDATE sessions SET refinement_status = 'failed', refinement_resume = 'pending', refinement_resume_generation = deletion_generation WHERE id = ?`, lostCut, true, storage.SummaryCompleted, 0},
		{"control: a pending splice and the summary failed", `UPDATE sessions SET summary_status = 'failed', summary_error = 'an earlier failure' WHERE id = ?`, pendingSplice, false, storage.SummaryFailed, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, dir := deletionOwingItsSummary(t, id)
			if _, err := store.DB().Exec(tc.row, id); err != nil {
				t.Fatal(err)
			}
			tc.cut(t, store, dir)
			// The start's recovery, which reads the sessions its retry owns.
			recovery := recoverAtStart(store)
			owns, err := store.DeletionRecoveryOwns(id)
			if err != nil {
				t.Fatal(err)
			}
			retryOwns := store.StartRetryOwns(id)
			pending, err := store.PendingSplices(dir)
			if err != nil {
				t.Fatal(err)
			}
			lost, err := store.MissingCompletedSplices(dir)
			if err != nil {
				t.Fatal(err)
			}
			var cuts []string
			for _, span := range slices.Concat(pending, lost) {
				cuts = append(cuts, span.SessionID)
			}
			if owns || retryOwns != tc.retryOwes || !slices.Contains(cuts, id) {
				t.Fatalf("UNKNOWN: the recovery owns it %t, the retry %t, the recovery's cuts %v; the case needs an unfinished cut the recovery does not own, and the retry's ownership %t", owns, retryOwns, cuts, tc.retryOwes)
			}

			manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0) // summaries off
			t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
			runner := deletionRunnerOf(t, store, manager, dir)
			if runner.summarizes() {
				t.Fatal("UNKNOWN: summaries are on; the case needs them off")
			}
			var retrying atomic.Bool
			var recoveryMade, retryMade atomic.Int32
			summarize := runner.summarize
			runner.summarize = func(ctx context.Context, sessionID string, startedAt time.Time) error {
				if sessionID == id {
					if retrying.Load() {
						retryMade.Add(1)
					} else {
						recoveryMade.Add(1)
					}
				}
				return summarize(ctx, sessionID, startedAt)
			}
			runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
			afterRecovery, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			if tc.retryOwes {
				// The retry's entry check refuses it, an end that makes no
				// summary: its summarizeOwed makes the pending one.
				retrying.Store(true)
				if owed := store.StartRetries(); !slices.Contains(owed, id) {
					t.Fatalf("UNKNOWN: the start's retries %v; the case needs the session's", owed)
				}
				recovery.retryRefused = func(context.Context, string) error {
					return errors.New("no recording is available on this unit or Drive")
				}
				recovery.summarizeOwed = runner.summarizeOwedAfterRetry
				recovery.retry(context.Background(), newWarningsRegistry(), runner.retryRefinement)
				recovery.retries.Wait()
			}
			got, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("after the deletion recovery: summary %q; after the start: summary %q; summaries made by the recovery %d, by the retry %d",
				afterRecovery.SummaryStatus, got.SummaryStatus, recoveryMade.Load(), retryMade.Load())
			if got.SummaryStatus != tc.want {
				t.Errorf("FAULT: with summaries off the start left the summary %q; want %q", got.SummaryStatus, tc.want)
			}
			if recoveryMade.Load() != tc.recovery {
				t.Errorf("FAULT: the deletion recovery made %d summaries of the session; want %d", recoveryMade.Load(), tc.recovery)
			}
			if tc.retryOwes && retryMade.Load() != 1 {
				t.Errorf("FAULT: the retry the session is owed made %d summaries of it; want the one", retryMade.Load())
			}
		})
	}
}

// TestTheStartsDeletionRecoveryMakesEverySummaryTheBackfillLeavesToIt fails
// if a summary the start's backfill would have made, and leaves to the
// start's deletion recovery, is not made by the recovery (review finding C):
// a failed summary, or an empty one still owed, of a session whose
// refinement is pending with no mark (a kept recording's write, where this
// unit refines nothing) on a unit that refines nothing. The backfill's rule
// (storage's SummaryBackfillable) decides it, not the pending status alone.
// The control: with summaries off the start runs no backfill, and the
// recovery leaves a failed summary failed.
func TestTheStartsDeletionRecoveryMakesEverySummaryTheBackfillLeavesToIt(t *testing.T) {
	runParallel(t)
	const id = "20261120080125"
	for _, tc := range []struct {
		name, set string
		on        bool
	}{
		{"a failed summary", `summary_status = 'failed', summary_error = 'an earlier failure'`, true},
		{"an empty summary still owed", `summary_status = 'completed', summary = '', summarized_revision = refined_revision + 1`, true},
		{"control: summaries off, a failed summary", `summary_status = 'failed', summary_error = 'an earlier failure'`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, dir := deletionOwingItsSummary(t, id)
			// The refinement is pending with no mark, as a kept recording's
			// write leaves it where this unit refines nothing.
			if _, err := store.DB().Exec(`UPDATE sessions SET refinement_status = 'pending', refinement_resume = '', `+tc.set+` WHERE id = ?`, id); err != nil {
				t.Fatal(err)
			}
			person, err := store.GetSessionsForBackfill()
			if err != nil {
				t.Fatal(err)
			}
			atStart, err := store.GetSessionsForStartBackfill()
			if err != nil {
				t.Fatal(err)
			}
			refine, err := store.DeletionsToRefine()
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(person, id) || slices.Contains(atStart, id) || !slices.Contains(refine, id) {
				t.Fatalf("UNKNOWN: a person's backfill %v, the start's %v, DeletionsToRefine %v; the case needs the session the recovery's", person, atStart, refine)
			}
			var summarizer *sessionSummaries
			if tc.on {
				summarizer = &sessionSummaries{}
			}
			listed, backfill, recovery, got := recoveredAfterTheBackfill(t, store, dir, id, summarizer)
			t.Logf("the start's backfill listed %v; summary %q %q after %d backfill and %d recovery summarizer calls",
				listed, got.SummaryStatus, got.Summary, backfill, recovery)
			if !tc.on {
				if got.SummaryStatus != storage.SummaryFailed {
					t.Errorf("FAULT: with summaries off the recovery left the failed summary %q; want it failed, as no backfill runs", got.SummaryStatus)
				}
				return
			}
			if slices.Contains(listed, id) || backfill != 0 {
				t.Errorf("control: the start's backfill listed %v and called the summarizer %d times for the recovery's session; want none", listed, backfill)
			}
			if got.SummaryStatus != storage.SummaryCompleted || got.Summary != "summary of "+id || recovery != 1 {
				t.Errorf("FAULT: after the start the summary is %q %q after %d recovery summarizer calls; want it made by one", got.SummaryStatus, got.Summary, recovery)
			}
		})
	}
}

// TestTheDeletionRecoveryMakesAnOwedEmptySummaryWhenItsRestoreFails fails if
// the start's deletion recovery, on a unit that refines, leaves unmade the
// empty summary a session still owes when the restore of the session's
// recording fails. The session is the recovery's (the deletion left its
// refinement pending), so the start's backfill does not list it
// (GetSessionsForStartBackfill), and the failure's commit starts no summary
// in place of a completed one (storage's FailRefinement): without the
// recovery's own summary it waited for the next start's backfill. The
// summary is made at the first start, by one summarizer call, and the second
// start makes none. The control: with summaries off the recovery leaves the
// empty summary as it is.
func TestTheDeletionRecoveryMakesAnOwedEmptySummaryWhenItsRestoreFails(t *testing.T) {
	runParallel(t)
	const id = "20261120080125"
	for _, on := range []bool{true, false} {
		t.Run(map[bool]string{true: "summaries on", false: "control: summaries off"}[on], func(t *testing.T) {
			store, dir := deletionOwingItsSummary(t, id)
			// The deletion left the refinement pending, and the summary is
			// completed empty and still owed. No Drive replacement is owed, so
			// the missing recording is no lost cut, and no Drive restores it.
			if _, err := store.DB().Exec(`UPDATE sessions SET refinement_status = 'pending', refinement_resume = '', summary_status = 'completed', summary = '',
				summarized_revision = refined_revision + 1, drive_replace_pending = 0 WHERE id = ?`, id); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(dir, id+".mp3")); err != nil {
				t.Fatal(err)
			}
			person, err := store.GetSessionsForBackfill()
			if err != nil {
				t.Fatal(err)
			}
			atStart, err := store.GetSessionsForStartBackfill()
			if err != nil {
				t.Fatal(err)
			}
			refine, err := store.DeletionsToRefine()
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(person, id) || slices.Contains(atStart, id) || !slices.Contains(refine, id) {
				t.Fatalf("UNKNOWN: a person's backfill %v, the start's %v, DeletionsToRefine %v; the case needs the session the recovery's", person, atStart, refine)
			}

			summarizer := &sessionSummaries{}
			var sum session.Summarizer
			if on {
				sum = summarizer
			}
			// start runs one start of the app over store, as main runs it:
			// the store's recovery, the summary backfill (summaries on), then
			// the deletion recovery, on a unit that refines.
			start := func(phase string) ([]string, storage.Session) {
				t.Helper()
				var listed []string
				_ = recoverAtStart(store)
				manager := session.NewManager(store, nil, sum, nil, session.NewDetector(time.Hour), 0)
				t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
				manager.SetBatchTranscriber(&transcriptions{})
				runner := deletionRunnerOf(t, store, manager, dir)
				summarizer.setPhase(phase)
				if on {
					online := newOnlineSummaries(store, fixedSummarizerOf(summarizer), &recordingBroadcaster{}, func(string) {})
					summaryBackfill{store: store, online: func(ctx context.Context, ids []string) {
						listed = append(listed, ids...)
						online(ctx, ids)
					}}.run(context.Background())
				}
				runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
				row, err := store.GetSession(id)
				if err != nil {
					t.Fatal(err)
				}
				return listed, row
			}
			listed1, first := start("start 1")
			listed2, second := start("start 2")
			t.Logf("start 1: backfill listed %v; refinement %q %q, summary %q %q after %d summarizer calls; start 2: backfill listed %v; summary %q %q after %d summarizer calls",
				listed1, first.RefinementStatus, first.RefinementError, first.SummaryStatus, first.Summary, summarizer.count("start 1", id),
				listed2, second.SummaryStatus, second.Summary, summarizer.count("start 2", id))
			if first.RefinementStatus != storage.RefinementFailed {
				t.Errorf("control: after start 1 the refinement is %q; want the restore's failure recorded", first.RefinementStatus)
			}
			if !on {
				if first.SummaryStatus != storage.SummaryCompleted || first.Summary != "" || summarizer.total(id) != 0 {
					t.Errorf("FAULT: with summaries off start 1 left the summary %q %q after %d summarizer calls; want it completed empty, as it was", first.SummaryStatus, first.Summary, summarizer.total(id))
				}
				return
			}
			if first.SummaryStatus != storage.SummaryCompleted || first.Summary != "summary of "+id || summarizer.count("start 1", id) != 1 {
				t.Errorf("FAULT: after start 1 the summary is %q %q after %d summarizer calls; want it made by one", first.SummaryStatus, first.Summary, summarizer.count("start 1", id))
			}
			if n := summarizer.count("start 2", id); n != 0 {
				t.Errorf("FAULT: start 2 made %d more summaries of the session; want none", n)
			}
		})
	}
}

// TestARefusedFailureWriteLeavesTheOwedSummaryToTheNextStartsRetry fails if
// the start's deletion recovery makes the summary a session still owes after
// the store refused to record its refinement's failure: the attempt failed
// (refinementAttemptFailed), but its mark stays, and the next start's
// recovery owes the session's refinement its automatic retry, whose end makes
// that summary. It is made once across the two starts: none at the first,
// one at the next. The store refuses the failure's write by a trigger. The
// control: the failure recorded, the first start makes the summary, and the
// next none (TestTheDeletionRecoveryMakesAnOwedEmptySummaryWhenItsRestoreFails).
func TestARefusedFailureWriteLeavesTheOwedSummaryToTheNextStartsRetry(t *testing.T) {
	runParallel(t)
	const id = "20261120080125"
	for _, refused := range []bool{true, false} {
		t.Run(map[bool]string{true: "the failure's write refused", false: "control: the failure recorded"}[refused], func(t *testing.T) {
			store, dir := deletionOwingItsSummary(t, id)
			// The deletion left the refinement pending, and the summary is
			// completed empty and still owed; the recording is gone, and no
			// Drive restores it.
			if _, err := store.DB().Exec(`UPDATE sessions SET refinement_status = 'pending', refinement_resume = '', summary_status = 'completed', summary = '',
				summarized_revision = refined_revision + 1, drive_replace_pending = 0 WHERE id = ?`, id); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(dir, id+".mp3")); err != nil {
				t.Fatal(err)
			}
			if refused {
				if _, err := store.DB().Exec(`CREATE TRIGGER refuse_the_failure BEFORE UPDATE OF refinement_status ON sessions
					WHEN NEW.refinement_status = 'failed' AND OLD.refinement_status != 'failed'
					BEGIN SELECT RAISE(ABORT, 'the failure write is refused'); END`); err != nil {
					t.Fatal(err)
				}
			}
			// start runs one start of the app over store, as main runs it,
			// summaries on, on a unit that refines: the store's recovery,
			// the summary backfill, the automatic retries and the deletion
			// recovery. It returns the session and the summaries it made.
			start := func() (storage.Session, string, int) {
				t.Helper()
				recovery := recoverAtStart(store)
				if _, err := store.RecoverInterruptedSummaries(); err != nil {
					t.Fatal(err)
				}
				summarizer := &sessionSummaries{}
				manager := session.NewManager(store, nil, summarizer, nil, session.NewDetector(time.Hour), 0)
				manager.SetBatchTranscriber(&transcriptions{})
				runner := deletionRunnerOf(t, store, manager, dir)
				recovery.retryRefused = runner.automaticRetryRefused
				recovery.summarizeOwed = runner.summarizeOwedAfterRetry
				summaryBackfill{store: store, online: newOnlineSummaries(store, fixedSummarizerOf(summarizer), &recordingBroadcaster{}, func(string) {})}.run(context.Background())
				recovery.retry(context.Background(), newWarningsRegistry(), runner.retryRefinement)
				recovery.retries.Wait()
				runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
				joinCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if err := manager.StopBackground(joinCtx); err != nil {
					t.Fatal(err)
				}
				row, err := store.GetSession(id)
				if err != nil {
					t.Fatal(err)
				}
				return row, resumeOf(t, store, id), summarizer.total(id)
			}
			first, firstResume, firstMade := start()
			if refused {
				if _, err := store.DB().Exec(`DROP TRIGGER refuse_the_failure`); err != nil {
					t.Fatal(err)
				}
			}
			second, secondResume, secondMade := start()
			t.Logf("start 1: refinement %q, resume %q, summary %q %q, %d summarizer calls; start 2: refinement %q, resume %q, summary %q %q, %d summarizer calls",
				first.RefinementStatus, firstResume, first.SummaryStatus, first.Summary, firstMade, second.RefinementStatus, secondResume, second.SummaryStatus, second.Summary, secondMade)
			want := map[bool][2]int{true: {0, 1}, false: {1, 0}}[refused]
			if firstMade != want[0] || secondMade != want[1] {
				t.Errorf("FAULT: the summary took %d summarizer calls at the first start and %d at the next; want %d and %d", firstMade, secondMade, want[0], want[1])
			}
			if second.SummaryStatus != storage.SummaryCompleted || second.Summary != "summary of "+id {
				t.Errorf("FAULT: after the two starts the summary is %q %q; want it made", second.SummaryStatus, second.Summary)
			}
		})
	}
}
