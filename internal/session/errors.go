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

// errStoreCut is returned by a store call the manager would start once
// StopBackground's limit has cut the ends (cutStore): the store closes once
// the stop returns.
var errStoreCut = fmt.Errorf("the shutdown's limit has passed, and the store takes no more calls: %w", stopping.ErrStopped)
