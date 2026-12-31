package voice

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// WisprState is the unit's function set over rec, for tests of the real
// sessions.
func WisprState(rec Recorder) *tools.Set { return newWatchedTools(rec).Set }

// TestTheEndOfAnAnswerWaitsAfterTheRoomHeardItsStart fails if words of a late
// answer that come after the room heard its start from another conversation do
// not wait: the next wake tells the voice them, before the answer is decided and
// after. The start is most of the answer, so that a judgement of the whole
// answer would end it. The start gets its row before the room hears it, at its
// settle or at a wispr_state call, or only after, with the end. The other
// conversation keeps its session, as GPT-Live does, or not, as Deepgram does.
// Its control is a room that heard something else: the whole answer waits.
func TestTheEndOfAnAnswerWaitsAfterTheRoomHeardItsStart(t *testing.T) {
	runParallel(t)
	const start, end = "Apple banana cherry dragon eagle falcon", " grape hammer island."
	for _, keeps := range []bool{true, false} {
		for _, tc := range []struct {
			name  string
			row   string // what writes the start's row before the room hears it
			says  string
			waits []string // before the answer is decided, then after
		}{
			{"its settle writes the start", "settle", start, []string{end, end}},
			{"a wispr_state call writes the start", "call", start, []string{end, end}},
			{"the start has no row yet", "", start, []string{start + end, end}},
			{"the room hears something else", "settle", "Nothing else happened today.", []string{start + end, start + end}},
		} {
			t.Run(fmt.Sprintf("%s/keeps its session %v", tc.name, keeps), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r, rec, old := lateAnswerRigWith(t, false, func(cfg *LoopConfig, r *loopRig, rec *heldRecorder) {
						r.syncJournal = true // the bubble has to end
						cfg.Tools = newWatchedTools(rec)
					})
					held := func() []string {
						items, err := rec.VoiceItems("sess-1")
						if err != nil {
							t.Fatal(err)
						}
						return storage.HeldResultTexts(items)
					}
					next := openAnother(t, r, keeps)
					next.is(t, nil, false)
					keys := sayUndecided(t, old, 976, start)
					old.barrier(t)
					switch tc.row {
					case "settle":
						r.clock.Advance(loopSaidSettle)
					case "call":
						askState(t, next.by, "state")
					}
					synctest.Wait()
					if waits := held(); (tc.row != "") != slices.Equal(waits, []string{start}) {
						t.Fatalf("control: before the room hears anything, %q waits", waits)
					}
					r.clock.Advance(10 * time.Millisecond)
					next.by.say(t, tc.says)
					synctest.Wait()
					if waits := held(); tc.says == start && len(waits) != 0 {
						t.Fatalf("control: the room heard the start, and %q waits", waits)
					}
					r.clock.Advance(10 * time.Millisecond)
					if !old.send(TalkEvent{Kind: Said, Speech: 976, Fragment: "end", Text: end}) {
						t.Fatal("the loop did not take the end of the answer")
					}
					r.clock.Advance(loopSaidSettle)
					synctest.Wait()

					wake := func() *wakeTold {
						t.Helper()
						next.by.setPending(0)
						r.quiet()
						synctest.Wait()
						if keeps {
							return toldByWake(t, r, next.by)
						}
						next = goAhead(t, r, nil, false)
						return next
					}
					wake().is(t, []string{strings.TrimSpace(tc.waits[0])}, true)
					for _, key := range append(keys, "end") {
						if !old.send(TalkEvent{Kind: Delivered, Fragments: []string{key}, Outcome: OutcomeHeld}) {
							t.Fatalf("the loop did not take the decision on %q", key)
						}
					}
					r.clock.Advance(loopSaidSettle)
					synctest.Wait()
					wake().is(t, []string{strings.TrimSpace(tc.waits[1])}, false)
				})
			})
		}
	}
}

