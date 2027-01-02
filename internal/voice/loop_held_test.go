package voice

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// heldRecorder keeps the real record contract, including reply deduplication.
type heldRecorder struct {
	*fakeLoopRecorder
	mu2          sync.Mutex
	fail         bool
	eraseOnAdd   bool
	erased       map[string]bool
	beforeLookup func()
}

//nolint:gocritic // The Recorder interface takes VoiceItem by value.
func (r *heldRecorder) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	r.mu2.Lock()
	defer r.mu2.Unlock()
	if r.fail {
		return 0, false, errors.New("store unavailable")
	}
	if r.eraseOnAdd {
		return 0, false, storage.ErrVoiceItemErased
	}
	if r.erased[item.EventID] {
		return 0, false, storage.ErrVoiceItemErased
	}
	if item.Kind == "reply" && item.EventID != "" {
		items := r.all()
		for i := range items {
			old := &items[i]
			if old.Kind == "reply" && old.EventID == item.EventID {
				return old.ID, false, nil
			}
		}
	}
	return r.fakeLoopRecorder.AddVoiceItem(item)
}
func (r *heldRecorder) VoiceItemByEvent(id string) (storage.VoiceItem, bool, error) {
	if r.beforeLookup != nil {
		r.beforeLookup()
	}
	items := r.all()
	for i := range items {
		item := &items[i]
		if item.Kind == "message" && item.EventID == id {
			return *item, true, nil
		}
	}
	return storage.VoiceItem{}, false, nil
}
func (r *heldRecorder) VoiceReplyByEvent(id string) (storage.VoiceItem, bool, error) {
	r.mu2.Lock()
	defer r.mu2.Unlock()
	if r.erased[id] {
		return storage.VoiceItem{}, false, storage.ErrVoiceItemErased
	}
	items := r.all()
	for i := range items {
		item := &items[i]
		if item.Kind == "reply" && item.EventID == id {
			return *item, true, nil
		}
	}
	return storage.VoiceItem{}, false, nil
}
func (r *heldRecorder) eraseReplies() {
	r.mu2.Lock()
	defer r.mu2.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.erased == nil {
		r.erased = make(map[string]bool)
	}
	for i := range r.items {
		if r.items[i].Kind == "reply" {
			r.erased[r.items[i].EventID] = true
		}
	}
	r.items = slices.DeleteFunc(r.items, func(item storage.VoiceItem) bool { return item.Kind == "reply" })
}
func (r *heldRecorder) ClearHeld(session string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.items {
		if r.items[i].SessionID == session {
			r.items[i].Held = false
		}
	}
	return nil
}

type sendingTools struct {
	*fakeLoopTools
	sending bool
}

func (s *sendingTools) Sending() bool { return s.sending }

func heldRig(t *testing.T) (*loopRig, *heldRecorder, *fakeWaitingLight) {
	t.Helper()
	light := &fakeWaitingLight{}
	var rec *heldRecorder
	r := newLoopRig(t, true, func(c *LoopConfig, r *loopRig) {
		rec = &heldRecorder{fakeLoopRecorder: r.rec}
		c.Recorder = rec
		c.Waiting = light
		c.Red = func() bool { return true }
	})
	return r, rec, light
}
func message() *envoy.Message {
	return &envoy.Message{EventID: "reply-1", SourceSession: "agent-1", Text: "The bridge is ready.", IssuedAt: loopBase}
}
func heldRows(rec *heldRecorder) []storage.VoiceItem {
	var out []storage.VoiceItem
	items := rec.all()
	for i := range items {
		if items[i].Held {
			out = append(out, items[i])
		}
	}
	return out
}
func TestAReplyGoesInAsThinkingWithTheSoundAndLED2(t *testing.T) {
	runParallel(t)
	r, rec, light := heldRig(t)
	c := r.wake("check the bridge")
	c.toldAtOpen(t)
	id, _, _ := rec.AddVoiceItem(storage.VoiceItem{SessionID: "sess-1", Kind: "message", Act: "a1", EventID: "ask-1", Exchange: 1, At: loopBase})
	m := message()
	m.InReplyTo = "ask-1"
	if err := r.l.Deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	rows := heldRows(rec)
	if len(rows) != 1 || rows[0].ReplyTo == nil || *rows[0].ReplyTo != id || rows[0].Text != m.Text {
		t.Fatalf("held replies: %+v", rows)
	}
	if !light.lit() {
		t.Fatal("answer did not light LED 2")
	}
	eventually(t, "answer context", func() bool {
		return slices.ContainsFunc(c.contextsNow(), func(s string) bool { return strings.Contains(s, m.Text) })
	})
	r.oneAnswerSound("the reply")
	r.clock.Advance(60 * time.Second)
	if light.lit() {
		t.Fatal("LED 2 still on after 60 seconds")
	}
}
func TestTheSameMessageDeliveredTwiceIsHeldOnce(t *testing.T) {
	runParallel(t)
	r, rec, light := heldRig(t)
	c := r.wake("check the bridge")
	c.toldAtOpen(t) // so the failure below is the reply's own context
	m := message()
	c.mu.Lock()
	c.contextError = m.Text
	c.mu.Unlock()
	if err := r.l.Deliver(context.Background(), m); err == nil {
		t.Fatal("failed context acknowledged")
	}
	if rows := heldRows(rec); len(rows) != 1 {
		t.Fatalf("first insert: %+v", rows)
	}
	eventually(t, "first answer sound", func() bool { return r.count("answer_chime") > 0 })
	if err := r.l.Deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if rows := heldRows(rec); len(rows) != 1 {
		t.Fatalf("duplicate replies: %+v", rows)
	}
	if got := light.callsCopy(); len(got) != 1 {
		t.Fatalf("duplicate flashed LED: %v", got)
	}
	r.oneAnswerSound("the reply and its duplicate")
	var count int
	for _, text := range c.contextsNow() {
		if strings.Contains(text, m.Text) {
			count++
		}
	}
	if count != 2 {
		t.Fatalf("context called %d times, want failed attempt and retry", count)
	}
}

