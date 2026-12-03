package voice

import (
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// Read the record inside Notify, as an open page does when the event arrives.
// A notification queued before its write cannot satisfy these assertions.
func recordEventRig(t *testing.T, keeps bool) (*loopRig, <-chan []storage.VoiceItem) {
	t.Helper()
	updates := make(chan []storage.VoiceItem, 128)
	r := newLoopRig(t, keeps, func(cfg *LoopConfig, r *loopRig) {
		cfg.Notify = func(kind, sessionID string) {
			if kind == "voice_record_updated" {
				if sessionID != "sess-1" {
					t.Errorf("record update names session %q, want sess-1", sessionID)
				}
				updates <- r.rec.all()
			}
		}
	})
	return r, updates
}

func waitRecordUpdate(t *testing.T, updates <-chan []storage.VoiceItem, want string, matches func([]storage.VoiceItem) bool) {
	t.Helper()
	timer := time.NewTimer(testWait)
	defer timer.Stop()
	var last []storage.VoiceItem
	for {
		select {
		case last = <-updates:
			if matches(last) {
				return
			}
		case <-timer.C:
			t.Fatalf("no record update after %s; last visible record: %+v", want, last)
		}
	}
}

// Fails if exchange-end rows, or a late transcript update, are written with
// no event after them. The earlier voice_spoken event has no speech rows yet.
func TestRecordUpdatesExposeExchangeEndAndLateWords(t *testing.T) {
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r, updates := recordEventRig(t, lc.keeps)
			c := r.wake("when does it ship?")
			c.setPending(1)
			c.send(TalkEvent{Kind: Said, Speech: 11, Text: "It ships Friday"})
			c.send(TalkEvent{Kind: SpeechEnded, Speech: 11})
			r.quiet()
			waitRecordUpdate(t, updates, "the exchange-end room and Wispr rows", func(rows []storage.VoiceItem) bool {
				var heard, said bool
				for i := range rows {
					row := &rows[i]
					heard = heard || row.Kind == "heard" && row.Text == "Wispr, when does it ship?"
					said = said || row.Kind == "said" && row.Text == "It ships Friday"
				}
				return heard && said
			})
			c.send(TalkEvent{Kind: Said, Speech: 11, Text: "."})
			waitRecordUpdate(t, updates, "the late Wispr transcript fragment", func(rows []storage.VoiceItem) bool {
				for i := range rows {
					row := &rows[i]
					if row.Kind == "said" && row.Text == "It ships Friday." {
						return true
					}
				}
				return false
			})
		})
	}
}

// Fails if only the first status, only successful results, or only statuses
// changed inside an open exchange notify the page.
func TestRecordUpdatesExposeEveryCallStatus(t *testing.T) {
	for _, status := range []tools.Status{tools.StatusOK, tools.StatusError, tools.StatusRefused, tools.StatusHeld, tools.StatusUnreachable, tools.StatusCancelled} {
		t.Run(string(status), func(t *testing.T) {
			r, updates := recordEventRig(t, true)
			r.tools.hold = true
			c := r.wake("what is happening?")
			c.call(t, "c1", time.Time{})
			r.tools.waitRun(t)
			waitCallRecordUpdate(t, updates, "running")
			c.send(TalkEvent{Kind: Said, Speech: 11, Text: "Let me check."})
			c.send(TalkEvent{Kind: SpeechEnded, Speech: 11})
			r.quiet()
			if status == tools.StatusCancelled {
				c.send(TalkEvent{Kind: Cancelled, CallID: "c1"})
			} else {
				r.tools.release("c1", tools.Result{Status: status})
			}
			waitCallRecordUpdate(t, updates, string(status))
		})
	}
	for _, tc := range []struct {
		name, status string
		finish       func(*loopRig)
	}{
		{"paused", "refused", func(r *loopRig) { r.closeGate() }},
		{"expired", "dropped", func(r *loopRig) { r.clock.Advance(loopExchangeCap + time.Second) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, updates := recordEventRig(t, false)
			r.tools.hold = true
			c := r.wake("what is happening?")
			c.call(t, "c1", time.Time{})
			r.tools.waitRun(t)
			waitCallRecordUpdate(t, updates, "running")
			c.setPending(1)
			c.send(TalkEvent{Kind: Said, Speech: 11, Text: "Let me check."})
			c.send(TalkEvent{Kind: SpeechEnded, Speech: 11})
			r.quiet()
			tc.finish(r)
			waitCallRecordUpdate(t, updates, tc.status)
		})
	}
}

func waitCallRecordUpdate(t *testing.T, updates <-chan []storage.VoiceItem, status string) {
	t.Helper()
	waitRecordUpdate(t, updates, "call status "+status, func(rows []storage.VoiceItem) bool {
		for i := range rows {
			row := &rows[i]
			if row.Kind == "call" && row.Status == status {
				return true
			}
		}
		return false
	})
}
