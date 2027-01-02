package main

import (
	"context"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// delayTestCalls is the meeting voice's function set, functions, with each
// call's result held for delay(session) before the voice is answered: a test
// span's call delay (POST /api/resume?test_session=true&test_call_delay=S,
// session.Manager.TestCallDelay), which is 0 for every ordinary session, whose
// calls are answered as functions answers them. An acceptance step's test
// session sets it so that the voice's answer comes after its exchange ended,
// which no voice does on its own in time: the voice talks while it waits,
// and its backend answers within the minute its exchange stays open for.
// With no functions it gives none (nil).
func delayTestCalls(functions voice.Tools, delay func(sessionID string) time.Duration) voice.Tools {
	if functions == nil {
		return nil
	}
	return delayedTools{Tools: functions, delay: delay}
}

// delayedTools holds a test session's call results (delayTestCalls).
type delayedTools struct {
	voice.Tools
	delay func(sessionID string) time.Duration
}

// Run runs call on the function set, then, for a session with a call delay,
// holds its result that long, or until ctx ends: the loop cancels a call's
// context when its conversation closes, as a pause closes it, and then takes
// no result of it.
//
//nolint:gocritic // voice.Tools takes the call by value.
func (t delayedTools) Run(ctx context.Context, call tools.Call) tools.Result {
	d := t.delay(call.SessionID)
	result := t.Tools.Run(ctx, call)
	if d <= 0 {
		return result
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
	return result
}
