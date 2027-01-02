package session

import (
	"context"
	"fmt"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/stopping"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// ctxClaim is the refinement claim a context carries (WithRefinementClaim),
// with the session it was started for.
type ctxClaim struct {
	sessionID string
	claim     storage.RefinementClaim
}

type refinementClaimKey struct{}

// WithRefinementClaim returns ctx carrying claim, the start of an attempt at
// session sessionID's refinement that its caller took (storage's
// StartRefinement, ClaimRefinementResume, RecordKeptRecording), for
// RefineSession and the summary of that attempt: RefineSession runs that
// attempt, and starts none of its own.
func WithRefinementClaim(ctx context.Context, sessionID string, claim storage.RefinementClaim) context.Context {
	return context.WithValue(ctx, refinementClaimKey{}, ctxClaim{sessionID: sessionID, claim: claim})
}

// unownedSummaryKey is the context key of a summary that starts only while
// no attempt at the session's refinement owns it (WithUnownedSummary).
type unownedSummaryKey struct{}

// WithUnownedSummary returns ctx for a summary (SummarizeSession) that
// starts only while no attempt at the session's refinement owns it, checked
// in the write that starts it (storage's StartUnownedSummary): a summary
// another attempt's commit makes is not started, and SummarizeSession then
// makes none and returns nil. refinementMayBePending leaves the
// refinement's own status out of the check: the start's automatic retry
// whose wait for the sealed lines ended leaves its refinement pending, and
// still makes the summary.
func WithUnownedSummary(ctx context.Context, refinementMayBePending bool) context.Context {
	return context.WithValue(ctx, unownedSummaryKey{}, refinementMayBePending)
}

// ErrClaimForAnotherSession is in the error RefinementClaimOf returns when
// ctx carries the claim of an attempt at another session's refinement: no
// attempt writes the outcome of a session it did not start.
var ErrClaimForAnotherSession = fmt.Errorf("the context carries the refinement claim of another session")

// RefinementClaimOf returns the refinement claim ctx carries for session
// sessionID (WithRefinementClaim) and whether it carries one. A claim for
// another session is an error that wraps ErrClaimForAnotherSession.
func RefinementClaimOf(ctx context.Context, sessionID string) (storage.RefinementClaim, bool, error) {
	c, ok := ctx.Value(refinementClaimKey{}).(ctxClaim)
	if !ok {
		return storage.RefinementClaim{}, false, nil
	}
	if c.sessionID != sessionID || (c.claim.SessionID() != "" && c.claim.SessionID() != sessionID) {
		return storage.RefinementClaim{}, false, fmt.Errorf("refine session %s: %w (%s)", sessionID, ErrClaimForAnotherSession, c.sessionID)
	}
	return c.claim, true, nil
}

// StartRefinement starts a caller's attempt at session sessionID's
// refinement, for an attempt that takes steps before RefineSession (a
// person's Retry restores the recording first, a merge and a deletion
// recovery may too): storage's StartRefinement on the manager's store, owed
// only on a unit that refines recordings (RefinesRecordings). It returns
// ctx carrying the claim (WithRefinementClaim), so the RefineSession the
// caller runs with that ctx is that attempt, and a failure before the
// refinement is its outcome (FailRefinementAttempt). When ctx already
// carries a claim for the session, that one is the attempt (a merge that
// restores through a Retry, the start's automatic retry), and ctx is
// returned as it is. It returns storage.ErrRefinementRunning while another
// attempt's refinement runs (decision D2), and storage.ErrRefinementNotOwed
// when this unit owes the session no refinement.
func (m *Manager) StartRefinement(ctx context.Context, sessionID string) (context.Context, error) {
	if _, carried, err := RefinementClaimOf(ctx, sessionID); err != nil || carried {
		return ctx, err
	}
	claim, err := m.store.StartRefinement(sessionID, storage.RefinementOwed(m.RefinesRecordings())...)
	if err != nil {
		return ctx, err
	}
	return WithRefinementClaim(ctx, sessionID, claim), nil
}

// FailRefinementAttempt commits that the attempt whose claim ctx carries
// failed before its refinement ran (its restore of the recording failed),
// with reason for the session's row: it is the attempt's one outcome write,
// made by the commit RefineSession uses (storage's FailRefinement), which
// then makes the summary that write started. It returns RefineSession's
// error for that outcome: one that wraps ErrRefinementFailed once the
// failure is recorded, and ErrRefinementSuperseded when a newer attempt
// holds the refinement or a segment deletion changed the text since the
// start. With no claim in ctx it records nothing and returns cause. An
// attempt the app's stop cut off (stopping.CutOff) did not fail: it records
// nothing and returns stopping.ErrStopped, as Run does once StopBackground has
// run, and the next start's recovery retries the refinement.
func (m *Manager) FailRefinementAttempt(ctx context.Context, sessionID string, startedAt time.Time, reason string, cause error) error {
	claim, carried, err := RefinementClaimOf(ctx, sessionID)
	if err != nil {
		return err
	}
	if !carried {
		return cause
	}
	if stopping.CutOff(ctx) {
		// The app's stop ends the app's context before StopBackground runs,
		// so this write can come first: it must not record the stop as the
		// refinement's failure.
		return fmt.Errorf("refine session %s: %w", sessionID, stopping.ErrStopped)
	}
	return m.Run(ctx, func(ctx context.Context) error {
		return m.commitRefinement(ctx, sessionID, "refine_session", startedAt, claim, attemptResult{outcome: refinementFailed, reason: reason, err: cause})
	})
}