// TestTheRestOfAnAnswerWaitsThoughItCameBeforeTheRoomHeardItsStart fails if a
// late answer loses words that its voice says after a wake told another voice the
// answer so far. That voice says what the unit told it before it began to speak,
// so the room did not hear them, wherever they come among its words: before its
// first, between two of them, or after its last, which is the control; whether
// that voice then reads them with wispr_state; when they are decided; and though
// the first of them is a word that any sentence has, or one of the start. The
// next wake tells the voice all of them and nothing of the start. A voice that
// read the first of them before it began says that one too, and the next wake
// tells it only the others.
func TestTheRestOfAnAnswerWaitsThoughItCameBeforeTheRoomHeardItsStart(t *testing.T) {
	runParallel(t)
	const start = "Apple banana cherry dragon eagle falcon"
	aloud := strings.SplitAfter(start, " ")
	type order struct {
		first   string // the first piece of the rest
		at      int    // it comes before this word of the start aloud
		call    bool   // the voice that says the start then calls wispr_state
		decided string
		keeps   bool
	}
	var orders []order
	for _, first := range []string{" grape", " at", " eagle"} {
		for _, at := range []int{0, 1, 3, len(aloud)} {
			for _, decided := range []string{"as they come", "at the end", "never"} {
				for n := range 4 {
					orders = append(orders, order{first, at, n&1 != 0, decided, n&2 != 0})
				}
			}
		}
	}
	for _, tc := range orders {
		t.Run(fmt.Sprintf("%q before word %d of %d/a call %v/decided %s/keeps its session %v", tc.first, tc.at, len(aloud), tc.call, tc.decided, tc.keeps), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, _, old := lateAnswerRigWith(t, false, func(cfg *LoopConfig, r *loopRig, rec *heldRecorder) {
					r.syncJournal = true
					cfg.Tools = newWatchedTools(rec)
				})
				say := func(c *fakeTalk, speech uint64, key, text string) {
					t.Helper()
					if !c.send(TalkEvent{Kind: Said, Speech: speech, Fragment: key, Text: text}) {
						t.Fatalf("the loop did not take %q", text)
					}
					r.clock.Advance(10 * time.Millisecond)
					if tc.decided == "as they come" && key != "" {
						decide(t, r, c, OutcomeHeld, key)
					}
				}
				say(old, 976, "start", start)
				r.clock.Advance(loopSaidSettle)
				synctest.Wait()
				next := openAnother(t, r, tc.keeps)
				next.is(t, []string{start}, tc.decided != "as they come")
				for i := range len(aloud) + 1 {
					if i == tc.at {
						say(old, 976, "first", tc.first)
						r.clock.Advance(loopSaidSettle) // it has its row before the room hears the rest of the start
						synctest.Wait()
						if tc.call {
							askState(t, next.by, "state")
							synctest.Wait()
							if a, _ := answerTo(next.by, "state"); !strings.Contains(a.Output, strings.TrimSpace(tc.first)) {
								t.Fatalf("control: wispr_state said %q, without %q", a.Output, tc.first)
							}
							r.clock.Advance(10 * time.Millisecond)
						}
					}
					if i < len(aloud) {
						say(next.by, 977, "", aloud[i])
					}
				}
				rest := tc.first + " hammer island."
				if tc.call && tc.at == 0 {
					say(next.by, 977, "", tc.first)
					rest = " hammer island."
				}
				say(old, 976, "last", " hammer island.")
				r.clock.Advance(loopSaidSettle)
				if tc.decided == "at the end" {
					decide(t, r, old, OutcomeHeld, "start", "first", "last")
				}
				next.by.setPending(0)
				r.quiet()
				synctest.Wait()
				if tc.keeps {
					next = toldByWake(t, r, next.by)
				} else {
					next = goAhead(t, r, nil, false)
				}
				if want := []string{strings.TrimSpace(rest)}; !slices.Equal(next.results, want) {
					t.Fatalf("the next wake told the voice the results %q, want %q", next.results, want)
				}
			})
		})
	}
}

