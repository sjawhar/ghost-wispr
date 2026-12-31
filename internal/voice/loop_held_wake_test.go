package voice

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// A wake can come while a late answer is still being said: its pieces wait for
// loopSaidSettle with no other piece and no decision before they are written, the voice decides
// each only later, and what a wake tells the voice is read from the record.

// lateAnswerRig is a loop whose voice still works on an exchange that ended,
// so that what it says next is held, on a voice that keeps its session (keeps)
// or opens one per exchange.
func lateAnswerRig(t *testing.T, keeps bool, changes ...func(*loopRig)) (*loopRig, *heldRecorder, *fakeTalk) {
	t.Helper()
	return lateAnswerRigOver(t, keeps, func(rec *heldRecorder) Recorder { return rec }, changes...)
}

// lateAnswerRigOver is lateAnswerRig with over's recorder in front of the record.
func lateAnswerRigOver(t *testing.T, keeps bool, over func(*heldRecorder) Recorder, changes ...func(*loopRig)) (*loopRig, *heldRecorder, *fakeTalk) {
	t.Helper()
	return lateAnswerRigWith(t, keeps, func(cfg *LoopConfig, r *loopRig, rec *heldRecorder) {
		cfg.Recorder = over(rec)
		for _, change := range changes {
			change(r)
		}
	})
}

// lateAnswerRigWith is lateAnswerRig with change made to the loop's config,
// whose recorder is the record.
func lateAnswerRigWith(t *testing.T, keeps bool, change func(*LoopConfig, *loopRig, *heldRecorder)) (*loopRig, *heldRecorder, *fakeTalk) {
	t.Helper()
	var rec *heldRecorder
	r := newLoopRig(t, keeps, func(cfg *LoopConfig, r *loopRig) {
		rec = &heldRecorder{fakeLoopRecorder: r.rec}
		cfg.Recorder = rec
		cfg.Red = func() bool { return true } // the answer sound needs it
		cfg.Waiting = &fakeWaitingLight{}
		change(cfg, r, rec)
	})
	c := r.wake("post a note on XYZ-37")
	c.barrier(t) // wake returns before the loop has the conversation
	if keeps {
		c.toldAtOpen(t)
	}
	c.setPending(1)
	r.quietPastWork()
	if !c.isHeld() {
		t.Fatal("control: the voice's audio is not held after its exchange")
	}
	return r, rec, c
}

// holdPieces has c say each piece as part of speech and moves the clock by
// gaps[i] after piece i. The fake decides each at once, on its own, as held,
// since c's audio is held.
func holdPieces(t *testing.T, r *loopRig, c *fakeTalk, speech uint64, pieces []string, gaps []time.Duration) {
	t.Helper()
	for i, text := range pieces {
		if !c.send(TalkEvent{Kind: Said, Speech: speech, Text: text}) {
			t.Fatalf("the loop did not take piece %q", text)
		}
		r.clock.Advance(gaps[i])
	}
}

// sayUndecided has c say each piece as part of speech, its delivery not
// decided, and returns the pieces' keys.
func sayUndecided(t *testing.T, c *fakeTalk, speech uint64, pieces ...string) []string {
	t.Helper()
	var keys []string
	for i, text := range pieces {
		key := fmt.Sprintf("undecided-%d-%d", speech, i)
		if !c.send(TalkEvent{Kind: Said, Speech: speech, Fragment: key, Text: text}) {
			t.Fatalf("the loop did not take piece %q", text)
		}
		keys = append(keys, key)
	}
	return keys
}

// decide has c decide the pieces keys, one at a time, as GPT-Live does, and
// waits until the record holds that.
func decide(t *testing.T, r *loopRig, c *fakeTalk, outcome Outcome, keys ...string) {
	t.Helper()
	for _, key := range keys {
		if !c.send(TalkEvent{Kind: Delivered, Fragments: []string{key}, Outcome: outcome}) {
			t.Fatalf("the loop did not take the decision on %q", key)
		}
	}
	r.clock.Advance(loopSaidSettle)
	drainRecord(t, r)
}

// wakeTold is what a wake told the voice of its earlier answers.
type wakeTold struct {
	by         *fakeTalk // the conversation told: the kept one, or the one the wake opened
	text       string    // what a kept one was told
	results    []string  // the held results
	unfinished bool      // it may have been in the middle of its last answer
}

// is fails the test unless a wake told the voice results, and what unfinished
// says (read).
func (w *wakeTold) is(t *testing.T, results []string, unfinished bool) {
	t.Helper()
	w.claimsNothing(t)
	if !slices.Equal(w.results, results) || w.unfinished != unfinished {
		t.Fatalf("the wake told the voice the results %q, in the middle of its last answer: %v; want %q, %v; the text was %q",
			w.results, w.unfinished, results, unfinished, w.text)
	}
}

// goAhead says "Wispr, go ahead" and returns what the wake tells the voice: c,
// which keeps its session, or a new session in its seed.
func goAhead(t *testing.T, r *loopRig, c *fakeTalk, keeps bool) *wakeTold {
	t.Helper()
	if !keeps {
		told := &wakeTold{by: r.wake("go ahead")}
		told.by.barrier(t) // until its open is done, the loop has told it nothing
		for _, result := range told.by.start.Seed.Held {
			told.results = append(told.results, result.Text)
		}
		told.unfinished = told.by.start.Unfinished
		told.read(t)
		return told
	}
	from := len(c.contextsNow())
	r.hear("Wispr, go ahead", true)
	told := &wakeTold{by: c}
	eventually(t, "the held results told at the wake", func() bool {
		i := slices.IndexFunc(c.contextsNow()[from:], func(s string) bool { return s != heldAnswerContext })
		if i < 0 {
			return false
		}
		told.text = c.contextsNow()[from+i]
		return true
	})
	told.read(t)
	return told
}

// read takes what w's text says into its other fields, if it has one, and
// fails the test if the voice was told what the record cannot show
// (claimsNothing).
func (w *wakeTold) read(t *testing.T) {
	t.Helper()
	w.claimsNothing(t)
	if w.text == "" {
		return
	}
	parts := strings.Split(w.text, "\n- ")
	w.results = parts[1:]
	w.unfinished = strings.Contains(parts[0], "You may have been in the middle")
}

