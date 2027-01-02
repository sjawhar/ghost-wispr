package storage

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// A session's outcome has two owners, each a number on its row:
// refinement_attempt owns the refinement (refinement_status, the refined
// transcript and its words and segments, refinement_error and
// refinement_resume), and summary_attempt owns the summary (summary,
// summary_status, summary_error, summary_model, summary_preset,
// speaker_names, summarized_revision, and the title a summary writes). A
// writer owns an outcome only through a start: one statement that moves the
// number and returns it, inside a claim (RefinementClaim, SummaryClaim) that
// only this package makes. Every later write of an owned column names its
// claim's number, and changes nothing once a newer start has moved it
// (ErrSuperseded). A refinement start moves both numbers, since the
// refinement makes the summary. A "Delete text" moves the transcript
// generation (deletion_generation) and no number: each write also keeps the
// generation fence it read its text under, since the two answer different
// questions (who owns the outcome; is the text still the one read).

// ErrSuperseded is in the error of a write named by a claim when the write
// matched no row: a newer start took the outcome, or a deletion changed the
// text the claim read. The outcome is someone else's; the caller then
// records, announces and releases nothing more. It wraps sql.ErrNoRows.
var ErrSuperseded = fmt.Errorf("a newer attempt owns the session's outcome, or its text changed: %w", sql.ErrNoRows)

// ErrRefinementRunning refuses a refinement start while the session's
// refinement is running: the running attempt's outcome stands, and a Retry
// is offered again when it ends.
var ErrRefinementRunning = errors.New("the session's refinement is running")

// ErrRefinementNotOwed refuses a refinement start where this unit owes the
// session no refinement: it refines no recording (no OwesRefinement), the
// session is a test session, it is not ended, or it has no recording on the
// unit and none removed that a Retry could restore.
var ErrRefinementNotOwed = errors.New("this unit owes the session no refinement")

// ErrSplicePending refuses an attempt at a session's refinement while a
// deletion's cut of its recording is not finished: the recording still
// holds the words the deletion took out of the text, and a refinement of it
// would bring them back. The attempt gives way, and the text the deletion
// left stands. A deletion in the run that made it does not refine the
// session after its cut: the deletion runner makes the summary. Only the
// start's recovery of a cut a stop left unfinished refines the session
// after the cut.
var ErrSplicePending = errors.New("a deletion's cut of the session's recording is not finished")

// splicePending is the SQL condition of a session one of whose deletions
// has not finished its cut of the recording (HasPendingSplice). "Delete
// text and audio" records the cut in the write that deletes the words
// (deleteRefinedSegment, recordSplice), and MarkSpliceComplete ends it once
// the recording is replaced.
const splicePending = `EXISTS (SELECT 1 FROM deleted_segments WHERE deleted_segments.session_id = sessions.id AND deleted_segments.splice_complete = 0)`

// refinementResumeRestoring marks a session whose refinement attempt holds
// it and is restoring its recording first (StartRefinement on a session
// whose recording is not all on the unit); the restore replaces it with
// seal_wait (RestoreAudioForRefinement). A stop before then leaves the start
// one automatic retry owed (RecoverStaleRefinements).
const refinementResumeRestoring = "restoring"

// SummaryClaim is a summary attempt's claim of a session's summary, made by
// its start (StartSummary, StartBackfillSummary, StartBatchSummary, and the
// summary PublishRefinement and FailRefinement start). Its writes
// (UpdateSummary, FailSummary, ReleaseSummary) change the session only while
// it is still the session's summary attempt.
type SummaryClaim struct {
	sessionID  string
	attempt    int
	generation int    // the transcript generation the start bound the summary to
	title      string // the title read by the start: the summary writes its title only over it
	delivered  bool   // at the start, Envoy may already have had a summary of the session
}

// SessionID returns the session the claim is of.
func (c SummaryClaim) SessionID() string { return c.sessionID }

// Held reports whether c is a claim a start made, not the zero claim.
func (c SummaryClaim) Held() bool { return c.attempt > 0 }

// RefinementClaim is a refinement attempt's claim of a session's
// refinement, made by its start (StartRefinement, ClaimRefinementResume,
// RecordKeptRecording). The start also took the session's summary number,
// so a summary running then stores nothing; the attempt's commit starts the
// summary (PublishRefinement, FailRefinement). The claim keeps only that
// number, which puts back a summary the start overtook
// (ReleaseRefinementSummary): it holds no summary claim, so nothing writes
// a summary under the start's number.
type RefinementClaim struct {
	sessionID      string
	attempt        int
	generation     int  // the transcript generation of the start, or of the claim once ClaimRefinement claimed the transcription
	summaryAttempt int  // the summary number the start took
	claimed        bool // ClaimRefinement claimed the transcription: the commit is fenced by generation
}

// SessionID returns the session the claim is of.
func (c RefinementClaim) SessionID() string { return c.sessionID }

// Held reports whether c is a claim a start made, not the zero claim.
func (c RefinementClaim) Held() bool { return c.attempt > 0 }

// summaryStartReturning is what each start returns of the summary it takes:
// its attempt, the transcript generation, the title, and whether Envoy may
// already have had a summary of the session (summary_version then moves with
// the next stored text, UpdateSummary).
const summaryStartReturning = ` RETURNING summary_attempt, deletion_generation, title, (summary != '' OR envoy_publish_status != 'pending')`

