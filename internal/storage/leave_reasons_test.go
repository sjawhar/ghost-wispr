package storage

import "testing"

// The words are the contract: a joined_agents row carries the reason as text,
// the API returns it in leave_reason and a page reads it, so a reason written
// by an earlier build must still read as the same reason. Only the way the
// code names them may change.
func TestTheLeaveReasonConstantsAreTheWordsTheSpecFixes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason string
		want   string
	}{
		{"LeaveMessage", LeaveMessage, "leave message"},
		{"LeaveMeetingEnded", LeaveMeetingEnded, "meeting ended"},
		{"LeaveSessionGone", LeaveSessionGone, "session gone"},
	} {
		if tc.reason != tc.want {
			t.Errorf("%s is %q; want %q", tc.name, tc.reason, tc.want)
		}
	}
}
