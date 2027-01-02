package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"google.golang.org/api/drive/v3"

	recordingname "github.com/sjawhar/ghost-wispr/internal/recording"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

type pendingSpliceOutcome struct {
	Span      storage.DeletedSpan
	Recovered bool
	Err       error
}

// refinementAfterSegmentDeletionError is why the refinement that the
// start's recovery of a segment deletion ran failed (err). Its outcome is on
// the session's row; the error is only logged
// (applyPendingSpliceRecoveryWarnings).
type refinementAfterSegmentDeletionError struct {
	sessionID string
	err       error
}

func (e refinementAfterSegmentDeletionError) Error() string {
	return fmt.Sprintf("refinement after segment deletion failed for session %s: %v", e.sessionID, e.err)
}

func (e refinementAfterSegmentDeletionError) Unwrap() error { return e.err }

// recoverAtStart runs recoverPendingSplices as the app starts and keeps its
// outcomes on /api/status, as work the stop cuts off and waits for
// (d.background.Run).
func (d *segmentDeleteRunner) recoverAtStart(ctx context.Context, source deletionRecordingSource, registry *warningsRegistry) {
	_ = d.background.Run(ctx, func(ctx context.Context) error {
		outcomes, err := d.recoverPendingSplices(ctx, source)
		applyPendingSpliceRecoveryWarnings(registry, outcomes)
		if err != nil {
			recordPendingSpliceRecoveryWarning(registry, err)
			return nil
		}
		recovered := 0
		for i := range outcomes {
			if outcomes[i].Recovered {
				recovered++
			}
		}
		if recovered > 0 {
			log.Printf("recovered %d pending segment splices", recovered)
		}
		return nil
	})
}

