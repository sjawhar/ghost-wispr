package main

import (
	"errors"
	"fmt"
	"log/slog"
)

const (
	pendingSpliceWarningKeyPrefix   = "pending-segment-splices:"
	pendingSpliceCleanupWarningKey  = pendingSpliceWarningKeyPrefix + "startup-cleanup"
	pendingSpliceRecoveryWarningKey = pendingSpliceWarningKeyPrefix + "startup-recovery"
)

func segmentDeletionWarningKey(prefix, sessionID, recording string) string {
	return prefix + sessionID + "\x00" + recording
}

func setPendingSpliceWarning(registry *warningsRegistry, sessionID, recording string, recoveryErr error) {
	registry.Set(segmentDeletionWarningKey(pendingSpliceWarningKeyPrefix, sessionID, recording),
		fmt.Sprintf("A segment deletion for session %s needs audio recovery: %v", sessionID, recoveryErr))
}

func clearPendingSpliceWarning(registry *warningsRegistry, sessionID, recording string) {
	registry.Clear(segmentDeletionWarningKey(pendingSpliceWarningKeyPrefix, sessionID, recording))
}

// applyPendingSpliceRecoveryWarnings keeps on /api/status what the start's
// recovery of segment deletions left undone (outcomes): an audio recovery
// that failed. An audio recovery the outcome reports is cleared. A
// refinement after a deletion is an attempt at the session's refinement,
// whose outcome is on the session's row (its commit), where the status
// warnings read it (refinementWarnings): its error is only logged.
func applyPendingSpliceRecoveryWarnings(registry *warningsRegistry, outcomes []pendingSpliceOutcome) {
	for i := range outcomes {
		outcome := outcomes[i]
		if outcome.Recovered {
			clearPendingSpliceWarning(registry, outcome.Span.SessionID, outcome.Span.AudioPath)
		}
		if outcome.Err == nil {
			continue
		}
		if refinementGaveWay(outcome.Err) {
			slog.Info("refinement after segment deletion gave way: another attempt's outcome stands, or the wait for the sealed lines ended and the refinement stays owed", "session_id", outcome.Span.SessionID, "recording", outcome.Span.AudioPath, "error", outcome.Err)
			continue
		}
		var refinementErr refinementAfterSegmentDeletionError
		if errors.As(outcome.Err, &refinementErr) {
			slog.Warn("refinement after segment deletion failed; the session's row keeps its outcome", "session_id", refinementErr.sessionID, "recording", outcome.Span.AudioPath, "error", refinementErr.err)
			continue
		}
		slog.Warn("pending segment splice failed", "session_id", outcome.Span.SessionID, "recording", outcome.Span.AudioPath, "error", outcome.Err)
		setPendingSpliceWarning(registry, outcome.Span.SessionID, outcome.Span.AudioPath, outcome.Err)
	}
}

// recordPendingSpliceCleanupWarning and recordPendingSpliceRecoveryWarning
// put on GET /api/status that a start-up step of segment deletions failed,
// and log why (err). They are warnings of the whole unit, which no delete
// clears, and err can name a recording, which is named for its session: the
// warning says which step failed, and only the log line holds err.
func recordPendingSpliceCleanupWarning(registry *warningsRegistry, err error) {
	slog.Warn("failed to clean leftover splice copies", "error", err)
	registry.Set(pendingSpliceCleanupWarningKey, "Leftover copies of a segment deletion's recording could not be cleaned up at startup; the app's log says why.")
}

func recordPendingSpliceRecoveryWarning(registry *warningsRegistry, err error) {
	slog.Warn("failed to recover pending segment splices", "error", err)
	registry.Set(pendingSpliceRecoveryWarningKey, "A segment deletion's audio recovery failed at startup; the app's log says why.")
}
