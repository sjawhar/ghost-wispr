package voice

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// readBackFails is endsAtTheInsert whose next read of a delivered reply after
// that insert fails once, as a busy database can refuse it.
type readBackFails struct {
	endsAtTheInsert
	fail bool
}

// AddVoiceItem is endsAtTheInsert's, and makes the read after it fail.
//
//nolint:gocritic // hugeParam: voice.Recorder passes the item by value
func (s *readBackFails) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	s.fail = true
	return s.endsAtTheInsert.AddVoiceItem(item)
}

func (s *readBackFails) VoiceReplyByEvent(eventID string) (storage.VoiceItem, bool, error) {
	if s.fail {
		s.fail = false
		return storage.VoiceItem{}, false, errors.New("database is locked")
	}
	return s.SQLiteStore.VoiceReplyByEvent(eventID)
}

// TestARedeliveryOfAMessageStoredAsItsMeetingEndedStartsItsNotice fails if
// the notice of a message that reached the unit as its meeting ended stays
// owed with nothing to send it, once Envoy delivers the message again. The
// meeting's end commits between Deliver's read of the recording session and
// its insert, so the insert stores the message unheld and queues its notice
// in one write (storage, AddVoiceItem). The read of the stored message that
// follows fails, so Deliver fails, and Envoy delivers the message again. The
// redelivery finds the stored message: it must start the owed send, as the
// insert's own path does (Outbox.SendSoon). An hour on the loop's clock
// passes, so no retry timer can stand in for it. In one case the end's own
// hook (Loop.SessionEnded) ran its send before the insert, with nothing owed
// yet.
func TestARedeliveryOfAMessageStoredAsItsMeetingEndedStartsItsNotice(t *testing.T) {
	runParallel(t)
	for _, hook := range []bool{false, true} {
		name := "the end commits before the insert"
		if hook {
			name = "the end and its hook run before the insert"
		}
		t.Run(name, func(t *testing.T) {
			store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
			recordMeeting(t, store, "sess-1")
			rec := &readBackFails{endsAtTheInsert: endsAtTheInsert{SQLiteStore: store}}
			envoyFake := &noticeEnvoy{}
			r := newLoopRig(t, true, func(cfg *LoopConfig, rig *loopRig) {
				cfg.Recorder = rec
				// The outbox's work runs on its caller, so a round SendSoon
				// starts is done when the call returns.
				cfg.Unheard = NewUnheardNotices(store, envoyFake.send, nil, rig.clock, func(f func(context.Context)) { f(context.Background()) }, t.Logf)
			})
			t.Cleanup(func() { r.l.cfg.Unheard.EnvoyClosed(^uint64(0)) })
			r.l.cfg.Unheard.EnvoyOpened(context.Background(), 1)
			rec.end = func() {
				endMeeting(t, store, "sess-1")
				r.setSession("")
				if hook {
					r.l.SessionEnded("sess-1")
				}
			}
			if err := r.l.Deliver(context.Background(), message()); err == nil {
				t.Fatal("control: the delivery whose read-back failed succeeded")
			}
			if owed := owedNotices(t, store); len(owed) != 1 || len(envoyFake.stored) != 0 {
				t.Fatalf("control: after the failed delivery the store owes %v and Envoy holds %v, want one owed and none sent", owed, envoyFake.stored)
			}
			if err := r.l.Deliver(context.Background(), message()); err != nil {
				t.Fatalf("the redelivery: %v", err)
			}
			r.clock.Advance(time.Hour)
			if owed := owedNotices(t, store); len(owed) != 0 || len(envoyFake.stored) != 1 {
				t.Fatalf("an hour after the redelivery the store owes %v and Envoy holds %v, want the notice sent", owed, envoyFake.stored)
			}
			if got := envoyFake.stored[0]; got.to != "agent-1" || got.inReplyTo != "reply-1" {
				t.Errorf("the notice went to %q in reply to %q, want agent-1 in reply to reply-1", got.to, got.inReplyTo)
			}
		})
	}
}