// TestUncertainSpeechSeedsOnlyWhatIsHeld fails if a new session's seed holds an
// answer of unknown delivery that no held result keeps, or lacks one that a
// wake left unknown and that waits as a held result.
func TestUncertainSpeechSeedsOnlyWhatIsHeld(t *testing.T) {
	runParallel(t)
	r, rec, _ := heldRig(t)
	for _, item := range []storage.VoiceItem{
		{SessionID: "sess-1", Kind: "said", Speech: 1, Text: "late answer", Held: true, Status: storage.VoiceDeliveryHeld},
		{SessionID: "sess-1", Kind: "said", Speech: 2, Text: "unconfirmed answer", Status: storage.VoiceDeliveryUnknown},
		{SessionID: "sess-1", Kind: "said", Speech: 3, Text: "answer a wake cut", Held: true, Status: storage.VoiceDeliveryUnknown},
	} {
		if _, inserted, err := rec.AddVoiceItem(item); err != nil || !inserted {
			t.Fatalf("store control %q: inserted=%t err=%v", item.Text, inserted, err)
		}
	}
	c := r.wake("what is held")
	var held []string
	for _, result := range c.start.Seed.Held {
		held = append(held, result.Text)
	}
	if want := []string{"late answer", "answer a wake cut"}; !slices.Equal(held, want) {
		t.Fatalf("the seed holds %q, want %q", held, want)
	}
}

func TestHeldResultsEndWithTheRecorderSession(t *testing.T) {
	runParallel(t)
	r, rec, _ := heldRig(t)
	if err := r.l.Deliver(context.Background(), message()); err != nil {
		t.Fatal(err)
	}
	c := r.wake("what is held")
	if len(c.start.Seed.Held) != 1 {
		t.Fatalf("seed: %+v", c.start.Seed.Held)
	}
	r.endSession()
	drainRecord(t, r)
	if rows := heldRows(rec); len(rows) != 0 {
		t.Fatalf("held after end: %+v", rows)
	}
}
func TestOldSessionEndDoesNotExtinguishNewSessionResult(t *testing.T) {
	runParallel(t)
	r, _, light := heldRig(t)
	r.startSession("sess-2")
	if err := r.l.Deliver(context.Background(), message()); err != nil {
		t.Fatal(err)
	}
	r.l.SessionEnded("sess-1")
	if !light.lit() {
		t.Fatal("old session end extinguished the new session's result")
	}
}
func TestAReplyAfterTheSessionEndedIsNotHeld(t *testing.T) {
	runParallel(t)
	r, rec, _ := heldRig(t)
	id, _, _ := rec.AddVoiceItem(storage.VoiceItem{SessionID: "sess-1", Kind: "message", Act: "a1", EventID: "ask-1", Exchange: 2, At: loopBase})
	r.endSession()
	m := message()
	m.InReplyTo = "ask-1"
	if err := r.l.Deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	rows := rec.rows("reply")
	if len(rows) != 1 || rows[0].Held || rows[0].ReplyTo == nil || *rows[0].ReplyTo != id {
		t.Fatalf("late reply: %+v", rows)
	}
}
func TestAMessageWithNoMeetingIsAnsweredAndNotStored(t *testing.T) {
	runParallel(t)
	var notice string
	r, rec, _ := heldRig(t)
	r.l.cfg.Notice = func(_ context.Context, to, reply, text string) error {
		notice = to + " " + reply + " " + text
		return nil
	}
	r.endSession()
	m := message()
	if err := r.l.Deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if len(rec.rows("reply")) != 0 || !strings.Contains(notice, "nobody heard") || !strings.Contains(notice, m.EventID) {
		t.Fatalf("notice %q, rows %+v", notice, rec.rows("reply"))
	}
}

// TestAMessageWithNoSenderIsAcknowledged fails if a message that names
// nobody to tell is left unacknowledged, on either path that tells a sender
// that nobody heard it: no meeting recording, and a reply whose message the
// unit does not know. Envoy delivers a frame the host does not acknowledge
// again and again, with the session's resume point pinned below it across
// restarts. A message with no sender session and no Dispatch delivery to
// answer names nobody, so the voice takes it and says so in its log; a
// message Dispatch delivered is answered there instead
// (TestNobodyHeardItIsToldWhereTheMessageCameFrom).
func TestAMessageWithNoSenderIsAcknowledged(t *testing.T) {
	runParallel(t)
	notices := 0
	r, rec, _ := heldRig(t)
	r.l.cfg.Notice = func(_ context.Context, to, _, _ string) error {
		notices++
		// The unit's own sender refuses a message to nobody, as Envoy does.
		return envoy.ValidSessionID(to)
	}
	r.endSession()
	for _, replyTo := range []string{"", "a message the unit does not know"} {
		m := message()
		m.SourceSession = ""
		m.InReplyTo = replyTo
		if err := r.l.Deliver(context.Background(), m); err != nil {
			t.Fatalf("a message with no sender session, in reply to %q: %v", replyTo, err)
		}
	}
	if notices != 0 || len(rec.rows("reply")) != 0 {
		t.Fatalf("notices %d, rows %+v, want neither", notices, rec.rows("reply"))
	}
}
func TestFailedNoticeIsNotAcked(t *testing.T) {
	runParallel(t)
	r, _, _ := heldRig(t)
	r.l.cfg.Notice = func(context.Context, string, string, string) error { return errors.New("notice unavailable") }
	r.endSession()
	if err := r.l.Deliver(context.Background(), message()); err == nil {
		t.Fatal("failed notice acknowledged")
	}
}
func TestAMessageTheStoreCannotWriteIsNotAcked(t *testing.T) {
	runParallel(t)
	r, rec, _ := heldRig(t)
	rec.fail = true
	if err := r.l.Deliver(context.Background(), message()); err == nil {
		t.Fatal("write failure acknowledged")
	}
}
func TestAReplyToAnUnknownMessageIsNotHeldAndTheSenderIsTold(t *testing.T) {
	runParallel(t)
	r, rec, _ := heldRig(t)
	var notice string
	r.l.cfg.Notice = func(_ context.Context, _, _, text string) error { notice = text; return nil }
	m := message()
	m.InReplyTo = "deleted-ask"
	if err := r.l.Deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if len(rec.rows("reply")) != 0 || !strings.Contains(notice, "deleted") {
		t.Fatalf("notice %q rows %+v", notice, rec.rows("reply"))
	}
}
func TestAReplyBeforeItsSendEndedIsNakked(t *testing.T) {
	runParallel(t)
	r, rec, _ := heldRig(t)
	r.l.cfg.Tools = &sendingTools{fakeLoopTools: r.tools, sending: true}
	m := message()
	m.InReplyTo = "ask-1"
	if err := r.l.Deliver(context.Background(), m); err == nil {
		t.Fatal("unresolved reply acknowledged during send")
	}
	if len(rec.rows("reply")) != 0 {
		t.Fatal("unresolved reply stored")
	}
}
func TestARowCommittedBetweenTheTwoReadsIsNotLost(t *testing.T) {
	runParallel(t)
	r, rec, _ := heldRig(t)
	r.l.cfg.Tools = &sendingTools{fakeLoopTools: r.tools, sending: true}
	rec.beforeLookup = func() {
		rec.beforeLookup = nil
		_, _, _ = rec.AddVoiceItem(storage.VoiceItem{SessionID: "sess-1", Kind: "message", Act: "a1", EventID: "ask-1", At: loopBase})
	}
	m := message()
	m.InReplyTo = "ask-1"
	if err := r.l.Deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if len(heldRows(rec)) != 1 {
		t.Fatal("committed message was not found")
	}
}
func TestGenuineLateAnswerSeedsReplacementConversation(t *testing.T) {
	runParallel(t)
	r, rec, _ := heldRig(t)
	c := r.wake("what happened")
	c.setPending(1)
	r.quietPastWork()
	c.say(t, "The bridge is ready.")
	c.barrier(t)
	r.clock.Advance(loopSaidSettle)
	drainRecord(t, r)
	if !slices.ContainsFunc(heldRows(rec), func(i storage.VoiceItem) bool {
		return i.Text == "The bridge is ready." && i.Status != storage.VoiceDeliveryUnknown
	}) {
		t.Fatal("control: the genuine late answer was not held")
	}
	c.send(TalkEvent{Kind: Closed})
	c.endEvents()
	eventually(t, "the first conversation to close", c.isClosed)
	next := r.wake("what is held")
	if !slices.ContainsFunc(next.start.Seed.Held, func(result storage.HeldResultRows) bool { return result.Text == "The bridge is ready." }) {
		t.Fatalf("replacement seed did not hold the late answer: %+v", next.start.Seed.Held)
	}
}

