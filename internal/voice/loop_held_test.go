package voice

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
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
	id, _, _ := rec.AddVoiceItem(storage.VoiceItem{SessionID: "sess-1", Kind: "message", EventID: "ask-1", Exchange: 1, At: loopBase})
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
	eventually(t, "answer sound", func() bool { return r.count("answer_chime") == 1 })
	r.clock.Advance(60 * time.Second)
	if light.lit() {
		t.Fatal("LED 2 still on after 60 seconds")
	}
}
func TestTheSameMessageDeliveredTwiceIsHeldOnce(t *testing.T) {
	runParallel(t)
	r, rec, light := heldRig(t)
	c := r.wake("check the bridge")
	// The held results told at the open come first, so the failure below is
	// the reply's own context.
	eventually(t, "the held results told at the open", func() bool { return len(c.contextsNow()) > 0 })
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
	eventually(t, "first answer sound", func() bool { return r.count("answer_chime") == 1 })
	if err := r.l.Deliver(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if rows := heldRows(rec); len(rows) != 1 {
		t.Fatalf("duplicate replies: %+v", rows)
	}
	if got := light.callsCopy(); len(got) != 1 {
		t.Fatalf("duplicate flashed LED: %v", got)
	}
	if got := r.count("answer_chime"); got != 1 {
		t.Fatalf("answer sound played %d times", got)
	}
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
func TestUncertainSpeechNeverSeedsHeldResults(t *testing.T) {
	runParallel(t)
	r, rec, _ := heldRig(t)
	for _, item := range []storage.VoiceItem{
		{SessionID: "sess-1", Kind: "said", Text: "late answer", Held: true, Status: storage.VoiceDeliveryHeld},
		{SessionID: "sess-1", Kind: "said", Text: "unconfirmed answer", Held: true, Status: storage.VoiceDeliveryUnknown},
	} {
		if _, inserted, err := rec.AddVoiceItem(item); err != nil || !inserted {
			t.Fatalf("store control %q: inserted=%t err=%v", item.Text, inserted, err)
		}
	}
	c := r.wake("what is held")
	if len(c.start.Seed.Held) != 1 || c.start.Seed.Held[0].Text != "late answer" {
		t.Fatalf("seed contains %+v, want only the genuine late answer", c.start.Seed.Held)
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
	id, _, _ := rec.AddVoiceItem(storage.VoiceItem{SessionID: "sess-1", Kind: "message", EventID: "ask-1", Exchange: 2, At: loopBase})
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
		_, _, _ = rec.AddVoiceItem(storage.VoiceItem{SessionID: "sess-1", Kind: "message", EventID: "ask-1", At: loopBase})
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
	if !slices.ContainsFunc(next.start.Seed.Held, func(item storage.VoiceItem) bool {
		return item.Text == "The bridge is ready." && item.Status != storage.VoiceDeliveryUnknown
	}) {
		t.Fatalf("replacement seed did not hold the late answer: %+v", next.start.Seed.Held)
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
	eventually(t, "late answer sound", func() bool { return r.count("answer_chime") == 1 })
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

// TestAWakeTellsAHeldAnswerInPiecesAsOneResult fails if the voice is told, at
// a wake, a late answer it said in pieces as a held result for each piece the
// record keeps, not as one.
func TestAWakeTellsAHeldAnswerInPiecesAsOneResult(t *testing.T) {
	runParallel(t)
	r, _, _ := heldRig(t)
	c := r.wake("post a note on XYZ-37")
	c.setPending(1)
	r.quietPastWork()
	sayHeldInPieces(t, r, c, "Posted:", " XYZ", "-", "three", " seven.")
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
	if want := HeldResultsContext([]string{"Posted: XYZ - three seven."}); told != want {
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
