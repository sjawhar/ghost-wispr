package session

import "context"

// RefinementAttempt is a caller's attempt at a session's refinement whose
// steps before RefineSession can fail or write (a Retry's restore of the
// recording, a merge's claim): StartRefinementAttempt starts it, and the
// RefineSession it calls with the context StartRefinementAttempt returned
// is it from then on (beginRefinement). Every write of its outcome is made
// through Owns, which runs it only while the attempt owns the session's
// refinement, under the fence the manager's own writes of an attempt's
// outcome are made under (asNewestRefinement).
//
// Starting one begins nothing: until its RefineSession begins, it owns the
// refinement only while no attempt at it has begun since it started, and
// none was under way when it started. So a Retry whose restore fails
// while another attempt runs or after a newer one began warns of nothing,
// and the other attempt's outcome stands; and a Retry pressed while
// another attempt transcribes does not take that attempt's outcome away
// before its own RefineSession begins.
type RefinementAttempt struct {
	m         *Manager
	sessionID string
	// latest and running are the manager's refineLatest and whether an
	// attempt was under way at the session's refinement when this one
	// started.
	latest  uint64
	running bool
	// attempt is its RefineSession's token (beginRefinement), 0 before it
	// begins; refineMu holds it.
	attempt uint64
}

type refinementAttemptKey struct{}

// StartRefinementAttempt starts a caller's attempt at session sessionID's
// refinement and returns ctx carrying it, for RefineSession and for the
// caller's own writes (RefinementAttemptOf). When ctx already carries one
// of this manager's attempts at that session's refinement, that one is
// returned, with ctx: a merge that restores through a Retry is one attempt.
func (m *Manager) StartRefinementAttempt(ctx context.Context, sessionID string) (context.Context, *RefinementAttempt) {
	if a := RefinementAttemptOf(ctx, sessionID); a != nil && a.m == m {
		return ctx, a
	}
	m.refineMu.Lock()
	_, running := m.refineRunning[sessionID]
	a := &RefinementAttempt{m: m, sessionID: sessionID, latest: m.refineLatest[sessionID], running: running}
	m.refineMu.Unlock()
	return context.WithValue(ctx, refinementAttemptKey{}, a), a
}

// RefinementAttemptOf returns the attempt at session sessionID's refinement
// that ctx carries (StartRefinementAttempt), or nil.
func RefinementAttemptOf(ctx context.Context, sessionID string) *RefinementAttempt {
	a, _ := ctx.Value(refinementAttemptKey{}).(*RefinementAttempt)
	if a == nil || a.sessionID != sessionID {
		return nil
	}
	return a
}

// Owns runs write, which writes an outcome of attempt a (a failure, a
// warning), only while a owns the session's refinement, and reports
// whether it ran. Once a's RefineSession has begun, a owns it while that
// is the newest attempt at it, under way or ended (asNewestRefinement);
// before, while no attempt has begun since a started and none was under
// way then. The manager's refineMu is held across write: write must not
// begin an attempt, call the manager's refinement methods, or wait on
// anything slow. A nil a, a caller with no manager that tracks attempts,
// runs write.
func (a *RefinementAttempt) Owns(write func()) bool {
	if a == nil {
		write()
		return true
	}
	a.m.refineMu.Lock()
	defer a.m.refineMu.Unlock()
	if !a.ownsLocked() {
		return false
	}
	write()
	return true
}

// ownsLocked reports whether a owns its session's refinement (Owns), with
// refineMu held.
func (a *RefinementAttempt) ownsLocked() bool {
	latest := a.m.refineLatest[a.sessionID]
	if a.attempt != 0 {
		return latest == a.attempt
	}
	return !a.running && latest == a.latest
}

// ownsRefinement returns the fence that writes of the outcome of an
// attempt at session sessionID's refinement are made under: attempt's own
// (asNewestRefinement), else that of the attempt ctx carries (Owns), else
// none, which runs every write (a summary no attempt makes).
func (m *Manager) ownsRefinement(ctx context.Context, sessionID string, attempt uint64) func(write func()) bool {
	if attempt != 0 {
		return func(write func()) bool { return m.asNewestRefinement(sessionID, attempt, write) }
	}
	if a := RefinementAttemptOf(ctx, sessionID); a != nil && a.m == m {
		return a.Owns
	}
	return func(write func()) bool {
		write()
		return true
	}
}