// claimsNothing fails the test if w's text, or anything else the loop told
// w.by, says that the room heard everything: the record cannot show that of
// every word the voice said.
func (w *wakeTold) claimsNothing(t *testing.T) {
	t.Helper()
	told := []string{w.text}
	if w.by != nil {
		told = append(told, w.by.contextsNow()...)
	}
	for _, text := range told {
		if strings.Contains(text, "heard everything") {
			t.Fatalf("the voice was told %q", text)
		}
	}
}

// changeVoice has the room say "Wispr, go ahead" once another voice is set, one
// that keeps its session or not, and returns what that voice is told as it
// opens. The old conversation c closes meanwhile, with the words of keys not
// decided (endUndecided).
func changeVoice(t *testing.T, r *loopRig, c *fakeTalk, keeps bool, keys ...string) *wakeTold {
	t.Helper()
	return changeVoiceAs(t, r, c, keeps, func() { endUndecided(c, keys...) })
}

// changeVoiceAs is changeVoice, with end as what c's close does to its events.
func changeVoiceAs(t *testing.T, r *loopRig, c *fakeTalk, keeps bool, end func()) *wakeTold {
	t.Helper()
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		for !c.isClosed() {
			time.Sleep(time.Millisecond)
		}
		end()
	}()
	told := openAnother(t, r, keeps)
	<-closed
	return told
}

// endUndecided ends c's events as both voices' sessions end them, whoever ends
// the session: its close decides the words of keys unknown first.
func endUndecided(c *fakeTalk, keys ...string) {
	for _, key := range keys {
		c.send(TalkEvent{Kind: Delivered, Fragments: []string{key}, Outcome: OutcomeUnknown, AtClose: true})
	}
	c.endEvents()
}

// openAnother sets another voice, one that keeps its session or not, has the
// room say "Wispr, go ahead", and returns what the voice is told as it opens.
func openAnother(t *testing.T, r *loopRig, keeps bool) *wakeTold {
	t.Helper()
	r.voice = newFakeTalkVoice(keeps)
	told := goAhead(t, r, nil, false)
	if keeps {
		told.by.toldAtOpen(t)
		told.text = told.by.contextsNow()[0]
		told.read(t)
	}
	return told
}

// TestAWakeWhileALateAnswerSettlesTellsEveryHeldPiece fails if a wake gives
// the voice a late answer without the pieces that were decided held but not
// written yet: the last one, when the wake comes less than loopSaidSettle
// after it, or all of them, when each came less than that after the one
// before. Its control is an answer whose pieces all settled before the wake.
func TestAWakeWhileALateAnswerSettlesTellsEveryHeldPiece(t *testing.T) {
	runParallel(t)
	const settle, soon = loopSaidSettle, loopSaidSettle / 3
	pieces := []string{"Posted:", " XYZ", "-", "three", " seven."}
	for _, tc := range []struct {
		name    string
		gaps    []time.Duration
		written int // the pieces the record holds before the wake
	}{
		{"the wake comes just after the last piece", []time.Duration{settle, settle, settle, settle, soon}, 4},
		{"the pieces keep coming until the wake", []time.Duration{soon, soon, soon, soon, soon}, 0},
		{"control: every piece settled", []time.Duration{settle, settle, settle, settle, settle}, 5},
	} {
		for _, lc := range lifecycles {
			t.Run(tc.name+", "+lc.name, func(t *testing.T) {
				r, rec, c := lateAnswerRig(t, lc.keeps)
				holdPieces(t, r, c, 701, pieces, tc.gaps)
				drainRecord(t, r)
				if held := heldTexts(rec); len(held) != tc.written {
					t.Fatalf("control: before the wake the record holds %q, want %d pieces", held, tc.written)
				}
				goAhead(t, r, c, lc.keeps).is(t, []string{"Posted: XYZ-three seven."}, false)
			})
		}
	}
}

// TestALateAnswerCutByAWakeStaysOneResult fails if a late answer that a wake
// caught before it settled is not written by that wake, is written again when
// its settle ends, or is split into two results by a piece held only after
// the wake: one that came then, or one the voice had not decided yet.
func TestALateAnswerCutByAWakeStaysOneResult(t *testing.T) {
	runParallel(t)
	const speech, soon = 702, loopSaidSettle / 3
	written := []string{"Posted:", " XYZ", "-", "three"}
	for _, tc := range []struct {
		name  string
		early bool // the last piece was said before the wake
	}{
		{"the last piece comes after the wake", false},
		{"the last piece is undecided at the wake", true},
	} {
		for _, lc := range lifecycles {
			t.Run(tc.name+", "+lc.name, func(t *testing.T) {
				r, rec, c := lateAnswerRig(t, lc.keeps)
				holdPieces(t, r, c, speech, written, []time.Duration{soon, soon, soon, soon})
				last := func() {
					if !c.send(TalkEvent{Kind: Said, Speech: speech, Fragment: "last", Text: " seven."}) {
						t.Fatal("the loop did not take the last piece")
					}
				}
				if tc.early {
					last()
				}
				goAhead(t, r, c, lc.keeps)
				atWake := slices.Clone(written)
				if tc.early {
					atWake = append(atWake, " seven.")
				}
				if held := heldTexts(rec); !slices.Equal(held, atWake) {
					t.Fatalf("as the wake told the voice, the record holds %q, want %q", held, atWake)
				}
				r.clock.Advance(loopSaidSettle)
				drainRecord(t, r)
				if held := heldTexts(rec); !slices.Equal(held, atWake) {
					t.Fatalf("once the answer settled after the wake, the record holds %q, want %q", held, atWake)
				}
				if !tc.early {
					last()
				}
				if !c.send(TalkEvent{Kind: Delivered, Speech: speech, Fragments: []string{"last"}, Outcome: OutcomeHeld}) {
					t.Fatal("the loop did not take the last piece's decision")
				}
				r.clock.Advance(loopSaidSettle)
				drainRecord(t, r)
				if held, want := heldTexts(rec), append(slices.Clone(written), " seven."); !slices.Equal(held, want) {
					t.Fatalf("with the last piece, the record holds %q, want %q", held, want)
				}
				if got, want := storage.HeldResultTexts(rec.all()), []string{"Posted: XYZ-three seven."}; !slices.Equal(got, want) {
					t.Fatalf("held results = %q, want %q", got, want)
				}
				if pending := pendingSaid(rec); len(pending) != 0 {
					t.Fatalf("a decided piece left a row undecided: %+v", pending)
				}
			})
		}
	}
}