// TestTheEndOfAWordAfterAWakeGoesWithTheWordsBeforeIt fails if the full stop of
// a late answer, or the end of its last word, which its voice sends after a wake
// told another voice the words before it, waits alone once the room heard those
// words, or if words after it do not wait. It comes before the room hears those
// words or after, and shares their row, or has one of its own when it is decided
// apart.
func TestTheEndOfAWordAfterAWakeGoesWithTheWordsBeforeIt(t *testing.T) {
	runParallel(t)
	type order struct {
		start, end, more string
		apart, heard     bool
	}
	var orders []order
	for _, more := range []string{"", " Grape hammer."} {
		for n := range 4 {
			orders = append(orders,
				order{"Apple banana cherry dragon eagle falcon", ".", more, n&1 != 0, n&2 != 0},
				order{"Apple banana cherry dragon eagle falc", "on.", more, n&1 != 0, n&2 != 0})
		}
	}
	for _, tc := range orders {
		t.Run(fmt.Sprintf("%q/then %q/decided apart %v/after the room heard the start %v", tc.end, tc.more, tc.apart, tc.heard), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, _, old := lateAnswerRigWith(t, false, func(_ *LoopConfig, r *loopRig, _ *heldRecorder) { r.syncJournal = true })
				say := func(key, text string) {
					t.Helper()
					if !old.send(TalkEvent{Kind: Said, Speech: 976, Fragment: key, Text: text}) {
						t.Fatalf("the loop did not take %q", text)
					}
					if tc.apart {
						decide(t, r, old, OutcomeHeld, key)
					}
					r.clock.Advance(loopSaidSettle)
					synctest.Wait()
				}
				say("start", tc.start)
				next := openAnother(t, r, true)
				next.is(t, []string{tc.start}, !tc.apart)
				r.clock.Advance(10 * time.Millisecond)
				if tc.heard {
					next.by.say(t, tc.start)
					r.clock.Advance(10 * time.Millisecond)
				}
				say("end", tc.end)
				var want []string
				if tc.more != "" {
					say("more", tc.more)
					want = []string{strings.TrimSpace(tc.more)}
				}
				if !tc.heard {
					next.by.say(t, tc.start)
				}
				next.by.setPending(0)
				r.quiet()
				synctest.Wait()
				if told := toldByWake(t, r, next.by); !slices.Equal(told.results, want) {
					t.Fatalf("the next wake told the voice the results %q, want %q", told.results, want)
				}
			})
		})
	}
}

