package phone

import (
	"slices"
	"testing"
	"time"
)

// Round 12's class tests of the Words lane: Sol's eleventh review, finding
// 6 and the stop of finding 7. Each test holds Sol's example and more
// members of its class, with controls. The tests run on the Words model
// world (wordsWorld) and set its hook handler, so they do not run in
// parallel.

// TestAYesWithMoreOfTheAnswerInItsSpeechRunIsNotSent fails if a yes is sent
// when Sami's speech went on after it, in the same speech run or in a new
// one, whether the stream gives that speech in a later result or never
// (Sol's eleventh review, finding 6: a short "no" less than 300 ms after
// the yes, in the same run, was not seen, and the yes was judged on the
// first result that ended the utterance). The microphone has the audio
// through 3.6 s before the stream gives any result. The controls: a plain
// yes and silence is sent; "Yes, but wait" is another answer.
func TestAYesWithMoreOfTheAnswerInItsSpeechRunIsNotSent(t *testing.T) {
	yes := wordsWord{"Yes.", 2.0, 2.4}
	yesComma := wordsWord{"Yes,", 2.0, 2.4}
	no := wordsWord{"no.", 2.45, 2.56}
	for _, tc := range []struct {
		name  string
		loud  [][2]float64
		steps [][]string // the stream's messages, each group given once the one before it was taken
		end   float64    // the end of the last final result
		word  float64    // the end of the last word
		sent  bool
	}{
		{"a short no in the same speech run, in the next result", [][2]float64{{2.0, 2.58}},
			[][]string{{dgResults(true, true, 1.0, 2.44, yesComma)}, {dgResults(true, true, 2.44, 2.62, no)}}, 2.62, 2.56, false},
		{"a sound the stream never gives, 180 ms on in the same run", [][2]float64{{2.0, 2.58}},
			[][]string{{dgResults(true, true, 1.0, 2.44, yes)}}, 2.44, 2.4, false},
		{"an utterance end after the yes before the no in its run is final", [][2]float64{{2.0, 2.58}},
			[][]string{{dgResults(true, false, 1.0, 2.44, yesComma), dgUtteranceEnd(2.4)}, {dgResults(true, true, 2.44, 2.62, no)}}, 2.62, 2.56, false},
		{"a short no the stream never gives, in a new run 340 ms on", [][2]float64{{2.0, 2.4}, {2.74, 2.9}},
			[][]string{{dgResults(true, true, 1.0, 2.44, yes)}}, 2.44, 2.4, false},
		{"a no in a new run, in the next result", [][2]float64{{2.0, 2.4}, {2.74, 2.9}},
			[][]string{{dgResults(true, true, 1.0, 2.44, yes)}, {dgResults(true, true, 2.44, 2.94, wordsWord{"No.", 2.74, 2.9})}}, 2.94, 2.9, false},
		{"control: a plain yes and silence", [][2]float64{{2.0, 2.4}},
			[][]string{{dgResults(true, true, 1.0, 2.44, yes)}}, 2.44, 2.4, true},
		{"control: yes, but wait", [][2]float64{{2.0, 2.8}},
			[][]string{{dgResults(true, true, 1.0, 2.84, wordsWord{"Yes,", 2.0, 2.3}, wordsWord{"but", 2.35, 2.5}, wordsWord{"wait.", 2.55, 2.8})}}, 2.84, 2.8, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWordsWorld(t, wkWhole, PostConfirm)
			defer w.close()
			w.feed(1.0)
			w.propose("exporter", "Answer the billing exporter rollout with option two.", "answer_ask", `{"ask":"a1","option":"2"}`)
			propHeard(t, w.c)
			w.loud = tc.loud
			w.feed(3.6)
			for _, msgs := range tc.steps {
				w.give(msgs...)
			}
			w.feed(4.6)
			w.give(dgResults(false, false, tc.end, 4.56), dgUtteranceEnd(tc.word))
			w.settle()
			if got := w.sent("ask-exporter"); got != tc.sent {
				t.Errorf("the answer was sent to Dispatch: %t; want %t (the proposal is %s)", got, tc.sent, w.f.ActState(w.acts["exporter"]))
				for _, e := range w.c.cfg.Audit.Events() {
					if e.Event == "answer" || e.Event == "proposal_dropped" {
						t.Logf("%s: %v", e.Event, e.Fields)
					}
				}
			}
		})
	}
}

