package session

import (
	"context"
	"fmt"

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
