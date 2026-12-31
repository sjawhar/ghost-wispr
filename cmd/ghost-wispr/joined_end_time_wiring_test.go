package main

import (
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// phaseReading is a manager's one read of its meeting.
type phaseReading struct {
	id     string
	phase  session.Phase
	endsAt time.Time
}

func (m phaseReading) MeetingPhase() (string, session.Phase, time.Time) {
	return m.id, m.phase, m.endsAt
}

// TestTheRosterReadsWhenTheEndUnderWayEndsTheMeeting fails if the unit's
// wiring of the roster to the recorder's manager (joinedMeeting) drops the
// time the manager names for the end under way, or changes it. The roster
// binds an agent's waiting join made before that time to the ending meeting
// when the agent joins again during the end, so the new JOIN listens to the
// next meeting; with no time it binds none, and the JOIN is absorbed by a
// join that ends with the meeting (spec v17: a JOIN that arrives after the
// unit begins to end a recorder session listens to the next one). The roster's
// own tests hand it the time themselves, so they pass whatever the unit's
// wiring does; this reads the wiring. The control is a meeting that records,
// whose read names no end time.
func TestTheRosterReadsWhenTheEndUnderWayEndsTheMeeting(t *testing.T) {
	runParallel(t)
	endsAt := time.Date(2026, 12, 31, 6, 0, 0, 123456789, time.UTC)
	if id, phase, got := joinedMeeting(phaseReading{"m1", session.PhaseRecording, time.Time{}})(); id != "m1" || phase != voice.PhaseRecording || !got.IsZero() {
		t.Errorf("control: a meeting that records reads as %q in %s ending at %v; want m1 in %s with no end time", id, phase, got, voice.PhaseRecording)
	}
	if id, phase, got := joinedMeeting(phaseReading{"m1", session.PhaseEnding, endsAt})(); id != "m1" || phase != voice.PhaseEnding || !got.Equal(endsAt) {
		t.Errorf("a meeting whose end runs reads as %q in %s ending at %v; want m1 in %s ending at %v, the manager's time", id, phase, got, voice.PhaseEnding, endsAt)
	}
}