// TestAWakeTellsAnAnswerTheVoiceHasNotDecided fails if a wake gives the voice a
// late answer without the pieces it has not decided yet, or does not say that
// the voice may have been in the middle of it. Its control is the same answer
// once decided, which is told with no such sentence.
func TestAWakeTellsAnAnswerTheVoiceHasNotDecided(t *testing.T) {
	runParallel(t)
	const speech = 703
	pieces := []string{"Posted:", " XYZ", "-three", " seven."}
	for _, tc := range []struct {
		name    string
		decided int // the first pieces, decided held before the wake
	}{
		{"no piece is decided", 0},
		{"the last pieces are not decided", 2},
		{"control: every piece is decided", len(pieces)},
	} {
		for _, lc := range lifecycles {
			t.Run(tc.name+", "+lc.name, func(t *testing.T) {
				r, _, c := lateAnswerRig(t, lc.keeps)
				keys := sayUndecided(t, c, speech, pieces...)
				decide(t, r, c, OutcomeHeld, keys[:tc.decided]...)
				goAhead(t, r, c, lc.keeps).is(t, []string{"Posted: XYZ-three seven."}, tc.decided < len(pieces))
			})
		}
	}
}

// sayInExchange has the room wake c again and c say pieces in that exchange,
// none decided, and ends the exchange. It returns the pieces' keys.
func sayInExchange(t *testing.T, r *loopRig, c *fakeTalk, speech uint64, pieces ...string) []string {
	t.Helper()
	c.setPending(0)
	goAhead(t, r, c, true) // waits until c was told, so a later wake's words are not this one's
	keys := sayUndecided(t, c, speech, pieces...)
	r.quiet()
	if !c.isHeld() {
		t.Fatal("control: the exchange the words were said in did not end")
	}
	return keys
}

// TestAWakeTellsOnlyTheLatePartOfAnAnswer fails if a wake does not tell the
// voice the words of an answer that came after its exchange ended, joined to
// words the room may have heard in it, or tells it those, also when the wake
// opens a new session; or, for a voice that keeps its session, if what the
// voice says once the wake let it play, under the same speech, waits too when
// all of it is left unknown, or is part of what waits until then.
func TestAWakeTellsOnlyTheLatePartOfAnAnswer(t *testing.T) {
	runParallel(t)
	const speech = 709
	late := " It ships on Friday."
	t.Run("a session an exchange", func(t *testing.T) {
		r, _, c := lateAnswerRig(t, false)
		c = goAhead(t, r, c, false).by // the answer starts in this session's exchange
		c.setPending(1)
		sayUndecided(t, c, speech, "The bridge", " is up.")
		r.quietPastWork()
		if !c.isHeld() {
			t.Fatal("control: the exchange the words were said in did not end")
		}
		if !c.send(TalkEvent{Kind: Said, Speech: speech, Fragment: "late", Text: late}) {
			t.Fatal("the loop did not take the late words")
		}
		goAhead(t, r, c, false).is(t, []string{"It ships on Friday."}, true)
	})
	t.Run("kept session", func(t *testing.T) {
		r, rec, c := lateAnswerRig(t, true)
		keys := sayInExchange(t, r, c, speech, "The bridge", " is up.")
		if !c.send(TalkEvent{Kind: Said, Speech: speech, Fragment: "late", Text: late}) {
			t.Fatal("the loop did not take the late words")
		}
		goAhead(t, r, c, true).is(t, []string{"It ships on Friday."}, true)
		eventually(t, "the audio released", func() bool { return !c.isHeld() })
		if !c.send(TalkEvent{Kind: Said, Speech: speech, Fragment: "reply", Text: " The budget is fine."}) {
			t.Fatal("the loop did not take the reply")
		}
		r.clock.Advance(loopSaidSettle)
		drainRecord(t, r)
		if held := heldTexts(rec); !slices.Equal(held, []string{late}) {
			t.Fatalf("once the voice spoke after the wake, the record holds %q, want %q", held, late)
		}
		decide(t, r, c, OutcomeUnknown, append(keys, "late", "reply")...)
		if held := heldTexts(rec); !slices.Equal(held, []string{late}) {
			t.Fatalf("once all is unknown, the record holds %q, want %q", held, late)
		}
	})
}

// TestAWakeNamesOnlyTheAnswersThatWait fails if a wake tells the voice, as a
// held result, an answer that does not wait: one said in its exchange and left
// undecided or unknown, or a late one decided unknown before any wake. Its
// controls are a late answer decided held, beside an unknown answer or a heard
// one: the wake names it alone.
func TestAWakeNamesOnlyTheAnswersThatWait(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name    string
		outcome Outcome // of an answer in an exchange; 0 leaves it undecided
		late    Outcome // of a late answer after it, if any
	}{
		{name: "an answer is unknown", outcome: OutcomeUnknown},
		{name: "an answer is undecided"},
		{name: "a late answer is unknown", outcome: OutcomeConfirmed, late: OutcomeUnknown},
		{name: "control: a held result waits beside an unknown answer", outcome: OutcomeUnknown, late: OutcomeHeld},
		{name: "control: a held result waits beside a heard answer", outcome: OutcomeConfirmed, late: OutcomeHeld},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, c := lateAnswerRig(t, true)
			keys := sayInExchange(t, r, c, 704, "It is", " in review.")
			if tc.outcome != 0 {
				decide(t, r, c, tc.outcome, keys...)
			}
			if tc.late != 0 {
				decide(t, r, c, tc.late, sayUndecided(t, c, 705, "It ships", " on Friday.")...)
			}
			var results []string
			if tc.late == OutcomeHeld {
				results = []string{"It ships on Friday."}
			}
			goAhead(t, r, c, true).is(t, results, false)
		})
	}
}

