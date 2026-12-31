package main

import (
	"fmt"
	"log/slog"
	"strings"
)

// refinementModelWarningKeyPrefix keys the warning a refinement sets when it
// refused to publish because the model a "Delete text" was recorded under
// cannot be used, followed by the session's id.
const refinementModelWarningKeyPrefix = "refinement-model-"

// refinementWarningHook is the session manager's refinement warning hook
// (session.Manager.SetRefinementWarningHook). A refinement that cannot use
// the model a "Delete text" was recorded under publishes nothing and says
// so on GET /api/status. A refinement that publishes (an empty warning)
// clears every warning of a failed refinement of the session: the model's,
// a failed "Retry refinement"'s and a failed refinement after a segment
// deletion's, whichever path refined it, since the session is refined now.
// The manager calls it only while the attempt that publishes owns the
// refinement, so it never clears the warning of a newer attempt's failure.
func refinementWarningHook(registry *warningsRegistry) func(sessionID, warning string) {
	return func(sessionID, warning string) {
		key := refinementModelWarningKeyPrefix + sessionID
		if warning == "" {
			registry.Clear(key)
			registry.Clear(refinementRetryWarningKeyPrefix + sessionID)
			registry.Clear(segmentDeletionWarningKey(pendingSpliceRefinementKeyPrefix, sessionID, ""))
			return
		}
		registry.Set(key, fmt.Sprintf("Session %s was not refined, and keeps its deleted text out: %s", sessionID, warning))
	}
}

// sessionWarningKeyPrefixes are the registry keys of the warnings about one
// session, each followed by the session's id:
//   - recordingMismatchWarningPrefix: GC found the recording does not match
//     its Drive copy;
//   - refinementRetryWarningKeyPrefix: a "Retry refinement" failed;
//   - refinementModelWarningKeyPrefix: a refinement could not use the model a
//     "Delete text" was recorded under;
//   - driveReplacementWarningKeyPrefix: Drive has been owed a replacement too
//     long (refreshDriveReplacementWarnings sets it from the store again);
//   - pendingSpliceWarningKeyPrefix and pendingSpliceRefinementKeyPrefix: a
//     segment deletion needs audio recovery, or its refinement failed; the id
//     ends at a NUL, and the recording follows (segmentDeletionWarningKey).
//
// The raw captures a restore could not put back
// (rawEraseReservationWarningKeyPrefix) are set from the store, whose rows of
// a session go with it, so refreshRawEraseReservationWarnings clears them.
var sessionWarningKeyPrefixes = []string{
	recordingMismatchWarningPrefix,
	refinementRetryWarningKeyPrefix,
	refinementModelWarningKeyPrefix,
	driveReplacementWarningKeyPrefix,
	pendingSpliceWarningKeyPrefix,
	pendingSpliceRefinementKeyPrefix,
}

// warningSession returns the session the registry key of a warning names
// (sessionWarningKeyPrefixes), or "" for a warning about no one session.
func warningSession(key string) string {
	for _, prefix := range sessionWarningKeyPrefixes {
		rest, ok := strings.CutPrefix(key, prefix)
		if !ok {
			continue
		}
		if prefix != pendingSpliceWarningKeyPrefix && prefix != pendingSpliceRefinementKeyPrefix {
			return rest
		}
		// The start-up cleanup and recovery warnings share the prefix and
		// name no session: they have no NUL.
		id, _, found := strings.Cut(rest, "\x00")
		if !found {
			return ""
		}
		return id
	}
	return ""
}

// forgetSessionWarnings clears every registry warning about a session in
// sessionIDs, which the database no longer has: none may name a deleted
// session.
func forgetSessionWarnings(registry *warningsRegistry, sessionIDs []string) {
	deleted := make(map[string]bool, len(sessionIDs))
	for _, id := range sessionIDs {
		deleted[id] = true
	}
	registry.WithRecordingMismatch(func() {
		registry.ClearWhere(func(key string) bool { return deleted[warningSession(key)] })
	})
}

// sessionLookup says whether the database has a session.
type sessionLookup interface {
	HasSession(id string) (bool, error)
}

// forgetWarningsOfGoneSessions clears every registry warning about a session
// the database does not have: one set after the session's delete, by work
// that was running when it was deleted (a "Retry refinement" that then
// failed). A warning whose session the store cannot look up stays.
func forgetWarningsOfGoneSessions(registry *warningsRegistry, sessions sessionLookup) {
	gone := map[string]bool{}
	for _, key := range registry.KeysWithPrefix("") {
		id := warningSession(key)
		if id == "" {
			continue
		}
		if _, seen := gone[id]; seen {
			continue
		}
		exists, err := sessions.HasSession(id)
		if err != nil {
			slog.Warn("could not check whether the session of a status warning exists", "session_id", id, "error", err)
			exists = true
		}
		gone[id] = !exists
	}
	registry.WithRecordingMismatch(func() {
		registry.ClearWhere(func(key string) bool { return gone[warningSession(key)] })
	})
}

// sessionsDeletedHook is what runs once DELETE /api/sessions/{id} has
// deleted sessionIDs (the session, then those merged into it): it clears
// every warning that names one of them (forgetSessionWarnings), and sets the
// raw capture warnings from the store again.
func sessionsDeletedHook(store rawEraseReservationStore, registry *warningsRegistry) func(sessionIDs []string) {
	return func(sessionIDs []string) {
		forgetSessionWarnings(registry, sessionIDs)
		if err := refreshRawEraseReservationWarnings(store, registry); err != nil {
			slog.Warn("raw erase reservations after deleting sessions", "session_ids", sessionIDs, "error", err)
		}
	}
}