// startSummaryIn starts session id's summary in q, as StartSummary does,
// while the session also meets extra ("" for none, else " AND <condition>"),
// and returns its claim; sql.ErrNoRows when it started none. The start sets
// the summary running for the current transcript generation and takes a new
// summary attempt; it moves neither the summary version nor Envoy's
// delivery state, which only a write that stores new text moves
// (UpdateSummary), since the start cannot know whether the run will store
// any.
func startSummaryIn(q querier, id, extra string, args ...any) (SummaryClaim, error) {
	claim := SummaryClaim{sessionID: id}
	err := q.QueryRow(`UPDATE sessions SET summary_status = 'running', summary_generation = deletion_generation, summary_attempt = summary_attempt + 1
		WHERE id = ? AND status != 'merged'`+extra+summaryStartReturning,
		append([]any{id}, args...)...).Scan(&claim.attempt, &claim.generation, &claim.title, &claim.delivered)
	if errors.Is(err, sql.ErrNoRows) {
		return SummaryClaim{}, sql.ErrNoRows
	}
	if err != nil {
		return SummaryClaim{}, fmt.Errorf("start summary of session %s: %w", id, err)
	}
	return claim, nil
}

// StartSummary starts session id's summary: it marks it running, and
// returns the attempt's claim, which every write of the summary names. The
// session keeps its title and its last good summary until a summary is
// stored (UpdateSummary). With under, the summary is that refinement
// attempt's, and starts only while under still holds the refinement and has
// not committed it (refinement pending or running): the end's live-words
// summary when the refinement outlasts its wait, and a merge's summary.
// sql.ErrNoRows when it started none (a merged session, or under no longer
// holds the refinement).
func (s *SQLiteStore) StartSummary(id string, under *RefinementClaim) (SummaryClaim, error) {
	if under == nil {
		return startSummaryIn(s.db, id, "")
	}
	if under.sessionID != id {
		return SummaryClaim{}, fmt.Errorf("start summary of session %s under a refinement claim of session %s", id, under.sessionID)
	}
	return startSummaryIn(s.db, id, ` AND refinement_attempt = ? AND refinement_attempt > 0 AND refinement_status IN ('pending', 'running')`, under.attempt)
}

// StartUnownedSummary starts session id's summary as StartSummary does, and
// in the same write only while no attempt at the session's refinement owns
// that summary: no start holds the refinement and has not yet claimed it
// (refinement_resume seal_wait or restoring: StartRefinement,
// RestoreAudioForRefinement, or the write that made the refinement pending
// and owes it, as OwesRefinement, MergeSessions and RecordKeptRecording
// do), no deletion's cut of its recording is pending (the deletion makes
// the summary after its cut), and, unless refinementMayBePending, the
// refinement is neither pending nor running. That attempt's commit makes
// the summary. Otherwise it starts nothing and returns sql.ErrNoRows. The
// automatic retry's own mark (attempted) is not such a start's.
//
// The start's automatic retry makes the summary it owes through it
// (cmd/ghost-wispr, summarizeOwedAfterRetry), so a person's Retry that
// starts its attempt after the retry read the session is seen by the
// summary's start itself.
func (s *SQLiteStore) StartUnownedSummary(id string, refinementMayBePending bool) (SummaryClaim, error) {
	extra := ` AND refinement_resume NOT IN (?, ?) AND NOT ` + splicePending
	args := []any{refinementResumeSealWait, refinementResumeRestoring}
	if !refinementMayBePending {
		extra += ` AND refinement_status NOT IN (?, ?)`
		args = append(args, RefinementPending, RefinementRunning)
	}
	return startSummaryIn(s.db, id, extra, args...)
}

// StartBackfillSummary starts session id's summary as StartSummary does,
// for a backfill, only while a backfill makes it (backfillable); otherwise it
// starts nothing and returns sql.ErrNoRows: the summary is being made now,
// a refinement holds the session and will make it, or it was made since the
// backlog listed the session. A backlog starts each session through it, so
// two backlogs that list one session make its summary once.
func (s *SQLiteStore) StartBackfillSummary(id string) (SummaryClaim, error) {
	return startSummaryIn(s.db, id, ` AND `+backfillable)
}

// StartBatchSummary is StartBackfillSummary for a summary batch job: its
// claim is kept with the job (RecordSummaryBatch), and the job's result or
// failure applies only while it is still the session's summary attempt.
func (s *SQLiteStore) StartBatchSummary(id string) (SummaryClaim, error) {
	return startSummaryIn(s.db, id, ` AND `+backfillable)
}

// SummaryFields are what a summary write stores: the title (kept when ""),
// the summary text (kept when "", with its preset, speaker names and model),
// the preset, the speaker names and the model the provider reported.
type SummaryFields struct {
	Title, Summary, Preset, SpeakerNames, Model string
}

