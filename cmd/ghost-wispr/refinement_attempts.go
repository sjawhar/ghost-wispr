package main

import (
	"context"
	"errors"

	"github.com/sjawhar/ghost-wispr/internal/session"
)

// refinementAttempts starts a caller's attempt at a session's refinement
// (session.Manager.StartRefinementAttempt): the app's entry points that take
// steps before the refinement itself (a Retry's restore, a merge's claim, the
// start's recovery of a segment deletion) start one first, and write the
// outcome of those steps only through its Owns.
type refinementAttempts interface {
	StartRefinementAttempt(ctx context.Context, sessionID string) (context.Context, *session.RefinementAttempt)
}

// startRefinementAttempt starts the caller's attempt at session sessionID's
// refinement through the runner's background, which in the app is the
// session manager (newAppDeleteRunner), and returns ctx carrying it. A
// background that tracks no attempts gives none: its Owns runs every
// write.
func (d *segmentDeleteRunner) startRefinementAttempt(ctx context.Context, sessionID string) (context.Context, *session.RefinementAttempt) {
	if attempts, ok := d.background.(refinementAttempts); ok {
		return attempts.StartRefinementAttempt(ctx, sessionID)
	}
	return ctx, nil
}

// refinementAttemptOf returns the attempt at session sessionID's refinement
// that ctx carries, or nil (session.RefinementAttemptOf), for code whose
// own names hide the session package.
func refinementAttemptOf(ctx context.Context, sessionID string) *session.RefinementAttempt {
	return session.RefinementAttemptOf(ctx, sessionID)
}

// refinementGaveWay reports whether err, from an attempt at a session's
// refinement, is no failure: the attempt gave way to a newer one, whose
// outcome stands (session.ErrRefinementSuperseded), or its wait for the
// session's sealed lines ended, and the refinement stays owed
// (session.ErrRefinementWaitEnded). Neither records a failure, or sets or
// clears a warning.
func refinementGaveWay(err error) bool {
	return errors.Is(err, session.ErrRefinementSuperseded) || errors.Is(err, session.ErrRefinementWaitEnded)
}
