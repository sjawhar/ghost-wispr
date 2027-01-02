package voice_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

type liveHeldRecord struct {
	mu   sync.Mutex
	rows []storage.VoiceItem
}

//nolint:gocritic // The Recorder interface takes VoiceItem by value.
func (r *liveHeldRecord) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.rows {
		row := &r.rows[i]
		if item.Kind == "reply" && item.EventID != "" && row.Kind == "reply" && row.EventID == item.EventID {
			return row.ID, false, nil
		}
	}
	item.ID = int64(len(r.rows) + 1)
	r.rows = append(r.rows, item)
	return item.ID, true, nil
}
func (*liveHeldRecord) SetVoiceItem(int64, *storage.VoiceItemUpdate) error { return nil }
func (r *liveHeldRecord) SetVoiceItemText(id int64, text string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.rows {
		if r.rows[i].ID == id {
			r.rows[i].Text = text
		}
	}
	return nil
}
func (r *liveHeldRecord) SetVoiceDelivery(id int64, text, status string, held bool, exchange int, speech uint64, from, to time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.rows {
		item := &r.rows[i]
		if item.ID == id && item.Kind == "said" && item.Status == storage.VoiceDeliveryPending {
			item.Text, item.Status, item.Held = text, status, held
			item.Exchange, item.Speech, item.HeardFrom, item.HeardTo = exchange, speech, &from, &to
			return true, nil
		}
	}
	return false, nil
}
func (r *liveHeldRecord) VoiceItems(session string) ([]storage.VoiceItem, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var rows []storage.VoiceItem
	for i := range r.rows {
		if r.rows[i].SessionID == session {
			rows = append(rows, r.rows[i])
		}
	}
	return rows, nil
}
func (r *liveHeldRecord) ClearHeld(session string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.rows {
		if r.rows[i].SessionID == session {
			r.rows[i].Held = false
		}
	}
	return nil
}
func (r *liveHeldRecord) ClearHeldResult(ids []int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.rows {
		if slices.Contains(ids, r.rows[i].ID) {
			r.rows[i].Held = false
		}
	}
	return nil
}
func (r *liveHeldRecord) VoiceItemByEvent(id string) (storage.VoiceItem, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.rows {
		if r.rows[i].Kind == "message" && r.rows[i].EventID == id {
			return r.rows[i], true, nil
		}
	}
	return storage.VoiceItem{}, false, nil
}
func (r *liveHeldRecord) VoiceReplyByEvent(id string) (storage.VoiceItem, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.rows {
		if r.rows[i].Kind == "reply" && r.rows[i].EventID == id {
			return r.rows[i], true, nil
		}
	}
	return storage.VoiceItem{}, false, nil
}
func (*liveHeldRecord) VoiceAskByID(string) (storage.VoiceItem, bool, error) {
	return storage.VoiceItem{}, false, nil
}
func (r *liveHeldRecord) MarkVoiceReplyAnnounced(id int64, at time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.rows {
		item := &r.rows[i]
		if item.ID == id && item.Kind == "reply" && item.Held && item.AnnouncedAt == nil {
			item.AnnouncedAt = &at
			return true, nil
		}
	}
	return false, nil
}

// has reports whether the record holds a result of text (storage.HeldResults).
func (r *liveHeldRecord) has(text string) bool {
	rows, _ := r.VoiceItems("sess-1")
	return slices.Contains(storage.HeldResultTexts(rows), text)
}

type liveHeldLight struct {
	mu sync.Mutex
	on bool
}

func (l *liveHeldLight) On()       { l.mu.Lock(); defer l.mu.Unlock(); l.on = true }
func (l *liveHeldLight) Off()      { l.mu.Lock(); defer l.mu.Unlock(); l.on = false }
func (l *liveHeldLight) lit() bool { l.mu.Lock(); defer l.mu.Unlock(); return l.on }