// recoverPendingSplices completes, as the app starts, recordings whose
// deletion transaction committed before its replacement file reached disk,
// restoring them from source (Drive, or nil when the app has none) as needed,
// then refines, and with it summarizes, every session whose deletion has its
// splice done but whose refinement or summary a stop cut off
// (storage.DeletionsToRefine): a splice found complete is not the end of the
// deletion, whose Drive replacement waits for both. A session whose pending
// or lost cut it cannot finish is not refined, and, when this recovery owns
// it (storage's DeletionRecoveryOwns), it makes the summary that session's
// deletion owes (summarizeOwedAfterDeletion): the start's summary backfill
// leaves every session this recovery owns to it (storage's
// GetSessionsForStartBackfill), and makes the summary of every other, such
// as one whose summary failed, but one the start's automatic retry owns.
// When this start runs no backfill (summaries off as main decided it:
// backfillAtStart), this recovery makes the pending summary of such a
// session too, but one the retry owns. Ownership is read as the start
// decided it (storage's StartRetryOwns), not after a retry's end. Drive's
// replacement still waits for the open splice. It returns one outcome per
// pending span and per session it refines only, so the caller owns the
// lifetime of each status warning.
func (d *segmentDeleteRunner) recoverPendingSplices(ctx context.Context, source deletionRecordingSource) (outcomes []pendingSpliceOutcome, err error) {
	audioDir := d.audioDir()
	pending, err := d.store.PendingSplices(audioDir)
	if err != nil {
		return nil, err
	}
	lost, err := d.store.MissingCompletedSplices(audioDir)
	if err != nil {
		return nil, err
	}
	outcomes = make([]pendingSpliceOutcome, 0, len(pending)+len(lost))
	refined := make(map[string]bool)
	recoveredRecordings := make(map[string]bool)
	// unfinished is, in order, each session one of whose cuts this recovery
	// could not finish; cutFinished, each session one of whose cuts it
	// finished, which refineAfterDeletion then refined.
	var unfinished []string
	cutFinished := make(map[string]bool)
	notFinished := func(sessionID string) {
		if !slices.Contains(unfinished, sessionID) {
			unfinished = append(unfinished, sessionID)
		}
	}
	for i := range lost {
		span := lost[i]
		key := span.SessionID + "\x00" + filepath.Base(span.AudioPath)
		if recoveredRecordings[key] {
			continue
		}
		recoveredRecordings[key] = true
		recovered, recoveryErr := d.recoverLostSplicedRecording(ctx, source, audioDir, &span)
		outcomes = append(outcomes, pendingSpliceOutcome{Span: span, Recovered: recovered, Err: recoveryErr})
		// A failed lost-cut recovery already has the actionable outcome and
		// must not also emit a second, generic Drive-refinement failure.
		refined[span.SessionID] = true
		if recovered {
			cutFinished[span.SessionID] = true
		} else {
			notFinished(span.SessionID)
		}
	}
	for i := range pending {
		span := pending[i]
		recovered, recoveryErr := d.recoverPendingSplice(ctx, source, audioDir, &span)
		outcomes = append(outcomes, pendingSpliceOutcome{Span: span, Recovered: recovered, Err: recoveryErr})
		// A splice recovered here was refined with it.
		refined[span.SessionID] = refined[span.SessionID] || recovered
		switch {
		case recovered:
			cutFinished[span.SessionID] = true
		case recoveryErr != nil:
			notFinished(span.SessionID)
		}
	}
	for _, sessionID := range unfinished {
		if cutFinished[sessionID] {
			continue
		}
		// A session this recovery does not own has its summary made by
		// another pass of this start, and a summary made here too would be
		// its second: the automatic retry's, for a session it owns
		// (storage's StartRetryOwns, as the start's recovery read it),
		// whatever the summaries setting (summarizeOwedAfterRetry); else
		// the backfill's, when this start runs it (backfillAtStart, as main
		// decided it). When it does not, the pending summary of such a
		// session is made here, as for one this recovery owns.
		owns, err := d.store.DeletionRecoveryOwns(sessionID)
		if err != nil {
			slog.Warn("the summary a segment deletion owes was not made after its cut could not be recovered: whether the start's recovery owns it could not be read", "session_id", sessionID, "error", err)
			continue
		}
		if !owns && (d.backfillAtStart || d.store.StartRetryOwns(sessionID)) {
			continue
		}
		if err := d.summarizeOwedAfterDeletion(ctx, sessionID); err != nil {
			slog.Warn("the summary a segment deletion owes was not made after its cut could not be recovered", "session_id", sessionID, "error", err)
		}
	}
	sessionIDs, err := d.store.DeletionsToRefine()
	if err != nil {
		return outcomes, err
	}
	for _, sessionID := range sessionIDs {
		if !refined[sessionID] {
			outcomes = append(outcomes, d.refineUnfinishedDeletion(ctx, source, audioDir, sessionID))
		}
	}
	return outcomes, nil
}