// TestWordsAWakeLeavesUnknownWaitAsAHeldResult fails if a late answer that a
// wake caught undecided, and that the voice then cannot place, stops waiting:
// no answer sound, or the next wake does not tell it. The room hearing it ends
// it. Its controls are the same answer left unknown with no wake, and said in
// an open exchange: neither is a held result. Only a voice that keeps its
// session can be left so: a wake lets no audio of another session play.
func TestWordsAWakeLeavesUnknownWaitAsAHeldResult(t *testing.T) {
	runParallel(t)
	const speech, answer = 707, "Posted: XYZ-three seven."
	pieces := []string{"Posted:", " XYZ", "-three", " seven."}
	t.Run("a wake while it is undecided", func(t *testing.T) {
		r, rec, c := lateAnswerRig(t, true)
		keys := sayUndecided(t, c, speech, pieces...)
		goAhead(t, r, c, true)
		if n := r.count("answer_chime"); n != 0 {
			t.Fatalf("control: %d answer sounds before the answer was decided", n)
		}
		decide(t, r, c, OutcomeUnknown, keys...)
		items := rec.all()
		if got := storage.HeldResultTexts(items); !slices.Equal(got, []string{answer}) {
			t.Fatalf("held results = %q, want %q; the record holds %+v", got, answer, items)
		}
		for i := range items {
			if items[i].Kind == "said" && items[i].Status != storage.VoiceDeliveryUnknown {
				t.Fatalf("the record says %q of %q, want %q", items[i].Status, items[i].Text, storage.VoiceDeliveryUnknown)
			}
		}
		eventually(t, "the answer sound", func() bool { return r.count("answer_chime") == 1 })
		c.setPending(0)
		r.quiet()
		goAhead(t, r, c, true).is(t, []string{answer}, false) // the voice had finished by this wake
		c.say(t, answer)
		drainRecord(t, r)
		if held := heldTexts(rec); len(held) != 0 {
			t.Fatalf("the room heard the answer, and the record still holds %q", held)
		}
	})
	t.Run("control: no wake", func(t *testing.T) {
		r, rec, c := lateAnswerRig(t, true)
		decide(t, r, c, OutcomeUnknown, sayUndecided(t, c, speech, pieces...)...)
		if held := heldTexts(rec); len(held) != 0 {
			t.Fatalf("the record holds %q as a result, want none", held)
		}
	})
	t.Run("control: said in an open exchange", func(t *testing.T) {
		r, rec, c := lateAnswerRig(t, true)
		decide(t, r, c, OutcomeUnknown, sayInExchange(t, r, c, speech, pieces...)...)
		if held := heldTexts(rec); len(held) != 0 {
			t.Fatalf("the record holds %q as a result, want none", held)
		}
	})
}

// TestAnAnswerHeardBeforeItsDecisionWaitsNoMore fails if a late answer that a
// wake told undecided, and that the voice then said to the room, waits on once
// its first saying is decided: held or unknown, said again by the same
// conversation or by the one the wake opened, open still or closed. It also
// fails if a voice that the wake told is told once more, at that decision, that
// the room has not heard the answer. Its control is a reply of other words,
// which leaves the answer waiting.
func TestAnAnswerHeardBeforeItsDecisionWaitsNoMore(t *testing.T) {
	runParallel(t)
	const answer = "Posted: XYZ-three seven."
	for _, tc := range []struct {
		name    string
		keeps   bool
		closes  bool // the conversation that said it to the room closes first
		reply   string
		outcome Outcome
		waits   bool
	}{
		{"decided held", true, false, answer, OutcomeHeld, false},
		{"decided unknown", true, false, answer, OutcomeUnknown, false},
		{"control: a reply of other words", true, false, "The budget is fine.", OutcomeHeld, true},
		{"said by the next session", false, false, answer, OutcomeHeld, false},
		{"said by the next session, closed since", false, true, answer, OutcomeHeld, false},
		{"control: other words of the next session", false, false, "The budget is fine.", OutcomeHeld, true},
		{"control: other words of the next session, closed since", false, true, "The budget is fine.", OutcomeHeld, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, rec, c := lateAnswerRig(t, tc.keeps)
			keys := sayUndecided(t, c, 708, "Posted:", " XYZ", "-three", " seven.")
			from := len(c.contextsNow())
			next := goAhead(t, r, c, tc.keeps).by
			eventually(t, "the audio released", func() bool { return !next.isHeld() })
			next.barrier(t)
			r.clock.Advance(time.Second) // the reply comes after the answer
			next.say(t, tc.reply)
			drainRecord(t, r)
			if tc.closes {
				r.quiet()
				r.clock.Advance(loopCheckEvery)
				eventually(t, "the next session closed", next.isClosed)
				r.clock.Advance(loopCheckEvery)
				drainRecord(t, r)
			}
			decide(t, r, c, tc.outcome, keys...)
			if waits := len(heldTexts(rec)) != 0; waits != tc.waits {
				t.Fatalf("after the room heard %q, the record holds %q: waits %v, want %v", tc.reply, heldTexts(rec), waits, tc.waits)
			}
			if !tc.keeps {
				return
			}
			c.setPending(0)
			r.quiet()
			goAhead(t, r, c, true) // told after whatever the decision told it
			if told := c.contextsNow()[from:]; slices.Contains(told, heldAnswerContext) {
				t.Fatalf("a wake told the voice the answer, and its decision told it %q again: %q", heldAnswerContext, told)
			}
		})
	}
}