func TestAReplyGoesInAsThinkingWithTheSoundAndLED2(t *testing.T) {
	voice.RunParallel(t)
	rec, light := &liveHeldRecord{}, &liveHeldLight{}
	r := newLiveRig(t, func(r *liveRig) { r.rec = rec; r.waiting = light })
	c := r.wake("check the bridge")
	// Told late, with the reply stored, this would be taken for the reply's text.
	waitUntil(t, "the held-results context at the open", func() bool { return slices.Contains(c.contexts(), voice.HeldResultsContext(nil)) })
	_, _, _ = rec.AddVoiceItem(storage.VoiceItem{SessionID: "sess-1", Kind: "message", Act: "a1", EventID: "ask-1", At: time.Now()})
	m := &envoy.Message{EventID: "reply-1", SourceSession: "agent-1", InReplyTo: "ask-1", Text: "The bridge is ready."}
	if err := r.l.Deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the reply's thinking text", func() bool {
		return slices.ContainsFunc(c.contexts(), func(s string) bool { return strings.Contains(s, m.Text) })
	})
	if !rec.has(m.Text) || !light.lit() {
		t.Fatalf("held=%v light=%v", rec.has(m.Text), light.lit())
	}
	waitUntil(t, "the answer sound", func() bool { return r.count("answer_chime") > 0 })
	voice.WaitSounds(t, r.l)
	if n := r.count("answer_chime"); n != 1 {
		t.Fatalf("the reply played %d answer sounds, want one", n)
	}
	r.clock.Advance(60 * time.Second)
	if light.lit() {
		t.Fatal("LED 2 remained on past 60 seconds")
	}
}

func TestALateAnswerIsHeldAndPlaysOnGoAhead(t *testing.T) {
	voice.RunParallel(t)
	rec := &liveHeldRecord{}
	r := newLiveRig(t, func(r *liveRig) { r.rec = rec })
	c := r.wake("check the bridge")
	c.DelegationCreated("d1", "r1")
	c.answer(t, "Let me check.")
	r.quietPastWork()
	waitUntil(t, "audio held after exchange", c.obs.held)
	// The first speech's 2 s quiet tail plays out (D1, D2) before the late
	// answer, which would otherwise join its speech on the speaker unseen.
	waitUntil(t, "the speaker to end the first speech", r.voiceQuiet)
	started := r.voiceStarts()
	// A later response's text starts with a space, as on the wire, so that
	// its first word does not join the acknowledgement's last (D19).
	c.timedAnswer(t, " The bridge is ready.", voice.OutcomeHeld)
	r.clock.Advance(time.Second)
	waitUntil(t, "held late answer", func() bool { return rec.has("The bridge is ready.") })
	if r.voiceStarts() != started {
		t.Fatal("late answer audio played outside the exchange")
	}
	r.hear("Wispr, go ahead")
	waitUntil(t, "audio released on wake", func() bool { return !c.obs.held() })
	c.answer(t, "The bridge is ready.")
	waitUntil(t, "answer plays on go ahead", func() bool { return r.voiceStarts() > started })
	t.Run("control: audio plays after exchange", func(t *testing.T) {
		got := droppedOutsideTheExchange(t, newLiveRig(t, func(r *liveRig) { r.ignoreHold = true }))
		if !strings.Contains(got, "It ships on Friday.") {
			t.Fatalf("the control failed to name the leaked audio: %q", got)
		}
	})
}

// SplitSaidRow writes a split's rows as the store does, one after another,
// and meets an erasure as the store does: a fake's writes have no other
// writer between them.
//
//nolint:gocritic // hugeParam: Recorder's contract passes the change by value.
func (r *liveHeldRecord) SplitSaidRow(change storage.SaidRowChange, rest []storage.VoiceItem) (storage.SplitSaidRowResult, error) {
	result := storage.SplitSaidRowResult{Changed: true}
	if change.Decide {
		changed, err := r.SetVoiceDelivery(change.ID, change.Text, change.Status, change.Held, change.Exchange, change.Speech, change.From, change.To)
		if errors.Is(err, storage.ErrVoiceItemErased) {
			// As the store: unknown at the row's origin.
			changed, result.Undecided = false, true
			if _, err = r.SetVoiceDelivery(change.ID, change.Text, storage.VoiceDeliveryUnknown, false,
				change.Origin.Exchange, change.Origin.Speech, change.Origin.From, change.Origin.To); errors.Is(err, storage.ErrVoiceItemErased) {
				err = nil
			}
		}
		if err != nil {
			return storage.SplitSaidRowResult{}, err
		}
		result.Changed = changed
	} else if err := r.SetVoiceItemText(change.ID, change.Text); err != nil {
		return storage.SplitSaidRowResult{}, err
	}
	for i := range rest {
		id, inserted, addErr := r.AddVoiceItem(rest[i])
		if errors.Is(addErr, storage.ErrVoiceItemErased) {
			// As the store: a rest row an erasure covers is not stored.
			id, inserted, addErr = 0, false, nil
		}
		if addErr != nil {
			return storage.SplitSaidRowResult{}, addErr
		}
		result.Rest = append(result.Rest, storage.VoiceItemInsert{ID: id, Inserted: inserted})
	}
	return result, nil
}