// TestANewSessionIsSeededAHeldAnswerInPiecesAsOne fails if a conversation
// that opens after a late answer was held in pieces is seeded a held result
// for each piece, as the Deepgram agent then gives each to its model as an
// answer of its own, or with the pieces' words joined otherwise than the
// voice said them.
func TestANewSessionIsSeededAHeldAnswerInPiecesAsOne(t *testing.T) {
	runParallel(t)
	r, rec, _ := heldRig(t)
	c := r.wake("what happened")
	c.setPending(1)
	r.quietPastWork()
	sayHeldInPieces(t, r, c, "Merged", " the", " refact", "oring.")
	if held := heldTexts(rec); len(held) < 2 {
		t.Fatalf("control: the late answer is held as %q, want several rows", held)
	}
	c.send(TalkEvent{Kind: Closed})
	c.endEvents()
	eventually(t, "the first conversation to close", c.isClosed)
	next := r.wake("what is held")
	var seeded []string
	for _, result := range next.start.Seed.Held {
		seeded = append(seeded, result.Text)
	}
	if want := []string{"Merged the refactoring."}; !slices.Equal(seeded, want) {
		t.Fatalf("the new conversation was seeded the held results %q, want %q", seeded, want)
	}
}

// TestALateAnswerIsHeldAndPlaysOnGoAhead fails if a late answer is not held
// with LED 2 and its sound, does not play on "Wispr, go ahead", or still
// waits once the room heard it: LED 2 still flashing, or the record still
// holding it, so that wispr_state lists it and the next "go ahead" plays it
// again (INFRA-4592: "Done: INFRA-4592" kept LED 2 flashing after GPT-Live
// told the room the comment was posted). Its control is an answer of other
// words in the same exchange, which leaves the result waiting.
func TestALateAnswerIsHeldAndPlaysOnGoAhead(t *testing.T) {
	runParallel(t)
	r, rec, light := heldRig(t)
	c := r.wake("what happened")
	c.setPending(1)
	r.quietPastWork()
	c.say(t, "The bridge is ready.")
	c.barrier(t)
	r.clock.Advance(loopSaidSettle)
	drainRecord(t, r)
	waiting := func() bool {
		return slices.ContainsFunc(heldRows(rec), func(i storage.VoiceItem) bool { return i.Text == "The bridge is ready." })
	}
	if !waiting() {
		t.Fatalf("late answer not held: %+v", rec.all())
	}
	if !light.lit() {
		t.Fatal("late answer did not light LED 2")
	}
	eventually(t, "late answer sound", func() bool { return r.count("answer_chime") > 0 })
	if n := r.count("answer_chime"); n != 1 {
		t.Fatalf("the late answer played %d answer sounds, want one", n)
	}
	_, dropped := c.spoken()
	if !slices.Contains(dropped, "The bridge is ready.") {
		t.Fatalf("late audio was not dropped: %v", dropped)
	}
	r.hear("Wispr, go ahead", true)
	eventually(t, "audio released for the next exchange", func() bool { return !c.isHeld() })
	c.say(t, "The budget is fine.")
	drainRecord(t, r)
	if !waiting() || !light.lit() {
		t.Fatalf("control: an answer of other words ended the held result (held %v, LED 2 %v)", waiting(), light.lit())
	}
	c.say(t, "The bridge is ready.")
	played, _ := c.spoken()
	if !slices.Contains(played, "The bridge is ready.") {
		t.Fatalf("answer did not play on go ahead: %v", played)
	}
	drainRecord(t, r)
	if waiting() {
		t.Fatal("the result the room heard still waits in the record")
	}
	if light.lit() {
		t.Fatal("LED 2 still flashes once the room heard the only held result")
	}
}

// sayHeldInPieces has c say pieces as one speech while its audio is held, as
// GPT-Live reports a late answer: each piece is decided held on its own and
// written to the record before the next one comes.
func sayHeldInPieces(t *testing.T, r *loopRig, c *fakeTalk, pieces ...string) {
	t.Helper()
	id := c.nextSpeech()
	if !c.send(TalkEvent{Kind: SpeechStarted, Speech: id}) {
		t.Fatal("the loop did not take the speech's start")
	}
	for i, text := range pieces {
		key := fmt.Sprintf("piece-%d-%d", id, i)
		if !c.send(TalkEvent{Kind: Said, Text: text, Speech: id, Fragment: key}) ||
			!c.send(TalkEvent{Kind: Delivered, Speech: id, Fragments: []string{key}, Outcome: OutcomeHeld}) {
			t.Fatalf("the loop did not take piece %q", text)
		}
		r.clock.Advance(loopSaidSettle)
		drainRecord(t, r)
	}
	if !c.send(TalkEvent{Kind: SpeechEnded, Speech: id}) {
		t.Fatal("the loop did not take the speech's end")
	}
	drainRecord(t, r)
}

