package session

import (
	"context"
	"errors"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// RefinementAttempt is a caller's attempt at a session's refinement whose
// steps before RefineSession can fail or write (a Retry's restore of the
// recording, a merge): StartRefinementAttempt starts it on the session's row
// (storage's StartRefinement) and returns a ctx that carries its claim
// (WithRefinementClaim), so the RefineSession it calls with that ctx is that
// attempt. Owns runs a write of its outcome only while its start still holds
// the refinement (storage's RefinementHeld).
//
// It is the bridge for the app's callers until they start their attempts and
// write their outcomes under the claim themselves.
type RefinementAttempt struct {
	m         *Manager
	sessionID string
	claim     storage.RefinementClaim
	// refused is why the start was refused, nil once it started.
	refused error
}

// StartRefinementAttempt starts a caller's attempt at session sessionID's
// refinement and returns ctx carrying its claim, for RefineSession and for
// the caller's own writes (RefinementAttemptOf). When ctx already carries a
// claim for that session, that one is the attempt: a merge that restores
// through a Retry is one attempt.
func (m *Manager) StartRefinementAttempt(ctx context.Context, sessionID string) (context.Context, *RefinementAttempt) {
	if a := RefinementAttemptOf(ctx, sessionID); a != nil && a.m == m {
		return ctx, a
	}
	if claim, ok, err := RefinementClaimOf(ctx, sessionID); err == nil && ok {
		a := &RefinementAttempt{m: m, sessionID: sessionID, claim: claim}
		return context.WithValue(ctx, refinementAttemptKey{}, a), a
	}
	claim, err := m.store.StartRefinement(sessionID, storage.RefinementOwed(m.RefinesRecordings())...)
	if err != nil {
		m.batchLogger.Info("the attempt at the session's refinement did not start", "operation", "refine_session", "session_id", sessionID, "error", err)
		return ctx, &RefinementAttempt{m: m, sessionID: sessionID, refused: err}
	}
	a := &RefinementAttempt{m: m, sessionID: sessionID, claim: claim}
	return context.WithValue(WithRefinementClaim(ctx, sessionID, claim), refinementAttemptKey{}, a), a
}

type refinementAttemptKey struct{}

// RefinementAttemptOf returns the attempt at session sessionID's refinement
// whose claim ctx carries (StartRefinementAttempt), or nil.
func RefinementAttemptOf(ctx context.Context, sessionID string) *RefinementAttempt {
	a, _ := ctx.Value(refinementAttemptKey{}).(*RefinementAttempt)
	if a == nil || a.sessionID != sessionID {
		return nil
	}
	return a
}

// Owns runs write, which writes an outcome of attempt a (a failure, a
// warning), only while a's start holds the session's refinement, and reports
// whether it ran. An attempt whose start was refused because this unit owes
// the session no refinement owns nothing to protect, and runs write; one
// refused because another attempt runs does not. A nil a runs write.
func (a *RefinementAttempt) Owns(write func()) bool {
	if a == nil {
		write()
		return true
	}
	if a.refused != nil {
		if errors.Is(a.refused, storage.ErrRefinementNotOwed) {
			write()
			return true
		}
		return false
	}
	held, err := a.m.store.RefinementHeld(a.claim)
	if err != nil || !held {
		return false
	}
	write()
	return true
}
