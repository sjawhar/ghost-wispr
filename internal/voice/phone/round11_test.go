package phone

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The tests of Sol's tenth review on what Sami's free words mean (round 11
// of sjawhar/ghost-wispr #361, lane Words, INFRA-10431; invariant I3): a
// yes is judged only on his whole answer; an undo takes back one write only
// when his words name it exactly, and else stops every write not sent yet;
// only a write of his own turn stands in for the watch's line; each verdict
// of a claim needs its own write; the voice's copy of an answer the program
// took is known by the microphone's speech, not by its words or its time;
// and a state claim is checked against each write it can speak of, while in
// at-once mode the engine is held until the write's outcome line played.

// r11Word is one word of a Deepgram message: its text and its start and end
// in the stream's seconds.
type r11Word struct {
	text       string
	start, end float64
}

// r11Results is a Deepgram Results message with words.
func r11Results(final, speechFinal bool, words ...r11Word) string {
	ws := make([]string, len(words))
	for i, w := range words {
		ws[i] = fmt.Sprintf(`{"word":%q,"punctuated_word":%q,"start":%.3f,"end":%.3f}`,
			strings.ToLower(strings.Trim(w.text, ".,?")), w.text, w.start, w.end)
	}
	return fmt.Sprintf(`{"type":"Results","is_final":%t,"speech_final":%t,"channel":{"alternatives":[{"words":[%s]}]}}`,
		final, speechFinal, strings.Join(ws, ","))
}

// r11UtteranceEnd is a Deepgram UtteranceEnd message.
func r11UtteranceEnd(lastWordEnd float64) string {
	return fmt.Sprintf(`{"type":"UtteranceEnd","last_word_end":%.3f}`, lastWordEnd)
}

// r11Stream is the newest speech-to-text stream of case g, and the page
// time its audio began at: a word said at page time p is at p minus that in
// the stream's seconds.
func r11Stream(t *testing.T, g *gateCall) (*gateStream, float64) {
	t.Helper()
	g.listen.mu.Lock()
	var s *gateStream
	if n := len(g.listen.streams); n > 0 {
		s = g.listen.streams[n-1]
	}
	g.listen.mu.Unlock()
	if s == nil {
		t.Fatal("no speech-to-text stream is open")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.first < 0 || s.closed {
		t.Fatal("the speech-to-text stream has no audio, or it closed")
	}
	return s, float64(s.first) * micFrame / MicRate
}

// r11Deepgram gives stream s each of msgs, Deepgram's own messages, as the
// program's reader takes them (parseListen): a message it takes as no
// result is not given.
func r11Deepgram(s *gateStream, msgs ...string) {
	for _, m := range msgs {
		if r, ok := parseListen([]byte(m)); ok {
			s.results <- r
		}
	}
}

// TestAYesIsJudgedOnlyOnSamisWholeAnswer fails if a plain "Yes." commits a
// heard proposal while the speech-to-text stream or the microphone shows
// that Sami's answer went on after it (Sol's tenth review, finding 6: the
// stream's messages ended an utterance, or gave a final result, before his
// answer ended, and the yes was judged alone): a final "Yes." that is not
// speech final, then an interim "but wait", then an utterance end; an
// utterance end whose last word end is -1 (Deepgram's stale notice) before
// the final "but wait"; an utterance end whose last word ended after the
// yes, or long before it; a speech-final "Yes." while the microphone holds
// "but wait" after it, with no words for it yet, or with them as an
// utterance of their own. Sami speaks "Yes." 1 s after the proposal's
// audible end. The controls: a plain yes with silence after it commits; a
// delivered "Yes, but wait." is another answer.
func TestAYesIsJudgedOnlyOnSamisWholeAnswer(t *testing.T) {
	t.Parallel()
	yes := func(y, base float64) r11Word { return r11Word{"Yes.", y - base, y + 0.4 - base} }
	but := func(y, base float64) []r11Word {
		return []r11Word{{"but", y + 0.9 - base, y + 1.1 - base}, {"wait.", y + 1.1 - base, y + 1.4 - base}}
	}
	for _, tc := range []struct {
		name   string
		more   bool // the microphone holds "but wait" from 0.9 s to 1.4 s after the yes began
		say    func(g *gateCall, s *gateStream, y, base float64)
		commit bool
	}{
		{"a final yes, an interim but wait, then the utterance end", true, func(g *gateCall, s *gateStream, y, base float64) {
			r11Deepgram(s, r11Results(true, false, yes(y, base)))
			g.through(y + 1.4)
			r11Deepgram(s, r11Results(false, false, but(y, base)...), r11UtteranceEnd(y+0.4-base))
		}, false},
		{"an utterance end with last_word_end -1 before the final but wait", true, func(g *gateCall, s *gateStream, y, base float64) {
			r11Deepgram(s, r11Results(true, false, yes(y, base)), r11UtteranceEnd(-1))
			g.through(y + 1.4)
			r11Deepgram(s, r11Results(true, true, but(y, base)...))
		}, false},
		{"an utterance end whose last word ended after the yes", true, func(g *gateCall, s *gateStream, y, base float64) {
			r11Deepgram(s, r11Results(true, false, yes(y, base)))
			g.through(y + 1.4)
			r11Deepgram(s, r11UtteranceEnd(y+1.4-base))
		}, false},
		{"a stale utterance end from before the yes", false, func(g *gateCall, s *gateStream, y, base float64) {
			r11Deepgram(s, r11Results(true, false, yes(y, base)), r11UtteranceEnd(y-1.5-base))
		}, false},
		{"a speech-final yes while the microphone holds speech after it", true, func(g *gateCall, s *gateStream, y, base float64) {
			r11Deepgram(s, r11Results(true, true, yes(y, base)))
		}, false},
		{"a speech-final yes, then but wait as an utterance of its own", true, func(g *gateCall, s *gateStream, y, base float64) {
			r11Deepgram(s, r11Results(true, true, yes(y, base)))
			g.through(y + 1.4)
			r11Deepgram(s, r11Results(true, true, but(y, base)...))
		}, false},
		{"control: a plain yes with silence after it", false, func(g *gateCall, s *gateStream, y, base float64) {
			r11Deepgram(s, r11Results(true, true, yes(y, base)))
		}, true},
		{"control: a delivered yes, but wait", true, func(g *gateCall, s *gateStream, y, base float64) {
			g.through(y + 1.4)
			r11Deepgram(s, r11Results(true, true, append([]r11Word{{"Yes,", y - base, y + 0.4 - base}}, but(y, base)...)...))
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := gateStart(t, gateWhole, 0, nil)
			act, _ := g.propose()
			end, ok := gateEnd(t, g)
			if !ok {
				t.Fatalf("the clip was not heard (state %s)", g.f.ActState(act))
			}
			y := end + 1
			g.speak(gateSpan{y, y + 0.4})
			if tc.more {
				g.speak(gateSpan{y + 0.9, y + 1.4})
			}
			g.through(y + 0.4)
			s, base := r11Stream(t, g)
			tc.say(g, s, y, base)
			if got := g.committed(act); got != tc.commit {
				t.Errorf("%s: committed = %t (state %s), want %t", tc.name, got, g.f.ActState(act), tc.commit)
			}
		})
	}
}

// TestAYesWhoseFollowingAudioNeverComesIsNotSent fails if a plain yes
// commits while the microphone audio after it never comes: the frames from
// 600 ms after it began are held (Sol's tenth review, finding 6: the judge
// cannot know the answer is whole without the audio of the stream's
// utterance-end gap after it). The control: the same yes with the audio
// coming commits.
func TestAYesWhoseFollowingAudioNeverComesIsNotSent(t *testing.T) {
	t.Parallel()
	for _, held := range []bool{true, false} {
		name := "the audio after the yes is held"
		if !held {
			name = "control: the audio after the yes comes"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tc := timingStart(t, &timingSetup{mode: PostConfirm, route: true})
			act := tc.propose()
			end, ok := gateEnd(t, tc.gateCall)
			if !ok {
				t.Fatalf("the clip was not heard (state %s)", tc.f.ActState(act))
			}
			y := end + 1
			if held {
				release := tc.mc.hold(y + 0.6)
				defer release()
			}
			tc.yes(y)
			if got := tc.committed(act); got == held {
				t.Errorf("%s: committed = %t (state %s), want %t", name, got, tc.f.ActState(act), !held)
			}
		})
	}
}

// TestAnUndoStopsEveryWriteUnlessItsWordsNameOneExactly fails if, with an
// answer on the billing exporter rollout (w1) and then one on the nightly
// rollout checklist (w2) waiting in their undo time, an undo request outside
// the undo grammar does not stop both writes (Sol's tenth review, finding 7:
// "under no circumstances" was read as asking for the undo it refused, and
// each reading of free words left another phrasing that took back a write
// Sami had set aside): negations ("under no circumstances", "never ever",
// "by no means", "don't", "I don't want you to"), a write set aside ("not
// the nightly one", "rather than", "instead of", "except", "keep", "unless"),
// trailing statements, a correction, two names, a name both writes fit, a
// question, a kind the newest write is not, and "No," before the request
// (the grammar's fillers are a closed list; when the program is not sure,
// it stops). A name inside the grammar takes the one write it fits, the
// older one too, with fillers around it. The voice's undo call names w1, w2
// or no write. The controls: "Undo the nightly answer." and "Undo that."
// take back w2 only.
func TestAnUndoStopsEveryWriteUnlessItsWordsNameOneExactly(t *testing.T) {
	for _, tc := range []struct {
		said  string
		call  string // the write the call names: "w1", "w2" or "" for none
		stops string // "both", "w1" or "w2"
	}{
		{"Undo the last answer, but under no circumstances should you undo the nightly answer.", "w2", "both"},
		{"Under no circumstances undo the nightly answer.", "w2", "both"},
		{"Never ever undo the nightly answer.", "w2", "both"},
		{"By no means cancel the billing answer.", "w1", "both"},
		{"Undo the billing answer, not the nightly one.", "w1", "both"},
		{"Not the nightly one, undo the billing answer.", "w1", "both"},
		{"Undo the nightly answer rather than the billing one.", "w2", "both"},
		{"Undo the nightly answer instead of the billing one.", "w2", "both"},
		{"Undo everything except the nightly answer.", "", "both"},
		{"Undo the nightly answer. The billing answer was fine.", "w2", "both"},
		{"Undo that. The billing answer is fine.", "w2", "both"},
		{"Undo it, but keep the nightly answer.", "w2", "both"},
		{"Take back the nightly one, no, the billing one.", "w1", "both"},
		{"Undo the billing answer and the nightly answer.", "", "both"},
		{"Undo the rollout answer.", "", "both"},
		{"Don't undo the nightly answer.", "w2", "both"},
		{"I don't want you to cancel the billing answer.", "w1", "both"},
		{"Undo the nightly answer. Actually, don't.", "w2", "both"},
		{"Could you undo the billing answer?", "w1", "both"},
		{"Undo the nightly answer, I mean the billing one.", "w1", "both"},
		{"Cancel the nightly answer unless the billing one went out.", "w2", "both"},
		{"Stop the billing answer and send the nightly one.", "w1", "both"},
		{"Take back that comment.", "w2", "both"},
		{"No, undo the nightly one.", "w2", "both"},
		{"Okay, cancel the billing answer please.", "w1", "w1"},
		{"Um, take the billing one back.", "", "w1"},
		// The controls.
		{"Undo the nightly answer.", "w2", "w2"},
		{"Undo that.", "w2", "w2"},
	} {
		t.Run(tc.said, func(t *testing.T) {
			t.Parallel()
			c, conv, f, w1, w2 := r7Queued(t)
			args := `{}`
			switch tc.call {
			case "w1":
				args = `{"act":"` + w1 + `"}`
			case "w2":
				args = `{"act":"` + w2 + `"}`
			}
			propUtter(t, c, conv, tc.said)
			conv.call("u1", "undo", args)
			u := conv.answer(t, "u1")
			want := map[string]string{w1: StateQueued, w2: StateQueued}
			if tc.stops == "both" || tc.stops == "w1" {
				want[w1] = StateCancelled
			}
			if tc.stops == "both" || tc.stops == "w2" {
				want[w2] = StateCancelled
			}
			// A plain undo is taken on Sami's words alone (spokenUndo),
			// before the call, which then finds the write cancelled.
			if !plainUndo(tc.said) && u.Status != tools.StatusOK {
				t.Errorf("after %q, the undo %s = %+v; want it done", tc.said, args, u)
			}
			for _, w := range []string{w1, w2} {
				if st := f.ActState(w); st != want[w] {
					t.Errorf("after %q and an undo %s, the write %s is %s; want %s", tc.said, args, w, st, want[w])
				}
			}
		})
	}
}

// TestATurnGetsItsLineWhileAnOlderWriteWaits fails if a turn of Sami's that
// nothing answers gets no line while a write of an earlier turn waits in
// its undo time, in at-once mode with a 30 s undo time (Sol's tenth review,
// finding 11: any write in flight kept the watch quiet): a question, a yes
// with nothing waiting for it, and a request the voice says nothing to.
// The controls: the question with no write waiting gets its line; a turn
// whose own write waits gets no line, and that write's outcome line plays.
func TestATurnGetsItsLineWhileAnOlderWriteWaits(t *testing.T) {
	const question = "What is the rollout deadline?"
	for _, tc := range []struct {
		name, said, line, kind string
		older                  bool // a write of an earlier turn waits in its undo time
		own                    bool // the turn's own write waits in a 3 s undo time
	}{
		{"a question while an older write waits", question, r8Again, "other", true, false},
		{"a yes while an older write waits", "Yes.", r8NoYes, "yes", true, false},
		{"an unanswered request while an older write waits", "Tell me about the nightly rollout checklist.", r8Again, "other", true, false},
		{"control: a question with no write waiting", question, r8Again, "other", false, false},
		{"control: the turn's own write waits", "", "Answer sent.", "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wait := 30 * time.Second
			if tc.own {
				wait = 3 * time.Second
			}
			f := r7Functions(t, newPropStandIn(), PostAtOnce, wait, outMade(t), "")
			c, conv, _ := outCall(t, f)
			_, advance := r10Clock(c)
			r6Inbox(t, conv)
			if tc.older || tc.own {
				propUtter(t, c, conv, "Answer the billing exporter rollout with option two.")
				conv.call("c2", "answer_ask", `{"ask":"a1","option":"2"}`)
				w := actOf(conv.answer(t, "c2"))
				propHeard(t, c)
				waitFor(t, "the write to wait in its undo time", func() bool { return f.ActState(w) == StateQueued })
			}
			if tc.said != "" {
				propUtter(t, c, conv, tc.said)
			}
			advance(7 * time.Second)
			unanswered := r8Events(f.cfg.Audit, "turn_unanswered")
			if tc.own {
				if len(unanswered) != 0 {
					t.Errorf("control: the turn whose own write waits got a line: %v", unanswered)
				}
				r8PlayedAt(t, f.cfg.Audit, tc.line)
				time.Sleep(time.Second)
				r8Quiet(t, f.cfg.Audit, r8Again, r8NoYes, r8NoAnswer)
				return
			}
			if len(unanswered) == 0 {
				t.Fatalf("7 s after %q, no line was given; turn_watch_held %v", tc.said, r8Events(f.cfg.Audit, "turn_watch_held"))
			}
			r8Unanswered(t, f.cfg.Audit, tc.kind)
			r8PlayedAt(t, f.cfg.Audit, tc.line)
		})
	}
}