// heldTexts is the text of each row the record still holds.
func heldTexts(rec *heldRecorder) []string {
	rows := heldRows(rec)
	out := make([]string, 0, len(rows))
	for i := range rows {
		out = append(out, rows[i].Text)
	}
	return out
}

// TestAHeldAnswerInPiecesEndsOnceTheRoomHeardIt fails if a late answer that
// the voice said in pieces, each held on its own, still waits once the room
// heard the voice say most of its words in other words: the record still
// holds a piece the voice did not say again ("Posted:") or one with no word
// ("-"), or LED 2 still flashes. Its controls: the answer is held in several
// rows and lights LED 2, and an answer of other words leaves it waiting.
func TestAHeldAnswerInPiecesEndsOnceTheRoomHeardIt(t *testing.T) {
	runParallel(t)
	r, rec, light := heldRig(t)
	c := r.wake("post a note on XYZ-37")
	c.setPending(1)
	r.quietPastWork()
	sayHeldInPieces(t, r, c, "Posted:", " XYZ", "-", "three", " seven.")
	if held := heldTexts(rec); len(held) < 2 || !light.lit() {
		t.Fatalf("control: the late answer is held as %q with LED 2 lit %v, want several rows and LED 2 lit", held, light.lit())
	}
	r.hear("Wispr, go ahead", true)
	eventually(t, "audio released for the next exchange", func() bool { return !c.isHeld() })
	c.say(t, "The budget is fine.")
	drainRecord(t, r)
	if len(heldTexts(rec)) == 0 || !light.lit() {
		t.Fatalf("control: an answer of other words ended the held answer (held %q, LED 2 %v)", heldTexts(rec), light.lit())
	}
	c.say(t, "Your note on XYZ-37 is up.")
	drainRecord(t, r)
	if held := heldTexts(rec); len(held) != 0 || light.lit() {
		t.Fatalf("once the room heard the answer, the record holds %q and LED 2 lit is %v; want nothing held and LED 2 off", held, light.lit())
	}
}

// TestAHeldAnswerSplitMidWordEndsOnceTheRoomHeardIt fails if a late answer
// whose pieces split words, as GPT-Live's transcript deltas do, still waits
// once the room heard the voice say it word for word: its pieces read as
// words no one said ("brid", "ge"), a space the voice sent as a piece of its
// own is lost ("bridgeis"), or LED 2 still flashes. Its controls: pieces split
// between words end the same, and split pieces of an answer the room did not
// hear keep waiting.
func TestAHeldAnswerSplitMidWordEndsOnceTheRoomHeardIt(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name   string
		pieces []string
		heard  string
		ends   bool
	}{
		{"pieces split words", []string{"The brid", "ge is rea", "dy."}, "The bridge is ready.", true},
		{"a word in three pieces", []string{"The brid", "g", "e is rea", "dy."}, "The bridge is ready.", true},
		{"a word split after a filler word", []string{"Merged", " the", " refact", "oring."}, "Merged the refactoring.", true},
		{"a space in a piece of its own", []string{"The bridge", " ", "is ready."}, "The bridge is ready.", true},
		{"control: pieces split between words", []string{"The bridge", " is", " ready."}, "The bridge is ready.", true},
		{"control: split pieces, other words heard", []string{"The brid", "ge is rea", "dy."}, "The budget is fine.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, rec, light := heldRig(t)
			c := r.wake("check the bridge")
			c.setPending(1)
			r.quietPastWork()
			sayHeldInPieces(t, r, c, tc.pieces...)
			if held := heldTexts(rec); len(held) < 2 || !light.lit() {
				t.Fatalf("control: held %q, LED 2 lit %v", held, light.lit())
			}
			r.hear("Wispr, go ahead", true)
			eventually(t, "audio released", func() bool { return !c.isHeld() })
			c.say(t, tc.heard)
			drainRecord(t, r)
			held := heldTexts(rec)
			if ended := len(held) == 0 && !light.lit(); ended != tc.ends {
				t.Fatalf("the room heard %q: the record holds %q and LED 2 lit is %v; want ended %v", tc.heard, held, light.lit(), tc.ends)
			}
		})
	}
}

// pendingSaid returns the said rows of rec still waiting for their delivery
// decision.
func pendingSaid(rec *heldRecorder) []storage.VoiceItem {
	var out []storage.VoiceItem
	items := rec.all()
	for i := range items {
		if items[i].Kind == "said" && items[i].Status == storage.VoiceDeliveryPending {
			out = append(out, items[i])
		}
	}
	return out
}

// TestASpaceBeforeAnotherSpeechStartsStillJoinsItsAnswer fails if a space
// GPT-Live sent as a piece of its own is lost when another speech starts
// before the answer's next piece: the answer then reads "Helloworld.".
func TestASpaceBeforeAnotherSpeechStartsStillJoinsItsAnswer(t *testing.T) {
	runParallel(t)
	r, rec, _ := heldRig(t)
	c := r.wake("what happened")
	c.setPending(1)
	r.quietPastWork()
	const answer, other = 501, 502
	held := func(key, text string) {
		t.Helper()
		if !c.send(TalkEvent{Kind: Said, Speech: answer, Fragment: key, Text: text}) ||
			!c.send(TalkEvent{Kind: Delivered, Speech: answer, Fragments: []string{key}, Outcome: OutcomeHeld}) {
			t.Fatalf("the loop did not take piece %q", text)
		}
		r.clock.Advance(loopSaidSettle)
		drainRecord(t, r)
	}
	c.send(TalkEvent{Kind: SpeechStarted, Speech: answer})
	held("hello", "Hello")
	held("space", " ")
	c.send(TalkEvent{Kind: SpeechStarted, Speech: other})
	held("world", "world.")
	if got, want := storage.HeldResultTexts(rec.all()), []string{"Hello world."}; !slices.Equal(got, want) {
		t.Fatalf("held results = %q, want %q", got, want)
	}
}