// TestWordsOfTwoRepliesEndNoHeldAnswer fails if a held answer ends because two
// replies of the voice, in two exchanges, each hold some of its words, once a
// later answer, said before them or after, is decided held: the room heard
// neither say it. Its controls are the same with no later answer, and one reply
// that says the answer.
func TestWordsOfTwoRepliesEndNoHeldAnswer(t *testing.T) {
	runParallel(t)
	const answer = "The bridge is ready."
	for _, tc := range []struct {
		name  string
		reply string // the second one
		later string // when the later answer is said, if it is
		waits bool
	}{
		{"a later answer, said before them", "Everything is ready for Friday.", "before", true},
		{"a later answer, said after them", "Everything is ready for Friday.", "after", true},
		{"control: no later answer", "Everything is ready for Friday.", "", true},
		{"control: one reply says it", "The bridge is ready now.", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, rec, c := lateAnswerRig(t, true)
			decide(t, r, c, OutcomeHeld, sayUndecided(t, c, 711, answer)...)
			if got := heldTexts(rec); !slices.Equal(got, []string{answer}) {
				t.Fatalf("control: the record holds %q as results, want %q", got, answer)
			}
			var later []string
			if tc.later == "before" {
				later = sayUndecided(t, c, 712, "Zed closed.")
			}
			c.setPending(0)
			for _, reply := range []string{"The bridge has a new owner.", tc.reply} {
				r.clock.Advance(time.Second)
				goAhead(t, r, c, true)
				eventually(t, "the audio released", func() bool { return !c.isHeld() })
				c.barrier(t)
				c.say(t, reply)
				drainRecord(t, r)
				r.quiet()
			}
			if tc.later == "after" {
				r.clock.Advance(time.Second)
				later = sayUndecided(t, c, 712, "Zed closed.")
			}
			decide(t, r, c, OutcomeHeld, later...)
			if waits := slices.Contains(heldTexts(rec), answer); waits != tc.waits {
				t.Fatalf("the room heard two replies, and the record holds %q: %q waits: %v, want %v", heldTexts(rec), answer, waits, tc.waits)
			}
		})
	}
}

// TestAWakeWithNoRecordDoesNotWaitForTheWrites fails if a wake of a loop with no
// recorder tells the voice what is held only once the queue of writes has run:
// there is nothing to read, and the room's audio waits for the telling.
func TestAWakeWithNoRecordDoesNotWaitForTheWrites(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, func(cfg *LoopConfig, _ *loopRig) { cfg.Recorder = nil })
	c := r.wake("what happened")
	c.toldAtOpen(t)
	r.quiet()
	defer holdQueue(r)()
	goAhead(t, r, c, true).is(t, nil, false)
}

// TestADecisionTellsTheVoiceWhatNoWakeTold fails if the voice is not told, at
// its decision, that the room has not heard an answer that a wake did not name:
// one said in an open exchange waits only once it is decided held. It also fails
// if the decision tells the voice again of a late answer that the wake named, in
// which one piece is a space alone.
func TestADecisionTellsTheVoiceWhatNoWakeTold(t *testing.T) {
	runParallel(t)
	const answer = "Posted: XYZ-three seven."
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("a late answer: %v", late), func(t *testing.T) {
			r, rec, c := lateAnswerRig(t, true)
			pieces := []string{"Posted:", " ", "XYZ-three seven."}
			var keys []string
			if late {
				keys = sayUndecided(t, c, 717, pieces...)
			} else {
				keys = sayInExchange(t, r, c, 717, pieces...)
			}
			from := len(c.contextsNow())
			if told := goAhead(t, r, c, true); late {
				told.is(t, []string{answer}, true)
			} else {
				told.is(t, nil, false)
			}
			decide(t, r, c, OutcomeHeld, keys...)
			if held := storage.HeldResultTexts(rec.all()); !slices.Equal(held, []string{answer}) {
				t.Fatalf("control: the record holds the results %q, want %q", held, answer)
			}
			c.setPending(0)
			r.quiet()
			goAhead(t, r, c, true) // told after whatever the decision told it
			if told := slices.Contains(c.contextsNow()[from:], heldAnswerContext); told == late {
				t.Errorf("the decision told the voice %q: %v, want %v; it was told %q", heldAnswerContext, told, !late, c.contextsNow()[from:])
			}
		})
	}
}

// TestAChangeOfVoiceKeepsALateAnswerWaiting fails if a wake that opens another
// voice, while a late answer of the old one is undecided, does not tell the new
// voice that answer and that it may have been in the middle of it, or if the
// answer stops waiting before the room hears it: the old conversation decides
// its words unknown as it closes, before the new one reads what waits. Its
// controls are an answer decided held before the change, one that the room
// heard, and one that the close finds the room heard while an earlier one waits:
// the new voice was not in the middle of that one.
func TestAChangeOfVoiceKeepsALateAnswerWaiting(t *testing.T) {
	runParallel(t)
	const answer = "Posted: XYZ-three seven."
	for _, tc := range []struct {
		name    string
		decided Outcome // before the change
		waits   bool
	}{
		{"undecided", 0, true},
		{"control: decided held", OutcomeHeld, true},
		{"control: heard", OutcomeConfirmed, false},
	} {
		for _, keeps := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, the new voice keeps its session: %v", tc.name, keeps), func(t *testing.T) {
				r, rec, c := lateAnswerRig(t, true, func(r *loopRig) { r.voice.lingers = true })
				keys := sayUndecided(t, c, 715, "Posted:", " XYZ", "-three", " seven.")
				if tc.decided != 0 {
					decide(t, r, c, tc.decided, keys...)
					keys = nil
				}
				var waits []string
				if tc.waits {
					waits = []string{answer}
				}
				told := changeVoice(t, r, c, keeps, keys...)
				told.is(t, waits, tc.decided == 0)
				drainRecord(t, r)
				if held := storage.HeldResultTexts(rec.all()); !slices.Equal(held, waits) {
					t.Fatalf("after the change of voice, the record holds the results %q, want %q", held, waits)
				}
				told.by.barrier(t)
				r.clock.Advance(time.Second) // what the room hears comes after what waits
				told.by.say(t, answer)
				drainRecord(t, r)
				if held := storage.HeldResultTexts(rec.all()); len(held) != 0 {
					t.Fatalf("the room heard the new voice say the answer, and the record still holds the results %q", held)
				}
			})
		}
	}
	for _, keeps := range []bool{true, false} {
		t.Run(fmt.Sprintf("control: the close finds it heard, the new voice keeps its session: %v", keeps), func(t *testing.T) {
			r, _, c := lateAnswerRig(t, true, func(r *loopRig) { r.voice.lingers = true })
			decide(t, r, c, OutcomeHeld, sayUndecided(t, c, 715, "Zed closed.")...)
			key := sayUndecided(t, c, 716, answer)[0]
			told := changeVoiceAs(t, r, c, keeps, func() {
				c.send(TalkEvent{Kind: Delivered, Fragments: []string{key}, Outcome: OutcomeConfirmed})
				c.endEvents()
			})
			told.is(t, []string{"Zed closed."}, false)
		})
	}
}