func (d *segmentDeleteRunner) recoverLostSplicedRecording(ctx context.Context, source deletionRecordingSource, audioDir string, first *storage.DeletedSpan) (bool, error) {
	unlock, done := d.locks.lockForRecovery(first.SessionID)
	defer done()

	session, err := d.store.GetSession(first.SessionID)
	if err != nil {
		return false, fmt.Errorf("get session %s for lost cut recovery: %w", first.SessionID, err)
	}
	recording := recordingname.Resolve(first.AudioPath, audioDir)
	if _, err := os.Stat(recording); err == nil {
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("stat lost cut recording %s: %w", recording, err)
	}
	if source == nil || session.GDriveFolderID == "" {
		return false, fmt.Errorf("recover lost cut recording %s: no Drive recording is available", recording)
	}
	files, err := source.ListFolderFiles(ctx, session.GDriveFolderID)
	if err != nil {
		return false, fmt.Errorf("list Drive recordings for lost cut %s: %w", recording, err)
	}
	var candidates []*drive.File
	for _, file := range files {
		name, ok := recordingname.LocalName(file.Name)
		if ok && strings.HasPrefix(file.MimeType, "audio/") && name == filepath.Base(recording) {
			candidates = append(candidates, file)
		}
	}
	downloaded, err := downloadDestination(recording)
	if err != nil {
		return false, err
	}
	if err := downloadDriveRecording(ctx, d.store, session.ID, session.GDriveFolderID, source, candidates, downloaded, recording, recordingname.FileName(recording), true); err != nil {
		_ = os.Remove(downloaded)
		return false, fmt.Errorf("restore pre-cut recording %s: %w", recording, err)
	}
	keepDownloaded := false
	defer func() {
		if !keepDownloaded {
			_ = os.Remove(downloaded)
		}
	}()
	spans, err := d.store.CompletedSplicesForRecording(first.SessionID, first.AudioPath)
	if err != nil {
		return false, err
	}
	if len(spans) == 0 {
		return false, fmt.Errorf("recover lost cut recording %s: no completed cut is recorded", recording)
	}
	hash, err := recordingname.SHA256(downloaded)
	if err != nil {
		return false, fmt.Errorf("hash restored pre-cut recording %s: %w", downloaded, err)
	}
	for i := range spans {
		span := &spans[i]
		if hash == span.SHA256After {
			continue
		}
		if hash != span.SHA256Before {
			return false, fmt.Errorf("restored pre-cut recording %s has SHA-256 %s, want %s", downloaded, hash, span.SHA256Before)
		}
		if err := d.resplice(ctx, downloaded, span); err != nil {
			return false, fmt.Errorf("recover lost cut recording %s: %w", recording, err)
		}
		if err := syncRecordingDirectory(downloaded); err != nil {
			return false, err
		}
		hash = span.SHA256After
	}
	if err := os.Rename(downloaded, recording); err != nil {
		return false, fmt.Errorf("install recovered cut recording %s: %w", recording, err)
	}
	if err := syncRecordingDirectory(recording); err != nil {
		return false, err
	}
	keepDownloaded = true
	unlock()
	return true, d.refineAfterDeletion(ctx, first.SessionID, session.AudioPath, session.StartedAt)
}

// refineAfterDeletion refines session sessionID, whose segment deletion the
// start's recovery finished, as an attempt at its refinement it starts
// (startRefinement), and returns why it failed
// (refinementAfterSegmentDeletionError), or nil. A start refused because
// another attempt's refinement runs gives way: that attempt's commit makes
// the refinement and the summary. On a unit that refines no recording, or
// for a session it owes none, no refinement is owed, and nothing warns; the
// summary the deletion still owes, if it is still pending, is made then
// (summarizeOwedAfterDeletion).
func (d *segmentDeleteRunner) refineAfterDeletion(ctx context.Context, sessionID, audioPath string, startedAt time.Time) error {
	ctx, err := d.startRefinement(ctx, sessionID)
	switch {
	case errors.Is(err, storage.ErrRefinementNotOwed):
		slog.Info("no refinement is owed after the segment deletion: this unit refines no recording, or the session cannot be refined", "session_id", sessionID)
		if err := d.summarizeOwedAfterDeletion(ctx, sessionID); err != nil {
			return refinementAfterSegmentDeletionError{sessionID: sessionID, err: err}
		}
		return nil
	case refinementGaveWay(err):
		slog.Info("the refinement after the segment deletion was not started: another attempt's refinement runs, and its outcome stands", "session_id", sessionID, "error", err)
		return nil
	case err != nil:
		return refinementAfterSegmentDeletionError{sessionID: sessionID, err: err}
	}
	if err := d.refine(ctx, sessionID, audioPath, startedAt); err != nil {
		return refinementAfterSegmentDeletionError{sessionID: sessionID, err: err}
	}
	return nil
}

