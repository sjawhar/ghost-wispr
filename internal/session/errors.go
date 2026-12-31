package session

import "errors"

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
// attempt at a session's refinement lost the refinement to a newer attempt
// at it before it wrote its outcome: in the wait for the sealed lines, at
// its owed mark or its claim, or at the write of its failure, its
// transcript or its summary, once the newer one had begun. The newer
// attempt owns the refinement, its outcome stands, and it makes the
// summary. The manager records, announces and summarizes nothing for the
// older attempt, and a caller must record no failure for it, and set or
// clear no warning, either (RefinementAttempt.Owns): what the older one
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
