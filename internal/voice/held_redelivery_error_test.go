package voice

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

type committedReplyErrorRecorder struct {
	*heldRecorder
	failed atomic.Bool
}

//nolint:gocritic // Recorder takes VoiceItem by value.
func (r *committedReplyErrorRecorder) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	id, inserted, err := r.heldRecorder.AddVoiceItem(item)
	if err == nil && item.Kind == "reply" && inserted && r.failed.CompareAndSwap(false, true) {
		return id, inserted, errors.New("connection lost after commit")
	}
	return id, inserted, err
}

type failedAnnouncementRecorder struct {
	*heldRecorder
	failed atomic.Bool
}

func (r *failedAnnouncementRecorder) MarkVoiceReplyAnnounced(id int64, at time.Time) (bool, error) {
	if r.failed.CompareAndSwap(false, true) {
		return false, errors.New("announcement state unavailable")
	}
	return r.heldRecorder.MarkVoiceReplyAnnounced(id, at)
}

func TestReplyRedeliveryAfterAnnouncementClaimError(t *testing.T) {
	runParallel(t)
	r, rec, light := heldRig(t)
	r.l.cfg.Recorder = &failedAnnouncementRecorder{heldRecorder: rec}
	m := message()
	if err := r.l.Deliver(context.Background(), m); err == nil {
		t.Fatal("control: failed announcement claim was acknowledged")
	}
	if rows := heldRows(rec); len(rows) != 1 || rows[0].AnnouncedAt != nil || !light.lit() {
		t.Fatalf("failed marker should leave one announced reply without a durable marker: %+v", rows)
	}
	eventually(t, "first answer sound", func() bool { return r.count("answer_chime") == 1 })
	if err := r.l.Deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if rows := heldRows(rec); len(rows) != 1 || rows[0].AnnouncedAt == nil {
		t.Fatalf("retry did not persist the announcement marker: %+v", rows)
	}
	r.waitSounds() // a second answer sound logs only once it plays
	if n := r.count("answer_chime"); n != 1 {
		t.Fatalf("claim retry played %d answer sounds, want one", n)
	}
	if !light.lit() || len(light.callsCopy()) != 1 {
		t.Fatalf("claim retry did not announce once: %v", light.callsCopy())
	}
}

func TestReplyRedeliveryAfterRecorderErrorFollowingCommit(t *testing.T) {
	runParallel(t)
	r, rec, light := heldRig(t)
	c := r.wake("check the bridge")
	c.toldAtOpen(t)
	r.l.cfg.Recorder = &committedReplyErrorRecorder{heldRecorder: rec}
	m := message()
	if err := r.l.Deliver(context.Background(), m); err == nil {
		t.Fatal("control: recorder error after commit was acknowledged")
	}
	if rows := heldRows(rec); len(rows) != 1 || rows[0].Text != m.Text {
		t.Fatalf("control: reply was not committed before the error: %+v", rows)
	}
	if !light.lit() {
		t.Fatal("committed reply was not announced before the recorder error")
	}
	eventually(t, "first answer sound", func() bool { return r.count("answer_chime") == 1 })
	if err := r.l.Deliver(context.Background(), m); err != nil {
		t.Fatalf("redelivery: %v", err)
	}
	if rows := heldRows(rec); len(rows) != 1 {
		t.Fatalf("redelivery duplicated the reply: %+v", rows)
	}
	if got := light.callsCopy(); len(got) != 1 {
		t.Fatalf("reply was announced %d times, want once: %v", len(got), got)
	}
	r.waitSounds() // a second answer sound logs only once it plays
	if n := r.count("answer_chime"); n != 1 {
		t.Fatalf("reply played %d answer sounds, want one", n)
	}
	var seen bool
	for _, text := range c.contextsNow() {
		if strings.Contains(text, m.Text) {
			seen = true
		}
	}
	if !seen {
		t.Fatal("redelivery did not send the committed reply to the conversation")
	}
}