// summarizeOwedAfterDeletion makes session sessionID's summary, where the
// start's summary backfill would have made it and no refinement of this
// recovery will: the refinement's start was refused (ErrRefinementNotOwed),
// or the recovery could not finish the session's cut, of a session it owns
// (storage's DeletionRecoveryOwns). The start's backfill does not list a
// session this recovery owns (storage's GetSessionsForStartBackfill), so
// this is that summary's one maker at the start.
//
// A pending summary is made whatever the summaries setting. It is the
// summary the deletion makes after its splice (DeleteRefinedSegmentAudio),
// which a stop cut off: without it the summary stays pending for good on a
// unit with summaries off, whose start runs no backfill, and the Drive
// replacement the deletion owes waits for it (gdrive's replacementReady), so
// Drive keeps the deleted words. While summaries are on (summarizes) one the
// backfill makes is made too: failed, or completed empty and still owed
// (storage's SummaryBackfillable). While they are off the start runs no
// backfill, and such a summary is left as it is: the summary path with no
// summarizer would complete a failed one with the text it kept. The
// setting read here is the current one (summarizes): whether a summarizer
// makes the summary now.
func (d *segmentDeleteRunner) summarizeOwedAfterDeletion(ctx context.Context, sessionID string) error {
	session, err := d.store.GetSession(sessionID)
	if err != nil {
		return fmt.Errorf("get session %s to summarize it: %w", sessionID, err)
	}
	return d.summarizeOwed(ctx, &session, "after its segment deletion")
}

// summarizeOwedAfterRetry makes session sessionID's summary after the
// start's automatic retry of its refinement ended as end, which made none
// (stopRecovery.summarizeOwed). The start's backfill left the session to
// that retry (storage's GetSessionsForStartBackfill), so this is that
// summary's one maker at the start, by summarizeOwedAfterDeletion's rule:
// a pending summary whatever the summaries setting, and while summaries are
// on one the backfill makes. It makes none for a session no longer ended
// (merged or discarded since) or a test session, and none after a failure
// (refinementAttemptFailed) that left the summary other than completed: the
// failure's write started that summary (storage's FailRefinement), which its
// commit made.
//
// Nor does it make one another attempt owns. The summary's start checks
// that in its own write (session.WithUnownedSummary, storage's
// StartUnownedSummary), so an attempt that starts after this read the
// session is seen too. Another attempt owns it while its start holds the
// session and has not claimed its transcription (seal_wait or restoring: a
// person's Retry pressed before the retry reached the session, say, whose
// refinement stays failed until it claims, so the retry's own start is
// refused, retryNotClaimed); while a deletion's cut of the recording is
// pending, after which the deletion makes the summary; and while its
// refinement is pending or running, unless the retry's wait for the sealed
// lines ended, which leaves the retry's own refinement pending. That
// attempt's commit makes the summary. The retry's own attempt writes no
// such mark: its mark is attempted, which stays after its wait for the
// sealed lines ended, and this then makes the summary.
func (d *segmentDeleteRunner) summarizeOwedAfterRetry(ctx context.Context, sessionID string, end retryEnd) error {
	current, err := d.store.GetSession(sessionID)
	if err != nil {
		return fmt.Errorf("get session %s to summarize it: %w", sessionID, err)
	}
	switch {
	case current.Status != storage.SessionEnded || current.TestSession:
		return nil
	case end == retryFailed && current.SummaryStatus != storage.SummaryCompleted:
		return nil
	}
	return d.summarizeOwed(session.WithUnownedSummary(ctx, end == retryWaitEnded), &current, "after its automatic refinement retry")
}

// summarizeOwed makes session's summary if the start owes it
// (summarizeOwedAfterDeletion's rule), as the session was read; after names
// the pass, for the error.
func (d *segmentDeleteRunner) summarizeOwed(ctx context.Context, session *storage.Session, after string) error {
	owed := session.SummaryStatus == storage.SummaryPending
	if !owed && d.summarizes() {
		var err error
		if owed, err = d.store.SummaryBackfillable(session.ID); err != nil {
			return fmt.Errorf("read whether session %s owes its summary: %w", session.ID, err)
		}
	}
	if !owed {
		return nil
	}
	if err := d.summarize(ctx, session.ID, session.StartedAt); err != nil {
		return fmt.Errorf("summarize session %s %s: %w", session.ID, after, err)
	}
	return nil
}

