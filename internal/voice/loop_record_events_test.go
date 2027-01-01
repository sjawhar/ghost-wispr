package voice

import (
	"fmt"
	"slices"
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

// Fails if exchange-end rows, or a late transcript update once it settles, are
// written with no event after them. The earlier voice_spoken event has no
// speech rows yet.
func TestRecordUpdatesExposeExchangeEndAndLateWords(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r, updates := recordEventRig(t, lc.keeps)
			c := r.wake("when does it ship?")
			c.setPending(1)
			c.send(TalkEvent{Kind: Said, Speech: 11, Fragment: "first", Text: "It ships Friday"})
			c.send(TalkEvent{Kind: SpeechEnded, Speech: 11})
			r.quietPastWork()
			waitRecordUpdate(t, updates, "the exchange-end room and Wispr rows", func(rows []storage.VoiceItem) bool {
				var heard, said bool
				for i := range rows {
					row := &rows[i]
					heard = heard || row.Kind == "heard" && row.Text == "Wispr, when does it ship?"
					said = said || row.Kind == "said" && row.Text == "It ships Friday"
				}
				return heard && said
			})
			c.send(TalkEvent{Kind: Said, Speech: 11, Fragment: "suffix", Text: "."})
			r.clock.Advance(loopSaidSettle)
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

// A held answer reaches the loop after its exchange ended as one transcript
// fragment every few tens of milliseconds, and an open page reads the whole
// record again on each record notice. Fails if a burst sends more than one
// notice, if that notice shows less than the burst's last fragment, or if it
// comes more than a second after it. The second burst is the control: a later
// burst gets a notice of its own.
func TestRecordUpdatesCoalesceAHeldAnswersFragments(t *testing.T) {
	runParallel(t)
	for _, speech := range []struct {
		name string
		id   uint64
		text string // the said row before the bursts
	}{
		{"the exchange's own speech", 11, "It ships Friday"},
		{"a speech held from its first fragment", 12, ""},
	} {
		for _, lc := range lifecycles {
			t.Run(speech.name+", "+lc.name, func(t *testing.T) {
				r, updates := recordEventRig(t, lc.keeps)
				c := r.wake("when does it ship?")
				// The wake's telling writes what waits before it reads the
				// record. One that runs in a burst sends a notice of its own.
				r.opsDone(t, c)
				c.setPending(1)
				c.send(TalkEvent{Kind: Said, Speech: 11, Fragment: "initial", Text: "It ships Friday"})
				c.send(TalkEvent{Kind: SpeechEnded, Speech: 11})
				r.quietPastWork()
				drainRecord(t, r)
				for len(updates) > 0 {
					<-updates
				}
				want := speech.text
				var keys []string
				if speech.id == 11 {
					keys = append(keys, "initial")
				}
				for burst := range 2 {
					for i := range 30 {
						fragment := fmt.Sprintf(" %d.%d", burst, i)
						key := fmt.Sprintf("burst-%d-%d", burst, i)
						c.send(TalkEvent{Kind: Said, Speech: speech.id, Fragment: key, Text: fragment})
						keys = append(keys, key)
						want += fragment
						r.clock.Advance(40 * time.Millisecond)
					}
					r.clock.Advance(time.Second)
					drainRecord(t, r)
					if n := len(updates); n != 1 {
						t.Fatalf("burst %d of 30 fragments sent %d record notices, want 1", burst, n)
					}
					var said []string
					for _, row := range <-updates {
						if row.Kind == "said" && row.Exchange == 1 {
							said = append(said, row.Text)
						}
					}
					if !slices.Contains(said, want) {
						t.Fatalf("burst %d's notice shows said rows %q, want one to read %q", burst, said, want)
					}
				}
				c.send(TalkEvent{Kind: Delivered, Speech: speech.id, Fragments: keys, Outcome: OutcomeHeld})
				r.clock.Advance(loopSaidSettle)
				drainRecord(t, r)
				if len(updates) != 1 {
					t.Fatalf("delivery decision sent %d notices, want one", len(updates))
				}
				var found bool
				for _, row := range <-updates {
					if row.Kind == "said" && row.Text == want &&
						row.Status == storage.VoiceDeliveryHeld && row.Held {
						found = true
					}
				}
				if !found {
					t.Fatal("the final notice did not show the held run")
				}
			})
		}
	}
}

// Fails if only the first status, only successful results, or only statuses
// changed inside an open exchange notify the page.
func TestRecordUpdatesExposeEveryCallStatus(t *testing.T) {
	runParallel(t)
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
			r.quietPastWork()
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
			r.quietPastWork()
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
