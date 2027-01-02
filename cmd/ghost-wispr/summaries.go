package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"strings"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/llm"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/stopping"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/summary"
)

// presetSummarizer makes the summary of a transcript, with the preset named
// or with one it picks.
type presetSummarizer interface {
	Summarize(ctx context.Context, sessionID, transcript string) (title, summary, preset, speakerNames string, err error)
	SummarizeWithPreset(ctx context.Context, sessionID, transcript, preset string) (title, summary, speakerNames string, err error)
}

// unitSummarizer is a summarizer as every summary path takes it: a requested
// summary's (presetSummarizer), and the backlog's and a merged session's
// (session.ReportedSummarizer). The unit's is a summary.Summarizer, which
// summarizers holds.
type unitSummarizer interface {
	presetSummarizer
	session.ReportedSummarizer
}

type reportedPresetSummarizer interface {
	SummarizeWithPresetReported(ctx context.Context, sessionID, transcript, preset string) (title, summary, speakerNames, model string, err error)
}

// summaryBroadcaster announces the progress of a session's summary.
type summaryBroadcaster interface {
	BroadcastSummaryReady(sessionID, title, summary, status, preset string)
	// BroadcastSummaryFailed announces a failed summary, why it failed
	// (reason), and the title, summary and preset the session keeps.
	BroadcastSummaryFailed(sessionID, title, summary, preset, reason string)
}

// resummarize makes session sessionID's summary again, with preset if one is
// named and with one the summarizer picks if not (resummarizeUnder). It
// starts the summary first (StartSummary): a start that fails writes
// nothing, calls no summarizer and returns its error (decision D5).
func resummarize(ctx context.Context, store *storage.SQLiteStore, summarizer presetSummarizer, hub summaryBroadcaster, publish func(sessionID string), sessionID, preset string) error {
	claim, err := store.StartSummary(sessionID, nil)
	if err != nil {
		return err
	}
	return resummarizeUnder(ctx, store, summarizer, hub, publish, claim, preset)
}

// resummarizeUnder makes the summary claim started, with preset if one is
// named and with one the summarizer picks if not, and publishes it once
// stored (publish, which in the unit also indexes the session's text:
// searchIndexer.indexAfter). It reads the text after the start, each
// segment after its speaker's label (storage's CanonicalizeForSummaryAt), as
// every summary does. While it runs, and if it fails, the session keeps its
// title and its last good summary (failSummary). Each write is made under
// claim, so once a newer start took the summary, or a segment deletion
// changed the text, this run stores nothing (storage's UpdateSummary,
// FailSummary). A run that stored neither puts the summary back to pending
// (endSummaryAttempt).
func resummarizeUnder(ctx context.Context, store *storage.SQLiteStore, summarizer presetSummarizer, hub summaryBroadcaster, publish func(sessionID string), claim storage.SummaryClaim, preset string) error {
	sessionID := claim.SessionID()
	stored := false // endSummaryAttempt has nothing to release once the summary or its failure is stored
	defer func() {
		if !stored {
			endSummaryAttempt(ctx, store, claim)
		}
	}()
	_, transcript, read, err := store.CanonicalizeForSummaryAt(sessionID)
	if err != nil {
		return err
	}
	hub.BroadcastSummaryReady(sessionID, "", "", storage.SummaryRunning, "")

	var title, summaryText, presetUsed, speakerNames, model string
	if preset != "" {
		presetUsed = preset
		if reporter, ok := summarizer.(reportedPresetSummarizer); ok {
			title, summaryText, speakerNames, model, err = reporter.SummarizeWithPresetReported(ctx, sessionID, transcript, preset)
		} else {
			title, summaryText, speakerNames, err = summarizer.SummarizeWithPreset(ctx, sessionID, transcript, preset)
		}
	} else if reporter, ok := summarizer.(session.ReportedSummarizer); ok {
		title, summaryText, presetUsed, speakerNames, model, err = reporter.SummarizeReported(ctx, sessionID, transcript)
	} else {
		title, summaryText, presetUsed, speakerNames, err = summarizer.Summarize(ctx, sessionID, transcript)
	}
	if err != nil {
		if cutOffByTheStop(ctx) {
			return err
		}
		stored = failSummary(store, hub, publish, claim, err)
		return err
	}

	if err := store.UpdateSummary(claim, read, storage.SummaryFields{Title: title, Summary: summaryText, Preset: presetUsed, SpeakerNames: speakerNames, Model: model}); err != nil {
		err = fmt.Errorf("store summary: %w", err)
		if errors.Is(err, sql.ErrNoRows) {
			// A newer start took the summary, or the text changed: this
			// run records no failure, and the newer one makes it.
			slog.Warn("discarded stale summary", "session_id", sessionID, "error", err)
			return err
		}
		stored = failSummary(store, hub, publish, claim, err)
		return err
	}
	stored = true
	hub.BroadcastSummaryReady(sessionID, title, summaryText, storage.SummaryCompleted, presetUsed)
	publish(sessionID)
	return nil
}