// TestARestOfManyRowsEndsWithOneWordInOtherWords fails if the rest of a late
// answer, whose words came one by one between the words of another voice and have
// a row each, still waits after a wake told it and the voice said it with one
// word of its own. Its control says one word of it.
func TestARestOfManyRowsEndsWithOneWordInOtherWords(t *testing.T) {
	runParallel(t)
	const start = "Apple banana cherry dragon eagle falcon"
	rest := []string{" grape", " hammer", " island", " jacket", " kettle", " lantern."}
	for _, tc := range []struct {
		says string
		want []string
	}{
		{"Grape hammer isle jacket kettle lantern.", nil},
		{"Grape and nothing more.", []string{"grape hammer island jacket kettle lantern."}},
	} {
		for _, decided := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/decided as they come %v", tc.says, decided), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r, rec, old := lateAnswerRigWith(t, false, func(_ *LoopConfig, r *loopRig, _ *heldRecorder) { r.syncJournal = true })
					late := func(key, text string) {
						t.Helper()
						if !old.send(TalkEvent{Kind: Said, Speech: 976, Fragment: key, Text: text}) {
							t.Fatalf("the loop did not take %q", text)
						}
						if decided {
							decide(t, r, old, OutcomeHeld, key)
						}
						r.clock.Advance(10 * time.Millisecond)
					}
					late("start", start)
					r.clock.Advance(loopSaidSettle)
					synctest.Wait()
					next := openAnother(t, r, true)
					next.is(t, []string{start}, !decided)
					r.clock.Advance(10 * time.Millisecond)
					for i, word := range strings.SplitAfter(start, " ") {
						if !next.by.send(TalkEvent{Kind: Said, Speech: 977, Text: word}) {
							t.Fatalf("the loop did not take %q", word)
						}
						r.clock.Advance(10 * time.Millisecond)
						late(fmt.Sprintf("rest-%d", i), rest[i])
					}
					wake := func() []string {
						t.Helper()
						r.clock.Advance(loopSaidSettle)
						next.by.setPending(0)
						r.quiet()
						synctest.Wait()
						return toldByWake(t, r, next.by).results
					}
					whole := []string{strings.TrimSpace(strings.Join(rest, ""))}
					if told := wake(); !slices.Equal(told, whole) {
						t.Fatalf("the wake after the room heard the start told the voice %q, want %q", told, whole)
					}
					if held := heldTexts(rec); len(held) != len(rest) {
						t.Fatalf("control: the rest waits in the rows %q, want one a word", held)
					}
					r.clock.Advance(10 * time.Millisecond)
					next.by.say(t, tc.says)
					if told := wake(); !slices.Equal(told, tc.want) {
						t.Fatalf("the wake after the room heard %q told the voice %q, want %q", tc.says, told, tc.want)
					}
				})
			})
		}
	}
}

// TestWordsThatNoReadToldWaitThoughTheirRowGrows fails if a late answer loses
// words that a wake could not tell because the write of its row's text failed:
// the voice says what it was told, the words come into the row once the store is
// back, and the room did not hear them. Its control stores them before the wake:
// the voice says the whole answer, and nothing waits.
func TestWordsThatNoReadToldWaitThoughTheirRowGrows(t *testing.T) {
	runParallel(t)
	const start, end = "Apple banana cherry dragon eagle falcon", " grape hammer island."
	for _, down := range []bool{true, false} {
		for _, keeps := range []bool{true, false} {
			t.Run(fmt.Sprintf("the write fails %v/keeps its session %v", down, keeps), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					rec := &writeFailRecorder{}
					r, _, old := lateAnswerRigOver(t, false, func(h *heldRecorder) Recorder {
						rec.heldRecorder = h
						return rec
					}, func(r *loopRig) { r.syncJournal = true })
					late := func(key, text string) {
						t.Helper()
						if !old.send(TalkEvent{Kind: Said, Speech: 976, Fragment: key, Text: text}) {
							t.Fatalf("the loop did not take %q", text)
						}
						r.clock.Advance(loopSaidSettle)
						synctest.Wait()
					}
					late("start", start)
					rec.failText.Store(down)
					late("end", end)
					told, want := start+end, []string(nil)
					if down {
						told, want = start, []string{start + end}
					}
					next := openAnother(t, r, keeps)
					next.is(t, []string{told}, true)
					r.clock.Advance(10 * time.Millisecond)
					next.by.say(t, told)
					rec.failText.Store(false)
					next.by.setPending(0)
					r.quiet()
					synctest.Wait()
					decide(t, r, old, OutcomeHeld, "start", "end")
					if keeps {
						next = toldByWake(t, r, next.by)
					} else {
						next = goAhead(t, r, nil, false)
					}
					if !slices.Equal(next.results, want) {
						t.Fatalf("the next wake told the voice the results %q, want %q", next.results, want)
					}
				})
			})
		}
	}
}

// downRecorder is the record of a store whose inserts of a said row fail while
// down is set.
type downRecorder struct {
	*heldRecorder
	down atomic.Bool
}

