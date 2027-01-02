package session

import (
	"errors"
	"fmt"

	"github.com/sjawhar/ghost-wispr/internal/stopping"
)

// ErrNoActiveSession is returned by ForceEndSession when no session is active.
var ErrNoActiveSession = errors.New("no active session")

// ErrSessionAlreadyActive is returned by ManualStartSession when a session is already active.
var ErrSessionAlreadyActive = errors.New("session already active")

// ErrCapturePaused is returned when a session would start while microphone
// capture is paused.
var ErrCapturePaused = errors.New("capture is paused")

// ErrCaptureNotPaused refuses to arm test sessions (ArmTestSessions) while
// capture is not paused: the sessions of a capture span already under way,
// a meeting's, stay what they are.
var ErrCaptureNotPaused = errors.New("capture is not paused")

// ErrRefinementSuperseded is in the error RefineSession returns when its
// attempt at a session's refinement no longer owned the outcome. The
// session's row holds the number of the attempt that owns it
// (refinement_attempt, which each start takes): a newer attempt's start had
// taken it, which the attempt saw in its wait for the sealed lines or when
// the row refused its claim or the write of its failure or its transcript
// (storage.ErrSuperseded), or a segment deletion had changed the text since
// its start or claim, and the row refused that write too. A refused write
// changes nothing. The attempt whose number the row holds owns the outcome,
// and its commit makes the summary. The manager records, announces and
// summarizes nothing for the older attempt, and a caller must record no
// failure for it, and set or clear no warning, either: what the older one
// did is not the session's outcome.
var ErrRefinementSuperseded = errors.New("a newer attempt at the session's refinement began, and its outcome stands")

// ErrRefinementWaitEnded is in the error RefineSession returns when the
// stop, or its caller's context, ended its wait for the session's sealed
// lines while it still owned the refinement: it refined nothing and failed
// nothing, and the refinement stays owed, which the next start's automatic
// retry runs. A caller records no failure for it, and sets or clears no
// warning.
var ErrRefinementWaitEnded = errors.New("the wait for the session's sealed lines ended before its refinement began; the refinement stays owed")

// ErrRefinementFailed is in the error RefineSession returns when its attempt
// at a session's refinement held the refinement and could not refine it, and
// recorded the failure and its reason on the session's row
// (storage.SQLiteStore.FailRefinement). That write started the summary when
// one is owed, and the attempt made it: a caller records nothing more and
// makes no second summary.
var ErrRefinementFailed = errors.New("the session's refinement failed, and its failure is recorded")

// errStoreCut is returned by a store call the manager would start once
// StopBackground's limit has cut the ends (cutStore): the store closes once
// the stop returns.
var errStoreCut = fmt.Errorf("the shutdown's limit has passed, and the store takes no more calls: %w", stopping.ErrStopped)