// TestAnEndedConversationsUndecidedAnswerWaits fails if a conversation that
// ends takes with it a late answer that it had not decided: the answer waits
// from then on, and the next conversation is told it and that the voice may have
// been in the middle, once, also when the first one after the end does not open,
// and when a wake before the end told the voice so.
// Its controls are an answer that the voice itself left unknown before the end,
// which does not wait, and one that it decided held, which has no middle.
func TestAnEndedConversationsUndecidedAnswerWaits(t *testing.T) {
	runParallel(t)
	const late = "A late answer."
	for _, tc := range []struct {
		name       string
		end        func(*testing.T, *loopRig, *fakeTalk, bool, []string)
		waits      []string
		unfinished bool
	}{
		{"it had not decided it", func(_ *testing.T, _ *loopRig, c *fakeTalk, _ bool, keys []string) {
			endUndecided(c, keys...)
		}, []string{late}, true},
		{"its events ended with no decision", func(_ *testing.T, _ *loopRig, c *fakeTalk, _ bool, _ []string) {
			c.endEvents()
		}, []string{late}, true},
		{"a wake had found it undecided", func(t *testing.T, r *loopRig, c *fakeTalk, keeps bool, keys []string) {
			goAhead(t, r, c, keeps).is(t, []string{late}, true)
			r.quiet()
			endUndecided(c, keys...)
		}, []string{late}, true},
		{"the next conversation did not open", func(t *testing.T, r *loopRig, c *fakeTalk, keeps bool, keys []string) {
			endUndecided(c, keys...)
			eventually(t, "the ended conversation gone", r.noTalks)
			failing := newFakeTalkVoice(keeps)
			failing.openErr = errors.New("no session")
			r.voice = failing
			r.hear("Wispr, go ahead", true)
			eventually(t, "the failed open", func() bool {
				failing.mu.Lock()
				defer failing.mu.Unlock()
				return failing.openCalls > 0
			})
			r.quiet()
		}, []string{late}, true},
		{"control: it had left it unknown", func(t *testing.T, r *loopRig, c *fakeTalk, _ bool, keys []string) {
			decide(t, r, c, OutcomeUnknown, keys...)
			endUndecided(c)
		}, nil, false},
		{"control: it had decided it held", func(t *testing.T, r *loopRig, c *fakeTalk, _ bool, keys []string) {
			decide(t, r, c, OutcomeHeld, keys...)
			endUndecided(c)
		}, []string{late}, false},
	} {
		for _, lc := range lifecycles {
			t.Run(tc.name+", "+lc.name, func(t *testing.T) {
				r, rec, c := lateAnswerRig(t, lc.keeps, func(r *loopRig) { r.voice.lingers = true })
				tc.end(t, r, c, lc.keeps, sayUndecided(t, c, 713, late))
				eventually(t, "the ended conversation closed", c.isClosed)
				eventually(t, "no conversation closing", func() bool { return r.closingTalks() == 0 })
				drainRecord(t, r)
				items, err := rec.VoiceItems("sess-1")
				if err != nil {
					t.Fatal(err)
				}
				if got := storage.HeldResultTexts(items); !slices.Equal(got, tc.waits) {
					t.Fatalf("once the conversation ended, the held results are %q, want %q", got, tc.waits)
				}
				told := openAnother(t, r, lc.keeps)
				told.is(t, tc.waits, tc.unfinished)
				r.quiet()
				goAhead(t, r, told.by, lc.keeps).is(t, tc.waits, false)
			})
		}
	}
}

// TestATellingRunsTheWorkLeftForAfterTheLock fails unless what a wake tells the
// voice, as it ends, runs the work that code under the loop's lock left for after
// it (unlock). Nothing that the telling itself does leaves such work today, so the
// test leaves some while the telling waits for the voice.
func TestATellingRunsTheWorkLeftForAfterTheLock(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	c := r.wake("what is happening?")
	r.waitTiming("wake_told") // the wake's own telling
	tell := c.gate(func(g chan struct{}) { c.contextGate = g })
	defer tell()
	before := len(c.contextsNow())
	r.l.mu.Lock()
	told := r.l.tellHeldLocked(r.l.ex.talk, r.l.ex)
	r.l.mu.Unlock()
	eventually(t, "a second telling under way", func() bool { return len(c.contextsNow()) > before })
	var ran atomic.Bool
	r.l.mu.Lock()
	r.l.later = append(r.l.later, func() { ran.Store(true) })
	r.l.mu.Unlock()
	tell()
	select {
	case <-told:
	case <-time.After(testWait):
		t.Fatal("the telling did not end")
	}
	if !ran.Load() {
		t.Error("the telling ended and did not run the work left for after the lock")
	}
}

// wakeToldLines are the wake_told timing lines so far, each its session and its
// fields.
func wakeToldLines(r *loopRig) (lines []string) {
	for _, line := range r.timingLines() {
		if line.event == "wake_told" {
			lines = append(lines, fmt.Sprintf("%s: %v", line.sessionID, line.kv))
		}
	}
	return lines
}