//nolint:gocritic // hugeParam: voice.Recorder passes the item by value
func (r *downRecorder) AddVoiceItem(item storage.VoiceItem) (int64, bool, error) {
	if item.Kind == "said" && r.down.Load() {
		return 0, false, errors.New("store unavailable")
	}
	return r.heldRecorder.AddVoiceItem(item)
}

// TestTheRestOfAnAnswerWaitsUntilItsVoiceGetsIt fails if a read of the record
// that the voice did not get before it began to speak counts as told. A wake told
// that voice the start of a late answer. The rest comes, and the unit reads it
// for the voice, which then says the start. The rest waits, decided or not, and
// the next wake tells it and nothing of the start, when the read failed, since
// another answer could not be stored; when the voice did not take the wake's
// text or the call's answer; and when it got that only once it spoke, also with words
// that the room did not hear, or with half of the start in a speech before. In
// the controls the voice got the read, so most of what it was told, the start,
// ends the rest too; and with no read the rest waits.
func TestTheRestOfAnAnswerWaitsUntilItsVoiceGetsIt(t *testing.T) {
	runParallel(t)
	const start, rest, other = "Bridge seventeen reopens beside the northern harbor today.", " Ferries resume tomorrow.", "Gate charlie closed."
	waits := []string{strings.TrimSpace(rest)}
	for _, tc := range []struct {
		read, trouble string
		keeps         []bool
		want          []string
	}{
		{"none", "", []bool{true, false}, waits},
		{"wake", "", []bool{true}, nil},
		{"wake", "the read fails", []bool{true}, append(waits, other)},
		{"wake", "the voice does not take it", []bool{true}, waits},
		{"call", "", []bool{true, false}, nil},
		{"call", "the read fails", []bool{true, false}, append(waits, other)},
		{"call", "the voice does not take it", []bool{true, false}, waits},
		{"call", "the voice speaks before it", []bool{true, false}, waits},
		{"call", "the voice began unheard before it", []bool{true, false}, waits},
		{"call", "between two speeches that say the start", []bool{true, false}, waits},
	} {
		for n := range 2 * len(tc.keeps) {
			keeps, decided := tc.keeps[n/2], n%2 != 0
			t.Run(fmt.Sprintf("%s/%s/keeps its session %v/decided %v", tc.read, tc.trouble, keeps, decided), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					store := &downRecorder{}
					r, _, old := lateAnswerRigWith(t, false, func(cfg *LoopConfig, r *loopRig, rec *heldRecorder) {
						r.syncJournal = true
						store.heldRecorder = rec
						cfg.Recorder, cfg.Tools = store, newWatchedTools(store)
					})
					var keys []string
					late := func(speech uint64, text string) {
						t.Helper()
						if !old.send(TalkEvent{Kind: Said, Speech: speech, Fragment: text, Text: text}) {
							t.Fatalf("the loop did not take %q", text)
						}
						keys = append(keys, text)
						r.clock.Advance(loopSaidSettle)
						synctest.Wait()
					}
					late(976, start)
					next := openAnother(t, r, keeps)
					next.is(t, []string{start}, true)
					r.clock.Advance(10 * time.Millisecond)
					late(976, rest)
					if tc.trouble == "the read fails" {
						store.down.Store(true)
						late(977, other)
					}
					answer := func() {}                 // lets the voice get the call's answer
					speech, aloud := uint64(978), start // what the voice says once the unit read the rest for it
					switch tc.read {
					case "wake":
						if tc.trouble == "the voice does not take it" {
							next.by.mu.Lock()
							next.by.contextError = strings.TrimSpace(rest)
							next.by.mu.Unlock()
						}
						next.by.setPending(0)
						r.quiet()
						synctest.Wait()
						next = toldByWake(t, r, next.by) // the fake lists a text that it did not take too
						next.by.mu.Lock()
						toFail := next.by.contextError
						next.by.mu.Unlock()
						if got := strings.Contains(next.text, waits[0]); got != (tc.trouble != "the read fails") || toFail != "" {
							t.Fatalf("control: the wake gave the voice %q, and is still to fail one with %q", next.text, toFail)
						}
					case "call":
						switch tc.trouble {
						case "the voice speaks before it", "the voice does not take it":
							answer = next.by.blockAnswers()
						case "between two speeches that say the start":
							half := strings.Index(start, " beside")
							if !next.by.send(TalkEvent{Kind: Said, Speech: speech, Text: start[:half]}) {
								t.Fatal("the loop did not take the first half of the start aloud")
							}
							speech, aloud = speech+1, start[half:]
							r.clock.Advance(10 * time.Millisecond)
						case "the voice began unheard before it":
							for _, e := range []TalkEvent{
								{Kind: Said, Speech: speech, Fragment: "unheard", Text: "Well, "},
								{Kind: Delivered, Fragments: []string{"unheard"}, Outcome: OutcomeUnknown},
							} {
								if !next.by.send(e) {
									t.Fatalf("the loop did not take %+v", e)
								}
							}
							r.clock.Advance(10 * time.Millisecond)
						}
						askState(t, next.by, "state")
						synctest.Wait()
						if a, _ := answerTo(next.by, "state"); strings.Contains(a.Output, waits[0]) != (tc.trouble != "the read fails") {
							t.Fatalf("control: wispr_state said %q", a.Output)
						}
						if tc.trouble == "the voice does not take it" {
							time.Sleep(loopVoiceWait + time.Second)
							synctest.Wait()
						}
						failed := slices.ContainsFunc(r.logsNow(), func(s string) bool { return strings.Contains(s, "answer a function call") })
						if failed != (tc.trouble == "the voice does not take it") {
							t.Fatalf("control: the voice did not take the call's answer: %v; the logs are %q", failed, r.logsNow())
						}
					}
					r.clock.Advance(10 * time.Millisecond)
					if !next.by.send(TalkEvent{Kind: Said, Speech: speech, Text: aloud}) {
						t.Fatal("the loop did not take the start aloud")
					}
					r.clock.Advance(10 * time.Millisecond)
					answer()
					synctest.Wait()
					store.down.Store(false)
					next.by.setPending(0)
					r.quiet()
					synctest.Wait()
					if decided { // the start aloud has its row now, so the unit judges it from the record
						decide(t, r, old, OutcomeHeld, keys...)
					}
					if keeps {
						next = toldByWake(t, r, next.by)
					} else {
						next = goAhead(t, r, nil, false)
					}
					if !slices.Equal(next.results, tc.want) {
						t.Fatalf("the next wake told the voice the results %q, want %q", next.results, tc.want)
					}
				})
			})
		}
	}
}