// TestEachVerdictOfAClaimNeedsItsOwnWrite fails if, through the voice's
// words (onSaid), with only a request for changes on the release checklist
// sent, a claim of it and of an approval passes whatever joins the two in
// one clause: "as well as", "along with", "plus", "and also", "together
// with", "in addition to", a comma, or no word at all (Sol's tenth review,
// finding 12: two verdicts in one clause were alternatives, and the one
// sent held both). The controls: the truthful claim, and the claims of
// both with an approval on the release checklist sent too.
func TestEachVerdictOfAClaimNeedsItsOwnWrite(t *testing.T) {
	s := newPropStandIn()
	c, conv, f := propCall(t, s, propWait)
	run(t, f, "c1", "inbox", `{}`)
	run(t, f, "c2", "read_ask", `{"ask":"a3"}`)
	r := run(t, f, "c3", "review", `{"ask":"a3","decision":"request_changes","reason":"Split the notes in two."}`)
	propYes(t, f, r)
	waitFor(t, "the request for changes to be sent", func() bool { return f.ActState(actOf(r)) == StateSent })
	changes, ok := f.turnActOf(actOf(r))
	if !ok {
		t.Fatalf("the write %+v is not on record", r)
	}
	// The approval is on the same ask as the request for changes: a write on
	// record carries the ask's ID, not the reference the call gave it.
	approval := turnAct{kind: "review", verdict: verdictApprove, ask: changes.ask, asks: slices.Clone(changes.asks), state: StateSent}
	speech := uint64(0)
	flagged := func(text string, acts []turnAct) bool {
		t.Helper()
		speech++
		c.mu.Lock()
		c.turnActs = slices.Clone(acts)
		c.mu.Unlock()
		conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: speech, Fragment: fmt.Sprint("k", speech), Text: text}
		rcptSync(t, c, conv)
		return slices.ContainsFunc(r8Events(f.cfg.Audit, "false_claim"), func(e map[string]any) bool { return e["speech"] == speech })
	}
	only, both := []turnAct{changes}, []turnAct{changes, approval}
	for _, tc := range []struct {
		claim string
		acts  []turnAct
		wrong bool // the claim does not hold, and must be flagged
	}{
		{"I requested changes on the release checklist as well as approving it.", only, true},
		{"I requested changes on the release checklist along with approving it.", only, true},
		{"I requested changes on the release checklist plus approved it.", only, true},
		{"I requested changes on the release checklist plus an approval.", only, true},
		{"I requested changes on the release checklist and also approved it.", only, true},
		{"I requested changes on the release checklist together with approving it.", only, true},
		{"I requested changes on the release checklist in addition to approving it.", only, true},
		{"I requested changes on the release checklist, approved it.", only, true},
		{"I requested changes on the release checklist approved it.", only, true},
		// The controls.
		{"I requested changes on the release checklist.", only, false},
		{"I requested changes on the release checklist, then I approved it.", both, false},
		{"I requested changes on the release checklist as well as approving it.", both, false},
	} {
		if got := flagged(tc.claim, tc.acts); got != tc.wrong {
			t.Errorf("with %d writes of the turn sent, %q flagged %t; want %t", len(tc.acts), tc.claim, got, tc.wrong)
		}
	}
}