// UpdateSummary completes claim's summary with f, read being what its
// writer read with the text it summarized (CanonicalizeForSummaryAt; a
// writer that read no revision gives noSummarizedRevision through
// SummaryReadAt). It stores only while claim is still the session's summary
// attempt and running, and read's generation is still the session's
// transcript generation and the one the start bound the summary to;
// otherwise it changes nothing and returns ErrSuperseded. So a claim writes
// once.
//
// An empty summary never replaces the one the session has: its summary,
// preset, speaker names and model stay. A summary that stores text moves the
// summary version and queues Envoy (summary_version, envoy_publish_status)
// when Envoy may already have had a summary of the session: the start saw
// one, or the text, title, preset, speaker names or model change one the
// session has. An empty one moves neither, so a summary Envoy already has is
// not sent again. The title is written only while the session still has the
// title the start read: a person's edit made while the summary ran stays.
func (s *SQLiteStore) UpdateSummary(claim SummaryClaim, read SummaryRead, f SummaryFields) error { //nolint:gocritic // hugeParam: SummaryFields is the value the write stores, and callers pass a literal
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin summary update for session %s: %w", claim.sessionID, err)
	}
	defer func() { _ = tx.Rollback() }()

	current, err := getSession(tx, claim.sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSuperseded
	}
	if err != nil {
		return err
	}
	bumpVersion := f.Summary != "" && (claim.delivered || summaryChangesDelivered(&current, claim, &f))
	res, err := tx.Exec(
		`UPDATE sessions
		 SET title = CASE WHEN ? != '' AND title = ? THEN ? ELSE title END,
		     summary_preset = CASE WHEN ? != '' THEN ? ELSE summary_preset END,
		     speaker_names = CASE WHEN ? != '' THEN ? ELSE speaker_names END,
		     summary = CASE WHEN ? != '' THEN ? ELSE summary END,
		     summary_model = CASE WHEN ? != '' AND ? != '' THEN ? ELSE summary_model END,
		     summary_version = CASE WHEN ? THEN summary_version + 1 ELSE summary_version END,
		     envoy_publish_status = CASE WHEN ? THEN 'pending' ELSE envoy_publish_status END,
		     summary_status = 'completed',
		     summary_error = '',
		     summarized_revision = ?
		 WHERE id = ? AND summary_attempt = ? AND summary_attempt > 0 AND summary_status IN ('running', 'pending')
		   AND summary_generation = deletion_generation AND deletion_generation = ? AND status != 'merged'`,
		f.Title, claim.title, f.Title,
		f.Summary, f.Preset,
		f.Summary, f.SpeakerNames,
		f.Summary, f.Summary,
		f.Summary, f.Model, f.Model,
		bumpVersion,
		bumpVersion,
		read.Revision,
		claim.sessionID, claim.attempt, read.Generation,
	)
	if err != nil {
		return fmt.Errorf("update summary for session %s: %w", claim.sessionID, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update summary rows affected: %w", err)
	}
	if rows == 0 {
		return ErrSuperseded
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit summary update for session %s: %w", claim.sessionID, err)
	}
	return nil
}

// summaryChangesDelivered reports whether storing f under claim changes a
// summary Envoy may already have had of session current: the session has a
// summary or Envoy publishing of it was attempted, and the write changes its
// text, preset, speaker names or model, or its title (written only over the
// title claim's start read).
func summaryChangesDelivered(current *Session, claim SummaryClaim, f *SummaryFields) bool {
	if current.Summary == "" && current.EnvoyPublishStatus == EnvoyPublishPending {
		return false
	}
	if f.Title != "" && current.Title == claim.title && f.Title != current.Title {
		return true
	}
	// An empty summary keeps the summary the session has, and with it the
	// model that made it.
	if f.Summary != "" && f.Model != "" && f.Model != current.SummaryModel {
		return true
	}
	return f.Summary != "" && (f.Summary != current.Summary || f.Preset != current.SummaryPreset || f.SpeakerNames != current.SpeakerNames)
}

// SummaryReadAt is the SummaryRead of a writer that read the text at
// transcript generation generation and no transcript revision with it: its
// empty summary stays owed (owedEmptySummary).
func SummaryReadAt(generation int) SummaryRead {
	return SummaryRead{Generation: generation, Revision: noSummarizedRevision}
}