// TestAnAnswerThatTheRoomHeardIsToldAtMostOnceMore fails if an answer that the
// room heard is told by more than one later wake, or by any in an ordinary
// order. Two orders tell its end once more, since the voice says the end in a
// speech that it began before the unit told it the end: it reads the end with
// wispr_state once that speech started, or says it from what it knows. In a
// third, the answer's own voice decides its last words only after the room heard
// them: they wait again, and are judged without the words decided before, so the
// room must have heard most of those alone. The next wake tells what waits, the
// voice says it, and no later wake does. In every other order most of the words
// that the voice was told, together, end all of them, also when it said the end
// in words of its own.
func TestAnAnswerThatTheRoomHeardIsToldAtMostOnceMore(t *testing.T) {
	runParallel(t)
	const start, end = "Apple banana cherry dragon eagle falcon", " grape hammer."
	for _, tc := range []struct {
		name  string
		order []string // the wake that opens the other conversation, the end of the late answer, that conversation's call, and what it says
		more  int      // the later wakes that tell the voice any of the answer
	}{
		{"a call in the middle of the speech reads the end", []string{"wake", "says the start", "end", "call", "says the end"}, 1},
		{"a call before the first word of the speech reads the end", []string{"wake", "end", "a speech starts", "call", "says the start", "says the end"}, 1},
		{"no read tells the end, and the voice says it", []string{"wake", "end", "says the start", "says the end"}, 1},
		{"a call before the speech reads the end, and the last words are decided after the speech", []string{"wake", "end", "call", "says the start", "says the end", "decides the rest"}, 1},
		{"a call before the speech reads the end", []string{"wake", "end", "call", "says the start", "says the end"}, 0},
		{"a call reads the end, and a new speech says it", []string{"wake", "says the start", "end", "call", "a new speech", "says the end"}, 0},
		{"the whole answer came before the wake", []string{"end", "wake", "says the start", "says the end"}, 0},
		{"the whole answer came before the wake, and a call read it", []string{"end", "wake", "call", "says the start", "says the end"}, 0},
		{"the whole answer came before the wake, and a call read it in the speech", []string{"end", "wake", "says the start", "call", "says the end"}, 0},
	} {
		for _, says := range []string{end, " grapes, a mallet."} {
			if says != end && slices.Contains(tc.order, "a new speech") {
				continue // that speech says none of the words of the end that the call told: the room has not heard it
			}
			for _, keeps := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/as %q/keeps its session %v", tc.name, says, keeps), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						r, _, old := lateAnswerRigWith(t, false, func(cfg *LoopConfig, r *loopRig, rec *heldRecorder) {
							r.syncJournal = true
							cfg.Tools = newWatchedTools(rec)
						})
						decidesLate := slices.Contains(tc.order, "decides the rest")
						late := func(key, text string, decided bool) {
							t.Helper()
							if !old.send(TalkEvent{Kind: Said, Speech: 976, Fragment: key, Text: text}) {
								t.Fatalf("the loop did not take %q", text)
							}
							if decided {
								decide(t, r, old, OutcomeHeld, key)
							}
						}
						var next *wakeTold
						speech := uint64(977)
						aloud := func(text string) {
							t.Helper()
							if !next.by.send(TalkEvent{Kind: Said, Speech: speech, Text: text}) {
								t.Fatalf("the loop did not take %q", text)
							}
						}
						const lastWord = " falcon"
						late("start", strings.TrimSuffix(start, lastWord), true)
						late("last word of the start", lastWord, !decidesLate)
						for _, step := range tc.order {
							r.clock.Advance(10 * time.Millisecond)
							switch step {
							case "wake":
								next = openAnother(t, r, keeps)
								if len(next.results) != 1 || !strings.HasPrefix(next.results[0], start) {
									t.Fatalf("control: the wake told the voice %q, want one answer that begins %q", next.results, start)
								}
							case "end":
								late("end", end, !decidesLate)
							case "decides the rest":
								decide(t, r, old, OutcomeHeld, "last word of the start", "end")
							case "call":
								askState(t, next.by, "state")
								synctest.Wait()
								if a, _ := answerTo(next.by, "state"); !strings.Contains(a.Output, strings.TrimSpace(end)) && !strings.HasPrefix(tc.name, "the whole answer") {
									t.Fatalf("control: wispr_state said %q, without %q", a.Output, end)
								}
							case "says the start":
								aloud(start)
							case "a new speech":
								speech++
							case "a speech starts":
								if !next.by.send(TalkEvent{Kind: SpeechStarted, Speech: speech}) {
									t.Fatal("the loop did not take the start of the speech")
								}
							case "says the end":
								aloud(says)
							}
						}
						if slices.Contains(tc.order, "a speech starts") && !next.by.send(TalkEvent{Kind: SpeechEnded, Speech: speech}) {
							t.Fatal("the loop did not take the end of the speech")
						}
						var told []string
						for range 3 {
							r.clock.Advance(10 * time.Millisecond)
							next.by.setPending(0)
							r.quiet()
							synctest.Wait()
							if keeps {
								next = toldByWake(t, r, next.by)
							} else {
								next = goAhead(t, r, nil, false)
							}
							r.clock.Advance(10 * time.Millisecond)
							for _, result := range next.results {
								told = append(told, result)
								next.by.say(t, result)
							}
						}
						waits, more := end, tc.more
						if decidesLate {
							waits = lastWord + end
							if says == end {
								more = 0 // the room heard each of these words
							}
						}
						if want := slices.Repeat([]string{strings.TrimSpace(waits)}, more); !slices.Equal(told, want) {
							t.Fatalf("the three wakes after the room heard the answer told the voice %q, want %q", told, want)
						}
					})
				})
			}
		}
	}
}