// summarizeMergedSession makes the summary of sessionID, a session a merge
// just made, and publishes it once stored (publish). It starts the summary
// before it reads the text: under the merge's claim of the session's
// refinement when ctx carries one (session.RefinementClaimOf; StartSummary
// then starts it only while that attempt holds the refinement and has not
// committed it), and on its own otherwise. A start refused because another
// attempt at the refinement began since the merge leaves the summary to
// that attempt; a start that failed otherwise is logged with the session
// and writes nothing (decision D5). The summary is then made under its
// claim (summarizeClaimed).
func summarizeMergedSession(ctx context.Context, store *storage.SQLiteStore, summarizer session.ReportedSummarizer, hub summaryBroadcaster, publish func(sessionID string), sessionID string) {
	refinement, underClaim, err := session.RefinementClaimOf(ctx, sessionID)
	var claim storage.SummaryClaim
	switch {
	case err != nil:
	case underClaim:
		claim, err = store.StartSummary(sessionID, &refinement)
	default:
		claim, err = store.StartSummary(sessionID, nil)
	}
	if errors.Is(err, sql.ErrNoRows) {
		slog.Info("the merged session's summary was not started: another attempt at its refinement began since the merge, and makes the summary", "session_id", sessionID)
		return
	}
	if err != nil {
		slog.Warn("failed to start the summary of merged session", "session_id", sessionID, "error", err)
		return
	}
	summarizeClaimed(ctx, store, summarizer, hub, publish, claim)
}

// summarizeBackfillSession makes the summary of session id online, one whose
// summary is missing, failed or never ended (a start's backlog, or POST
// /api/sessions/batch-backfill gone online), and publishes it once stored
// (publish). It starts the summary before it reads the text
// (StartBackfillSummary), which starts none for a session whose summary is
// being made now, or was made since its backlog listed it: two backlogs that
// list one session summarize it once. A start that failed otherwise is
// logged with the session and writes nothing (decision D5). The summary is
// then made under its claim (summarizeClaimed).
func summarizeBackfillSession(ctx context.Context, store *storage.SQLiteStore, summarizer session.ReportedSummarizer, hub summaryBroadcaster, publish func(sessionID string), id string) {
	log.Printf("summarizing session %s online", id)
	claim, err := store.StartBackfillSummary(id)
	if errors.Is(err, sql.ErrNoRows) {
		log.Printf("session %s: its summary is being made now, or was made since the backlog listed it; skipping", id)
		return
	}
	if err != nil {
		slog.Warn("failed to start the summary of session", "session_id", id, "error", err)
		return
	}
	summarizeClaimed(ctx, store, summarizer, hub, publish, claim)
}