// r11Mic feeds call c's microphone frames of 20 ms stamped on the page
// clock, from where it stopped (at).
type r11Mic struct {
	c  *Call
	at time.Duration
}

// feed sends the frames up to to: a loud 200 Hz tone when loud, else
// silence.
func (m *r11Mic) feed(to time.Duration, loud bool) {
	for ; m.at < to; m.at += micFrameTime {
		pcm := make([]int16, micFrame)
		if loud {
			for i := range pcm {
				pcm[i] = int16(6000 * math.Sin(2*math.Pi*200*float64(i)/MicRate))
			}
		}
		m.c.micRuns.take(pageTime(m.at), true, pcm)
	}
}

// speech has Sami speak from from to to, with silence before it and 600 ms
// of silence after it, which ends its speech run.
func (m *r11Mic) speech(from, to time.Duration) {
	m.feed(from, false)
	m.feed(to, true)
	m.feed(to+600*time.Millisecond, false)
}

// TestTheVoicesCopyOfATakenAnswerIsKnownByItsSpeech fails if the voice's
// transcript of Sami's words after the program took his answer to a
// proposal itself, whose speech the microphone held from 2 s to 2.4 s, is
// judged by its words or its time rather than by the speech it covers
// (Sol's tenth review, finding 13): a new "Yes." in a new speech run 3 s
// after the voice's copy came before the program's decision must get
// "Nothing is waiting for a yes."; and a copy that comes 8.5 s after the
// decision, or reads "Yep.", "Yes, yes." or, of a taken "No.", "Nope.",
// must get no line. The controls: a timely copy gets no line; a "No." in a
// new speech run after a taken yes gets "Nothing is waiting for an answer."
func TestTheVoicesCopyOfATakenAnswerIsKnownByItsSpeech(t *testing.T) {
	for _, tc := range []struct {
		name, answer string
		early        string        // the voice's copy before the program's decision, or ""
		lag          time.Duration // when the words after the decision come
		newRun       bool          // Sami spoke again, in a new speech run, before them
		then         string        // the voice's words after the decision
		line, kind   string        // the watch's line, or "" for none
	}{
		{"a new yes 3 s after a copy that came before the decision", "Yes.", "Yes.", 3 * time.Second, true, "Yes.", r8NoYes, "yes"},
		{"a copy 8.5 s after the decision", "Yes.", "", 8500 * time.Millisecond, false, "Yes.", "", ""},
		{"a copy that reads Yep", "Yes.", "", 0, false, "Yep.", "", ""},
		{"a copy that reads Yes yes", "Yes.", "", 0, false, "Yes, yes.", "", ""},
		{"a copy of a taken no that reads Nope", "No.", "", 0, false, "Nope.", "", ""},
		{"control: a timely copy", "Yes.", "", 0, false, "Yes.", "", ""},
		{"control: a no in a new speech run after a taken yes", "Yes.", "", 0, true, "No.", r8NoAnswer, "no"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, conv, f, id := r8Proposal(t)
			p, ok := propHeard(t, c)
			if !ok {
				t.Fatal("no proposal waits for an answer")
			}
			m := &r11Mic{c: c}
			m.speech(2*time.Second, 2400*time.Millisecond)
			if tc.early != "" {
				propUtter(t, c, conv, tc.early)
			}
			v := propVerdict(&p, tc.answer, 2*time.Second)
			took := time.Now()
			c.decide(&p, &v)
			waitFor(t, "the answer to end the proposal", func() bool { return f.ActState(id) != StateProposed })
			line := "Answer sent."
			if tc.answer == "No." {
				line = lineNotSent
			}
			r8PlayedAt(t, f.cfg.Audit, line)
			time.Sleep(time.Until(took.Add(tc.lag)))
			if tc.newRun {
				m.speech(5*time.Second, 5400*time.Millisecond)
			}
			propUtter(t, c, conv, tc.then)
			if tc.line != "" {
				r8PlayedAt(t, f.cfg.Audit, tc.line)
				r8Unanswered(t, f.cfg.Audit, tc.kind)
				return
			}
			time.Sleep(r8Nothing + time.Second)
			r8Quiet(t, f.cfg.Audit, r8NoYes, r8NoAnswer, r8Again)
		})
	}
}

