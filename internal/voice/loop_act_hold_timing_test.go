package voice

import "testing"

func TestActHoldTimingFollowsCombinedHoldCount(t *testing.T) {
	r := newLoopRig(t, true, nil)
	r.wake("make a change")
	r.l.mu.Lock()
	tk := r.l.ex.talk
	r.l.mu.Unlock()
	hooks := r.l.hooksOf(tk)
	hooks.HoldVoiceAudio(true)
	hooks.HoldCancelWindow(true)
	hooks.HoldVoiceAudio(false)
	hooks.HoldCancelWindow(false)
	hooks.HoldCancelWindow(false)
	var values []bool
	for _, line := range r.timingLines() {
		if line.event != "act_hold" {
			continue
		}
		if line.sessionID != "sess-1" || len(line.kv) != 2 || line.kv[0] != "on" {
			t.Fatalf("bad act hold line: %+v", line)
		}
		on, ok := line.kv[1].(bool)
		if !ok {
			t.Fatalf("act hold is not boolean: %+v", line)
		}
		values = append(values, on)
	}
	if len(values) != 2 || !values[0] || values[1] {
		t.Fatalf("act hold transitions = %v; want true, false", values)
	}
}