// FailSummary records that claim's summary failed, and why (errMsg, in
// summary_error), and returns the session as it then is, only while claim
// is still the session's running summary attempt and no deletion has
// changed the text since its start; otherwise it records nothing and
// returns ErrSuperseded. The session keeps its title and its last good
// summary: a failed summary takes nothing away.
func (s *SQLiteStore) FailSummary(claim SummaryClaim, errMsg string) (Session, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return Session{}, fmt.Errorf("fail summary of session %s: %w", claim.sessionID, err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(`UPDATE sessions SET summary_status = 'failed', summary_error = ?
		WHERE id = ? AND summary_attempt = ? AND summary_attempt > 0 AND summary_status IN ('running', 'pending')
		  AND summary_generation = deletion_generation AND deletion_generation = ? AND status != 'merged'`,
		errMsg, claim.sessionID, claim.attempt, claim.generation)
	if err != nil {
		return Session{}, fmt.Errorf("fail summary of session %s: %w", claim.sessionID, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return Session{}, fmt.Errorf("fail summary rows affected: %w", err)
	}
	if rows == 0 {
		return Session{}, ErrSuperseded
	}
	sess, err := getSession(tx, claim.sessionID)
	if err != nil {
		return Session{}, err
	}
	if err := tx.Commit(); err != nil {
		return Session{}, fmt.Errorf("fail summary of session %s: %w", claim.sessionID, err)
	}
	return sess, nil
}

// ReleaseSummary puts claim's summary back to pending while claim is still
// the session's summary attempt and running, and reports whether it did:
// for a run that ended with neither a summary nor a failure stored. A
// running summary is one a worker makes now, which no backfill takes, so
// without it the summary would wait for the next start. A summary or
// failure stored, or a newer start, is left as it is.
func (s *SQLiteStore) ReleaseSummary(claim SummaryClaim) (bool, error) {
	return s.releaseSummary(claim.sessionID, claim.attempt)
}

// ReleaseRefinementSummary puts back to pending a summary that was running
// when claim's refinement start took the summary's number, while no start has
// taken it since: a run of the summary from before the start can no longer
// store it, and an attempt that ends with no commit (superseded, or its wait
// for the sealed lines ended) leaves it for a backlog. It reports whether it
// did. The claim gives no summary claim of its own: the start set no summary
// running, so nothing may write a summary under its number.
func (s *SQLiteStore) ReleaseRefinementSummary(claim RefinementClaim) (bool, error) {
	return s.releaseSummary(claim.sessionID, claim.summaryAttempt)
}

// releaseSummary puts session id's summary back to pending while attempt is
// still its summary attempt and the summary runs.
func (s *SQLiteStore) releaseSummary(id string, attempt int) (bool, error) {
	res, err := s.db.Exec(`UPDATE sessions SET summary_status = 'pending'
		WHERE id = ? AND summary_attempt = ? AND summary_attempt > 0 AND summary_status = 'running'`,
		id, attempt)
	if err != nil {
		return false, fmt.Errorf("release summary of session %s: %w", id, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("release summary rows affected: %w", err)
	}
	return rows > 0, nil
}

// RepairStructuredSummary replaces session id's stored summary readSummary,
// raw structured output a summarizer stored, with text, its readable form,
// and its speaker names, and its title with title while the session still
// has readTitle, the title read with it, only while the session still has
// readSummary at transcript generation generation: the repair is a function
// of the stored text, so a newer summary with other text refuses it. It
// moves the summary version and queues Envoy, which must get the readable
// summary. It writes no status, preset or model, and names no summary
// attempt: the text it compares is what it derives from. It reports whether
// it wrote.
func (s *SQLiteStore) RepairStructuredSummary(id, readSummary, readTitle string, generation int, title, text, speakerNames string) (bool, error) {
	res, err := s.db.Exec(`UPDATE sessions
		SET summary = ?, speaker_names = ?,
		    title = CASE WHEN ? != '' AND title = ? THEN ? ELSE title END,
		    summary_version = summary_version + 1, envoy_publish_status = 'pending'
		WHERE id = ? AND summary = ? AND deletion_generation = ?`,
		text, speakerNames,
		title, readTitle, title,
		id, readSummary, generation)
	if err != nil {
		return false, fmt.Errorf("repair the structured summary of session %s: %w", id, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("repair the structured summary of session %s: %w", id, err)
	}
	return rows > 0, nil
}

// FillEmptyTitle gives session id title, made from its transcript at
// transcript generation generation, only while it has no title and that is
// still its generation, and reports whether it did. It names no summary
// attempt: it fills only an empty title, and only from text still current.
func (s *SQLiteStore) FillEmptyTitle(id, title string, generation int) (bool, error) {
	res, err := s.db.Exec(`UPDATE sessions SET title = ? WHERE id = ? AND title = '' AND deletion_generation = ?`, title, id, generation)
	if err != nil {
		return false, fmt.Errorf("fill the empty title of session %s: %w", id, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("fill the empty title of session %s: %w", id, err)
	}
	return rows > 0, nil
}

// refinementStartReturning is what each refinement start returns: its
// refinement attempt, the summary number it took, and the transcript
// generation.
const refinementStartReturning = ` RETURNING refinement_attempt, summary_attempt, deletion_generation`

// scanRefinementStart reads a refinement start's RETURNING row into the
// claim of session id.
func scanRefinementStart(row *sql.Row, id string) (RefinementClaim, error) {
	claim := RefinementClaim{sessionID: id}
	if err := row.Scan(&claim.attempt, &claim.summaryAttempt, &claim.generation); err != nil {
		return RefinementClaim{}, err
	}
	return claim, nil
}

// StartRefinement starts an attempt at session id's refinement and returns
// its claim, which every write of the attempt's outcome names. The start is
// one statement: it takes a new refinement attempt and a new summary
// attempt (the refinement makes the summary, so a summary running now stores
// nothing), and marks the session held by the attempt, replacing whatever
// mark it finds (an owed or exhausted automatic retry, or the automatic
// retry's own): seal_wait while it waits to claim the transcription, or
// restoring when its recording must first come back from Drive. A stop
// before the attempt commits leaves the mark, and the next start owes the
// session one automatic retry (RecoverStaleRefinements); GC takes no
// recording from a held session.
//
// The caller gives OwesRefinement when this unit refines a recording;
// without it the start writes nothing and returns ErrRefinementNotOwed. It
// starts nothing on a test session, a session that is not ended (an active
// one, or one merged or discarded), or one with no recording on the unit and
// none removed (ErrRefinementNotOwed), nor while the refinement is running
// (ErrRefinementRunning): the running attempt's outcome stands. Nor does it
// start one while a deletion's cut of the recording is pending
// (ErrSplicePending): the text the deletion left stands.
func (s *SQLiteStore) StartRefinement(id string, opts ...EndOption) (RefinementClaim, error) {
	if !owesRefinement(opts) {
		return RefinementClaim{}, fmt.Errorf("start the refinement of session %s: %w", id, ErrRefinementNotOwed)
	}
	claim, err := scanRefinementStart(s.db.QueryRow(`UPDATE sessions
		SET refinement_attempt = refinement_attempt + 1, summary_attempt = summary_attempt + 1,
		    refinement_resume = CASE WHEN refinement_resume = 'attempted' THEN 'attempted' /* mutant R7a */ WHEN refinement_status = 'no_audio' OR audio_path = '' OR audio_removed_at != '' THEN 'restoring' ELSE 'seal_wait' END
		WHERE id = ? AND status = 'ended' AND test_session = 0 AND (audio_path != '' OR audio_removed_at != '')
		  AND refinement_status != 'running' AND NOT `+splicePending+refinementStartReturning, id), id)
	if err == nil {
		return claim, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return RefinementClaim{}, fmt.Errorf("start the refinement of session %s: %w", id, err)
	}
	var status string
	var cutPending bool
	switch err := s.db.QueryRow(`SELECT refinement_status, `+splicePending+` FROM sessions WHERE id = ?`, id).Scan(&status, &cutPending); {
	case errors.Is(err, sql.ErrNoRows):
		return RefinementClaim{}, fmt.Errorf("start the refinement of session %s: %w", id, sql.ErrNoRows)
	case err != nil:
		return RefinementClaim{}, fmt.Errorf("start the refinement of session %s: %w", id, err)
	case status == RefinementRunning:
		return RefinementClaim{}, fmt.Errorf("start the refinement of session %s: %w", id, ErrRefinementRunning)
	case cutPending:
		return RefinementClaim{}, fmt.Errorf("start the refinement of session %s: %w", id, ErrSplicePending)
	}
	return RefinementClaim{}, fmt.Errorf("start the refinement of session %s: %w", id, ErrRefinementNotOwed)
}

// RefinementHeld reports whether claim still holds its session's
// refinement: no newer start has taken it.
func (s *SQLiteStore) RefinementHeld(claim RefinementClaim) (bool, error) {
	var held int
	err := s.db.QueryRow(`SELECT 1 FROM sessions WHERE id = ? AND refinement_attempt = ? AND refinement_attempt > 0`, claim.sessionID, claim.attempt).Scan(&held)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read whether the refinement attempt of session %s still holds it: %w", claim.sessionID, err)
	}
	return true, nil
}

// ClaimRefinement marks claim's refinement running, dropping any earlier
// refined transcript and its model, while claim still holds the
// refinement, the refinement is not running already (a claim claims once),
// the session still names audioPath, the recording the attempt will read,
// and no deletion's cut of that recording is pending: GC changes the audio
// path before it removes a file (MarkAudioRemoved), and takes nothing from
// a held or running session. It returns claim at the transcript generation
// it claimed at, which the attempt's commit stores at (PublishRefinement,
// FailRefinement), and clears the attempt's mark, but for the automatic
// retry's own (attempted), which its end clears (FinishRefinementResume).
// When claim no longer holds the refinement it returns ErrSuperseded. When
// it holds it and a cut is pending it returns ErrSplicePending, and in the
// same write clears the attempt's own mark (seal_wait, or restoring): the
// recording still holds the deleted words, so the attempt gives way, and
// nothing else would run it or clear the mark. The automatic retry's own
// mark (attempted) stays, for its end to clear. When it holds it and the
// session no longer names audioPath, it claims nothing and reports false.
//
// An attempt reads the recording only after its claim. A cut's deletion
// commits only while the refinement is completed, so while no claim is
// running (deleteRefinedSegment), and its write moves the transcript
// generation, which an older claim's commit no longer matches
// (PublishRefinement). So a refinement that stores its words read the
// recording after its cut.
func (s *SQLiteStore) ClaimRefinement(claim RefinementClaim, audioPath string) (RefinementClaim, bool, error) {
	var generation int
	err := s.db.QueryRow(`UPDATE sessions
		SET refined_transcript = '', refinement_status = 'running', refinement_model = '', refinement_generation = deletion_generation,
		    refinement_resume = CASE WHEN refinement_resume = 'attempted' THEN refinement_resume ELSE '' END
		WHERE id = ? AND refinement_attempt = ? AND refinement_attempt > 0 AND refinement_status != 'running'
		  AND audio_path = ? AND audio_path != '' AND status != 'merged' AND test_session = 0 AND NOT `+splicePending+`
		RETURNING refinement_generation`,
		claim.sessionID, claim.attempt, audioPath).Scan(&generation)
	if err == nil {
		claim.generation, claim.claimed = generation, true
		return claim, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return claim, false, fmt.Errorf("claim refinement of session %s: %w", claim.sessionID, err)
	}
	// A cut pending refuses an attempt that still holds the refinement: its
	// own mark goes with the refusal, in this one write.
	var refused int
	err = s.db.QueryRow(`UPDATE sessions SET refinement_resume = ''
		WHERE id = ? AND refinement_attempt = ? AND refinement_attempt > 0
		  AND refinement_resume IN ('seal_wait', 'restoring') AND `+splicePending+`
		RETURNING 1`,
		claim.sessionID, claim.attempt).Scan(&refused)
	if err == nil {
		return claim, false, fmt.Errorf("claim refinement of session %s: %w", claim.sessionID, ErrSplicePending)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return claim, false, fmt.Errorf("claim refinement of session %s: %w", claim.sessionID, err)
	}
	held, err := s.RefinementHeld(claim)
	if err != nil {
		return claim, false, fmt.Errorf("claim refinement of session %s: %w", claim.sessionID, err)
	}
	if !held {
		return claim, false, fmt.Errorf("claim refinement of session %s: %w", claim.sessionID, ErrSuperseded)
	}
	var cutPending bool
	if err := s.db.QueryRow(`SELECT `+splicePending+` FROM sessions WHERE id = ?`, claim.sessionID).Scan(&cutPending); err != nil {
		return claim, false, fmt.Errorf("claim refinement of session %s: %w", claim.sessionID, err)
	}
	if cutPending {
		return claim, false, fmt.Errorf("claim refinement of session %s: %w", claim.sessionID, ErrSplicePending)
	}
	return claim, false, nil
}

// PublishRefinement stores claim's completed refinement (transcript, model,
// words and segments, as the refinement's publication does) and starts the
// session's summary in the same transaction, whose claim it returns with the
// new transcript revision: the refinement's commit makes the summary of the
// refined text. It stores only while claim holds the refinement and has it
// running (a claim publishes once), and no deletion has changed the text
// since the claim; otherwise it changes nothing and returns ErrSuperseded.
// It clears the reason of any earlier failure (refinement_error).
func (s *SQLiteStore) PublishRefinement(claim RefinementClaim, transcript, model string, words []RefinedWord, segments []RefinedSegment) (int, SummaryClaim, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, SummaryClaim{}, fmt.Errorf("begin refinement publication for session %s: %w", claim.sessionID, err)
	}
	defer func() { _ = tx.Rollback() }()
	nextRevision, err := publishRefinedWords(tx, claim.sessionID, model, words, segments)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, SummaryClaim{}, fmt.Errorf("publish refinement for session %s: %w", claim.sessionID, ErrSuperseded)
	}
	if err != nil {
		return 0, SummaryClaim{}, err
	}
	canonical, err := transcriptWithUntimedSegments(tx, claim.sessionID, transcript)
	if err != nil {
		return 0, SummaryClaim{}, err
	}
	res, err := tx.Exec(`UPDATE sessions
		SET refined_transcript = ?, refinement_status = 'completed', refinement_model = ?, refinement_error = '', refinement_resume = '',
			canonical_transcript = ?, transcript_source = ?, refined_revision = ?
		WHERE id = ? AND refinement_attempt = ? AND refinement_attempt > 0 AND refinement_status = 'running'
		  AND deletion_generation = ? AND refinement_generation = ? AND status != 'merged'`,
		canonical, model, canonical, TranscriptSourceRefined, nextRevision,
		claim.sessionID, claim.attempt, claim.generation, claim.generation)
	if err != nil {
		return 0, SummaryClaim{}, fmt.Errorf("publish refinement for session %s: %w", claim.sessionID, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return 0, SummaryClaim{}, fmt.Errorf("read refinement publication for session %s: %w", claim.sessionID, err)
	}
	if rows == 0 {
		return 0, SummaryClaim{}, fmt.Errorf("publish refinement for session %s: %w", claim.sessionID, ErrSuperseded)
	}
	if _, err := tx.Exec(`INSERT INTO sessions_fts(sessions_fts) VALUES('rebuild')`); err != nil {
		return 0, SummaryClaim{}, fmt.Errorf("rebuild search after refining session %s: %w", claim.sessionID, err)
	}
	summary, err := startSummaryIn(tx, claim.sessionID, "")
	if err != nil {
		return 0, SummaryClaim{}, fmt.Errorf("start the summary of refined session %s: %w", claim.sessionID, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, SummaryClaim{}, fmt.Errorf("commit refinement for session %s: %w", claim.sessionID, err)
	}
	return nextRevision, summary, nil
}

// FailRefinement records that claim's refinement attempt failed, and why
// (reason, in refinement_error, which the page's warning shows), while claim
// holds the refinement and, once the attempt claimed the transcription, no
// deletion has changed the text since its claim; otherwise it changes
// nothing and returns ErrSuperseded. An attempt that never claimed read no
// text, so a deletion since its start does not make its failure stale: it
// is recorded, and the row warns, instead of keeping the start's mark with
// nothing to run it until the next start. A
// running or pending refinement becomes failed; any other keeps its status:
// an attempt whose recording could not be restored leaves no_audio, and one
// that failed before it claimed a completed refinement leaves it completed.
// The attempt's mark goes (seal_wait, restoring), and so does the
// automatic retry's own (attempted): the failure ends that retry, which is
// owed no more, and its end (FinishRefinementResume) then finds no mark.
//
// In the same transaction it starts the session's summary, whose claim it
// returns with true, when the attempt claimed the transcription (the
// refinement was running) or the session has no completed summary: the
// summary of the live text is the session's now. Otherwise it returns false
// and the session keeps its summary.
func (s *SQLiteStore) FailRefinement(claim RefinementClaim, reason string) (SummaryClaim, bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return SummaryClaim{}, false, fmt.Errorf("begin recording the failed refinement of session %s: %w", claim.sessionID, err)
	}
	defer func() { _ = tx.Rollback() }()
	var refinementStatus, summaryStatus string
	switch err := tx.QueryRow(`SELECT refinement_status, summary_status FROM sessions WHERE id = ?`, claim.sessionID).Scan(&refinementStatus, &summaryStatus); {
	case errors.Is(err, sql.ErrNoRows):
		return SummaryClaim{}, false, fmt.Errorf("record the failed refinement of session %s: %w", claim.sessionID, ErrSuperseded)
	case err != nil:
		return SummaryClaim{}, false, fmt.Errorf("record the failed refinement of session %s: %w", claim.sessionID, err)
	}
	if strings.TrimSpace(reason) == "" {
		reason = "its refinement failed"
	}
	res, err := tx.Exec(`UPDATE sessions
		SET refinement_status = CASE WHEN refinement_status IN ('running', 'pending') THEN 'failed' ELSE refinement_status END,
		    refinement_error = ?,
		    refinement_resume = ''
		WHERE id = ? AND refinement_attempt = ? AND refinement_attempt > 0 AND (deletion_generation = ? OR NOT ?) AND status != 'merged'
		  AND (refinement_status = 'running' OR refinement_resume IN ('seal_wait', 'restoring', 'attempted'))`,
		reason, claim.sessionID, claim.attempt, claim.generation, claim.claimed)
	if err != nil {
		return SummaryClaim{}, false, fmt.Errorf("record the failed refinement of session %s: %w", claim.sessionID, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return SummaryClaim{}, false, fmt.Errorf("record the failed refinement of session %s: %w", claim.sessionID, err)
	}
	if rows == 0 {
		return SummaryClaim{}, false, fmt.Errorf("record the failed refinement of session %s: %w", claim.sessionID, ErrSuperseded)
	}
	var summary SummaryClaim
	summarize := refinementStatus == RefinementRunning || summaryStatus != SummaryCompleted
	if summarize {
		if summary, err = startSummaryIn(tx, claim.sessionID, ""); err != nil {
			return SummaryClaim{}, false, fmt.Errorf("start the summary of session %s after its failed refinement: %w", claim.sessionID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return SummaryClaim{}, false, fmt.Errorf("record the failed refinement of session %s: %w", claim.sessionID, err)
	}
	return summary, summarize, nil
}

// RestoreAudioForRefinement records recordings restored from Drive for
// claim's refinement attempt, which restores them before it refines: the
// session names restoredAudioPath, its refinement becomes pending (unless
// running), and the attempt's restoring mark becomes seal_wait. It writes
// only while claim holds the refinement and the session still names
// beforeAudioPath, the path read before the restore, and reports whether it
// wrote. The automatic retry's own mark (attempted) stays: the restore is
// part of that retry.
func (s *SQLiteStore) RestoreAudioForRefinement(claim RefinementClaim, beforeAudioPath, restoredAudioPath string) (bool, error) {
	if strings.TrimSpace(restoredAudioPath) == "" {
		return false, errors.New("restored audio path is required")
	}
	res, err := s.db.Exec(`UPDATE sessions SET audio_path = ?, audio_removed_at = '',
			refinement_status = CASE WHEN refinement_status != 'running' THEN 'pending' ELSE refinement_status END,
			refinement_resume = CASE WHEN refinement_resume = 'restoring' THEN 'seal_wait' ELSE refinement_resume END
		WHERE id = ? AND refinement_attempt = ? AND refinement_attempt > 0 AND audio_path = ?`,
		restoredAudioPath, claim.sessionID, claim.attempt, beforeAudioPath)
	if err != nil {
		return false, fmt.Errorf("record restored audio for session %s: %w", claim.sessionID, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("count restored audio session %s: %w", claim.sessionID, err)
	}
	return rows > 0, nil
}

// RestoreAudioUnrefined records recordings restored from Drive on a unit
// that refines none (a person's Retry there only brings the recording
// back): it writes only while the session still names beforeAudioPath, the
// path read before the restore, and reports whether it wrote. A refinement
// that failed, or any other but no_audio, is left as it was found: it keeps
// the state the page offers its Retry from (web/src/components/SessionCard.svelte),
// and made pending it would read as a refinement under way that nothing
// runs. A no_audio refinement becomes failed, because it is no longer true:
// the recording is back, and the refinement did not run. It takes no
// attempt and writes no mark: nothing on this unit refines the recording.
func (s *SQLiteStore) RestoreAudioUnrefined(id, beforeAudioPath, restoredAudioPath string) (bool, error) {
	if strings.TrimSpace(restoredAudioPath) == "" {
		return false, errors.New("restored audio path is required")
	}
	res, err := s.db.Exec(`UPDATE sessions SET audio_path = ?, audio_removed_at = '',
			refinement_status = CASE WHEN refinement_status = 'no_audio' THEN 'failed' ELSE refinement_status END
		WHERE id = ? AND audio_path = ?`,
		restoredAudioPath, id, beforeAudioPath)
	if err != nil {
		return false, fmt.Errorf("record restored audio for session %s: %w", id, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("count restored audio session %s: %w", id, err)
	}
	return rows > 0, nil
}

// ClaimRefinementResume starts the start's automatic retry of session id's
// refinement, and returns its claim and true, only once, and only while the
// refinement is still the one a stop cut off: failed, or no_audio once GC
// took its synced recording, which the retry restores, with no deletion
// since the start found it, on a session neither merged nor a test session.
// The start takes new refinement and summary attempts, as StartRefinement
// does, and marks the retry attempted until its end
// (FinishRefinementResume). A session that cannot take its owed retry (a
// deletion since, a person's Retry ran it, it was merged, or a deletion's
// cut of its recording is pending, which the deletion refines after) owes
// it no more: the mark goes. A refusal because the refinement is pending or
// running keeps the mark: the refinement is under way, or owed.
func (s *SQLiteStore) ClaimRefinementResume(id string) (RefinementClaim, bool, error) {
	claim, err := scanRefinementStart(s.db.QueryRow(`UPDATE sessions
		SET refinement_resume = 'attempted', refinement_attempt = refinement_attempt + 1, summary_attempt = summary_attempt + 1
		WHERE id = ? AND refinement_resume = 'pending' AND refinement_status IN ('failed', 'no_audio')
		  AND deletion_generation = refinement_resume_generation AND status != 'merged' AND test_session = 0
		  AND NOT `+splicePending+refinementStartReturning, id), id)
	if err == nil {
		return claim, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return RefinementClaim{}, false, fmt.Errorf("claim the automatic refinement retry of session %s: %w", id, err)
	}
	if _, err := s.db.Exec(`UPDATE sessions SET refinement_resume = ''
		WHERE id = ? AND refinement_resume = 'pending' AND refinement_status NOT IN ('pending', 'running')`, id); err != nil {
		return RefinementClaim{}, false, fmt.Errorf("drop the automatic refinement retry of session %s: %w", id, err)
	}
	return RefinementClaim{}, false, nil
}

// DropRefinementResume ends the automatic retry session id is owed when the
// retry cannot run (the unit no longer refines recordings, or the recording
// is on neither the unit nor Drive), and records why (reason, in
// refinement_error), so the session's warning says it, instead of staying
// owed and silent at every start. It changes only a session still owed the
// retry, with a failed or no_audio refinement.
func (s *SQLiteStore) DropRefinementResume(id, reason string) error {
	if _, err := s.db.Exec(`UPDATE sessions SET refinement_resume = '', refinement_error = ?
		WHERE id = ? AND refinement_resume = 'pending' AND refinement_status IN ('failed', 'no_audio')`, reason, id); err != nil {
		return fmt.Errorf("drop the automatic refinement retry of session %s: %w", id, err)
	}
	return nil
}

// FinishRefinementResume records that claim's automatic retry ended: the
// session owes nothing more. It changes only a session the retry still
// holds (attempted, claim's attempt): a person's press that overtook the
// retry holds a newer attempt, and its own mark stays.
func (s *SQLiteStore) FinishRefinementResume(claim RefinementClaim) error {
	if _, err := s.db.Exec(`UPDATE sessions SET refinement_resume = ''
		WHERE id = ? AND refinement_attempt = ? AND refinement_attempt > 0 AND refinement_resume = 'attempted'`,
		claim.sessionID, claim.attempt); err != nil {
		return fmt.Errorf("finish the automatic refinement retry of session %s: %w", claim.sessionID, err)
	}
	return nil
}

// RefinementWarning is a session whose refinement warns on the page: it is
// failed, or no_audio with a reason, or its automatic retry was cut off, or
// it is completed and a later attempt's failure left its reason, and nothing
// holds or owes it now (RefinementWarnings).
type RefinementWarning struct {
	// Session holds the fields the warning reads: the id, the refinement's
	// status and reason, and the recording fields a Retry's check reads.
	Session Session
	// Resume is the session's refinement_resume: "" or "exhausted".
	Resume string
}

// Exhausted reports whether the session's automatic retry was cut off.
func (w *RefinementWarning) Exhausted() bool { return w.Resume == refinementResumeExhausted }

// RefinementWarnings lists, oldest first, the sessions whose refinement the
// page warns of: a failed refinement, a no_audio one with a reason (its
// restore failed) or whose automatic retry was cut off, or a completed one
// with a reason (an attempt that failed before its claim, as a Retry whose
// restore failed, keeps the earlier refinement: FailRefinement), that no
// attempt holds and no start owes (refinement_resume empty or exhausted), on a
// session neither merged, discarded nor a test session. It is read on each
// status request, so the warnings are what the rows say now; a publication
// clears the reason (PublishRefinement).
func (s *SQLiteStore) RefinementWarnings() ([]RefinementWarning, error) {
	rows, err := s.db.Query(`SELECT id, refinement_status, refinement_resume, refinement_error, audio_path, audio_removed_at, gdrive_folder_id, sync_state, sync_status
		FROM sessions
		WHERE ((refinement_status IN ('failed', 'no_audio')
		        AND (refinement_status = 'failed' OR refinement_error != '' OR refinement_resume = 'exhausted'))
		       OR (refinement_status = 'completed' AND refinement_error != ''))
		  AND refinement_resume IN ('', 'exhausted')
		  AND status NOT IN ('merged', 'discarded') AND test_session = 0
		ORDER BY started_at, id`)
	if err != nil {
		return nil, fmt.Errorf("list refinement warnings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var warnings []RefinementWarning
	for rows.Next() {
		var w RefinementWarning
		if err := rows.Scan(&w.Session.ID, &w.Session.RefinementStatus, &w.Resume, &w.Session.RefinementError, &w.Session.AudioPath, &w.Session.AudioRemovedAt, &w.Session.GDriveFolderID, &w.Session.SyncState, &w.Session.SyncStatus); err != nil {
			return nil, fmt.Errorf("list refinement warnings: %w", err)
		}
		warnings = append(warnings, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list refinement warnings: %w", err)
	}
	return warnings, nil
}

// owesRefinement reports whether opts hold OwesRefinement.
func owesRefinement(opts []EndOption) bool {
	for _, opt := range opts {
		if opt == OwesRefinement {
			return true
		}
	}
	return false
}
