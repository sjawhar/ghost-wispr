package tools

import (
	"strings"
	"testing"
	"time"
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

// TestTheFollowUpLeavesAVoiceFilingDispatchHasNotAnswered fails if the
// follow-up of the meeting, or another voice act, can claim an item whose
// voice filing lost its answer once the voice's claim is older than its
// hold: Dispatch may have made the issue, so a second filing would make a
// second one. Its control is an item whose voice claim is as old with no
// filing sent, which the follow-up claims.
func TestTheFollowUpLeavesAVoiceFilingDispatchHasNotAnswered(t *testing.T) {
	r, d, _ := newKeyedRig(t)
	id := r.settledItem(t, "Order the new chairs")
	lostFiling(t, r, d, id)
	stale := r.settledItem(t, "Book the offsite bus")
	if ok, err := r.store.ClaimFiling(t.Context(), stale, "voice:stopped-before-sending", meetingNow); err != nil || !ok {
		t.Fatalf("the stale claim = %v, %v", ok, err)
	}
	late, followUp := meetingNow.Add(time.Hour), "follow-up:"+r.meeting.ID
	if ok, err := r.store.ClaimFiling(t.Context(), id, followUp, late); err != nil || ok {
		t.Fatalf("the follow-up's claim an hour after the voice's lost answer = %v, %v; want refused", ok, err)
	}
	if ok, err := r.store.ClaimFiling(t.Context(), id, "voice:another-act", late); err != nil || ok {
		t.Fatalf("another voice act's claim = %v, %v; want refused", ok, err)
	}
	if ok, err := r.store.ClaimFiling(t.Context(), stale, followUp, late); err != nil || !ok {
		t.Fatalf("control: the follow-up's claim of an item whose voice claim is stale and sent nothing = %v, %v; want it", ok, err)
	}
}
