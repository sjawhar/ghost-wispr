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

	"google.golang.org/genai"

	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/providererr"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/summary"
)

const batchResultDiscarded = "discarded"

// newSummaryBatchSubmitter is the summary batch submit of the unit's backlog
// and of POST /api/sessions/batch-backfill: it sends sessionIDs' summaries as
// one batch job of the summarization provider of the settings saved last,
// and returns the job's name and the sessions it holds. Each session's
// summary starts before its text is read (startBatchSummaries); a session
// whose summary is being made now, or was made since it was listed, is left
// out, and with none left it sends no job. A session with no words gets an
// empty completed summary at once, announced on hub and handed to publish as
// a completed one is (completeEmptySummaries). A provider that takes no batch job
// returns errNoBatchProvider before any session starts. A batch job that is
// not taken after the sessions started (the provider refused it), or not
// recorded (no poll could store its results), fails each under its claim,
// keeping its last good summary, which it sends to Envoy (failBatchClaim,
// publish); a claim whose failure was
// not stored either is pending again (endSummaryAttempt), for a backlog of
// this run. None is left running with nothing to end it. A claim the store
// recorded with its job stays the job's: its poll stores the result under it.
func newSummaryBatchSubmitter(store *storage.SQLiteStore, hub summaryBroadcaster, summaries *summarizers, cfgStore interface{ Get() config.Config }, publish func(sessionID string)) func(ctx context.Context, sessionIDs []string) (string, int, error) {
	return func(ctx context.Context, sessionIDs []string) (string, int, error) {
		if summaries.get() == nil {
			return "", 0, errSummariesOff
		}
		latestCfg := cfgStore.Get()
		clientConfig, model, err := batchClientConfig(&latestCfg)
		if err != nil {
			return "", 0, err
		}

		batch, err := startBatchSummaries(store, sessionIDs)
		completeEmptySummaries(store, hub, publish, batch.empty)
		recorded := false
		defer func() {
			if recorded {
				return
			}
			for _, claim := range batch.claims {
				endSummaryAttempt(ctx, store, claim)
			}
		}()
		fail := func(err error) (string, int, error) {
			for _, claim := range batch.claims {
				failBatchClaim(store, hub, publish, claim, err)
			}
			return "", 0, err
		}
		if err != nil {
			return fail(err)
		}
		if len(batch.sessions) == 0 {
			if batch.skipped == 0 {
				return "", 0, fmt.Errorf("no sessions with transcripts found for backfill")
			}
			return "", 0, nil
		}

		requests, err := summaries.batchRequests(ctx, batch.sessions)
		if err != nil {
			return fail(fmt.Errorf("build batch requests: %w", err))
		}

		genaiClient, err := genai.NewClient(ctx, clientConfig)
		if err != nil {
			return fail(fmt.Errorf("create genai client: %w", err))
		}

		job, err := genaiClient.Batches.Create(ctx, model, &genai.BatchJobSource{
			InlinedRequests: requests,
		}, nil)
		if err != nil {
			// The refusal names the provider as the config names it.
			provider, _, _ := config.ParseModelRef(latestCfg.Summarization.Model)
			return fail(fmt.Errorf("create batch job: %w", providererr.From(provider, err)))
		}
		provider, _, _ := config.ParseModelRef(latestCfg.Summarization.Model)
		if err := store.RecordSummaryBatch(job.Name, provider, batch.claims); err != nil {
			// Unrecorded, the job's results cannot be stored.
			return fail(fmt.Errorf("persist summary batch %s: %w", job.Name, err))
		}
		recorded = true
		return job.Name, len(batch.sessions), nil
	}
}