// summarizeClaimed makes the summary claim started, and publishes it once
// stored (publish, which in the unit also indexes the session's text:
// searchIndexer.indexAfter). It reads the text after the start. A session
// with no words gets an empty completed summary (completeEmptySummary).
// Otherwise it announces on hub that the summary runs, then the summary
// stored, or the title and summary the session keeps with why it failed
// (failSummary), so the page shows each with no reload. Each write is made
// under claim, as the summary of the transcript revision read with the text,
// so once a newer start took the summary, or a deletion changed the text, it
// stores nothing. A run that stored neither puts the summary back to pending
// (endSummaryAttempt).
func summarizeClaimed(ctx context.Context, store *storage.SQLiteStore, summarizer session.ReportedSummarizer, hub summaryBroadcaster, publish func(sessionID string), claim storage.SummaryClaim) {
	id := claim.SessionID()
	stored := false // endSummaryAttempt has nothing to release once the summary or its failure is stored
	defer func() {
		if !stored {
			endSummaryAttempt(ctx, store, claim)
		}
	}()
	transcript, labeled, read, err := store.CanonicalizeForSummaryAt(id)
	if err != nil {
		slog.Warn("failed to read the transcript of session", "session_id", id, "error", err)
		return
	}
	if strings.TrimSpace(transcript) == "" {
		if stored = completeEmptySummary(store, claim, read); stored {
			announceEmptySummary(store, hub, publish, id)
		}
		return
	}
	hub.BroadcastSummaryReady(id, "", "", storage.SummaryRunning, "")
	title, summaryText, preset, speakerNames, model, err := summarizer.SummarizeReported(ctx, id, strings.TrimSpace(labeled))
	if err != nil {
		if cutOffByTheStop(ctx) {
			return
		}
		slog.Warn("summarization failed", "session_id", id, "error", err)
		stored = failSummary(store, hub, publish, claim, err)
		return
	}
	if err := store.UpdateSummary(claim, read, storage.SummaryFields{Title: title, Summary: summaryText, Preset: preset, SpeakerNames: speakerNames, Model: model}); err != nil {
		slog.Warn("the summary was not stored", "session_id", id, "error", err)
		return
	}
	stored = true
	log.Printf("summarized session %s with preset %s", id, preset)
	hub.BroadcastSummaryReady(id, title, summaryText, storage.SummaryCompleted, preset)
	publish(id)
}

// cutOffByTheStop reports whether the stop cut off the work ctx is for
// (stopping.ErrStopped). A summary cut off so is left running, with the
// session's last good one kept: the next start makes it pending again
// (storage.SQLiteStore.RecoverInterruptedSummaries) and its backfill makes it.
// It did not fail.
func cutOffByTheStop(ctx context.Context) bool {
	if stopping.CutOff(ctx) {
		slog.Info("summary cut off by the stop; the next start makes it")
		return true
	}
	return false
}

// completeEmptySummary completes, empty, the summary claim started, whose
// text read with read was empty, and reports whether it stored it: an empty
// summary keeps the session's summary, and is the summary of the transcript
// revision read (storage's UpdateSummary). Once a newer start took the
// summary, or a deletion changed the text since, it stores nothing.
func completeEmptySummary(store *storage.SQLiteStore, claim storage.SummaryClaim, read storage.SummaryRead) bool {
	if err := store.UpdateSummary(claim, read, storage.SummaryFields{SpeakerNames: "{}"}); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			slog.Warn("failed to complete the empty summary of session", "session_id", claim.SessionID(), "error", err)
		}
		return false
	}
	return true
}

// announceEmptySummary announces session id's summary, which an empty write
// just completed (completeEmptySummary), as a completed summary is announced:
// on hub, with the title, summary and preset the session keeps, which an
// empty write does not change, so an open page shows it completed with no
// reload. Then it hands it to publish (Envoy's PublishSummaryReady, which
// sends only a summary Envoy does not have). A session it cannot read is
// announced with no title. A nil hub or publish is skipped, as failSummary
// skips them.
func announceEmptySummary(store *storage.SQLiteStore, hub summaryBroadcaster, publish func(sessionID string), id string) {
	kept, err := store.GetSession(id)
	if err != nil {
		slog.Warn("failed to read the session to announce its empty summary; it is announced with no title", "session_id", id, "error", err)
	}
	if hub != nil {
		hub.BroadcastSummaryReady(id, kept.Title, kept.Summary, storage.SummaryCompleted, kept.SummaryPreset)
	}
	if publish != nil {
		publish(id)
	}
}

// endSummaryAttempt ends the summary claim started, when its worker returns
// or panics. A running summary is one a worker makes now, which no backfill
// takes, so a worker that stored neither its summary nor its failure (the
// store refused the write, or it panicked) puts it back to pending
// (storage's ReleaseSummary), and a backlog of this run makes it. One the
// stop cut off stays running, for the next start (cutOffByTheStop). A
// summary or failure stored, or a newer start, is left as it is.
func endSummaryAttempt(ctx context.Context, store *storage.SQLiteStore, claim storage.SummaryClaim) {
	if stopping.CutOff(ctx) {
		return
	}
	released, err := store.ReleaseSummary(claim)
	switch {
	case err != nil:
		slog.Warn("a summary ended with nothing stored, and could not be put back to pending; the next start takes it", "session_id", claim.SessionID(), "error", err)
	case released:
		slog.Warn("a summary ended with nothing stored; it is pending again, for a backlog", "session_id", claim.SessionID())
	}
}

