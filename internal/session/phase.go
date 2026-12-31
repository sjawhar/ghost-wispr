package session

import (
	"fmt"
	"time"
)

// Phase is where the current meeting is in its life, read under one hold of
// the manager's lock (MeetingPhase). Every reader of it is a switch that
// names every phase and has no default (TestEveryPhaseSwitchNamesEveryPhase),
// so a phase added later is read by no reader as an old one by accident:
// each must decide what it means.
type Phase int

const (
	// PhaseNone: no session is current. Words heard now open one.
	PhaseNone Phase = iota
	// PhaseStarting: a session start is under way. The id it claimed may
	// still move to the next (startSession), so MeetingPhase names none, as
	// SettledSession does. Words wait for the start, and then go to it.
	PhaseStarting
	// PhaseRecording: the session records, and stores the words heard.
	PhaseRecording
	// PhaseEnding: an end of the session is under way, from its claim until
	// the session is cleared. Words captured after its recording closed wait
	// for the next session; once the end seals the session (its write is
	// under way), no flush stores words in it.
	PhaseEnding
	// PhaseEndFailedRecording: an end failed after it stored when the
	// recording closed, and waits for its retry, which ends the session at
	// that close time. The recording goes on, and the session still stores
	// the words heard.
	PhaseEndFailedRecording
	// PhaseEndFailedSealed: an end failed after capture resumed onto the
	// session (ResumeCapture, pull request #347), so the session stays
	// sealed until an end of it is done: no flush stores words in it, and
	// the words heard since wait for the next session. MeetingPhase names
	// the session, which is still current. Nothing on this branch reaches
	// it yet; the readers decide it now.
	PhaseEndFailedSealed
)

// phases is every Phase, in order.
var phases = []Phase{PhaseNone, PhaseStarting, PhaseRecording, PhaseEnding, PhaseEndFailedRecording, PhaseEndFailedSealed}

func (p Phase) String() string {
	switch p {
	case PhaseNone:
		return "none"
	case PhaseStarting:
		return "starting"
	case PhaseRecording:
		return "recording"
	case PhaseEnding:
		return "ending"
	case PhaseEndFailedRecording:
		return "end_failed_recording"
	case PhaseEndFailedSealed:
		return "end_failed_sealed"
	}
	return fmt.Sprintf("Phase(%d)", int(p))
}

// MeetingPhase returns the current session and its phase, read under one hold
// of the manager's lock. The session is "" in PhaseNone and PhaseStarting.
// It replaces EndingSession: an agent that joins the meeting while it is
// PhaseEnding or PhaseEndFailedRecording listens to the next recorder
// session, not to the one that is going, whose join would end at once, at
// the close time, before it was made.
//
// endsAt is, in PhaseEnding, the time the end under way ends the session at,
// which it writes as the session's close time and its ended_at: its claim's
// own time, or the time of the failed end it finishes. It is zero in every
// other phase. For a moment after the claim the store holds no close time;
// a join made before endsAt is the ending meeting's and one made after it
// the next one's, which the roster of joined agents tells apart by this
// time alone.
func (m *Manager) MeetingPhase() (sessionID string, phase Phase, endsAt time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	phase = m.phaseLocked()
	switch phase {
	case PhaseNone, PhaseStarting:
		return "", phase, time.Time{}
	case PhaseEnding:
		return m.currentSessionID, phase, m.endingAt
	case PhaseRecording, PhaseEndFailedRecording, PhaseEndFailedSealed:
		return m.currentSessionID, phase, time.Time{}
	}
	panic(fmt.Sprintf("session: MeetingPhase has no answer for %s", phase))
}

// phaseLocked is the current meeting's phase. m.mu is held. An end under way
// comes first: it holds the session whether or not it has sealed it, and a
// start cannot be under way while an end is (claimSessionLocked waits for
// one, and an end claims only a current session). A test may set the phase
// it reports (phaseOverride), to reach a phase no state of the manager gives.
func (m *Manager) phaseLocked() Phase {
	if m.phaseOverride != nil {
		return *m.phaseOverride
	}
	switch {
	case m.currentSessionID == "":
		return PhaseNone
	case m.endingSession:
		return PhaseEnding
	case m.sealedSession != "" && m.sealedSession == m.currentSessionID:
		return PhaseEndFailedSealed
	case m.sessionStarts > 0:
		return PhaseStarting
	case m.failedEnd.closeStored && m.failedEnd.sessionID == m.currentSessionID:
		return PhaseEndFailedRecording
	default:
		return PhaseRecording
	}
}