// TestTheRoomHearingBothPartsOfAnAnswerEndsBoth fails if an answer whose start
// the room heard, and then, once it came, its end, still waits after its voice
// decides that it waits. Its control hears the start alone.
func TestTheRoomHearingBothPartsOfAnAnswerEndsBoth(t *testing.T) {
	runParallel(t)
	const start, end = "Apple banana cherry dragon eagle falcon", " grape hammer island."
	for _, both := range []bool{true, false} {
		t.Run(fmt.Sprintf("the room hears the end %v", both), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, _, old := lateAnswerRigWith(t, false, func(_ *LoopConfig, r *loopRig, _ *heldRecorder) { r.syncJournal = true })
				next := openAnother(t, r, true)
				keys := sayUndecided(t, old, 976, start)
				r.clock.Advance(10 * time.Millisecond)
				next.by.say(t, start)
				r.clock.Advance(10 * time.Millisecond)
				if !old.send(TalkEvent{Kind: Said, Speech: 976, Fragment: "end", Text: end}) {
					t.Fatal("the loop did not take the end of the answer")
				}
				r.clock.Advance(10 * time.Millisecond)
				want := []string{strings.TrimSpace(end)}
				if both {
					next.by.say(t, end)
					want = nil
				}
				for _, key := range append(keys, "end") {
					if !old.send(TalkEvent{Kind: Delivered, Fragments: []string{key}, Outcome: OutcomeHeld}) {
						t.Fatalf("the loop did not take the decision on %q", key)
					}
				}
				r.clock.Advance(loopSaidSettle)
				next.by.setPending(0)
				r.quiet()
				synctest.Wait()
				toldByWake(t, r, next.by).is(t, want, false)
			})
		})
	}
}

