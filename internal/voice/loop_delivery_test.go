package voice

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

func TestSaidIsPendingBeforeDelivery(t *testing.T) {
	r := newLoopRig(t, true, nil)
	c := r.wake("what happened?")
	c.setPending(1)
	e := TalkEvent{Kind: Said, Speech: 11, Text: "An answer."}
	if field := reflect.ValueOf(&e).Elem().FieldByName("Fragment"); field.IsValid() {
		field.SetString("fragment-1")
	}
	c.send(e)
	c.send(TalkEvent{Kind: SpeechEnded, Speech: 11})
	r.quietPastWork()
	drainRecord(t, r)
	for _, row := range r.rec.all() {
		if row.Kind == "said" {
			if row.Text != "An answer." || row.Status != "delivery_pending" {
				t.Fatalf("undecided row = %+v; want pending", row)
			}
			return
		}
	}
	t.Fatal("no row for the provisional answer")
}

func TestDeliverySplitsWrittenPendingRowIntoRuns(t *testing.T) {
	r := newLoopRig(t, true, nil)
	c := r.wake("what happened?")
	c.setPending(1)
	for i, text := range []string{"First ", "second ", "third."} {
		e := TalkEvent{Kind: Said, Speech: 11, Text: text}
		if field := reflect.ValueOf(&e).Elem().FieldByName("Fragment"); field.IsValid() {
			field.SetString(string(rune('a' + i)))
		}
		c.send(e)
	}
	c.send(TalkEvent{Kind: SpeechEnded, Speech: 11})
	r.quietPastWork()
	drainRecord(t, r)
	// The reflected event also runs against the base contract in the overlay.
	deliver := func(fragment string, outcome int64) {
		e := TalkEvent{Kind: 9}
		v := reflect.ValueOf(&e).Elem()
		if field := v.FieldByName("Fragments"); field.IsValid() {
			field.Set(reflect.ValueOf([]string{fragment}))
			v.FieldByName("Outcome").SetInt(outcome)
		}
		c.send(e)
	}
	deliver("b", 2)
	deliver("a", 1)
	deliver("c", 3)
	r.clock.Advance(loopSaidSettle)
	drainRecord(t, r)
	var said []storage.VoiceItem
	for _, item := range r.rec.all() {
		if item.Kind == "said" {
			said = append(said, item)
		}
	}
	if len(said) != 3 || said[0].Text != "First " || said[0].Status != "" ||
		said[1].Text != "second " || said[1].Status != "delivery_held" || !said[1].Held ||
		said[2].Text != "third." || said[2].Status != "delivery_unknown" {
		t.Fatalf("delivery runs = %+v", said)
	}
}

func TestUnresolvedFragmentsBecomeUnknownWhenEventsEnd(t *testing.T) {
	r := newLoopRig(t, true, nil)
	c := r.wake("what happened?")
	c.setPending(1)
	e := TalkEvent{Kind: Said, Speech: 11, Text: "Not confirmed."}
	if field := reflect.ValueOf(&e).Elem().FieldByName("Fragment"); field.IsValid() {
		field.SetString("unfinished")
	}
	c.send(e)
	c.send(TalkEvent{Kind: SpeechEnded, Speech: 11})
	r.quiet()
	drainRecord(t, r)
	c.endEvents()
	eventually(t, "unresolved fragment to become unknown", func() bool {
		for _, item := range r.rec.all() {
			if item.Kind == "said" && item.Status == "delivery_unknown" {
				return true
			}
		}
		return false
	})
}