// TestAPendingAnswerIsJoinedWhateverOrderItsPiecesAreDecidedIn fails if a
// late answer written while undecided, then decided piece by piece in any
// order, leaves a row undecided (a split that leaves a written row a space
// alone, which then held words another row holds too), or joins its pieces
// otherwise than the voice sent them (a space decided after the next piece's
// row was written, "The bridgeis ready.").
func TestAPendingAnswerIsJoinedWhateverOrderItsPiecesAreDecidedIn(t *testing.T) {
	runParallel(t)
	pieces := []string{"The bridge", " ", "is ready."}
	for _, order := range [][]int{{0, 1, 2}, {2, 1, 0}, {1, 0, 2}, {0, 2, 1}} {
		t.Run(fmt.Sprint(order), func(t *testing.T) {
			r, rec, _ := heldRig(t)
			c := r.wake("check the bridge")
			c.toldAtOpen(t) // its read of the record ends the run of words that wait then
			c.setPending(1)
			r.quietPastWork()
			const speech = 601
			c.send(TalkEvent{Kind: SpeechStarted, Speech: speech})
			for i, text := range pieces {
				if !c.send(TalkEvent{Kind: Said, Speech: speech, Fragment: fmt.Sprint(i), Text: text}) {
					t.Fatalf("the loop did not take piece %q", text)
				}
			}
			r.clock.Advance(loopSaidSettle)
			drainRecord(t, r)
			if n := len(pendingSaid(rec)); n != 1 {
				t.Fatalf("control: the undecided answer is in %d pending rows, want 1: %+v", n, rec.all())
			}
			for _, i := range order {
				if !c.send(TalkEvent{Kind: Delivered, Speech: speech, Fragments: []string{fmt.Sprint(i)}, Outcome: OutcomeHeld}) {
					t.Fatalf("the loop did not take the decision of piece %d", i)
				}
				r.clock.Advance(loopSaidSettle)
				drainRecord(t, r)
			}
			if pending := pendingSaid(rec); len(pending) != 0 {
				t.Fatalf("decided pieces left rows pending: %+v", pending)
			}
			if got, want := storage.HeldResultTexts(rec.all()), []string{"The bridge is ready."}; !slices.Equal(got, want) {
				t.Fatalf("held results = %q, want %q", got, want)
			}
		})
	}
}

// TestAWakeTellsAHeldAnswerInPiecesAsOneResult fails if the voice is told, at
// a wake, a late answer it said in pieces as a held result for each piece the
// record keeps, not as one, or with a space inside a word a piece split.
func TestAWakeTellsAHeldAnswerInPiecesAsOneResult(t *testing.T) {
	runParallel(t)
	r, _, _ := heldRig(t)
	c := r.wake("post a note on XYZ-37")
	c.toldAtOpen(t)
	c.setPending(1)
	r.quietPastWork()
	sayHeldInPieces(t, r, c, "Post", "ed:", " XYZ", "-", "three", " seven.")
	from := len(c.contextsNow())
	r.hear("Wispr, go ahead", true)
	var told string
	eventually(t, "the held results told at the wake", func() bool {
		for _, s := range c.contextsNow()[from:] {
			if strings.Contains(s, "XYZ") {
				told = s
				return true
			}
		}
		return false
	})
	if want := HeldResultsContext([]string{"Posted: XYZ-three seven."}); told != want {
		t.Fatalf("the voice was told %q, want %q", told, want)
	}
}

// TestAHeldAnswerOfNoWordsEndsOnceTheRoomHearsTheVoice fails if a late
// answer that holds no content word still waits, with LED 2 flashing, once
// the room heard the voice speak after it: no words of Wispr can hold most of
// none. Its control: the answer is held and lights LED 2 until then.
func TestAHeldAnswerOfNoWordsEndsOnceTheRoomHearsTheVoice(t *testing.T) {
	runParallel(t)
	r, rec, light := heldRig(t)
	c := r.wake("what happened")
	c.setPending(1)
	r.quietPastWork()
	sayHeldInPieces(t, r, c, "So,", " it", " is.")
	if held := heldTexts(rec); len(held) == 0 || !light.lit() {
		t.Fatalf("control: the late answer is held as %q with LED 2 lit %v, want it held and LED 2 lit", held, light.lit())
	}
	r.hear("Wispr, go ahead", true)
	eventually(t, "audio released for the next exchange", func() bool { return !c.isHeld() })
	c.say(t, "The budget is fine.")
	drainRecord(t, r)
	if held := heldTexts(rec); len(held) != 0 || light.lit() {
		t.Fatalf("once the room heard the voice after the answer, the record holds %q and LED 2 lit is %v; want nothing held and LED 2 off", held, light.lit())
	}
}

// TestTwoHeldAnswersOfOneExchangeEndOnlyAsTheRoomHearsEach fails if a late
// answer stops waiting once the room heard another late answer of the same
// exchange: the record holds nothing of "Zed closed.", LED 2 is off, or the
// next wake does not tell the voice of it, although the room never heard it.
// It also fails if the go-ahead does not tell the voice both.
// Its control: once the room hears it too, nothing waits.
func TestTwoHeldAnswersOfOneExchangeEndOnlyAsTheRoomHearsEach(t *testing.T) {
	runParallel(t)
	r, rec, light := heldRig(t)
	c := r.wake("two things")
	c.toldAtOpen(t)
	c.setPending(1)
	r.quietPastWork()
	sayHeldInPieces(t, r, c, "The nightly build", " is green on every runner today.")
	sayHeldInPieces(t, r, c, "Zed", " closed.")
	r.hear("Wispr, go ahead", true)
	eventually(t, "audio released for the next exchange", func() bool { return !c.isHeld() })
	both := HeldResultsContext([]string{"The nightly build is green on every runner today.", "Zed closed."})
	eventually(t, "the go-ahead tells the voice both answers", func() bool { return slices.Contains(c.contextsNow(), both) })
	// Only then does the room hear the first answer: told after that, the
	// go-ahead's held results read as the next wake's do.
	c.say(t, "The nightly build is green on every runner today.")
	drainRecord(t, r)
	if held := heldTexts(rec); !slices.Equal(held, []string{"Zed", " closed."}) || !light.lit() {
		t.Fatalf("once the room heard only the first answer, the record holds %q and LED 2 lit is %v; want the second answer held and LED 2 lit", held, light.lit())
	}
	c.setPending(0)
	r.quiet()
	from := len(c.contextsNow())
	r.hear("Wispr, anything else?", true)
	want := HeldResultsContext([]string{"Zed closed."})
	eventually(t, "the next wake tells the voice the answer the room has not heard", func() bool {
		return slices.Contains(c.contextsNow()[from:], want)
	})
	c.say(t, "Zed is closed.")
	drainRecord(t, r)
	if held := heldTexts(rec); len(held) != 0 || light.lit() {
		t.Fatalf("control: once the room heard both answers, the record holds %q and LED 2 lit is %v", held, light.lit())
	}
}