// r12Writes are the writes the round 12 tests queue: what Sami asks, the
// function the voice calls, and its arguments.
var r12Writes = map[string][3]string{
	"exporter": {"Answer the billing exporter rollout with option two.", "answer_ask", `{"ask":"a1","option":"2"}`},
	"nightly":  {"Answer the nightly rollout checklist with option one.", "answer_ask", `{"ask":"a2","option":"1"}`},
	"comment":  {"Post a comment on the release checklist: hold the notes.", "comment", `{"issue":"APP-3","body":"Hold the notes."}`},
}

// r12Queue has the voice propose each write of roles in at-once mode, each
// heard, so each waits in its undo time.
func r12Queue(w *wordsWorld, roles ...string) {
	w.t.Helper()
	for _, r := range roles {
		wr := r12Writes[r]
		w.queued(r, wr[0], wr[1], wr[2])
	}
}

// TestAnUndoStopCancelsEveryQueuedWriteAsOneStep fails if an undo whose
// words name no write exactly lets a write that waited in its undo time
// when the stop began go out, because that write's due timer ran between
// two cancels of the stop (Sol's eleventh review, finding 7: the stop
// cancelled its writes one at a time, so the timer of the second sent it
// before the stop reached it). The answers on the billing exporter rollout
// and on the nightly rollout checklist, and a comment on the release
// checklist, wait in their undo time, in that order; the hook point before
// each cancel of the stop (words.stop.undo) runs the named write's due
// timer at the given cancel. The controls: the same stop with no timer
// running cancels all three; a name that fits one write takes that write
// alone; a plain undo takes the newest write.
func TestAnUndoStopCancelsEveryQueuedWriteAsOneStep(t *testing.T) {
	all := []string{"exporter", "nightly", "comment"}
	for _, tc := range []struct {
		name, said string
		race       string // the write whose due timer runs at the stop's cancel at, or ""
		at         int
		cancelled  []string
	}{
		{"a name that fits two answers, the nightly answer's timer between the first two cancels", "Undo the rollout answer.", "nightly", 2, all},
		{"a negated undo, the nightly answer's timer between the first two cancels", "Don't undo the nightly answer.", "nightly", 2, all},
		{"two names, the comment's timer between the last two cancels", "Undo the billing answer and the nightly answer.", "comment", 3, all},
		{"a name that fits no write, the billing answer's timer at the first cancel", "Undo the audit comment.", "exporter", 1, all},
		{"control: the stop with no timer running", "Undo the rollout answer.", "", 0, all},
		{"control: a name that fits one write", "Undo the billing answer.", "", 0, []string{"exporter"}},
		{"control: a plain undo", "Undo that.", "", 0, []string{"comment"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWordsWorld(t, wkUndo, PostAtOnce)
			defer w.close()
			w.feed(1.0)
			r12Queue(w, all...)
			if tc.race != "" {
				w.raceAt(tc.at, tc.race)
			}
			propUtter(t, w.c, w.conv, tc.said)
			w.conv.call("u1", "undo", `{}`)
			w.conv.answer(t, "u1")
			w.setHook(nil)
			r8Within(2*time.Second, func() bool {
				return !slices.ContainsFunc(w.order, func(r string) bool { return w.f.ActState(w.acts[r]) == StateSending })
			})
			w.settle()
			for _, r := range w.order {
				want := StateQueued
				if slices.Contains(tc.cancelled, r) {
					want = StateCancelled
				}
				if got := w.f.ActState(w.acts[r]); got != want {
					t.Errorf("after %q, the %s write is %s; want %s", tc.said, r, got, want)
				}
				if slices.Contains(tc.cancelled, r) && w.sentNow(r) {
					t.Errorf("after %q, the %s write, queued when the stop began, went out", tc.said, r)
				}
			}
		})
	}
}
