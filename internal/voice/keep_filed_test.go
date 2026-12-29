package voice

import (
	"testing"
)

// keptIn is the session the loop keeps the room's final of text under, and
// whether it keeps it at all.
func keptIn(l *Loop, text string) (session string, kept bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, t := range l.recent {
		if t.Text == text {
			return t.session, true
		}
	}
	return "", false
}

// TestTheLoopKeepsNoFinalFiledInAMeetingThatIsNoLongerSettled fails if the
// loop keeps, among the room's recent words, a final the session manager
// filed in a meeting that is no longer the settled one: that meeting's end
// moved off it, and its hook, which drops the meeting's words, may have run
// already (dropEndedSession). It reads the loop's recent words, not a seed,
// so it fails whatever the seed leaves out. The controls are finals filed in
// the settled meeting, before and right after its start hook: the loop keeps
// them under it.
func TestTheLoopKeepsNoFinalFiledInAMeetingThatIsNoLongerSettled(t *testing.T) {
	const words = "The old meeting picked option red."
	for _, tc := range []struct {
		name    string
		then    func(r *loopRig)
		filedIn string
		kept    bool
	}{
		{"a final filed in the old meeting after its end hook ran", func(r *loopRig) { r.endSession() }, "sess-1", false},
		{"a final filed in the old meeting once the next one started", func(r *loopRig) { r.setSession(""); r.startSession("sess-2") }, "sess-1", false},
		{"control: a final filed in the settled meeting right after its start hook", func(r *loopRig) { r.setSession(""); r.startSession("sess-2") }, "sess-2", true},
		{"control: a final filed in the settled meeting before its start hook", func(r *loopRig) { r.setSession(""); r.setSession("sess-2") }, "sess-2", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runParallel(t)
			r := newLoopRig(t, true, nil)
			tc.then(r)
			final := r.result(words, true)
			final.Filed, final.FiledIn = true, tc.filedIn
			r.l.OnTranscript(final)
			session, kept := keptIn(r.l, words)
			if kept != tc.kept || (kept && session != tc.filedIn) {
				t.Errorf("the loop kept the final filed in %s: %v, under %q; want kept %v, under %s", tc.filedIn, kept, session, tc.kept, tc.filedIn)
			}
		})
	}
}