// TestAWakeWritesHowManyResultsItTold fails unless a wake writes one timing line
// with the voice it told, whether that was held results or that none is held, how
// many, and none of their words; or if a wake that could not tell its voice writes
// one. A held row of spaces alone, which a split can leave, is no result that a
// voice is told, so the line does not count it.
func TestAWakeWritesHowManyResultsItTold(t *testing.T) {
	runParallel(t)
	for _, keeps := range []bool{true, false} {
		for _, tc := range []struct {
			name   string
			held   int
			spaces bool // the record also holds a held row of spaces alone
			text   string
		}{
			{"0 held", 0, false, "nothing-held"},
			{"1 held", 1, false, "held"},
			{"2 held", 2, false, "held"},
			{"0 held and a row of spaces", 0, true, "nothing-held"},
			{"1 held and a row of spaces", 1, true, "held"},
		} {
			held, text := tc.held, tc.text
			t.Run(fmt.Sprintf("kept session %v, %s", keeps, tc.name), func(t *testing.T) {
				r := newLoopRig(t, keeps, nil)
				if tc.spaces {
					_, _, _ = r.rec.AddVoiceItem(storage.VoiceItem{SessionID: "sess-1", Kind: "said", Held: true, Status: storage.VoiceDeliveryHeld, Speech: 700, Text: " "})
				}
				for i := range held {
					_, _, _ = r.rec.AddVoiceItem(storage.VoiceItem{SessionID: "sess-1", Kind: "reply", Held: true, Text: fmt.Sprintf("Build %d is green.", i)})
				}
				c := r.wake("go ahead")
				want := []string{fmt.Sprintf("sess-1: [voice %s text %s held %d]", r.voice.engine, text, held)}
				eventually(t, "the line of what the wake told", func() bool { return len(wakeToldLines(r)) > 0 })
				if got := wakeToldLines(r); !slices.Equal(got, want) {
					t.Fatalf("the wake wrote %q, want %q", got, want)
				}
				failed := "open the voice" // the opening tells it
				if keeps {
					failed = "tell the voice"
				}
				c.mu.Lock()
				c.contextError = "held"
				if held > 0 {
					c.contextError = "Build 0"
				}
				c.mu.Unlock()
				r.voice.mu.Lock()
				r.voice.openErr = errors.New("no session")
				r.voice.mu.Unlock()
				r.quiet()
				r.hear("Wispr, go ahead", true)
				eventually(t, "the failed telling", func() bool {
					return slices.ContainsFunc(r.logsNow(), func(line string) bool { return strings.Contains(line, failed) })
				})
				if got := wakeToldLines(r); !slices.Equal(got, want) {
					t.Errorf("a wake that could not tell its voice wrote %q", got[len(want):])
				}
			})
		}
	}
}

// TestAVoiceThatWasNotToldLeavesTheMiddleToTheNext fails if a wake that found a
// late answer undecided, but could not tell its voice so, keeps the next wake
// from saying that the voice may have been in the middle: the telling failed, the
// conversation closed while its voice was told, or that voice was still opening.
// Its controls are a telling that worked, with and without a close after it.
func TestAVoiceThatWasNotToldLeavesTheMiddleToTheNext(t *testing.T) {
	runParallel(t)
	const late = "A late answer."
	for _, fails := range []bool{true, false} {
		t.Run(fmt.Sprintf("the telling failed: %v", fails), func(t *testing.T) {
			r, _, c := lateAnswerRig(t, true)
			keys := sayUndecided(t, c, 718, late)
			if fails {
				c.mu.Lock()
				c.contextError = late
				c.mu.Unlock()
			}
			goAhead(t, r, c, true).is(t, []string{late}, true) // the text of the call, failed or not
			decide(t, r, c, OutcomeUnknown, keys...)
			c.setPending(0)
			r.quiet()
			goAhead(t, r, c, true).is(t, []string{late}, fails)
		})
	}
	for _, during := range []bool{true, false} {
		t.Run(fmt.Sprintf("the conversation closed while its voice was told: %v", during), func(t *testing.T) {
			r, _, c := lateAnswerRig(t, true, func(r *loopRig) { r.voice.lingers = true })
			keys := sayUndecided(t, c, 720, late)
			release := c.gate(func(g chan struct{}) { c.contextGate = g })
			defer release()
			goAhead(t, r, c, true).is(t, []string{late}, true)
			if !during {
				release()
				eventually(t, "the unmute, which follows the telling", func() bool { return !c.muted() })
			}
			endUndecided(c, keys...)
			eventually(t, "the conversation closing", func() bool { return r.closingTalks() == 1 || r.noTalks() })
			release()
			eventually(t, "the ended conversation gone", r.noTalks)
			openAnother(t, r, true).is(t, []string{late}, true)
		})
	}
	for _, lc := range lifecycles {
		t.Run("it was still opening, "+lc.name, func(t *testing.T) {
			r, _, c := lateAnswerRig(t, lc.keeps, func(r *loopRig) { r.voice.lingers = true })
			endUndecided(c, sayUndecided(t, c, 719, late)...)
			eventually(t, "the ended conversation gone", r.noTalks)
			opening := newFakeTalkVoice(lc.keeps)
			gate := make(chan struct{})
			defer close(gate)
			opening.openGate = gate
			r.voice = opening
			r.hear("Wispr, go ahead", true)
			eventually(t, "the open under way", func() bool { return opening.calls() > 0 })
			r.quiet()
			openAnother(t, r, lc.keeps).is(t, []string{late}, true)
		})
	}
}

// TestAnOpenVoiceIsToldTheMiddleOnce fails if the close of a conversation, which
// leaves its late answer undecided, makes the loop say again that the voice may
// have been in the middle of that answer to a voice that was told so and is still
// open: that of the conversation which a wake opened before the close came. Its
// control is the same close once that voice is gone too: the next one is told.
func TestAnOpenVoiceIsToldTheMiddleOnce(t *testing.T) {
	runParallel(t)
	const late = "A late answer."
	for _, lc := range lifecycles {
		for _, open := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, the told voice is open: %v", lc.name, open), func(t *testing.T) {
				r, _, c := lateAnswerRig(t, lc.keeps, func(r *loopRig) { r.voice.lingers = true })
				keys := sayUndecided(t, c, 721, late)
				// The wake closes a kept session: slower than the next one opens.
				release := c.gate(func(g chan struct{}) { c.closeGate = g })
				defer release()
				told := openAnother(t, r, true)
				told.is(t, []string{late}, true)
				if !open {
					talks := r.countTalks()
					told.by.endEvents()
					eventually(t, "the told voice gone", func() bool { return r.countTalks() < talks })
				}
				release()
				endUndecided(c, keys...)
				eventually(t, "the late answer's conversation gone", func() bool {
					return c.isClosed() && r.closingTalks() == 0
				})
				drainRecord(t, r)
				if open {
					r.quiet()
					goAhead(t, r, told.by, true).is(t, []string{late}, false)
				} else {
					openAnother(t, r, true).is(t, []string{late}, true)
				}
			})
		}
	}
}