// clearFailingRecorder refuses, once, the first end of a held result that
// names row fail, and ends none of its rows then.
type clearFailingRecorder struct {
	*heldRecorder
	fail   atomic.Int64
	failed atomic.Bool
}

func (r *clearFailingRecorder) ClearHeldResult(ids []int64) error {
	if slices.Contains(ids, r.fail.Load()) && r.failed.CompareAndSwap(false, true) {
		return errors.New("store unavailable")
	}
	return r.heldRecorder.ClearHeldResult(ids)
}

// TestAFailedEndLeavesTheWholeHeldAnswerWaiting fails if a write that cannot
// end a held answer the room heard ends some of its rows and leaves the
// others, which then wait as an answer of their own that the room may never
// hear again. Its controls: the write was refused, and the room hearing the
// answer again ends it whole.
func TestAFailedEndLeavesTheWholeHeldAnswerWaiting(t *testing.T) {
	runParallel(t)
	r, rec, light := heldRig(t)
	failing := &clearFailingRecorder{heldRecorder: rec}
	r.l.cfg.Recorder = failing
	c := r.wake("post a note on XYZ-37")
	c.setPending(1)
	r.quietPastWork()
	sayHeldInPieces(t, r, c, "Posted:", " XYZ", "-", "three", " seven.")
	rows := heldRows(rec)
	if len(rows) < 2 {
		t.Fatalf("control: the late answer is held in %d rows, want several", len(rows))
	}
	failing.fail.Store(rows[1].ID)
	r.hear("Wispr, go ahead", true)
	eventually(t, "audio released for the next exchange", func() bool { return !c.isHeld() })
	c.say(t, "Your note on XYZ-37 is up.")
	drainRecord(t, r)
	if !failing.failed.Load() {
		t.Fatal("control: no end of the held answer was refused")
	}
	if held := heldTexts(rec); len(held) != len(rows) || !light.lit() {
		t.Fatalf("after a refused end, the record holds %q of its %d rows and LED 2 lit is %v; want every row held and LED 2 lit", held, len(rows), light.lit())
	}
	c.say(t, "Your note on XYZ-37 is up.")
	drainRecord(t, r)
	if held := heldTexts(rec); len(held) != 0 || light.lit() {
		t.Fatalf("control: the room heard the answer again, the record holds %q and LED 2 lit is %v", held, light.lit())
	}
}

// TestAReplyIsTimedByItsArrivalOnTheUnit fails if an agent's reply is timed
// by the sender's clock: 5 s ahead, the voice telling the room the reply just
// after it arrived does not end it, and LED 2 flashes on; 5 s behind, words
// the room heard before it arrived end it, though the room has not heard it.
func TestAReplyIsTimedByItsArrivalOnTheUnit(t *testing.T) {
	runParallel(t)
	t.Run("sender's clock ahead", func(t *testing.T) {
		r, rec, light := heldRig(t)
		c := r.wake("check the bridge")
		m := message()
		m.IssuedAt = r.clock.Now().Add(5 * time.Second)
		if err := r.l.Deliver(context.Background(), m); err != nil {
			t.Fatal(err)
		}
		if held := heldTexts(rec); len(held) != 1 || !light.lit() {
			t.Fatalf("control: the reply is held as %q with LED 2 lit %v", held, light.lit())
		}
		r.clock.Advance(time.Second)
		c.say(t, "The bridge is ready.")
		drainRecord(t, r)
		if held := heldTexts(rec); len(held) != 0 || light.lit() {
			t.Fatalf("the room heard the reply after it arrived, yet the record holds %q and LED 2 lit is %v", held, light.lit())
		}
	})
	t.Run("sender's clock behind", func(t *testing.T) {
		r, rec, light := heldRig(t)
		c := r.wake("check the bridge")
		c.say(t, "The bridge is ready.")
		drainRecord(t, r)
		r.clock.Advance(time.Second)
		m := message()
		m.IssuedAt = r.clock.Now().Add(-5 * time.Second)
		if err := r.l.Deliver(context.Background(), m); err != nil {
			t.Fatal(err)
		}
		r.clock.Advance(time.Second)
		c.say(t, "The budget is fine.")
		drainRecord(t, r)
		if held := heldTexts(rec); len(held) != 1 || !light.lit() {
			t.Fatalf("the room heard nothing of the reply after it arrived, yet the record holds %q and LED 2 lit is %v; want it held and LED 2 lit", held, light.lit())
		}
	})
}

// TestGoAheadIsToldOnlyTheUnheardResult fails if the voice, on "Wispr, go
// ahead" or as a new conversation opens, is not told which result the room
// has not heard, apart from the answers it heard, or is still told of one
// the room heard since (INFRA-4592: told only that "results of earlier
// requests are held", GPT-Live repeated an answer the room heard before it
// spoke the held one).
func TestGoAheadIsToldOnlyTheUnheardResult(t *testing.T) {
	runParallel(t)
	r, _, _ := heldRig(t)
	// toldHeld waits for a context told to c after its first from that names
	// the held result, and fails if one names the answer the room heard.
	toldHeld := func(c *fakeTalk, from int) {
		t.Helper()
		eventually(t, "the voice told the result the room has not heard", func() bool {
			return slices.ContainsFunc(c.contextsNow()[from:], func(s string) bool { return strings.Contains(s, "The bridge is ready.") })
		})
		for _, s := range c.contextsNow()[from:] {
			if strings.Contains(s, "It is in review.") {
				t.Fatalf("the voice was told %q, which names an answer the room heard", s)
			}
		}
	}
	c := r.wake("what is happening?")
	c.toldAtOpen(t)
	c.say(t, "It is in review.")
	c.setPending(1)
	r.quietPastWork()
	c.say(t, "The bridge is ready.")
	c.barrier(t)
	r.clock.Advance(loopSaidSettle)
	drainRecord(t, r)
	from := len(c.contextsNow())
	r.hear("Wispr, go ahead", true)
	toldHeld(c, from)
	c.setPending(0)
	c.send(TalkEvent{Kind: Closed})
	c.endEvents()
	eventually(t, "the first conversation to close", c.isClosed)
	next := r.wake("go ahead")
	toldHeld(next, 0)
	next.say(t, "The bridge is ready.")
	drainRecord(t, r)
	r.quiet()
	from = len(next.contextsNow())
	r.hear("Wispr, go ahead", true)
	eventually(t, "the held results told at the next wake", func() bool { return len(next.contextsNow()) > from })
	for _, s := range next.contextsNow()[from:] {
		if strings.Contains(s, "The bridge is ready.") {
			t.Fatalf("the voice was told %q once the room heard that result", s)
		}
	}
}

