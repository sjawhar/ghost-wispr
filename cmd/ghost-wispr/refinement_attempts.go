package main

import (
	"context"
	"errors"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// refinementAttempts starts a caller's attempt at a session's refinement and
// commits its failure before the refinement (session.Manager's
// StartRefinement and FailRefinementAttempt): the app's entry points that
// take steps before the refinement itself (a Retry's restore, a merge, the
// start's recovery of a segment deletion) start one first, carry its claim
// in ctx to the restore and to RefineSession, and record a failed restore
// through it.
type refinementAttempts interface {
	StartRefinement(ctx context.Context, sessionID string) (context.Context, error)
	FailRefinementAttempt(ctx context.Context, sessionID string, startedAt time.Time, reason string, cause error) error
}

// startRefinement starts the caller's attempt at session sessionID's
// refinement through the runner's background, which in the app is the
// session manager (newAppDeleteRunner), and returns ctx carrying its claim.
// A background that starts no attempts starts none, and ctx is returned as
// it is.
func (d *segmentDeleteRunner) startRefinement(ctx context.Context, sessionID string) (context.Context, error) {
	if attempts, ok := d.background.(refinementAttempts); ok {
		return attempts.StartRefinement(ctx, sessionID)
	}
	return ctx, nil
}

// failRefinement records, as the outcome of the attempt whose claim ctx
// carries, that it failed before its refinement (cause, with reason for the
// session's row), through the runner's background
// (session.Manager.FailRefinementAttempt). A background that starts no
// attempts records nothing, and cause is returned.
func (d *segmentDeleteRunner) failRefinement(ctx context.Context, sessionID string, startedAt time.Time, reason string, cause error) error {
	if attempts, ok := d.background.(refinementAttempts); ok {
		return attempts.FailRefinementAttempt(ctx, sessionID, startedAt, reason, cause)
	}
	return cause
}

// refinementHeldStore is what refinementHeld reads.
type refinementHeldStore interface {
	RefinementHeld(claim storage.RefinementClaim) (bool, error)
}

// refinementHeld reports whether the attempt whose claim ctx carries for
// session sessionID still holds the session's refinement (storage's
// RefinementHeld): no newer start took it. With no claim in ctx the caller
// runs no attempt another could replace, and it reports true.
func refinementHeld(ctx context.Context, store refinementHeldStore, sessionID string) bool {
	claim, carried, err := session.RefinementClaimOf(ctx, sessionID)
	if err != nil {
		return false
	}
	if !carried {
		return true
	}
	held, err := store.RefinementHeld(claim)
	return err == nil && held
}

// refinementClaimOf returns the refinement claim ctx carries for session
// sessionID, and whether it carries one (session.RefinementClaimOf), for
// code whose own names hide the session package.
func refinementClaimOf(ctx context.Context, sessionID string) (storage.RefinementClaim, bool, error) {
	return session.RefinementClaimOf(ctx, sessionID)
}

// withClaimOf returns ctx carrying the refinement claim that from carries
// for session sessionID, if any: the work a synchronous start returns runs
// later, on its own context, under that claim.
func withClaimOf(ctx, from context.Context, sessionID string) context.Context {
	if claim, carried, err := session.RefinementClaimOf(from, sessionID); err == nil && carried {
		return session.WithRefinementClaim(ctx, sessionID, claim)
	}
	return ctx
}

// refinementGaveWay reports whether err, from an attempt at a session's
// refinement, is no failure: the attempt gave way to a newer one, whose
// outcome stands (session.ErrRefinementSuperseded), its start was refused
// because another attempt's refinement runs (storage.ErrRefinementRunning,
// decision D2), or its wait for the session's sealed lines ended, and the
// refinement stays owed (session.ErrRefinementWaitEnded). None records a
// failure, sets or clears a warning, or makes a fallback summary: the
// running or newer attempt's commit makes the summary. A start or claim
// refused because a deletion's cut of the recording is pending gives way
// too (storage.ErrSplicePending; a refused claim's mark goes with the
// refusal): the text the deletion left stands, and the deletion makes the
// summary.
func refinementGaveWay(err error) bool {
	return errors.Is(err, session.ErrRefinementSuperseded) || errors.Is(err, session.ErrRefinementWaitEnded) ||
		errors.Is(err, storage.ErrRefinementRunning) || errors.Is(err, storage.ErrSplicePending)
}

// refinementAttemptFailed reports whether err, from failRefinement, is the
// attempt's own failure (session.ErrRefinementFailed), whether the session
// manager recorded it or the store refused its write: not an attempt that
// gave way, whose outcome is another attempt's, nor one the stop cut off,
// which the next start retries. A refused write records nothing: the
// attempt's mark and the refinement stay as they were, and the next start's
// recovery fails the refinement (storage's RecoverStaleRefinements).
func refinementAttemptFailed(err error) bool {
	return errors.Is(err, session.ErrRefinementFailed)
}
