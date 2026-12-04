package voice

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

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

func TestReplyRedeliveryAfterRecorderErrorFollowingCommit(t *testing.T) {
	r, rec, light := heldRig(t)
	c := r.wake("check the bridge")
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
