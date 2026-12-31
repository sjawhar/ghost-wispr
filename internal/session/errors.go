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
// attempt at a session's refinement gave way to a newer attempt at it: in
// the wait for the sealed lines or at its claim, once the newer one had
// begun, or by failing after the newer one began (its owed mark or its
// transcription). The newer attempt owns the refinement, its outcome
// stands, and it makes the summary. The manager records, announces and
// summarizes nothing for the older attempt, and a caller must record no
// failure for it, and clear no warning, either: nothing failed, and nothing
// was refined.
var ErrRefinementSuperseded = errors.New("a newer attempt at the session's refinement began, and its outcome stands")