func TestNextSeedWaitsForClosingDelivery(t *testing.T) {
	r := newLoopRig(t, true, nil)
	r.voice.lingers = true
	c := r.wake("what happened?")
	t.Cleanup(c.endEvents)
	c.setPending(1)
	e := TalkEvent{Kind: Said, Speech: 11, Text: "A late result."}
	if field := reflect.ValueOf(&e).Elem().FieldByName("Fragment"); field.IsValid() {
		field.SetString("late")
	}
	c.send(e)
	c.send(TalkEvent{Kind: SpeechEnded, Speech: 11})
	r.quiet()
	drainRecord(t, r)
	r.l.Stop("button")
	eventually(t, "conversation close", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.closed
	})
	r.hear("Wispr, another question", true)
	r.noOpen("the next conversation opened before closing delivery", 100*time.Millisecond)
	decision := TalkEvent{Kind: 9}
	v := reflect.ValueOf(&decision).Elem()
	if field := v.FieldByName("Fragments"); field.IsValid() {
		field.Set(reflect.ValueOf([]string{"late"}))
		v.FieldByName("Outcome").SetInt(2)
	}
	c.send(decision)
	c.endEvents()
	next := r.waitOpen()
	t.Cleanup(next.endEvents)
	if len(next.start.Seed.Held) != 1 || next.start.Seed.Held[0].Text != "A late result." {
		t.Fatalf("next seed held results = %+v", next.start.Seed.Held)
	}
}

func TestFinalSpeechOwnerControlsHeldAnnouncement(t *testing.T) {
	r, _, _ := heldRig(t) // its light is red, so the answer sound plays
	c := r.wake("what happened?")
	c.setPending(1)
	for _, item := range []struct {
		key    string
		speech uint64
	}{{"first", 11}, {"second", 12}} {
		e := TalkEvent{Kind: Said, Speech: item.speech, Text: item.key}
		if field := reflect.ValueOf(&e).Elem().FieldByName("Fragment"); field.IsValid() {
			field.SetString(item.key)
		}
		c.send(e)
	}
	for _, key := range []string{"first", "second"} {
		e := TalkEvent{Kind: 9, Speech: 12}
		v := reflect.ValueOf(&e).Elem()
		if field := v.FieldByName("Fragments"); field.IsValid() {
			field.Set(reflect.ValueOf([]string{key}))
			v.FieldByName("Outcome").SetInt(2)
		}
		c.send(e)
	}
	c.send(TalkEvent{Kind: SpeechEnded, Speech: 12})
	r.quietPastWork()
	drainRecord(t, r)
	if got := r.count("answer_ready"); got != 1 {
		t.Fatalf("held fragments of final speech 12 announced %d times, want once", got)
	}
	r.oneAnswerSound("the held answer")
}

func TestDeliveryMovesProvisionalRowToFinalSpeechExchange(t *testing.T) {
	r := newLoopRig(t, true, nil)
	c := r.wake("first question")
	c.setPending(1)
	e := TalkEvent{Kind: Said, Speech: 11, Text: "The answer."}
	if field := reflect.ValueOf(&e).Elem().FieldByName("Fragment"); field.IsValid() {
		field.SetString("answer")
	}
	c.send(e)
	c.send(TalkEvent{Kind: SpeechEnded, Speech: 11})
	r.quietPastWork()
	drainRecord(t, r)
	var originalID int64
	for _, row := range r.rec.all() {
		if row.Kind == "said" {
			originalID = row.ID
		}
	}
	if originalID == 0 {
		t.Fatal("control: no provisional row")
	}
	r.hear("Wispr, another question", true)
	eventually(t, "second exchange", r.exchangeOpen)
	c.send(TalkEvent{Kind: SpeechStarted, Speech: 12})
	decision := TalkEvent{Kind: 9, Speech: 12}
	v := reflect.ValueOf(&decision).Elem()
	if field := v.FieldByName("Fragments"); field.IsValid() {
		field.Set(reflect.ValueOf([]string{"answer"}))
		v.FieldByName("Outcome").SetInt(1)
	}
	c.send(decision)
	c.send(TalkEvent{Kind: SpeechEnded, Speech: 12})
	r.quietPastWork()
	drainRecord(t, r)
	for _, row := range r.rec.all() {
		if row.Kind == "said" && row.Text == "The answer." {
			if row.ID != originalID || row.Exchange != 2 || row.Status != "" {
				t.Fatalf("final speech row = %+v; want same id in exchange 2, confirmed", row)
			}
			return
		}
	}
	t.Fatal("the provisional answer disappeared")
}

