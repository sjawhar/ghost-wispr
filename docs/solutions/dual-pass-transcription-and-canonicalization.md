---
title: "Dual-Pass Transcription and Canonicalization"
category: general
tags:
  - transcription
  - deepgram
  - batch-refinement
  - canonical-transcript
  - summarization
date: 2026-03-24
status: active
module: transcribe
symptoms:
  - "summary based on wrong transcript"
  - "refined transcript not used"
  - "refinement stuck at pending"
  - "canonical transcript empty"
---

# Dual-Pass Transcription and Canonicalization

## The Architecture

Ghost Whisper uses two transcription passes:

1. **Streaming** (live): Deepgram nova-3 WebSocket, real-time segments stored in `segments` table. Used for live display in the UI.

2. **Batch refinement** (post-session): After session ends and audio is encoded, the saved audio file is submitted to Deepgram's pre-recorded REST API. Result stored in `refined_transcript` column.

The **canonical transcript** is the best available version:
- If batch refinement completed: canonical = refined transcript
- If batch refinement failed or pending: canonical = assembled streaming segments

The summarizer, FTS5 search index, and Google Drive sync all use the canonical transcript — not raw segments. The summarizer reads its words with each segment's speaker label (`Speaker 0: …`), so the speaker ids it names are the segments' own, not guesses from turn order; the stored canonical transcript, search and Drive have no labels.

## The Flow

```
Session ends
  → Audio encoded to MP3
  → Batch refinement starts (background goroutine)
  → Summarizer waits up to 30s for refinement
  → If refinement completes in time: canonicalize with refined transcript
  → If timeout: canonicalize with streaming segments, summarize anyway
  → If refinement completes later: re-canonicalize, optionally re-summarize
```

## Key Implementation Details

### Batch Transcriber Interface

```go
type BatchTranscriber interface {
    Transcribe(ctx context.Context, audioPath string) (string, error)
}
```

Only Deepgram is implemented: `batch_transcription.model` names a provider/model whose provider speaks the Deepgram API (`config.RoleBatchTranscription`). The interface is ready for other providers.

### Canonicalization

`storage.Canonicalize(sessionID)` checks `refinement_status`:
- If `completed` and refined transcript is non-empty: use refined, set `transcript_source = 'refined'`
- Otherwise: assemble streaming segments, set `transcript_source = 'streaming'`

It returns that chosen text with the deletion generation from the same
transaction that writes it. The store has one SQLite connection, so segment
deletion waits for the transaction; canonicalization does not retry after a
deletion. Callers use the returned text and generation together rather than
reading the canonical transcript again.

