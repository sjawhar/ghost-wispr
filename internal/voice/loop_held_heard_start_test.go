package voice

import (
	"fmt"
	"slices"
	"strings"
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