// refineUnfinishedDeletion runs the refinement, and with it the summary, of
// session sessionID, whose segment deletion has its splice done but whose
// refinement or summary a stop cut off, as the deletion runner runs them
// after its splice. A deletion of the session is refused while it runs, as
// during a splice recovery; one already under way finishes first, and the
// session is read as it left it.
//
// It is one attempt at the refinement, its restore included: it starts the
// attempt first (startRefinement), so the restore and the refinement write
// under its claim. A restore that fails is the attempt's outcome, recorded
// with its reason on the session's row (failRefinement), which also makes
// the summary the session is owed. Its commit starts no summary when the
// session's summary was completed (storage's FailRefinement): an empty one
// still owed then is made here (summarizeOwedAfterDeletion), since the
// start's backfill did not list a session this recovery owns, and the
// failure leaves it to no later pass of this start. A failure whose write
// the store refused is a failure too (refinementAttemptFailed), but it
// records nothing: the attempt's mark stays, and the next start's recovery
// owes the session its automatic retry, which makes the summary. The
// summary is not made here then: it is not pending, and storage's
// backfillable, which SummaryBackfillable reads, leaves out a session whose
// refinement_resume is seal_wait, restoring or attempted. A failed read of
// the session is not an outcome: it records nothing (decision D10), the
// attempt's mark stays, and the next start's recovery owes the session its
// automatic retry. A start refused because another attempt's refinement
// runs gives way to it.
func (d *segmentDeleteRunner) refineUnfinishedDeletion(ctx context.Context, source deletionRecordingSource, audioDir, sessionID string) pendingSpliceOutcome {
	ctx, startErr := d.startRefinement(ctx, sessionID)
	unlock, done := d.locks.lockForRecovery(sessionID)
	defer done()
	session, err := d.store.GetSession(sessionID)
	unlock()
	outcome := pendingSpliceOutcome{Span: storage.DeletedSpan{SessionID: sessionID, AudioPath: session.AudioPath}}
	switch {
	case errors.Is(startErr, storage.ErrRefinementNotOwed):
		slog.Info("no refinement is owed after the segment deletion: this unit refines no recording, or the session cannot be refined", "session_id", sessionID)
		if err := d.summarizeOwedAfterDeletion(ctx, sessionID); err != nil {
			outcome.Err = refinementAfterSegmentDeletionError{sessionID: sessionID, err: err}
		}
		return outcome
	case refinementGaveWay(startErr):
		slog.Info("the refinement after the segment deletion was not started: another attempt's refinement runs, and its outcome stands", "session_id", sessionID, "error", startErr)
		return outcome
	case startErr != nil:
		outcome.Err = refinementAfterSegmentDeletionError{sessionID: sessionID, err: startErr}
		return outcome
	case err != nil:
		outcome.Err = refinementAfterSegmentDeletionError{sessionID: sessionID, err: fmt.Errorf("get session %s to refine it: %w", sessionID, err)}
		return outcome
	}
	if err := d.restoreRefinementRecording(ctx, d.store, &session, audioDir, func(ctx context.Context, current storage.Session) (deletionRecordingSet, error) {
		return restoreDeletionRecordings(ctx, d.store, &current, audioDir, source, "")
	}); err != nil {
		if !refinementGaveWay(err) {
			// The session as the restore read it, before the failure's commit.
			summaryCompleted := session.SummaryStatus == storage.SummaryCompleted
			err = d.failRefinement(ctx, sessionID, session.StartedAt, err.Error(), fmt.Errorf("restore session %s to refine it: %w", sessionID, err))
			if summaryCompleted && refinementAttemptFailed(err) {
				if summaryErr := d.summarizeOwedAfterDeletion(ctx, sessionID); summaryErr != nil {
					err = errors.Join(err, summaryErr)
				}
			}
		}
		outcome.Err = refinementAfterSegmentDeletionError{sessionID: sessionID, err: err}
		return outcome
	}
	if session, err = d.store.GetSession(sessionID); err == nil {
		err = d.refine(ctx, sessionID, session.AudioPath, session.StartedAt)
	} else {
		err = fmt.Errorf("get session %s to refine it: %w", sessionID, err)
	}
	if err != nil {
		outcome.Err = refinementAfterSegmentDeletionError{sessionID: sessionID, err: err}
	}
	return outcome
}