// newSummaryBatchPoller is the poll of a summary batch job, by the start's
// backlog and by GET /api/batches/{name}: it reads the job from the
// provider that took it (batchPollClientConfig), signed in as the settings
// saved last have it, and, once the job has ended, stores its results at
// their claims (applySummaryBatchResults). A job this unit never submitted
// is storage's ErrUnknownSummaryBatch, which the route answers 404. A job
// whose provider is gone from the settings, speaks another API now or has
// no key cannot be asked about: its sessions fail with the reason, and a
// backlog takes them.
func newSummaryBatchPoller(store *storage.SQLiteStore, hub summaryBroadcaster, summaries *summarizers, cfgStore interface{ Get() config.Config }, publish func(sessionID string)) func(ctx context.Context, batchName string) (map[string]any, error) {
	return func(ctx context.Context, batchName string) (map[string]any, error) {
		latestCfg := cfgStore.Get()
		took, err := store.SummaryBatchProvider(batchName)
		if err != nil {
			return nil, err
		}
		// Its refusals name the provider as the config names it.
		clientConfig, provider, err := batchPollClientConfig(&latestCfg, took)
		if errors.Is(err, errBatchProviderGone) {
			// The job cannot be asked about: its state is unknown, and the
			// unit gives it up (abandoned), failing its claims.
			reason := strings.TrimPrefix(err.Error(), errBatchProviderGone.Error()+": ")
			failed, err := failPendingBatchSessions(store, hub, publish, batchName, errors.New(reason))
			if err != nil {
				return nil, err
			}
			return map[string]any{"name": batchName, "abandoned": true, "failed": failed, "total": failed, "error": reason}, nil
		}
		if err != nil {
			return nil, err
		}

		genaiClient, err := genai.NewClient(ctx, clientConfig)
		if err != nil {
			return nil, fmt.Errorf("create genai client: %w", err)
		}

		job, err := genaiClient.Batches.Get(ctx, batchName, nil)
		if err != nil {
			return nil, fmt.Errorf("get batch job: %w", providererr.From(provider, err))
		}

		result := map[string]any{
			"name":  job.Name,
			"state": string(job.State),
		}

		if job.State == genai.JobStateSucceeded || job.State == genai.JobStatePartiallySucceeded {
			var sessions []summary.BatchSession
			if job.Dest != nil {
				for _, resp := range job.Dest.InlinedResponses {
					id := ""
					if resp.Metadata != nil {
						id = resp.Metadata["session_id"]
					}
					transcript := ""
					if id != "" {
						if loaded, ok := loadSessionTranscript(store, id); ok {
							transcript = loaded
						}
					}
					sessions = append(sessions, summary.BatchSession{ID: id, Transcript: transcript})
				}
			}
			batchResults := summaries.batchResults(job, sessions)
			if len(batchResults) == 0 {
				slog.Warn("summary batch completed without inline results; marking submitted sessions failed", "batch", batchName)
			}
			succeeded, failed, err := applySummaryBatchResults(store, hub, publish, batchName, batchResults)
			if err != nil {
				return nil, err
			}
			result["succeeded"] = succeeded
			result["failed"] = failed
			result["total"] = succeeded + failed
		}

		if reason, ended := unsuccessfulBatchEnd(job.State); ended {
			// Gemini's message can quote the requests, the transcripts: the
			// reason keeps the error's code's name.
			if job.Error != nil && job.Error.Code != nil {
				reason += ": " + providererr.RPC(provider, *job.Error.Code, job.Error.Message).Error()
			}
			failed, err := failPendingBatchSessions(store, hub, publish, batchName, errors.New(reason))
			if err != nil {
				return nil, err
			}
			result["failed"] = failed
			result["total"] = failed
			result["error"] = reason
		}

		return result, nil
	}
}

// unsuccessfulBatchEnd says whether a batch job in state has ended without
// results, and how: failed, cancelled or expired, the states genai names
// final short of success. A paused job can resume, and a cancelling one can
// still succeed or fail.
func unsuccessfulBatchEnd(state genai.JobState) (reason string, ended bool) {
	switch state {
	case genai.JobStateFailed:
		return "the batch job failed", true
	case genai.JobStateCancelled:
		return "the batch job was cancelled", true
	case genai.JobStateExpired:
		return "the batch job expired", true
	}
	return "", false
}

// failPendingBatchSessions fails, with cause, the summary of each session of
// batch job batchName whose result is still pending, under the job's claim
// (failBatchSummary): a job that ended without results leaves none of its
// sessions running, which no backlog takes, and changes no summary started
// since it claimed the session. Each failure sends the kept summary to Envoy
// (publish, when not nil).
func failPendingBatchSessions(store *storage.SQLiteStore, hub summaryBroadcaster, publish func(sessionID string), batchName string, cause error) (int, error) {
	sessions, err := store.SummaryBatchSessions(batchName)
	if err != nil {
		return 0, err
	}
	failed := 0
	for _, batchSession := range sessions {
		if batchSession.State != "pending" {
			continue
		}
		if err := failBatchSummary(store, hub, publish, batchName, batchSession.Claim, cause); err != nil {
			return failed, err
		}
		failed++
	}
	return failed, nil
}

