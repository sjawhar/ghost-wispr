package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/stopping"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// lifecyclePublishWait bounds the stop's wait for the current session's
// lifecycle events to reach the hub (session.Manager.WaitForLifecyclePublishes).
const lifecyclePublishWait = 5 * time.Second

// httpShutdownWait bounds the stop's wait for the requests under way to end
// (stopServing): a long download must not use the time the store's work has
// to end in.
const httpShutdownWait = 5 * time.Second

// stopServing stops server taking requests and waits, for wait at most and
// within ctx, for those under way to end, then closes the connections still
// open. The stop runs it before it waits for the store's work, so no request
// starts store work once that wait has begun. The work a request admitted
// through the session manager is waited for there.
func stopServing(ctx context.Context, server *http.Server, wait time.Duration) {
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	if err := server.Shutdown(waitCtx); err != nil {
		slog.Warn("requests under way did not end before shutdown; closing their connections", "error", err, "waited", wait)
		_ = server.Close()
	}
}

// closeWithin runs closeConn, a network close in the shutdown, on a
// goroutine of its own and waits for it within ctx, and reports whether it
// ended. A close can wait on its peer, as a websocket's close frame waits for
// a peer that stopped reading; at ctx's end the shutdown waits no longer,
// and the close goes on behind it until the process exits.
func closeWithin(ctx context.Context, what string, closeConn func()) bool {
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		closeConn()
	}()
	select {
	case <-closed:
		return true
	case <-ctx.Done():
		slog.Warn(what+" still closing at the shutdown's deadline; the process exit ends it", "error", context.Cause(ctx))
		return false
	}
}

// closingStore is the store as the shutdown closes it.
type closingStore interface {
	CloseWithin(ctx context.Context) error
}

// closeStore closes the store at the end of the shutdown, waiting within ctx
// for the statements still under way. The store refuses every other
// statement from the moment it starts closing (storage), so nothing writes it
// after it closed. When a statement outlasts ctx, the store is left open
// under it and closeStore reports false: main then returns, and the process
// exits with SQLite left to the operating system, which the write-ahead log
// makes safe. It never closes the database under a writer.
func closeStore(ctx context.Context, store closingStore) bool {
	if err := store.CloseWithin(ctx); err != nil {
		slog.Error("store work still runs at the shutdown's deadline; exiting without closing the database under it", "error", err)
		return false
	}
	return true
}

// newAppContext is the app's context. stop ends it at shutdown with the cause
// stopping.ErrStopped, so work it cuts off reads, as work the session
// manager's stop cuts off does, as stopped and not as failed: the start's
// summary backfill leaves its summary running for the next start.
func newAppContext() (ctx context.Context, stop func()) {
	ctx, cancel := context.WithCancelCause(context.Background())
	return ctx, func() { cancel(stopping.ErrStopped) }
}

// backgroundWork admits work the stop cuts off and waits for: the session
// manager's Go and Run (session.Manager). Every goroutine of the app that
// writes the store, and that no caller waits for, starts through Go or runs
// inside Run, so the store closes under none of it. A loop runs each pass
// inside Run, and ends once Run refuses it (stopping.ErrStopped).
type backgroundWork interface {
	Go(f func(ctx context.Context))
	Run(ctx context.Context, f func(ctx context.Context) error) error
}

// goUntilStop runs loop on a goroutine of its own, inside background.Run, so
// the stop waits for it: loop must end once its context does, which the
// app's stop or the stop's wait ends. Nil background runs loop under ctx
// alone (a test's loop, which the test joins).
func goUntilStop(ctx context.Context, background backgroundWork, loop func(ctx context.Context)) {
	go func() {
		if background == nil {
			loop(ctx)
			return
		}
		_ = background.Run(ctx, func(ctx context.Context) error {
			loop(ctx)
			return nil
		})
	}()
}