func (d *segmentDeleteRunner) recoverPendingSplice(ctx context.Context, source deletionRecordingSource, audioDir string, span *storage.DeletedSpan) (bool, error) {
	unlock, done := d.locks.lockForRecovery(span.SessionID)
	defer done()

	session, err := d.store.GetSession(span.SessionID)
	if err != nil {
		return false, fmt.Errorf("get session %s for pending splice: %w", span.SessionID, err)
	}
	recordingSet, err := restoreDeletionRecordings(ctx, d.store, &session, audioDir, source, filepath.Base(span.AudioPath))
	if err != nil {
		return false, fmt.Errorf("restore pending splice %s: %w", span.AudioPath, err)
	}
	recording := recordingNamed(recordingSet.Paths, span.AudioPath)
	if recording == "" {
		removeFiles(recordingSet.Downloaded)
		return false, fmt.Errorf("pending splice recording %s is unavailable", span.AudioPath)
	}
	hash, err := recordingname.SHA256(recording)
	if err != nil {
		removeFiles(recordingSet.Downloaded)
		return false, fmt.Errorf("hash pending splice recording %s: %w", recording, err)
	}
	if hash == span.SHA256After {
		if err := syncRecordingDirectory(recording); err != nil {
			return false, err
		}
		if err := d.store.MarkSpliceComplete(span); err != nil {
			return false, err
		}
		return false, nil
	}
	if hash != span.SHA256Before {
		removeFiles(recordingSet.Downloaded)
		return false, fmt.Errorf("pending splice recording %s has SHA-256 %s, want %s", recording, hash, span.SHA256Before)
	}
	if err := d.resplice(ctx, recording, span); err != nil {
		removeFiles(recordingSet.Downloaded)
		return false, err
	}
	if err := syncRecordingDirectory(recording); err != nil {
		return false, err
	}
	if err := d.store.MarkSpliceComplete(span); err != nil {
		return false, err
	}
	unlock()
	return true, d.refineAfterDeletion(ctx, span.SessionID, session.AudioPath, session.StartedAt)
}

// resplice cuts span out of recording again, through a copy, and puts the
// copy in recording's place only when it has the SHA-256 span records after
// the cut. The caller flushes the directory.
func (d *segmentDeleteRunner) resplice(ctx context.Context, recording string, span *storage.DeletedSpan) error {
	tempPath, err := copyForSplice(recording)
	if err != nil {
		return fmt.Errorf("copy %s to re-splice it: %w", recording, err)
	}
	afterHash, err := d.splice(ctx, tempPath, span.Start, span.End)
	if err != nil {
		_ = os.Remove(tempPath)
		return fmt.Errorf("re-splice %s: %w", recording, err)
	}
	if afterHash != span.SHA256After {
		_ = os.Remove(tempPath)
		return fmt.Errorf("re-splice %s produced SHA-256 %s, want %s", recording, afterHash, span.SHA256After)
	}
	if err := os.Rename(tempPath, recording); err != nil {
		return fmt.Errorf("replace %s with its re-splice: %w", recording, err)
	}
	return nil
}
