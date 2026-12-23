package tools

import (
	"strings"
	"testing"
)

// TestFileItemLeavesAnItemTheFollowUpIsFiling fails if "file these" files
// an item the follow-up of the meeting holds a claim on, which would file it
// twice, or if a filing Dispatch refused keeps the item from the follow-up.
func TestFileItemLeavesAnItemTheFollowUpIsFiling(t *testing.T) {
	r := newMeetingRig(t, nil, "LINUX-2718")
	held := r.settledItem(t, "Order the new chairs")
	if ok, err := r.store.ClaimFiling(t.Context(), held, "follow-up:"+r.meeting.ID, meetingNow); err != nil || !ok {
		t.Fatalf("the follow-up's claim = %v, %v", ok, err)
	}
	if got := r.run(t, "file_item", map[string]any{"item": held, "requester": "Jason"}); got.Status == StatusOK || !strings.Contains(got.Output, "being filed now") || len(r.writer.issues) != 0 {
		t.Fatalf("file_item of an item the follow-up holds = %+v with issues %+v, want not filed", got, r.writer.issues)
	}

	free := r.settledItem(t, "Book the offsite bus")
	r.writer.refuseParent = true
	if got := r.run(t, "file_item", map[string]any{"item": free, "requester": "Jason"}); got.Status == StatusOK {
		t.Fatalf("file_item under a refused parent = %+v, want not filed", got)
	}
	if ok, err := r.store.ClaimFiling(t.Context(), free, "follow-up:"+r.meeting.ID, meetingNow); err != nil || !ok {
		t.Fatalf("the follow-up's claim after the voice's filing was refused = %v, %v; want the voice's claim released", ok, err)
	}
}