// pollStartupSummaryBatch polls the start's summary batch job batchName
// (poll) every interval until it has ended, with results or without them,
// the unit gave it up (its provider can no longer be asked about it), or ctx
// ends.
func pollStartupSummaryBatch(ctx context.Context, poll func(context.Context, string) (map[string]any, error), batchName string, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		result, err := poll(ctx, batchName)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Warn("startup batch job poll failed", "batch", batchName, "error", err)
		} else if abandoned, _ := result["abandoned"].(bool); abandoned {
			reason, _ := result["error"].(string)
			failed, _ := result["failed"].(int)
			log.Printf("startup: batch job %s given up (%s): %d sessions failed", batchName, reason, failed)
			return
		} else if state, _ := result["state"].(string); state != "" {
			succeeded, _ := result["succeeded"].(int)
			failed, _ := result["failed"].(int)
			if state == string(genai.JobStateSucceeded) || state == string(genai.JobStatePartiallySucceeded) {
				log.Printf("startup: batch job %s complete: %d succeeded, %d failed", batchName, succeeded, failed)
				return
			}
			if _, ended := unsuccessfulBatchEnd(genai.JobState(state)); ended {
				reason, _ := result["error"].(string)
				log.Printf("startup: batch job %s ended without results (%s): %d sessions failed", batchName, reason, failed)
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// batchStart is what startBatchSummaries started: the sessions the job
// summarizes, each with its labelled transcript, and their claims, in the
// same order; the claims of sessions with no words, each with what was read
// with its empty text; and how many sessions it skipped, since their
// summary was being made or was made since they were listed.
type batchStart struct {
	sessions []summary.BatchSession
	claims   []storage.SummaryClaim
	empty    []claimedRead
	skipped  int
}

// claimedRead is a summary's claim and what was read after its start.
type claimedRead struct {
	claim storage.SummaryClaim
	read  storage.SummaryRead
}

// startBatchSummaries starts each of sessionIDs' summaries for a batch job
// (StartBatchSummary), and then reads its text, each segment after its
// speaker's label (CanonicalizeForSummaryAt), as every summary reads it: a
// delete after the start changes the generation the claim was bound to, and
// the job's result is refused. A session whose summary is being made now, or
// was made since it was listed, starts none and is skipped. It returns what
// started up to an error, whose claims the caller ends.
func startBatchSummaries(store *storage.SQLiteStore, sessionIDs []string) (batchStart, error) {
	var b batchStart
	for _, sessionID := range sessionIDs {
		claim, err := store.StartBatchSummary(sessionID)
		if errors.Is(err, sql.ErrNoRows) {
			// Being made now, or made since the backlog listed it: it is
			// not this job's (summarizeBackfillSession).
			b.skipped++
			continue
		}
		if err != nil {
			return b, fmt.Errorf("start batch summary for %s: %w", sessionID, err)
		}
		transcript, labeled, read, err := store.CanonicalizeForSummaryAt(sessionID)
		if err != nil {
			b.claims = append(b.claims, claim)
			return b, fmt.Errorf("canonicalize batch summary input for %s: %w", sessionID, err)
		}
		if strings.TrimSpace(transcript) == "" {
			b.empty = append(b.empty, claimedRead{claim: claim, read: read})
			continue
		}
		b.sessions = append(b.sessions, summary.BatchSession{ID: sessionID, Transcript: labeled})
		b.claims = append(b.claims, claim)
	}
	return b, nil
}

// completeEmptySummaries completes, empty, the summary of each session whose
// text was empty, under its claim, as completeEmptySummary does, and
// announces each one stored on hub and hands it to publish
// (announceEmptySummary). One a newer start took, or whose text a deletion
// changed since, is left to that run and announced by it; one that could not
// be stored otherwise is pending again (endSummaryAttempt).
func completeEmptySummaries(store *storage.SQLiteStore, hub summaryBroadcaster, publish func(sessionID string), empty []claimedRead) {
	for _, e := range empty {
		if !completeEmptySummary(store, e.claim, e.read) {
			endSummaryAttempt(context.Background(), store, e.claim)
			continue
		}
		announceEmptySummary(store, hub, publish, e.claim.SessionID())
	}
}

// applySummaryBatchResults stores each terminal response only under its
// claim: while the job's summary attempt is still the session's, at the
// generation its start bound it to (storage's UpdateSummary), and publishes
// each one stored (publish, which in the unit also indexes the session's
// text: searchIndexer.indexAfter). Missing responses are failures;
// already-handled sessions are skipped so a repeated poll cannot publish a
// result twice. A result or failure whose claim is stale is dropped with a
// log line (dropStaleBatchResult).
func applySummaryBatchResults(store *storage.SQLiteStore, hub summaryBroadcaster, publish func(string), batchName string, results []summary.BatchResult) (succeeded, failed int, err error) {
	sessions, err := store.SummaryBatchSessions(batchName)
	if err != nil {
		return 0, 0, err
	}
	handled := make(map[string]struct{}, len(results))
	for _, result := range results {
		batchSession, ok := sessions[result.SessionID]
		if !ok || batchSession.State != "pending" {
			continue
		}
		handled[result.SessionID] = struct{}{}
		if result.Error != nil {
			if err := failBatchSummary(store, hub, publish, batchName, batchSession.Claim, result.Error); err != nil {
				return succeeded, failed, err
			}
			failed++
			continue
		}
		fields := storage.SummaryFields{Title: result.Title, Summary: result.Summary, Preset: result.PresetName, SpeakerNames: result.SpeakerNames, Model: result.Model}
		if err := store.UpdateSummary(batchSession.Claim, batchSession.Read(), fields); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				if err := dropStaleBatchResult(store, batchName, result.SessionID); err != nil {
					return succeeded, failed, err
				}
				failed++
				continue
			}
			return succeeded, failed, fmt.Errorf("store batch summary for %s: %w", result.SessionID, err)
		}
		if err := store.MarkSummaryBatchSessionDone(batchName, result.SessionID, storage.SummaryCompleted); err != nil {
			return succeeded, failed, err
		}
		if hub != nil {
			hub.BroadcastSummaryReady(result.SessionID, result.Title, result.Summary, storage.SummaryCompleted, result.PresetName)
		}
		if publish != nil {
			publish(result.SessionID)
		}
		succeeded++
	}
	for sessionID, batchSession := range sessions {
		if batchSession.State != "pending" {
			continue
		}
		if _, ok := handled[sessionID]; ok {
			continue
		}
		if err := failBatchSummary(store, hub, publish, batchName, batchSession.Claim, errors.New("batch job returned no result for session")); err != nil {
			return succeeded, failed, err
		}
		failed++
	}
	return succeeded, failed, nil
}