func TestErasedFinalOwnerDiscardsConversationAndKeepsOriginalUnknown(t *testing.T) {
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "voice.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.CreateSession("sess-1", loopBase.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	r := newLoopRig(t, true, func(cfg *LoopConfig, _ *loopRig) { cfg.Recorder = store })
	c := r.wake("first question")
	c.setPending(1)
	c.setSaved(SeedTurn{Role: "assistant", Text: "deleted meeting secret", At: loopBase})
	e := TalkEvent{Kind: Said, Speech: 11, Text: "A provisional answer."}
	if field := reflect.ValueOf(&e).Elem().FieldByName("Fragment"); field.IsValid() {
		field.SetString("answer")
	}
	c.send(e)
	c.send(TalkEvent{Kind: SpeechEnded, Speech: 11})
	r.quietPastWork()
	drainRecord(t, r)
	items, err := store.VoiceItems("sess-1")
	if err != nil {
		t.Fatal(err)
	}
	var original storage.VoiceItem
	for _, item := range items {
		if item.Kind == "said" {
			original = item
		}
	}
	if original.ID == 0 || original.Status != "delivery_pending" {
		t.Fatalf("control: no pending source row: %+v", items)
	}
	r.hear("Wispr, another question", true)
	eventually(t, "second exchange", r.exchangeOpen)
	c.send(TalkEvent{Kind: SpeechStarted, Speech: 12})
	r.l.mu.Lock()
	from, to := r.l.ex.heardFrom, r.l.ex.heardTo
	r.l.mu.Unlock()
	const sqlTime = "2006-01-02T15:04:05.000000000Z07:00"
	if _, err := store.DB().Exec(`INSERT INTO voice_question_erasures(session_id, heard_from, heard_to) VALUES (?, ?, ?)`,
		"sess-1", from.UTC().Format(sqlTime), to.UTC().Format(sqlTime)); err != nil {
		t.Fatal(err)
	}
	decision := TalkEvent{Kind: 9, Speech: 12}
	v := reflect.ValueOf(&decision).Elem()
	if field := v.FieldByName("Fragments"); field.IsValid() {
		field.Set(reflect.ValueOf([]string{"answer"}))
		v.FieldByName("Outcome").SetInt(1)
	}
	c.send(decision)
	r.clock.Advance(loopSaidSettle)
	drainRecord(t, r)
	items, err = store.VoiceItems("sess-1")
	if err != nil {
		t.Fatal(err)
	}
	var got storage.VoiceItem
	for _, item := range items {
		if item.ID == original.ID {
			got = item
		}
	}
	if got.ID != original.ID || got.Exchange != original.Exchange || got.Status != "delivery_unknown" ||
		!got.HeardFrom.Equal(*original.HeardFrom) || !got.HeardTo.Equal(*original.HeardTo) {
		t.Fatalf("erased move left row %+v, original %+v", got, original)
	}
	if c.isClosed() {
		t.Fatal("the conversation closed before its exchange ended")
	}
	c.send(TalkEvent{Kind: SpeechEnded, Speech: 12})
	r.quietPastWork()
	eventually(t, "the deleted conversation to close", c.isClosed)
	r.l.mu.Lock()
	saved := append([]SeedTurn(nil), r.l.saved...)
	r.l.mu.Unlock()
	if len(saved) != 0 {
		t.Fatalf("deleted conversation remained in loop saved turns: %+v", saved)
	}
	next := r.wake("a new question")
	for _, turn := range next.start.Seed.Turns {
		if turn.Text == "deleted meeting secret" {
			t.Fatalf("deleted conversation reached the next seed: %+v", next.start.Seed)
		}
	}
}