`storage.CanonicalizeForSummaryAt(sessionID)` is `Canonicalize` that also
returns, from the same transaction, the transcript every summary path reads
(the session's end, Resummarize, a merged session, the backlog online, a
summary batch job, a preset's test): each segment on a line of its own after
its speaker's label (`transcribe.Segment.SpeakerLine`). The segments hold the
canonical words: the live ones, or the refinement's, which replace them when
it is published. A session refined before refinements kept their words
(`refined_revision` 0) still has its live segments, which are not the refined
text, so it is summarized from the refined text without labels. The
summarizer counts words and makes a title from the transcript without the
labels (`transcribe.WithoutSpeakerLabels`). It also returns the transcript
generation and revision read with the text (`storage.SummaryRead`), which
the summary is stored at (`UpdateSummary`, under the claim its start took).

### FTS5 Index

FTS5 indexes `canonical_transcript`, not segments. Triggers keep it in sync. When canonicalization updates the canonical transcript, the UPDATE trigger automatically re-indexes.

## Gotchas

1. **Historical sessions show "refine pending"**: Sessions created before batch refinement was added default to `refinement_status = 'pending'`. They'll never be refined. After importing old data, run:
   ```sql
   UPDATE sessions SET refinement_status = 'completed', transcript_source = 'streaming'
   WHERE refinement_status = 'pending' AND status IN ('ended', 'discarded');
   ```

2. **Batch transcription is optional**: If `batch_transcription.model` (by default `transcription.model`) is empty, or its provider's key is not set, the manager's `batchTranscriber` is nil. Summarization proceeds immediately with streaming segments. No error is raised. Such a unit refines nothing: a session's row keeps `refinement_status = 'pending'`, but every API response that carries a session (the list, the detail, the current transcript, a rename and a merge) reads that refinement as `off` when no attempt holds it (`refinement_resume` empty, `pending` or `exhausted`), so the page shows "Refine: off" and does not say the session is still being refined. An attempt that began before a config reload turned batch transcription off holds its row (`seal_wait`, `restoring` or `attempted`) and can still refine it, so that row keeps reading `pending`. The reading is computed on each response from the row and the unit's configuration (`ControlHooks.RefinesRecordings`); it is never stored.

3. **The end's summary waits 30 seconds for the refinement**: When the end starts the session's refinement, that refinement's commit makes the summary. The end's own summary is a fallback: after 30 seconds (`refinementWait`), only if the refinement has not committed (it is still pending or running) and the end's attempt still holds it, the end makes a summary of the streaming transcript, so a seal or a transcription that outlasts the wait does not leave the session without one. During the wait the summary reads `pending`. For very long recordings (>1 hour), batch refinement may take longer: the session gets the streaming summary first, and the refinement's commit replaces it with a summary of the refined transcript.

4. **Every refinement commit re-summarizes**: The commit of a refinement (`PublishRefinement`) stores the refined transcript as the canonical one and starts the session's summary in the same transaction, and the manager then makes that summary. A refinement that completes late therefore re-summarizes the session from the refined transcript, and Envoy gets a new `summary_ready` through the `summary_version` bump. A refinement that fails (`FailRefinement`) starts the summary of the live text when it had claimed the transcription or the session has no completed summary.

5. **No recording, no refinement**: A session that ends without a saved recording (its recording could not be saved after five attempts, or the app stopped mid-session and recovered it at startup) gets `refinement_status = 'no_audio'`. This is terminal unless a recording is available locally or the audio was removed to free space after a successful Drive sync: the session must have `audio_removed_at`, a `synced` status, a non-`REMOTE_DELETED` sync state, and its Drive folder. Sessions imported from Drive are also marked this way, because their recording remains in their Drive folder. `POST /api/sessions/{id}/retry-refinement` checks those conditions and answers 409 with a reason when none holds. It also answers 409 while the session's refinement is running: "Session X's refinement is running. Retry refinement is offered again when it ends." Otherwise it starts the attempt at the session's refinement before it answers (`StartRetryRefinement`, storage's `StartRefinement`), answers 202, then restores and refines in the background, restoring from Drive only when the recording is not on disk.

6. **A stop cuts a refinement off; the next start retries it once**: a refinement still `running` when the app stops (a deploy, a restart, a power cut) is marked `failed` at the next start (`recoverAtStart`, `RecoverStaleRefinements`), so GC is not held off, and the store records that the start owes it one automatic retry (`refinement_resume = 'pending'`). So is a refinement the stop found waiting, before it started, for the meeting's lines to be sealed (the roster of joined agents' sealed hook): the manager marks that wait when it begins (`refinement_resume = 'seal_wait'`) and clears the mark when the wait ends, as the refinement's claim does; a refinement that is merely `pending`, with no mark, is not retried. A stop that cuts off the start's own retry, while it runs or while it waits, leaves the refinement `exhausted`, also when the retry had restored the recording (`pending`) or GC took it again (`no_audio`). Once the recording directories are cleaned up, the start runs each owed retry with the Retry refinement action, one at a time, oldest first (`stopRecovery.retry`). Each retry is recorded (`attempted`) before it starts, so if it crashes or hangs the process, or another stop cuts it off, the next start does not run it again: the refinement stays `failed`, or `no_audio` if GC took its recording (`exhausted`), and `/api/status` warns of it until a person's Retry starts a new attempt. A retry the start had not reached when a stop came stays owed at the next start. A retry that fails stays `failed` with its reason stored on the session's row (`refinement_error`), as a pressed Retry does. The warnings come from the rows on each `/api/status` read (`RefinementWarnings`), not from anything a start keeps: "Session X is not refined: <reason>. Press Retry refinement." when the check Retry runs accepts the recording, or "Session X is not refined: <reason>. It cannot be refined again: <why>." when it refuses. The reason is the one the row stores, else "its automatic retry was cut off" for an `exhausted` row, else "its refinement failed". A session whose refinement completed keeps it when a later Retry fails before it claims the recording (its restore failed); its row then warns "Session X keeps its earlier refinement, but Retry refinement failed: <reason>." with the same second sentence, until a refinement publishes. A refinement refused for the model a "Delete text" was recorded under says instead that the session was not refined and keeps its deleted text out. The stop (`stopRecovery.stop`) waits, within its shutdown deadline, for the retries it cancelled.