// TestASecondWakeThatFindsTheAnswerUndecidedSaysTheMiddleAgain fails if a wake
// that finds a late answer still undecided does not tell the voice again that it
// may have been in the middle, when an earlier wake told it so: it is owed from
// each wake that finds a word undecided until one voice is told it. The answer
// is that of a voice that opens a session for each exchange, whose session stays
// open beside the new voice, which keeps its session. Its control is the answer
// decided held before the second wake.
func TestASecondWakeThatFindsTheAnswerUndecidedSaysTheMiddleAgain(t *testing.T) {
	runParallel(t)
	const late = "A late answer."
	for _, tc := range []struct {
		name    string
		decided bool // the answer is decided held before the second wake
	}{
		{"still undecided at the second wake", false},
		{"control: decided held before the second wake", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, c := lateAnswerRig(t, false)
			keys := sayUndecided(t, c, 748, late)
			told := openAnother(t, r, true) // c stays open beside it, its audio held
			told.is(t, []string{late}, true)
			if tc.decided {
				decide(t, r, c, OutcomeHeld, keys...)
			}
			r.quiet()
			goAhead(t, r, told.by, true).is(t, []string{late}, !tc.decided)
		})
	}
}

// TestAClosingVoiceIsNotToldTheMiddle fails if a telling that still waits in its
// voice's queue, as a wake closes that conversation for another voice, takes the
// late answer over from the new voice. The new voice is told that it may have
// been in the middle, and the old one's close then has the voice after it told
// so again.
func TestAClosingVoiceIsNotToldTheMiddle(t *testing.T) {
	runParallel(t)
	const first, late = "Zed closed.", "A late answer."
	r, _, c := lateAnswerRig(t, true, func(r *loopRig) { r.voice.lingers = true })
	release := c.gate(func(g chan struct{}) { c.contextGate = g })
	defer release()
	decide(t, r, c, OutcomeHeld, sayUndecided(t, c, 722, first)...)
	eventually(t, "a call to the voice under way", func() bool { return slices.Contains(c.contextsNow(), heldAnswerContext) })
	keys := sayUndecided(t, c, 723, late)
	r.hear("Wispr, go ahead", true) // its telling waits for that call
	c.setPending(0)
	r.quiet()
	opening := newFakeTalkVoice(false)
	opened := make(chan struct{})
	openGate := sync.OnceFunc(func() { close(opened) })
	defer openGate()
	opening.openGate = opened
	r.voice = opening
	r.hear("Wispr, go ahead", true)
	eventually(t, "the new voice's open under way", func() bool { return opening.calls() > 0 })
	release()
	eventually(t, "the old session closed", c.isClosed)
	endUndecided(c, keys...)
	eventually(t, "the old conversation gone", func() bool { return r.countTalks() == 1 })
	openGate()
	told := r.waitOpen()
	told.barrier(t)
	if !told.start.Unfinished {
		t.Fatal("control: the new voice was not told that it may have been in the middle")
	}
	r.quiet()
	openAnother(t, r, false).is(t, []string{first, late}, false)
}

// TestTheStartOfAnAnswerDoesNotWaitWithItsEnd fails if words that the voice said
// in an exchange wait as a held result with those that came after it. The first
// words are decided just as the late ones come, so the undecided words between
// them get a row of their own, and the late ones join it before it is written.
func TestTheStartOfAnAnswerDoesNotWaitWithItsEnd(t *testing.T) {
	runParallel(t)
	const speech = 724
	r, rec, c := lateAnswerRig(t, true)
	keys := sayInExchange(t, r, c, speech, "The bridge is up.", " It was slow.")
	for _, e := range []TalkEvent{
		{Kind: Delivered, Fragments: keys[:1], Outcome: OutcomeConfirmed},
		{Kind: Said, Speech: speech, Fragment: "late", Text: " It ships on Friday."},
	} {
		if !c.send(e) {
			t.Fatalf("the loop did not take %+v", e)
		}
	}
	r.clock.Advance(loopSaidSettle)
	drainRecord(t, r)
	if held := storage.HeldResultTexts(rec.all()); len(held) != 0 {
		t.Fatalf("before a wake or a decision told the late words from those before, the record holds %q as results", held)
	}
	goAhead(t, r, c, true).is(t, []string{"It ships on Friday."}, true)
}

// readCounter counts the reads of a recording session's rows.
type readCounter struct {
	*heldRecorder
	reads atomic.Int64
}

func (r *readCounter) VoiceItems(sessionID string) ([]storage.VoiceItem, error) {
	r.reads.Add(1)
	return r.heldRecorder.VoiceItems(sessionID)
}

// TestALateAnswerReadsNoOlderExchange fails if the decision of a late answer
// reads the record once more for each exchange that the room heard before the
// answer came. None of those can hold it, and a wake's telling waits for the
// reads: late in a long meeting, "Wispr, go ahead" would have to wait.
func TestALateAnswerReadsNoOlderExchange(t *testing.T) {
	runParallel(t)
	reads := func(older int) int64 {
		r, rec, c := lateAnswerRig(t, true)
		c.setPending(0)
		for range older {
			goAhead(t, r, c, true)
			c.say(t, "The bridge is up.")
			r.quiet()
		}
		drainRecord(t, r)
		if heard := len(rec.rows("said")); heard != older {
			t.Fatalf("control: the record holds %d answers that the room heard, want %d", heard, older)
		}
		counter := &readCounter{heldRecorder: rec}
		r.l.cfg.Recorder = counter
		decide(t, r, c, OutcomeHeld, sayUndecided(t, c, 725, "It ships on Friday.")...)
		if held := storage.HeldResultTexts(rec.all()); !slices.Equal(held, []string{"It ships on Friday."}) {
			t.Fatalf("control: the record holds the results %q", held)
		}
		return counter.reads.Load()
	}
	if one, five := reads(1), reads(5); one == 0 || five != one {
		t.Fatalf("the decision read the record %d times after one older exchange and %d times after five, want the same", one, five)
	}
}

// closingTalks counts the loop's conversations that close and are not gone.
func (r *loopRig) closingTalks() (n int) {
	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	for _, tk := range r.l.talks {
		if tk.closing {
			n++
		}
	}
	return n
}

// noTalks reports whether the loop has no conversation.
func (r *loopRig) noTalks() bool { return r.countTalks() == 0 }

// countTalks counts the loop's conversations.
func (r *loopRig) countTalks() int {
	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	return len(r.l.talks)
}