// TestAWordOfAnAnswerInOtherSpeechLeavesItWaiting fails if an answer in two
// rows, one for each decision, loses the first to a later sentence with only
// that row's word in it: no words came between the rows, so the room heard
// neither as the answer. Its control is a sentence that holds most of the
// answer, which ends both.
func TestAWordOfAnAnswerInOtherSpeechLeavesItWaiting(t *testing.T) {
	runParallel(t)
	const first, second = "Falcon", " lands on Friday with cargo."
	for says, waits := range map[string][]string{
		"The falcon flew.": {first + second},
		first + second:     nil,
	} {
		t.Run("the room hears "+says, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, rec, old := lateAnswerRigWith(t, false, func(_ *LoopConfig, r *loopRig, _ *heldRecorder) { r.syncJournal = true })
				next := openAnother(t, r, true)
				keys := sayUndecided(t, old, 976, first, second)
				for _, key := range keys {
					decide(t, r, old, OutcomeHeld, key)
				}
				items, err := rec.VoiceItems("sess-1")
				if err != nil {
					t.Fatal(err)
				}
				if results := storage.HeldResults(items); len(results) != 1 || len(results[0].IDs) != 2 {
					t.Fatalf("control: the results are %+v, want one of two rows", results)
				}
				r.clock.Advance(10 * time.Millisecond)
				next.by.say(t, says)
				next.by.setPending(0)
				r.quiet()
				synctest.Wait()
				toldByWake(t, r, next.by).is(t, waits, false)
			})
		})
	}
}