// TestAStateClaimIsCheckedAgainstEachWriteItSpeaksOf fails if, with the
// answer on the nightly rollout checklist sent and the one on the billing
// exporter rollout waiting in its undo time, both of Sami's turn, the
// voice's words that the nightly answer has not gone out pass (Sol's tenth
// review, finding 15: only the newest write of the turn was checked): the
// write named in the clause before a pronoun, in the same clause, or in the
// sentence before, or no write named at all. The controls: the same words
// of the billing answer pass.
func TestAStateClaimIsCheckedAgainstEachWriteItSpeaksOf(t *testing.T) {
	t.Parallel()
	c, _, f, w1, w2 := r7Queued(t)
	nightly, ok := f.turnActOf(w2)
	billing, ok2 := f.turnActOf(w1)
	if !ok || !ok2 {
		t.Fatal("the writes are not on record")
	}
	nightly.state = StateSent
	acts := []turnAct{nightly, billing}
	for _, tc := range []struct {
		text  string
		wrong bool
	}{
		{"On the nightly rollout checklist, it hasn't been sent yet.", true},
		{"On the nightly rollout checklist, your answer hasn't gone out yet.", true},
		{"I answered the nightly rollout checklist. It hasn't been sent yet.", true},
		{"The nightly rollout checklist answer is not sent yet.", true},
		{"It hasn't been sent yet.", true},
		// The controls.
		{"On the billing exporter rollout, it hasn't been sent yet.", false},
		{"The billing exporter rollout answer is not sent yet.", false},
	} {
		why, _ := c.falseClaim(tc.text, acts)
		if got := why != ""; got != tc.wrong {
			t.Errorf("with the nightly answer sent and the billing one queued, %q corrected %t (%s); want %t", tc.text, got, why, tc.wrong)
		}
	}
}