// startSummaryBackfill runs the start's summary backfill (summaryBackfill.run)
// in the background, as work the stop cuts off and waits for
// (session.Manager.Run), so the store closes under none of it.
func startSummaryBackfill(ctx context.Context, manager *session.Manager, backfill summaryBackfill) {
	go func() {
		_ = manager.Run(ctx, func(ctx context.Context) error {
			backfill.run(ctx)
			return nil
		})
	}()
}

// mergedSessionHook is the API's OnSessionMerged: the refinement and summary
// of a session a merge just made (onSessionMerged), run as work the stop cuts
// off and waits for (session.Manager.Run). The summary is made with the
// summarizer current returns then, or, while it returns none (summaries
// off), with the manager's own (session.Manager.SummarizeSession), which
// completes it empty. The merge is one attempt at the session's refinement,
// which the hook starts first (session.Manager.StartRefinement): its
// restore, its refinement and its failure write under that claim, so a
// person's Retry that began since records its own outcome and makes its own
// summary. A start refused because another attempt's refinement runs gives
// way to it: that attempt's commit makes the summary. A merge that starts
// no attempt (this unit refines no recording, the merged session has none,
// or its start failed) makes its summary at once (onSessionMerged).
func mergedSessionHook(manager *session.Manager, store *storage.SQLiteStore, current func() unitSummarizer, hub summaryBroadcaster, publish func(sessionID string), retryRefinement func(context.Context, string) error) func(context.Context, string) {
	return func(ctx context.Context, sessionID string) {
		_ = manager.Run(ctx, func(ctx context.Context) error {
			ctx, err := manager.StartRefinement(ctx, sessionID)
			switch {
			case errors.Is(err, storage.ErrRefinementNotOwed):
			case refinementGaveWay(err):
				slog.Info("the merged session's refinement was not started: another attempt's refinement runs, and its commit makes the summary", "session_id", sessionID, "error", err)
				return nil
			case err != nil:
				slog.Warn("start the merged session's refinement", "session_id", sessionID, "error", err)
			}
			onSessionMerged(ctx, store, manager.RefineSession, func(ctx context.Context, sessionID string, startedAt time.Time) error {
				return summarizeMerged(ctx, store, current, hub, publish, sessionID, startedAt, manager.SummarizeSession)
			}, retryRefinement, sessionID)
			return nil
		})
	}
}

// summarizeMerged makes a merged session's summary (summarizeMergedSession)
// with the summarizer current returns, or, while it returns none (summaries
// off), with fallback: the session manager's, which then completes it empty.
func summarizeMerged(ctx context.Context, store *storage.SQLiteStore, current func() unitSummarizer, hub summaryBroadcaster, publish func(sessionID string), sessionID string, startedAt time.Time, fallback func(context.Context, string, time.Time) error) error {
	summarizer := current()
	if summarizer == nil {
		return fallback(ctx, sessionID, startedAt)
	}
	summarizeMergedSession(ctx, store, summarizer, hub, publish, sessionID)
	return nil
}

// summaryBackfill is the start's summary backfill: the sessions whose summary
// is missing, failed or never ended, but those the start's deletion recovery
// owns and summarizes (storage.SQLiteStore.GetSessionsForStartBackfill), are
// summarized as one batch job of the summarization provider when
// batchJobs (summarization.batch_jobs) is on, there are startupBatchMin or
// more, and the provider takes the job (submit, then poll every pollEvery
// until it ends), and else each online, in order (online).
type summaryBackfill struct {
	store     *storage.SQLiteStore
	batchJobs bool
	submit    func(ctx context.Context, sessionIDs []string) (batchName string, count int, err error)
	poll      func(ctx context.Context, batchName string) (map[string]any, error)
	online    func(ctx context.Context, sessionIDs []string)
	pollEvery time.Duration
}