func TestHeldAnswerSoundRequiresRedLight(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name string
		red  func() bool
	}{
		{"false", func() bool { return false }},
		{"unavailable", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, rec, _ := heldRig(t)
			r.l.cfg.Red = tc.red
			if err := r.l.Deliver(context.Background(), message()); err != nil {
				t.Fatal(err)
			}
			if len(heldRows(rec)) != 1 {
				t.Fatal("result was not held")
			}
			time.Sleep(100 * time.Millisecond)
			if n := r.count("answer_chime"); n != 0 {
				t.Fatalf("answer sound played %d times without red", n)
			}
		})
	}
}

func TestRedeliveryAfterMeetingChangeDoesNotReachTheNewMeeting(t *testing.T) {
	runParallel(t)
	r, rec, _ := heldRig(t)
	m := message()
	if err := r.l.Deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	r.endSession()
	drainRecord(t, r)
	r.startSession("sess-2")
	c := r.wake("what happened")
	if err := r.l.Deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if rows := rec.rows("reply"); len(rows) != 1 || rows[0].SessionID != "sess-1" {
		t.Fatalf("redelivered rows: %+v", rows)
	}
	if slices.ContainsFunc(c.contextsNow(), func(s string) bool { return strings.Contains(s, m.Text) }) {
		t.Fatal("old meeting's answer reached new conversation")
	}
}

func TestDeletedReplyRedeliveryIsDropped(t *testing.T) {
	runParallel(t)
	r, rec, _ := heldRig(t)
	m := message()
	if err := r.l.Deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	rec.eraseReplies()
	r.l.SessionsDeleted([]string{"sess-1"})
	if err := r.l.Deliver(context.Background(), m); err != nil {
		t.Fatalf("erased event should be acknowledged: %v", err)
	}
	if len(rec.rows("reply")) != 0 {
		t.Fatal("deleted reply was recreated")
	}
}

func TestDeletedReplyWithNoMeetingIsNotNoticed(t *testing.T) {
	runParallel(t)
	r, rec, _ := heldRig(t)
	m := message()
	notices := 0
	r.l.cfg.Notice = func(context.Context, string, string, string) error { notices++; return nil }
	if err := r.l.Deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	rec.eraseReplies()
	r.endSession()
	drainRecord(t, r)
	if err := r.l.Deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if notices != 0 {
		t.Fatalf("erased reply produced %d notices", notices)
	}
}

func TestReplyErasedBetweenLookupAndInsertIsDropped(t *testing.T) {
	runParallel(t)
	r, rec, light := heldRig(t)
	c := r.wake("what happened")
	rec.eraseOnAdd = true
	if err := r.l.Deliver(context.Background(), message()); err != nil {
		t.Fatal(err)
	}
	if len(rec.rows("reply")) != 0 || light.lit() || slices.ContainsFunc(c.contextsNow(), func(s string) bool { return strings.Contains(s, message().Text) }) {
		t.Fatal("erased reply was recorded or announced")
	}
}

func TestSegmentDeletionDoesNotDuplicateRetainedReply(t *testing.T) {
	runParallel(t)
	r, rec, _ := heldRig(t)
	m := message()
	c := r.wake("check the bridge")
	if err := r.l.Deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	before := len(c.contextsNow())
	r.l.SegmentsDeleted("sess-1")
	if err := r.l.Deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if rows := rec.rows("reply"); len(rows) != 1 {
		t.Fatalf("segment deletion duplicated retained reply: %+v", rows)
	}
	if len(c.contextsNow()) != before {
		t.Fatal("reply re-entered a conversation invalidated by segment deletion")
	}
}

// TestNobodyHeardItIsToldWhereTheMessageCameFrom fails if the voice does not
// tell the sender of a message nobody heard on the road the message came by:
// a delivery of Dispatch's is answered in Dispatch, under the message its
// writer wrote, since Dispatch names no Envoy sender on it; an agent's Envoy
// message is answered to its session, as before. Both roads are checked on
// both paths that tell a sender: nothing recording, and a reply whose
// message the unit does not know (INFRA-9984).
func TestNobodyHeardItIsToldWhereTheMessageCameFrom(t *testing.T) {
	runParallel(t)
	address := &envoy.DispatchDelivery{ID: "730d61a9-1b8d-401b-b6c0-9c10dc12edde", Attempt: 2}
	for _, tc := range []struct {
		name      string
		dispatch  *envoy.DispatchDelivery
		sender    string
		replyTo   string
		wantWords string
	}{
		{"a message Dispatch delivered while nothing records", address, "", "", "nobody heard this message"},
		{"a Dispatch reply whose message the unit does not know", address, "", "a message the unit does not know", "deleted"},
		{"an agent's Envoy message while nothing records", nil, "agent-1", "", "nobody heard this message"},
		{"an agent's Envoy reply whose message the unit does not know", nil, "agent-1", "a message the unit does not know", "deleted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, rec, _ := heldRig(t)
			var answers, notices []string
			var answeredTo *envoy.DispatchDelivery
			r.l.cfg.Answer = func(_ context.Context, to *envoy.DispatchDelivery, text string) error {
				answeredTo, answers = to, append(answers, text)
				return nil
			}
			r.l.cfg.Notice = func(_ context.Context, to, inReplyTo, text string) error {
				notices = append(notices, to+" "+inReplyTo+" "+text)
				return nil
			}
			r.endSession()
			m := message()
			m.SourceSession, m.Dispatch, m.InReplyTo = tc.sender, tc.dispatch, tc.replyTo
			if err := r.l.Deliver(context.Background(), m); err != nil {
				t.Fatal(err)
			}
			if tc.dispatch != nil {
				if len(notices) != 0 {
					t.Errorf("Envoy notices %q, want none for a message Dispatch delivered", notices)
				}
				if len(answers) != 1 || !strings.Contains(answers[0], tc.wantWords) || answeredTo != tc.dispatch {
					t.Fatalf("answers %q to %+v, want one naming %q to %+v", answers, answeredTo, tc.wantWords, tc.dispatch)
				}
			} else {
				if len(answers) != 0 {
					t.Errorf("Dispatch answers %q, want none for a message an agent sent through Envoy", answers)
				}
				if len(notices) != 1 || !strings.Contains(notices[0], tc.wantWords) ||
					!strings.Contains(notices[0], m.SourceSession) || !strings.Contains(notices[0], m.EventID) {
					t.Fatalf("notices %q, want one to %s naming %q and the event", notices, m.SourceSession, tc.wantWords)
				}
			}
			if rows := rec.rows("reply"); len(rows) != 0 {
				t.Errorf("rows %+v, want a message nobody heard stored nowhere", rows)
			}
		})
	}
}

