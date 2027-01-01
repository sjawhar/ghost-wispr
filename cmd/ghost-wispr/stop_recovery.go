package main

import (
	"context"
	"errors"
	"fmt"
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
	RefinementResumes() (pending, exhausted []string, err error)
	RefinementsToRetry() ([]string, error)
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
	// toRetry are the sessions whose refinement had failed by this start,
	// and that only a person's Retry refines (warnRefinementsToRetry).
	toRetry []string
	// retryRefused, when set, is the automatic retry's entry check: why
	// session sessionID's refinement cannot be retried on this unit now
	// (it refines no recording, or the recording is on neither the unit
	// nor Drive), or nil. main sets it
	// (segmentDeleteRunner.automaticRetryRefused).
	retryRefused func(ctx context.Context, sessionID string) error
}

// recoverAtStart marks failed every refinement the last stop cut off and
// records, in the store, the one automatic retry the start owes each
// (storage.RecoverStaleRefinements). It must run before anything can start a
// refinement: one this run started would be taken for one a stop cut off.
//
// It also reads the refinements that failed before this start and that only
// a person's Retry runs now (storage.SQLiteStore.RefinementsToRetry), for
// warnRefinementsToRetry: read before anything can start a refinement, the
// list holds none that a refinement of this run has since refined.
func recoverAtStart(store stopRecoveryStore) *stopRecovery {
	if err := store.RecoverStaleRefinements(); err != nil {
		slog.Warn("failed to recover stale refinements", "error", err)
	}
	toRetry, err := store.RefinementsToRetry()
	if err != nil {
		slog.Warn("the failed refinements are not warned of after this start", "error", err)
	}
	return &stopRecovery{store: store, toRetry: toRetry}
}

// warnRefinementsToRetry tells, on /api/status, of each refinement that had
// failed by this start and that only a person's Retry refines: the warning
// that told the person to press Retry was in memory, and a restart drops it,
// while the failed refinement is in the store. It is the Retry's warning
// (refinementRetryWarningKeyPrefix), so a Retry that succeeds, or any
// refinement of the session that publishes (refinementWarningHook), clears
// it. Its reason is not kept: the store keeps that the refinement failed,
// not why. main calls it once the registry exists, before the manager that
// starts refinements does.
func (r *stopRecovery) warnRefinementsToRetry(warnings *warningsRegistry) {
	for _, id := range r.toRetry {
		warnings.Set(refinementRetryWarningKeyPrefix+id, fmt.Sprintf("Session %s is not refined: its refinement failed before this start. Press Retry refinement.", id))
	}
}

// retry runs in the background, one at a time and oldest first, the
// automatic retry the store owes each refinement a stop cut off, with the
// "Retry refinement" action (retryRefinement), so a restart during a
// meeting's refinement does not leave it failed until a person presses Retry.
// It runs after the recording directories are cleaned up, since a retry may
// restore recordings. Each retry is recorded before it starts, so a crash or
// a hang in it is not followed by another: from the next start on, that
// refinement keeps failed, with Retry's warning, until a person's Retry. A
// retry that fails leaves its session failed, with that warning, and the next
// one still runs. The retries stop when ctx ends; those not reached stay owed,
// and the one cut off is not retried again on its own.
func (r *stopRecovery) retry(ctx context.Context, warnings *warningsRegistry, retryRefinement func(context.Context, string) error) {
	r.retries.Add(1)
	go func() {
		defer r.retries.Done()
		resumeStoppedRefinementsChecked(ctx, r.store, warnings, retryRefinement, r.retryRefused)
	}()
}

// stop ends the current session and waits, within shutdownCtx's deadline, for
// any session end under way (a pause's), for the session's lifecycle events
// (for lifecycleWait at most), for the app's background work on the store
// (backgroundWork: what a session's end leaves running, the merge hook, the
// retries, the sweeps), which the stop cuts off, and for the start's
// retries, which the stop has cancelled, so the database closes under none of
// them and the stop still ends on time. A refinement or summary cut off stays
// running in the store, for the next start (stopping.ErrStopped).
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

// errRefinementRetryCutOff is why a refinement whose automatic retry ended
// without refining it is not retried again on its own: a stop cut that
// retry off, or it was under way when a person's Retry made the refinement
// pending again and nothing claimed it.
var errRefinementRetryCutOff = errors.New("the automatic retry of its refinement ended without refining it; it is not retried again on its own: press Retry refinement")

// resumeStoppedRefinements is the retries' loop with no entry check
// (resumeStoppedRefinementsChecked).
func resumeStoppedRefinements(ctx context.Context, store stopRecoveryStore, warnings *warningsRegistry, retryRefinement func(context.Context, string) error) {
	resumeStoppedRefinementsChecked(ctx, store, warnings, retryRefinement, nil)
}

// resumeStoppedRefinementsChecked is the retries' loop (stopRecovery.retry).
// Each retry first asks refused, the entry check, when it is set: a session that fails it owes
// the retry no more, and its row keeps why (DropRefinementResume), so it
// warns instead of staying owed and silent at every start. Otherwise the
// retry's start (ClaimRefinementResume) returns its claim, and the retry
// runs under it (retryRefinement, with the claim in ctx), so its mark
// (attempted) stays until its end is recorded (FinishRefinementResume)
// after every outcome but a stop's cut-off and a wait for the sealed lines
// that ended.
func resumeStoppedRefinementsChecked(ctx context.Context, store stopRecoveryStore, warnings *warningsRegistry, retryRefinement func(context.Context, string) error, refused func(context.Context, string) error) {
	pending, exhausted, err := store.RefinementResumes()
	if err != nil {
		slog.Warn("the refinements a stop cut off are not retried", "error", err)
		return
	}
	for _, id := range exhausted {
		recordRefinementRetryFailure(warnings, id, errRefinementRetryCutOff)
	}
	for _, id := range pending {
		if ctx.Err() != nil {
			return
		}
		if refused != nil {
			if why := refused(ctx, id); why != nil {
				slog.Info("the refinement a stop cut off cannot be retried", "session_id", id, "reason", why)
				if err := store.DropRefinementResume(id, why.Error()); err != nil {
					slog.Warn("the refinement a stop cut off cannot be retried, and why is not recorded", "session_id", id, "error", err)
				}
				recordRefinementRetryFailure(warnings, id, why)
				continue
			}
		}
		claim, claimed, err := store.ClaimRefinementResume(id)
		if err != nil {
			slog.Warn("the refinement a stop cut off is not retried", "session_id", id, "error", err)
			continue
		}
		if !claimed {
			continue
		}
		slog.Info("retrying the refinement a stop cut off", "session_id", id)
		err = retryRefinement(session.WithRefinementClaim(ctx, id, claim), id)
		if ctx.Err() != nil {
			// A stop cut this retry off: it stays attempted, so the next
			// start leaves the refinement failed, with Retry's warning.
			return
		}
		if errors.Is(err, session.ErrRefinementWaitEnded) {
			// Its wait for the sealed lines ended: it stays attempted, as
			// one a stop cut off.
			continue
		}
		if err := store.FinishRefinementResume(claim); err != nil {
			slog.Warn("the end of an automatic refinement retry is not recorded", "session_id", id, "error", err)
		}
	}
}