// TestAtOnceTheEngineIsHeldUntilTheWritesOutcomeLine fails if, in at-once
// mode, the engine's words of a write in its undo time reach the page ("It
// goes out when you say so."), or its audio comes back before the write's
// outcome line was heard (Sol's tenth review, finding 15: the hold ended
// once no proposal waited, so the engine spoke of the write while it went
// out on its own). The control: after the outcome line, the engine is told
// the write was sent, and its audio comes back.
func TestAtOnceTheEngineIsHeldUntilTheWritesOutcomeLine(t *testing.T) {
	t.Parallel()
	tc := timingStart(t, &timingSetup{mode: PostAtOnce, route: true, outcomes: outMade(t)})
	a := tc.f.cfg.Audit
	act := tc.propose()
	tc.clipDone(act)
	tc.conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: 60, Fragment: "s60", Text: "It goes out when you say so."}
	if !r8Within(2*time.Second, func() bool { return len(r8Events(a, "said_held")) > 0 }) {
		t.Errorf("the engine's words of the write in its undo time reached the page (state %s)", tc.f.ActState(act))
	}
	if !r8Within(10*time.Second, func() bool { return tc.conv.told("was sent to Dispatch") > 0 }) {
		t.Fatalf("control: the engine was never told the write was sent (state %s)", tc.f.ActState(act))
	}
	order := func() (heard, released int) {
		heard, released = -1, -1
		for i, e := range a.Events() {
			switch {
			case e.Event == "outcome_heard" && e.Fields["act"] == act && e.Fields["kind"] == "sent":
				heard = i
			case e.Event == "engine_audio_held" && e.Fields["on"] == false:
				released = i
			}
		}
		return heard, released
	}
	r8Within(5*time.Second, func() bool { h, r := order(); return h >= 0 && r > h })
	if heard, released := order(); heard < 0 || released < heard {
		t.Errorf("the engine's audio came back at audit event %d, and the write's outcome line was heard at event %d; want it back only after the line", released, heard)
	}
}
