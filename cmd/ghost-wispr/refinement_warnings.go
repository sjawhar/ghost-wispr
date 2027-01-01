package main

import (
	"fmt"
	"log/slog"
	"strings"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// refinementWarningsStore lists the sessions whose refinement the page warns
// of (storage.SQLiteStore.RefinementWarnings).
type refinementWarningsStore interface {
	RefinementWarnings() ([]storage.RefinementWarning, error)
}

// refinementWarnings is what GET /api/status says of the sessions whose
// refinement failed, read from their rows on each request (plan 2.7): a
// failed refinement, a no_audio one whose restore failed, or one whose
// automatic retry was cut off, that no attempt holds and no start owes, on a
// session not merged, discarded or a test session. Each warning is the row's
// now, so a Retry that refines the session, a restart and a merge change it
// with the row, and nothing in memory is kept or cleared. audioDir is the
// unit's recording directory, where the check Retry runs looks for the
// recording (rowRefinementWarning). A failed read of the rows is one warning
// that says so.
func refinementWarnings(store refinementWarningsStore, audioDir string) []string {
	rows, err := store.RefinementWarnings()
	if err != nil {
		slog.Warn("the failed refinements could not be read for the status warnings", "error", err)
		return []string{"The sessions whose refinement failed could not be read; the app's log says why."}
	}
	warnings := make([]string, 0, len(rows))
	for i := range rows {
		warnings = append(warnings, rowRefinementWarning(&rows[i], audioDir))
	}
	return warnings
}

// refinementCutOffReason is the reason of a row whose automatic retry was
// cut off and that stores none (a row from before refinement_error was
// kept): the text the start's recovery stores on such a row.
const refinementCutOffReason = "its automatic retry was cut off"

// rowRefinementWarning is the warning of one row (decision D3). A
// refinement that refused to publish because it cannot use the model a
// "Delete text" was recorded under (session.ErrRefinementModel) says that
// the session keeps its deleted text out. Any other names its reason, the
// first of: the reason the row stores; that its automatic retry was cut off;
// that its refinement failed. A completed row, whose later attempt failed
// before its claim (a Retry whose restore failed), says that the session
// keeps its earlier refinement and that the Retry failed; any other says
// the session is not refined. It then says to press Retry refinement when
// the check Retry runs accepts the recording (refinementRecordingAvailable),
// or why it cannot be refined again.
func rowRefinementWarning(row *storage.RefinementWarning, audioDir string) string {
	id := row.Session.ID
	reason := strings.TrimSuffix(strings.TrimSpace(row.Session.RefinementError), ".")
	if strings.HasPrefix(reason, session.ErrRefinementModel.Error()) {
		return fmt.Sprintf("Session %s was not refined, and keeps its deleted text out: %s", id, reason)
	}
	switch {
	case reason != "":
	case row.Exhausted():
		reason = refinementCutOffReason
	default:
		reason = "its refinement failed"
	}
	warning := fmt.Sprintf("Session %s is not refined: %s.", id, reason)
	if row.Session.RefinementStatus == storage.RefinementCompleted {
		warning = fmt.Sprintf("Session %s keeps its earlier refinement, but Retry refinement failed: %s.", id, reason)
	}
	if err := refinementRecordingAvailable(&row.Session, audioDir); err != nil {
		return fmt.Sprintf("%s It cannot be refined again: %s.", warning, strings.TrimSuffix(err.Error(), "."))
	}
	return warning + " Press Retry refinement."
}