// failBatchSummary records that batch job batchName's claim of a session's
// summary failed (cause), only while the claim is still the session's
// summary attempt (storage's FailSummary), and marks the claim done. Then it
// sends the kept summary to Envoy (publish, when not nil; PublishSummaryReady
// sends only a summary Envoy does not have): a repair that rewrote it while
// the job held the summary queued it, and a running summary is not sent. A
// stale claim is dropped with a log line (dropStaleBatchResult): the summary
// started since stays as it is.
func failBatchSummary(store *storage.SQLiteStore, hub summaryBroadcaster, publish func(sessionID string), batchName string, claim storage.SummaryClaim, cause error) error {
	sessionID := claim.SessionID()
	kept, err := store.FailSummary(claim, fmt.Sprintf("summarization failed: %v", cause))
	if errors.Is(err, sql.ErrNoRows) {
		return dropStaleBatchResult(store, batchName, sessionID)
	}
	if err != nil {
		return err
	}
	if err := store.MarkSummaryBatchSessionDone(batchName, sessionID, storage.SummaryFailed); err != nil {
		return err
	}
	if hub != nil {
		hub.BroadcastSummaryFailed(sessionID, kept.Title, kept.Summary, kept.SummaryPreset, kept.SummaryError)
	}
	if publish != nil {
		publish(sessionID)
	}
	return nil
}

// dropStaleBatchResult marks batch job batchName's claim of session
// sessionID discarded, and logs it: the session's summary was started again
// (the start's backlog after a restart, a Resummarize), or its transcript
// changed, since the job claimed it, so the job's result or failure is not
// the session's.
func dropStaleBatchResult(store *storage.SQLiteStore, batchName, sessionID string) error {
	slog.Warn("dropped a stale summary batch result: the session's summary was started again, or its transcript changed, since the job claimed it", "batch", batchName, "session_id", sessionID)
	return store.MarkSummaryBatchSessionDone(batchName, sessionID, batchResultDiscarded)
}

// failBatchClaim records that the summary batch job being submitted could
// not take the summary claim started (cause), only while the claim is still
// the session's summary attempt, announces on hub (when not nil) the title
// and summary the session keeps with the reason, and sends the kept summary
// to Envoy (publish, when not nil). The job holds no record yet: a stale
// claim is only logged.
func failBatchClaim(store *storage.SQLiteStore, hub summaryBroadcaster, publish func(sessionID string), claim storage.SummaryClaim, cause error) {
	failSummary(store, hub, publish, claim, cause)
}