// TestAnAnswerDispatchDidNotTakeIsNotAcked fails if the voice acknowledges a
// message whose answer Dispatch did not take: Envoy would never deliver it
// again, and its writer would never be told. The frame stays unacknowledged,
// so Envoy delivers it again while it keeps the message.
func TestAnAnswerDispatchDidNotTakeIsNotAcked(t *testing.T) {
	runParallel(t)
	r, rec, _ := heldRig(t)
	r.l.cfg.Answer = func(context.Context, *envoy.DispatchDelivery, string) error {
		return errors.New("dispatch: unreachable")
	}
	r.endSession()
	m := message()
	m.SourceSession, m.Dispatch = "", &envoy.DispatchDelivery{ID: "msg-1", Attempt: 1}
	if err := r.l.Deliver(context.Background(), m); err == nil {
		t.Fatal("the voice acknowledged a message whose answer Dispatch did not take")
	}
	if rows := rec.rows("reply"); len(rows) != 0 {
		t.Errorf("rows %+v, want nothing stored", rows)
	}
}

// TestAnEventTheUnitOnlyFollowsTellsNobody fails if the voice tells anyone
// that nobody heard an event of Dispatch's it only follows, or holds it for a
// meeting as a message from someone. Dispatch names the agent that caused such
// an event as its source session, but that agent sent the voice no message:
// a held row that names a sender is owed a notice when its meeting ends.
func TestAnEventTheUnitOnlyFollowsTellsNobody(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name, replyTo string
		records       bool
		held          int
	}{
		{"nothing records", "", false, 0},
		{"a reply whose message the unit does not know", "a message the unit does not know", true, 0},
		{"a meeting records, which holds it from nobody", "", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, rec, _ := heldRig(t)
			told := 0
			r.l.cfg.Answer = func(context.Context, *envoy.DispatchDelivery, string) error { told++; return nil }
			r.l.cfg.Notice = func(context.Context, string, string, string) error { told++; return nil }
			if !tc.records {
				r.endSession()
			}
			m := message()
			m.Followed, m.InReplyTo = true, tc.replyTo
			if err := r.l.Deliver(context.Background(), m); err != nil {
				t.Fatal(err)
			}
			if told != 0 {
				t.Errorf("the voice told somebody %d times, want never", told)
			}
			rows := heldRows(rec)
			if len(rows) != tc.held {
				t.Fatalf("held rows %+v, want %d", rows, tc.held)
			}
			for i := range rows {
				if rows[i].Target != "" {
					t.Errorf("the held row names %q as its sender, want nobody", rows[i].Target)
				}
			}
			if logs := strings.Join(r.logsNow(), "\n"); tc.held == 0 && !strings.Contains(logs, "message "+m.EventID+" is a Dispatch event") {
				t.Errorf("log %q does not say why nobody is told", logs)
			}
		})
	}
}

// TestAVoiceWiredWithNoDispatchAnswerTakesNoDispatchMessage fails if a loop
// built without LoopConfig.Answer acknowledges a message Dispatch delivered:
// a unit whose wiring lost it would tell nobody, and nothing would show it.
func TestAVoiceWiredWithNoDispatchAnswerTakesNoDispatchMessage(t *testing.T) {
	runParallel(t)
	r, _, _ := heldRig(t)
	r.endSession()
	m := message()
	m.SourceSession, m.Dispatch = "", &envoy.DispatchDelivery{ID: "msg-1", Attempt: 1}
	if err := r.l.Deliver(context.Background(), m); err == nil {
		t.Fatal("the voice acknowledged a message it has no way to answer")
	}
}

// TestASlowNoticeHoldsNothingElse fails if the voice holds heldMu, which
// orders every delivery and the end of a meeting, across the network call that
// tells a sender nobody heard its message: the answer in Dispatch or the Envoy
// notice, on either path that sends one. The next message, of a meeting that
// started meanwhile, would wait as long as that call does.
func TestASlowNoticeHoldsNothingElse(t *testing.T) {
	runParallel(t)
	delivery := &envoy.DispatchDelivery{ID: "msg-1", Attempt: 1}
	for _, tc := range []struct {
		name            string
		dispatch        *envoy.DispatchDelivery
		sender, replyTo string
	}{
		{"in Dispatch, nothing records", delivery, "", ""},
		{"in Dispatch, a reply whose message the unit does not know", delivery, "", "a message the unit does not know"},
		{"over Envoy, nothing records", nil, "agent-1", ""},
		{"over Envoy, a reply whose message the unit does not know", nil, "agent-1", "a message the unit does not know"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, rec, _ := heldRig(t)
			started, release := make(chan struct{}), make(chan struct{})
			releaseCall := sync.OnceFunc(func() { close(release) })
			t.Cleanup(releaseCall)
			call := func() error {
				close(started)
				<-release
				return nil
			}
			r.l.cfg.Answer = func(context.Context, *envoy.DispatchDelivery, string) error { return call() }
			r.l.cfg.Notice = func(context.Context, string, string, string) error { return call() }
			r.endSession()
			slow := message()
			slow.EventID, slow.SourceSession, slow.InReplyTo, slow.Dispatch = "slow", tc.sender, tc.replyTo, tc.dispatch
			answered := make(chan error, 1)
			go func() { answered <- r.l.Deliver(context.Background(), slow) }()
			select {
			case <-started:
			case <-time.After(10 * time.Second):
				t.Fatal("the voice never told the sender")
			}

			next := make(chan error, 1)
			go func() {
				r.startSession("sess-2")
				next <- r.l.Deliver(context.Background(), message())
			}()
			select {
			case err := <-next:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the next meeting's message waited behind the call that tells the sender")
			}
			if rows := heldRows(rec); len(rows) != 1 || rows[0].SessionID != "sess-2" {
				t.Errorf("held rows %+v, want the next meeting's message", rows)
			}
			releaseCall()
			if err := <-answered; err != nil {
				t.Fatal(err)
			}
		})
	}
}
