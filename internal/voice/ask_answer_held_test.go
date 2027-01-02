package voice

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// TestAPersonsAnswerToWisprsAskBecomesAHeldResult fails if a person's answer
// to an ask the voice opened with ask_person is dropped. Dispatch sends the
// answer to the ask's author, the unit's session, as an ask.answered event
// the session follows: no delivery and no sender session, in reply to the
// ask's id, which the unit keeps in the link of the write row that opened
// the ask (dispatch://<key>/ask/<id>). While a meeting records, the answer
// is held for that meeting, whatever meeting opened the ask, as a person's
// Dispatch message is: whole, with the labels and the text in Dispatch's
// one line, naming nobody to tell, announced as a held result is. It fails
// too if an answer to an ask the unit did not open is taken as a message, or
// if the answer, with nothing recording, is answered to anyone: it carries
// no address to answer, so the unit logs it and tells nobody (INFRA-9984).
func TestAPersonsAnswerToWisprsAskBecomesAHeldResult(t *testing.T) {
	runParallel(t)
	const askID = "5d2c8b1e-3f4a-4c6b-9e7d-1a2b3c4d5e6f"
	const otherAsk = "0b9c8d7e-6f5a-4b3c-8d2e-1f0a9b8c7d6e"
	// The typed text runs past both of the cuts of Dispatch's summary, 120
	// runes of the line and 160 of the whole summary, so a held answer cut
	// at either would show.
	const typed = "Either day works, but only after lunch: the morning is taken by the release review, " +
		"and the second half of the week is shorter than it looks because of the holiday. " +
		"Please book ninety minutes, not sixty, and send the agenda first — the naïve estimate of the café break runs long."
	if n := len([]rune(typed)); n <= 160 {
		t.Fatalf("control: the typed text is %d runes, want more than 160", n)
	}
	const answer = "Thursday, Friday - " + typed
	// The unit's record of the ask: the write of ask_person, in the meeting
	// before the one now recording.
	openAsk := func(rec *heldRecorder) {
		t.Helper()
		if _, inserted, err := rec.AddVoiceItem(storage.VoiceItem{
			SessionID: "sess-0", Kind: "write", Name: "ask_person", Act: "a1", Status: "done",
			Link: "dispatch://ABC-1/ask/" + askID, Text: "ada@example.test: Which day suits the review?", Exchange: 1, At: loopBase,
		}); err != nil || !inserted {
			t.Fatalf("control: store the ask: inserted=%t err=%v", inserted, err)
		}
	}
	answered := func(inReplyTo string) *envoy.Message {
		return &envoy.Message{EventID: "9a8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d", InReplyTo: inReplyTo, Text: answer, Followed: true, IssuedAt: loopBase}
	}
	// told counts every answer in Dispatch and every Envoy notice.
	told := func(r *loopRig) *[]string {
		var calls []string
		r.l.cfg.Answer = func(_ context.Context, to *envoy.DispatchDelivery, text string) error {
			calls = append(calls, "Dispatch "+to.ID+": "+text)
			return nil
		}
		r.l.cfg.Notice = func(_ context.Context, to, inReplyTo, text string) error {
			calls = append(calls, "Envoy "+to+" "+inReplyTo+": "+text)
			return nil
		}
		return &calls
	}

	t.Run("a meeting records", func(t *testing.T) {
		r, rec, light := heldRig(t)
		calls := told(r)
		c := r.wake("is there an answer yet")
		c.toldAtOpen(t)
		openAsk(rec)
		m := answered(askID)
		if err := r.l.Deliver(context.Background(), m); err != nil {
			t.Fatal(err)
		}
		rows := heldRows(rec)
		if len(rows) != 1 {
			t.Fatalf("held rows %+v, want the answer held once", rows)
		}
		// The answer is held in the meeting recording, as a message of a
		// person's is, and names nobody: no Envoy target and no Dispatch
		// address. Every field but those the store and the loop set is
		// compared, so an address of any kind fails it.
		got := rows[0]
		got.ID, got.At, got.Exchange, got.AnnouncedAt = 0, loopBase, 0, nil
		want := storage.VoiceItem{SessionID: "sess-1", Kind: "reply", At: loopBase, Text: answer, EventID: m.EventID, Held: true}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("the held answer is %+v, want %+v", got, want)
		}
		if !light.lit() {
			t.Error("the held answer did not light LED 2")
		}
		eventually(t, "the answer in the voice's context", func() bool {
			return slices.ContainsFunc(c.contextsNow(), func(s string) bool { return strings.Contains(s, answer) })
		})
		r.oneAnswerSound("the held answer")
		if len(*calls) != 0 {
			t.Errorf("the voice told %q, want nobody", *calls)
		}
	})

	t.Run("an answer to an ask the unit did not open", func(t *testing.T) {
		r, rec, light := heldRig(t)
		calls := told(r)
		openAsk(rec)
		m := answered(otherAsk)
		if err := r.l.Deliver(context.Background(), m); err != nil {
			t.Fatal(err)
		}
		if rows := rec.rows("reply"); len(rows) != 0 {
			t.Errorf("reply rows %+v, want none: it answers no ask the unit opened", rows)
		}
		if light.lit() {
			t.Error("an answer to an ask the unit did not open lit LED 2")
		}
		if len(*calls) != 0 {
			t.Errorf("the voice told %q, want nobody", *calls)
		}
		if logs := strings.Join(r.logsNow(), "\n"); !strings.Contains(logs, "message "+m.EventID+" is a Dispatch event the voice only follows") {
			t.Errorf("log %q does not say why the answer is not taken", logs)
		}
	})

	t.Run("nothing records", func(t *testing.T) {
		r, rec, _ := heldRig(t)
		calls := told(r)
		openAsk(rec)
		r.endSession()
		m := answered(askID)
		if err := r.l.Deliver(context.Background(), m); err != nil {
			t.Fatal(err)
		}
		if rows := rec.rows("reply"); len(rows) != 0 {
			t.Fatalf("reply rows %+v, want none with nothing recording", rows)
		}
		if len(*calls) != 0 {
			t.Errorf("the voice told %q, want nobody: the answer carries no address", *calls)
		}
		logs := strings.Join(r.logsNow(), "\n")
		if !strings.Contains(logs, "message "+m.EventID+" answers the ask "+askID) || !strings.Contains(logs, "nobody is told") {
			t.Errorf("log %q does not say that the answer to the ask came with nothing recording and nobody is told", logs)
		}
	})
}