// runPasses runs pass inside background.Run at once and then every interval,
// until ctx ends or the stop refuses a pass.
func runPasses(ctx context.Context, background backgroundWork, interval time.Duration, pass func(ctx context.Context)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := background.Run(ctx, func(ctx context.Context) error {
			pass(ctx)
			return nil
		}); errors.Is(err, stopping.ErrStopped) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// stopRecoveryStore is what the app keeps in the store about the
// refinements a stop cuts off (storage.RecoverStaleRefinements).
type stopRecoveryStore interface {
	RecoverStaleRefinements() error
	StartRetries() []string
	ClaimRefinementResume(id string) (storage.RefinementClaim, bool, error)
	FinishRefinementResume(claim storage.RefinementClaim) error
	DropRefinementResume(id, reason string) error
}

// shutdownSessionEnder is the part of the session manager the stop drives.
type shutdownSessionEnder interface {
	ForceEndSession(ctx context.Context) error
	WaitForLifecyclePublishes(ctx context.Context) error
	StopBackground(ctx context.Context) error
}

// stopRecovery is what the app does about the work a stop cuts off: a
// session's refinement, its session end and that end's events. main makes it
// at the start (recoverAtStart), starts its retries once the recording
// directories are cleaned up (retry), and ends with it at the stop (stop).
type stopRecovery struct {
	store   stopRecoveryStore
	retries sync.WaitGroup
	// retryRefused, when set, is the automatic retry's entry check: why
	// session sessionID's refinement cannot be retried on this unit now
	// (it refines no recording, or the recording is on neither the unit
	// nor Drive), or nil. main sets it
	// (segmentDeleteRunner.automaticRetryRefused).
	retryRefused func(ctx context.Context, sessionID string) error
	// summarizeOwed, when set, makes session sessionID's summary after its
	// automatic retry ended as end, which made none. The start's backfill
	// leaves a session the retry owes to it (storage's
	// GetSessionsForStartBackfill), so the retry makes that summary: its
	// refinement's commit, or this. main sets it
	// (segmentDeleteRunner.summarizeOwedAfterRetry).
	summarizeOwed func(ctx context.Context, sessionID string, end retryEnd) error
}

// retryEnd is an end of the start's automatic retry of a session's
// refinement that makes no summary (stopRecovery.summarizeOwed).
type retryEnd int

const (
	// retryRefusedByCheck: its entry check refused it (retryRefused).
	retryRefusedByCheck retryEnd = iota
	// retryNotClaimed: its start was refused, or failed
	// (ClaimRefinementResume).
	retryNotClaimed
	// retryWaitEnded: its wait for the session's sealed lines ended
	// (session.ErrRefinementWaitEnded).
	retryWaitEnded
	// retryFailed: the refinement failed (refinementAttemptFailed). A
	// recorded failure's write makes no summary in place of a completed one
	// (storage's FailRefinement); the store may also have refused that
	// write.
	retryFailed
)

// recoverAtStart marks failed every refinement the last stop cut off and
// records, in the store, the one automatic retry the start owes each
// (storage.RecoverStaleRefinements). It must run before anything can start a
// refinement: one this run started would be taken for one a stop cut off.
// The refinements that failed, and those whose automatic retry a stop cut
// off, warn from their rows (refinementWarnings), after a restart as
// before it.
func recoverAtStart(store stopRecoveryStore) *stopRecovery {
	if err := store.RecoverStaleRefinements(); err != nil {
		slog.Warn("failed to recover stale refinements", "error", err)
	}
	return &stopRecovery{store: store}
}

// retry runs in the background, one at a time and oldest first, the
// automatic retry the store owes each refinement a stop cut off, with the
// "Retry refinement" action (retryRefinement), so a restart during a
// meeting's refinement does not leave it failed until a person presses Retry.
// It runs after the recording directories are cleaned up, since a retry may
// restore recordings. Each retry is recorded before it starts, so a crash or
// a hang in it is not followed by another: from the next start on, that
// refinement keeps failed, and its row warns, until a person's Retry. A
// retry that fails leaves its session failed, and its row warns, and the
// next one still runs. The retries stop when ctx ends; those not reached
// stay owed, and the one cut off is not retried again on its own.
func (r *stopRecovery) retry(ctx context.Context, _ *warningsRegistry, retryRefinement func(context.Context, string) error) {
	r.retries.Add(1)
	go func() {
		defer r.retries.Done()
		resumeStoppedRefinementsChecked(ctx, r.store, retryRefinement, r.retryRefused, r.summarizeOwed)
	}()
}

// stop ends the current session and waits, within shutdownCtx's deadline, for
// any session end under way (a pause's), for the session's lifecycle events
// (for lifecycleWait at most), for the app's background work on the store
// (backgroundWork: what a session's end leaves running, the merge hook, the
// retries, the sweeps), which the stop cuts off, and for the start's
// retries, which the stop has cancelled, so the database closes under none of
// them. The words flushes took, a pause's session end that finishes an end
// the stop's own end left failed, and the stop's own end once the words it
// waited for are stored, are waited for up to the session manager's
// stored-words grace (session.DefaultStoredWordsGrace) past the deadline,
// so the stop ends under systemd's stop timeout. A refinement or summary cut
// off stays running in the store, for the next start (stopping.ErrStopped).
func (r *stopRecovery) stop(shutdownCtx context.Context, manager shutdownSessionEnder, lifecycleWait time.Duration) {
	if err := manager.ForceEndSession(shutdownCtx); err != nil {
		slog.Warn("force end session failed", "error", err)
	}
	lifecycleCtx, cancel := context.WithTimeout(shutdownCtx, lifecycleWait)
	defer cancel()
	if err := manager.WaitForLifecyclePublishes(lifecycleCtx); err != nil {
		slog.Warn("lifecycle event publishing did not finish before shutdown", "error", err)
	}
	if err := manager.StopBackground(shutdownCtx); err != nil {
		slog.Warn("the app's background work on the store did not end before shutdown", "error", err)
	}
	retried := make(chan struct{})
	go func() {
		r.retries.Wait()
		close(retried)
	}()
	select {
	case <-retried:
	case <-shutdownCtx.Done():
		slog.Warn("the refinement retries a stop cut off did not end before shutdown", "error", shutdownCtx.Err())
	}
}

// resumeStoppedRefinements is the retries' loop with no entry check and no
// summary (resumeStoppedRefinementsChecked).
func resumeStoppedRefinements(ctx context.Context, store stopRecoveryStore, _ *warningsRegistry, retryRefinement func(context.Context, string) error) {
	resumeStoppedRefinementsChecked(ctx, store, retryRefinement, nil, nil)
}

// resumeStoppedRefinementsChecked is the retries' loop (stopRecovery.retry),
// over the sessions the start's recovery read as the retry's (storage's
// StartRetries): the start's one answer to which sessions the retry owns,
// which its other passes read too.
// Each retry first asks refused, the entry check, when it is set: a session that fails it owes
// the retry no more, and its row keeps why (DropRefinementResume), so it
// warns instead of staying owed and silent at every start. Otherwise the
// retry's start (ClaimRefinementResume) returns its claim, and the retry
// runs under it (retryRefinement, with the claim in ctx), so its mark
// (attempted) stays until its end is recorded (FinishRefinementResume)
// after every outcome but a stop's cut-off and a wait for the sealed lines
// that ended.
//
// The retry owns the session's summary at the start (storage's
// GetSessionsForStartBackfill leaves it): its refinement's commit makes it,
// and after an end that makes none (retryEnd) summarizeOwed, when set, does.
// A stop makes none: the next start's recovery makes a retry the stop cut
// off exhausted, and the next start's backfill makes its summary; a retry
// not reached stays owed, and the next start's retry owns its summary.
func resumeStoppedRefinementsChecked(ctx context.Context, store stopRecoveryStore, retryRefinement func(context.Context, string) error, refused func(context.Context, string) error, summarizeOwed func(context.Context, string, retryEnd) error) {
	owed := func(id string, end retryEnd) {
		if summarizeOwed == nil || ctx.Err() != nil {
			return
		}
		if err := summarizeOwed(ctx, id, end); err != nil {
			slog.Warn("the summary the automatic refinement retry owes was not made", "session_id", id, "error", err)
		}
	}
	for _, id := range store.StartRetries() {
		if ctx.Err() != nil {
			return
		}
		if refused != nil {
			if why := refused(ctx, id); why != nil {
				slog.Info("the refinement a stop cut off cannot be retried", "session_id", id, "reason", why)
				if err := store.DropRefinementResume(id, why.Error()); err != nil {
					slog.Warn("the refinement a stop cut off cannot be retried, and why is not recorded", "session_id", id, "error", err)
				}
				owed(id, retryRefusedByCheck)
				continue
			}
		}
		claim, claimed, err := store.ClaimRefinementResume(id)
		if err != nil {
			slog.Warn("the refinement a stop cut off is not retried", "session_id", id, "error", err)
			owed(id, retryNotClaimed)
			continue
		}
		if !claimed {
			owed(id, retryNotClaimed)
			continue
		}
		slog.Info("retrying the refinement a stop cut off", "session_id", id)
		err = retryRefinement(session.WithRefinementClaim(ctx, id, claim), id)
		if ctx.Err() != nil {
			// A stop cut this retry off: it stays attempted, so the next
			// start leaves the refinement failed, and its row warns.
			return
		}
		if errors.Is(err, session.ErrRefinementWaitEnded) {
			// Its wait for the sealed lines ended: it stays attempted, as
			// one a stop cut off.
			owed(id, retryWaitEnded)
			continue
		}
		if err := store.FinishRefinementResume(claim); err != nil {
			slog.Warn("the end of an automatic refinement retry is not recorded", "session_id", id, "error", err)
		}
		if refinementAttemptFailed(err) {
			owed(id, retryFailed)
		}
	}
}
