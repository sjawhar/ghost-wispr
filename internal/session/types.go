package session

import (
	"context"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

type Store interface {
	// CreateSession creates the session; with storage.RecordingToStart, as
	// one whose recording is still to start, which RecordingStarted
	// confirms (storage.SQLiteStore.CreateSession).
	CreateSession(id string, startedAt time.Time, opts ...storage.CreateOption) error
	// CreateTestSession is CreateSession for a test session, whose words never
	// leave the unit (storage.SQLiteStore.CreateTestSession).
	CreateTestSession(id string, startedAt time.Time, opts ...storage.CreateOption) error
	// RecordingStarted records that the recording of a session created with
	// storage.RecordingToStart has started.
	RecordingStarted(id string) error
	// TestSession reports whether session id is a test session; sql.ErrNoRows
	// for an unknown one.
	TestSession(id string) (bool, error)
	// EndSession ends the session, and queues the lifecycle event queueEvent,
	// unless "", in the same write (storage.SQLiteStore.EndSession). With
	// storage.OwesRefinement, the same write marks the refinement the end owes
	// and has not started, for the next start if none claims it.
	EndSession(id string, endedAt time.Time, audioPath, queueEvent string, opts ...storage.EndOption) error
	// RecordSessionClose records when an end of the active session closed its
	// recording, so a start after an end that did not finish ends it then.
	RecordSessionClose(id string, closedAt time.Time) error
	// DiscardSession retires the session; the same write clears the mark of
	// a refinement owed and not yet claimed.
	DiscardSession(id string) error
	AppendSegment(sessionID string, seg transcribe.Segment) error
	GetSegments(sessionID string) ([]transcribe.Segment, error)
	CountSegments(sessionID string) (int, error)
	// StartRefinement starts an attempt at the session's refinement: one
	// write raises the session's refinement and summary attempt numbers,
	// marks the refinement owed, and returns the claim every write of the
	// attempt's outcome names (storage.SQLiteStore.StartRefinement). It is
	// refused with storage.ErrRefinementRunning while the refinement runs.
	StartRefinement(sessionID string, opts ...storage.EndOption) (storage.RefinementClaim, error)
	// RefinementHeld reports whether claim's attempt still holds the
	// session's refinement: no newer start took it.
	RefinementHeld(claim storage.RefinementClaim) (bool, error)
	// ClaimRefinement marks the refinement running under claim while the
	// session still names audioPath, the recording it will read, and returns
	// the claim at the transcript generation it claimed at. A claim a newer
	// start overtook is storage.ErrSuperseded; one still held whose recording
	// is gone claims nothing.
	ClaimRefinement(claim storage.RefinementClaim, audioPath string) (storage.RefinementClaim, bool, error)
	// PublishRefinement publishes the completed refinement under claim, and
	// starts the summary in the same write, whose claim it returns.
	PublishRefinement(claim storage.RefinementClaim, transcript, model string, words []storage.RefinedWord, segments []storage.RefinedSegment) (int, storage.SummaryClaim, error)
	// FailRefinement records the refinement failed under claim, and why, and
	// starts the summary in the same write when it is owed one, whose claim
	// it returns with whether it started it.
	FailRefinement(claim storage.RefinementClaim, reason string) (storage.SummaryClaim, bool, error)
	// StartSummary starts the session's summary: the session keeps its title
	// and its last good summary until a new one is stored. Under a
	// refinement claim, only while that attempt holds the refinement and it
	// is pending or running.
	StartSummary(sessionID string, under *storage.RefinementClaim) (storage.SummaryClaim, error)
	// StartUnownedSummary starts the session's summary as StartSummary
	// does, in the same write only while no attempt at the session's
	// refinement owns that summary (storage.SQLiteStore.StartUnownedSummary);
	// otherwise it starts none and returns sql.ErrNoRows.
	StartUnownedSummary(sessionID string, refinementMayBePending bool) (storage.SummaryClaim, error)
	// UpdateSummary stores the summary under claim, as the summary of read's
	// transcript revision, only while read's generation is still the
	// session's transcript generation.
	UpdateSummary(claim storage.SummaryClaim, read storage.SummaryRead, f storage.SummaryFields) error
	// FailSummary records under claim that the summary failed, and why,
	// keeping the session's title and last good summary, and returns the
	// session.
	FailSummary(claim storage.SummaryClaim, errMsg string) (storage.Session, error)
	// ReleaseSummary puts the summary back to pending while claim is still
	// its own and running, for a run that ended with nothing stored, and
	// reports whether it did.
	ReleaseSummary(claim storage.SummaryClaim) (bool, error)
	// ReleaseRefinementSummary puts back to pending a summary that was
	// running when claim's refinement start took its number, while no start
	// has taken it since, and reports whether it did.
	ReleaseRefinementSummary(claim storage.RefinementClaim) (bool, error)
	// DeletionGeneration returns the session's transcript generation.
	DeletionGeneration(sessionID string) (int, error)
	GetRefinement(sessionID string) (transcript, status string, err error)
	// TextDeletionSpans returns the spans "Delete text" recorded in
	// recording, whose words a refinement of it leaves out.
	TextDeletionSpans(recording string) ([]storage.TextDeletionSpan, error)
	UpdateTitle(sessionID, title string) error
	Canonicalize(sessionID string) (transcript string, generation int, err error)
	// CanonicalizeForSummaryAt is Canonicalize, and also returns, from the
	// same transaction, the transcript a summary reads: each segment after
	// its speaker's label, with the transcript generation and revision read
	// with it.
	CanonicalizeForSummaryAt(sessionID string) (canonical, labeled string, read storage.SummaryRead, err error)
}

type Recorder interface {
	StartSession(sessionID string) error
	// StartTestSession is StartSession for a test session
	// (Manager.ArmTestSessions): its recording is kept as WAV, the samples
	// captured, with no MP3 encode, for the measurements that read it.
	StartTestSession(sessionID string) error
	EndSession(sessionID string) (string, error)
	DiscardUnsaved() string
	// HoldPreroll makes the next session's recording start a preroll before
	// the audio captured ago, keeping that audio and all the audio from now
	// on until that session starts or ReleasePreroll; it does nothing while a
	// recording is open.
	HoldPreroll(ago time.Duration)
	// ReleasePreroll ends a hold whose words opened no session: only the
	// usual preroll then leads the next session.
	ReleasePreroll()
	// SetLookback sets how far before now HoldPreroll can reach, besides
	// the preroll.
	SetLookback(lookback time.Duration)
	// Pending returns how much audio the next session's recording would
	// open with if it started now; 0 while a recording is open.
	Pending() time.Duration
	// SinceClose returns how much audio has been taken since the last
	// recording closed, and true; false while a recording is open.
	SinceClose() (time.Duration, bool)
}

// LiveStream is the stream of audio live transcription sends Deepgram, which
// times the words in its results from the stream's start.
type LiveStream interface {
	// CapturedSince returns how much audio has been captured after the
	// point at into the stream.
	CapturedSince(at time.Duration) time.Duration
	// Captured returns how much audio has been captured in all, on a count
	// no reconnect moves.
	Captured() time.Duration
	// CapturedBefore returns how much audio had been captured before the
	// point at into the stream, on the count Captured gives.
	CapturedBefore(at time.Duration) time.Duration
	// MaxBehind returns how far the stream can fall behind the microphone.
	MaxBehind() time.Duration
}

type Summarizer interface {
	Summarize(ctx context.Context, sessionID, transcript string) (title, summary, preset, speakerNames string, err error)
}

// ReportedSummarizer returns a summary and its provider-reported model in one
// result, avoiding a shared result cache across concurrent sessions.
type ReportedSummarizer interface {
	SummarizeReported(ctx context.Context, sessionID, transcript string) (title, summary, preset, speakerNames, model string, err error)
}

type SessionSyncer interface {
	SyncSession(ctx context.Context, sessionID string) error
}

type EventPublisher interface {
	PublishSessionStarted(ctx context.Context, sessionID string) error
	PublishSessionEnded(ctx context.Context, sessionID string) error
	PublishSummaryReady(ctx context.Context, sessionID string) error
}

type EmbeddingIndexer interface {
	IndexSessionAtGeneration(ctx context.Context, sessionID, transcript string, generation int) error
}

type EventBroadcaster interface {
	BroadcastLiveTranscript(sessionID string, seg transcribe.Segment)
	BroadcastSessionStarted(sessionID string)
	BroadcastSessionEnded(sessionID string, duration time.Duration)
	BroadcastSummaryReady(sessionID, title, summary, status, preset string)
	// BroadcastSummaryFailed announces a failed summary, why it failed
	// (reason), and the title, summary and preset the session keeps.
	BroadcastSummaryFailed(sessionID, title, summary, preset, reason string)
	BroadcastLiveTranscriptInterim(sessionID string, speaker int, text string, startTime float64)
	// BroadcastSessionComponentStatus announces a component's status about
	// session sessionID (its refinement, summary or sync), naming the session
	// in the event's session_id, so deleting the session deletes the event.
	BroadcastSessionComponentStatus(sessionID, component, status, message string)
}

type LifecycleManager interface {
	Message(mr *api.MessageResponse) error
	UtteranceEnd(ur *api.UtteranceEndResponse) error
	ForceEndSession(ctx context.Context) error
}