func (b summaryBackfill) run(ctx context.Context) {
	pendingIDs, err := b.store.GetSessionsForStartBackfill()
	if err != nil {
		slog.Warn("failed to query sessions needing summary", "error", err)
		return
	}
	if len(pendingIDs) == 0 {
		return
	}
	batchName, count := summarizeBacklog(ctx, b.batchJobs, pendingIDs, startupBatchMin, b.submit, b.online)
	if batchName == "" {
		return // summarizeBacklog summarized them online
	}
	log.Printf("startup: submitting %d sessions to batch summarization", count)
	pollStartupSummaryBatch(ctx, b.poll, batchName, b.pollEvery)
}

// resummarizeUntilStop is the API's resummarize (server.ControlHooks.Resummarize),
// in two phases. Inside work the stop waits for (session.Manager.Run), it
// starts session sessionID's summary (StartSummary) and returns the start's
// error: errSummariesOff while current returns none (summaries off),
// stopping.ErrStopped once the stop has run, sql.ErrNoRows for a merged or
// gone session, or a store error; a failed start writes nothing and calls no
// summarizer (decision D5). Otherwise it returns the summary's work, which
// makes the summary under the start's claim with the summarizer current
// returned (resummarizeUnder), for the route to run after its answer.
func resummarizeUntilStop(manager *session.Manager, store *storage.SQLiteStore, current func() unitSummarizer, hub summaryBroadcaster, publish func(sessionID string)) func(ctx context.Context, sessionID, preset string) (func(context.Context), error) {
	return func(ctx context.Context, sessionID, preset string) (func(context.Context), error) {
		var summarize func(context.Context)
		err := manager.Run(ctx, func(context.Context) error {
			summarizer := current()
			if summarizer == nil {
				return errSummariesOff
			}
			beforeResummarizeStart(sessionID) // a test's hook in the callfault build; nothing in the release
			claim, err := store.StartSummary(sessionID, nil)
			if err != nil {
				return err
			}
			summarize = func(ctx context.Context) {
				_ = resummarizeUnder(ctx, store, summarizer, hub, publish, claim, preset)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		return summarize, nil
	}
}

// loadSessionTranscript returns session sessionID's canonical transcript, or,
// when it has none stored, the one its segments and refinement make. It
// reports false when it could not read the session.
func loadSessionTranscript(store *storage.SQLiteStore, sessionID string) (string, bool) {
	sess, err := store.GetSession(sessionID)
	if err != nil {
		slog.Warn("failed to get session", "session_id", sessionID, "error", err)
		return "", false
	}
	transcript := strings.TrimSpace(sess.CanonicalTranscript)
	if transcript != "" {
		return transcript, true
	}
	segments, err := store.GetSegments(sessionID)
	if err != nil {
		slog.Warn("failed to get segments", "session_id", sessionID, "error", err)
		return "", false
	}
	return strings.TrimSpace(buildCanonicalTranscript(store, sessionID, segments)), true
}

// presetTester is the settings page's test of a summary preset: the answer
// of the preset's model, or summarization.model's, to the preset's prompt
// over session sessionID's transcript, as the config saved last has them.
// The model reads the transcript as a summary does, each segment after its
// speaker's label.
func presetTester(cfgStore interface{ Get() config.Config }, store *storage.SQLiteStore, clients summary.ClientFactory) func(ctx context.Context, presetName, sessionID string) (string, error) {
	return func(ctx context.Context, presetName, sessionID string) (string, error) {
		latestCfg := cfgStore.Get()
		preset, ok := latestCfg.Summarization.Presets[presetName]
		if !ok {
			return "", fmt.Errorf("preset %q not found", presetName)
		}

		_, transcript, _, err := store.CanonicalizeForSummaryAt(sessionID)
		if err != nil {
			return "", err
		}

		modelStr := preset.Model
		if modelStr == "" {
			modelStr = latestCfg.Summarization.Model
		}

		provider, model, err := config.ParseModelRef(modelStr)
		if err != nil {
			return "", err
		}

		client, err := clients(provider, model)
		if err != nil {
			return "", err
		}

		userContent := strings.ReplaceAll(preset.UserTemplate, "{{transcript}}", transcript)
		msgs := []llm.Message{
			{Role: "system", Content: preset.SystemPrompt},
			{Role: "user", Content: userContent},
		}

		return client.Complete(ctx, msgs)
	}
}

// summaryRepairStore is what repairing stored summaries reads and writes.
type summaryRepairStore interface {
	GetDates() ([]string, error)
	GetSessionsByDate(date string, includeDiscarded bool) ([]storage.Session, error)
	GetSessionWithGeneration(id string) (storage.Session, int, error)
	RepairStructuredSummary(id, readSummary, readTitle string, generation int, title, text, speakerNames string) (bool, error)
}

// repairStructuredSummaries rewrites every stored summary that is still the
// raw structured (JSON) reply of a summarizer as its title, summary text and
// speaker names, publishes each one it rewrote, and returns how many it
// rewrote. It reads each summary with its transcript generation and
// rewrites it only while the session still has that summary at that
// generation (storage's RepairStructuredSummary): a summary written since,
// or a segment deletion since, refuses it, so it never writes the deleted
// words back nor replaces a newer summary. The title is written only over
// the one read with the summary. It writes no summary status: a summary
// started since keeps running.
func repairStructuredSummaries(ctx context.Context, store summaryRepairStore, publish func(sessionID string)) (int, error) {
	dates, err := store.GetDates()
	if err != nil {
		return 0, err
	}

	repaired := 0
	seenSessionIDs := make(map[string]struct{})
	for _, date := range dates {
		select {
		case <-ctx.Done():
			return repaired, ctx.Err()
		default:
		}

		sessions, err := store.GetSessionsByDate(date, true)
		if err != nil {
			return repaired, err
		}

		for i := range sessions {
			if _, exists := seenSessionIDs[sessions[i].ID]; exists {
				continue
			}
			seenSessionIDs[sessions[i].ID] = struct{}{}

			if !strings.HasPrefix(strings.TrimSpace(sessions[i].Summary), "{") {
				continue
			}
			sess, generation, err := store.GetSessionWithGeneration(sessions[i].ID)
			if err != nil {
				return repaired, err
			}
			trimmedSummary := strings.TrimSpace(sess.Summary)
			if !strings.HasPrefix(trimmedSummary, "{") {
				continue
			}

			title, summaryText, speakerNames, err := parseStoredStructuredSummary(trimmedSummary)
			if err != nil {
				continue
			}
			if speakerNames == "" {
				speakerNames = "{}"
			}

			wrote, err := store.RepairStructuredSummary(sess.ID, sess.Summary, sess.Title, generation, title, summaryText, speakerNames)
			if err != nil {
				return repaired, err
			}
			if !wrote {
				slog.Warn("discarded the repair of a session's summary: its summary or its transcript changed since it was read", "session_id", sess.ID)
				continue
			}
			publish(sess.ID)
			repaired++
		}
	}

	return repaired, nil
}

// failSummary records that making the summary claim started failed, and
// why (cause), and announces on hub (when not nil) the title and summary the
// session keeps, its last good ones if it has them, with the reason. A
// failed summary takes nothing away. Then it sends the kept summary to Envoy
// (publish, when not nil; PublishSummaryReady sends only a summary Envoy does
// not have): a repair that rewrote it while this summary ran queued it, and
// a running summary is not sent. Once a newer start took the summary, or a
// deletion changed the text, it records nothing: the newer run's status
// stays. It reports whether it recorded the failure.
func failSummary(store *storage.SQLiteStore, hub summaryBroadcaster, publish func(sessionID string), claim storage.SummaryClaim, cause error) bool {
	kept, err := store.FailSummary(claim, fmt.Sprintf("summarization failed: %v", cause))
	if errors.Is(err, sql.ErrNoRows) {
		slog.Warn("discarded a stale failed summary: a newer attempt took the summary, or its transcript changed since it was read", "session_id", claim.SessionID(), "cause", cause)
		return false
	}
	if err != nil {
		slog.Warn("could not record the failed summary", "session_id", claim.SessionID(), "error", err)
		return false
	}
	if hub != nil {
		hub.BroadcastSummaryFailed(claim.SessionID(), kept.Title, kept.Summary, kept.SummaryPreset, kept.SummaryError)
	}
	if publish != nil {
		publish(claim.SessionID())
	}
	return true
}
