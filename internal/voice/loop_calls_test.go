package voice

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The tests here bind an exchange to its recording session, and give each
// function call its exchange, its heard text and its record.

// unsentHas reports whether the open exchange holds a timing line of event
// for its session.
func (r *loopRig) unsentHas(event string) bool {
	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	return r.l.ex != nil && slices.ContainsFunc(r.l.ex.unsent, func(e loopTiming) bool { return e.event == event })
}

// allName fails unless every timing line names want, and there is one.
func (r *loopRig) allName(t *testing.T, want string) {
	t.Helper()
	lines := r.timingLines()
	if len(lines) == 0 {
		t.Fatal("control: no timing line was written")
	}
	for _, l := range lines {
		if l.sessionID != want {
			t.Errorf("%s names session %q, want %q", l.event, l.sessionID, want)
		}
	}
}

// TestEveryTimingEventOfTheFirstExchangeNamesItsSession fails if a timing
// event of a recording session's first exchange names no session, as its wake
// and its wake sound did: the session starts when Deepgram's first
// speech_final or UtteranceEnd flushes its finals, after the wake was heard
// on an interim result.
func TestEveryTimingEventOfTheFirstExchangeNamesItsSession(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.setSession("")
			r.hear("Wispr,", false) // an interim result, before any session
			c := r.waitOpen()
			eventually(t, "the wake sound's first frame", func() bool { return r.unsentHas("wake_chime_queued") })
			r.setSession("sess-2") // Deepgram's first speech_final starts the session
			r.hear("Wispr, what is happening?", true)
			c.say(t, "It is in review.")
			r.waitTiming("wake_heard", "wake_chime_queued", "first_audio", "speech_end")
			var wakeAt, firstAt time.Time
			for _, l := range r.timingLines() {
				if l.sessionID != "sess-2" {
					t.Errorf("%s names session %q, want sess-2", l.event, l.sessionID)
				}
				switch l.event {
				case "wake_heard":
					wakeAt = l.at.Wall
				case "first_audio":
					firstAt = l.at.Wall
				}
			}
			if wakeAt.IsZero() || firstAt.IsZero() {
				t.Fatalf("wake_heard at %v, first_audio at %v", wakeAt, firstAt)
			}
			if !slices.Contains(r.notesNow(), EventExchangeStarted+":sess-2") {
				t.Errorf("/ws events %v, want voice_exchange_started for sess-2", r.notesNow())
			}
		})
	}
}

// TestTheWakeReachesTheWebSocketAsItIsHeard fails if the voice_wake of an
// exchange that opened before its recording session waits for that session to
// start, as it did until the question's first final transcript, a second or
// more after the wake (INFRA-4592 S2-0a): the page and the acceptance driver
// read the event as the wake. Before its session it names none; the
// exchange's other events still wait for the session and name it. In a
// recording session it names that session.
func TestTheWakeReachesTheWebSocketAsItIsHeard(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name+", in a recording session", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.hear("Wispr,", false)
			r.waitOpen()
			eventually(t, "voice_wake for sess-1", func() bool {
				return slices.Contains(r.notesNow(), EventWakeHeard+":sess-1")
			})
		})
		t.Run(lc.name+", before its recording session", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.setSession("")
			r.hear("Wispr,", false) // an interim result, before any session
			r.waitOpen()
			eventually(t, "voice_wake on /ws before the session starts", func() bool {
				return slices.Contains(r.notesNow(), EventWakeHeard+":")
			})
			if !r.unsentHas("wake_heard") {
				t.Fatal("control: the exchange already has its session, so the wake did not come before it")
			}
			r.startSession("sess-2")
			eventually(t, "voice_exchange_started for sess-2", func() bool {
				return slices.Contains(r.notesNow(), EventExchangeStarted+":sess-2")
			})
			wakes := 0
			for _, n := range r.notesNow() {
				if strings.HasPrefix(n, EventWakeHeard+":") {
					wakes++
				}
			}
			if wakes != 1 {
				t.Errorf("/ws events %v, want one voice_wake", r.notesNow())
			}
		})
	}
}

// TestHeldTimingLinesAreWrittenAsTheSessionStarts fails if the timing lines
// an exchange held for its session wait past the session's start for the
// next transcript, speech event or the exchange's end: the acceptance driver
// acts on first_audio as it comes.
func TestHeldTimingLinesAreWrittenAsTheSessionStarts(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.setSession("")
			c := r.wake("what is happening?")
			c.say(t, "It is in review.")
			eventually(t, "the exchange to hold its first audio", func() bool { return r.unsentHas("first_audio") })
			if lines := r.timingLines(); len(lines) != 0 {
				t.Fatalf("control: before any session the exchange wrote %+v, want its lines held", lines)
			}
			r.startSession("sess-2")
			var events []string
			for _, l := range r.timingLines() {
				events = append(events, l.event)
				if l.sessionID != "sess-2" {
					t.Errorf("%s names session %q, want sess-2", l.event, l.sessionID)
				}
			}
			if !slices.Contains(events, "first_audio") {
				t.Errorf("as the session started the exchange wrote %v, want its held first_audio among them", events)
			}
		})
	}
}

// TestTheExchangeTakesTheSessionThatStartedAfterItOpened fails if an exchange
// that opened with no session is bound to any session but the start after it
// opened, on any binding path: the session-started hook, a speech event, a
// transcript, or its end. Here that start, A, settles and ends, and a later
// one, B, becomes current, before anything binds the exchange. An exchange
// that ends before any start settles names no session, and the log says its
// session is unknown; never a later one.
func TestTheExchangeTakesTheSessionThatStartedAfterItOpened(t *testing.T) {
	runParallel(t)
	open := func(t *testing.T) (*loopRig, *fakeTalk) {
		r := newLoopRig(t, true, nil)
		r.setSession("")
		r.hear("Wispr,", false)
		c := r.waitOpen()
		eventually(t, "every line the wake holds: its sound's first frame and what it told the voice", func() bool {
			return r.unsentHas("wake_chime_queued") && r.unsentHas("wake_told")
		})
		return r, c
	}
	aThenB := func(r *loopRig) {
		r.setSession("sess-a")
		r.setSession("")
		r.setSession("sess-b")
	}
	t.Run("B's hook comes first, then A's", func(t *testing.T) {
		r, _ := open(t)
		aThenB(r)
		r.l.SessionStarted("sess-b", 3)
		if lines := r.timingLines(); len(lines) != 0 {
			t.Fatalf("B's hook wrote %+v; the exchange waits for A", lines)
		}
		r.l.SessionStarted("sess-a", 2)
		r.allName(t, "sess-a")
	})
	t.Run("a speech event before A's hook", func(t *testing.T) {
		r, c := open(t)
		aThenB(r)
		c.say(t, "Yes?")
		r.l.SessionStarted("sess-a", 2) // late: the exchange is bound already
		r.allName(t, "sess-a")
	})
	t.Run("a transcript before A's hook", func(t *testing.T) {
		r, _ := open(t)
		aThenB(r)
		r.hear("Wispr, what is happening?", true)
		r.allName(t, "sess-a")
	})
	t.Run("A's hook never comes", func(t *testing.T) {
		r, _ := open(t)
		aThenB(r)
		r.clock.Advance(loopNoWordWait + 100*time.Millisecond)
		eventually(t, "the exchange to end", func() bool { return !r.exchangeOpen() })
		r.allName(t, "sess-a")
	})
	t.Run("no start settles before the end", func(t *testing.T) {
		r, _ := open(t)
		r.clock.Advance(loopNoWordWait + 100*time.Millisecond)
		eventually(t, "the exchange to end", func() bool { return !r.exchangeOpen() })
		r.setSession("sess-b") // after the end: not the exchange's
		r.allName(t, "")
		if logs := r.logsNow(); !slices.ContainsFunc(logs, func(l string) bool { return strings.Contains(l, "its session is unknown") }) {
			t.Errorf("the log holds %q, want a line that the exchange's session is unknown", logs)
		}
	})
}

// TestACallBeforeTheBindWaitsForIt fails if a call of an exchange with no
// recording session yet runs before the session starts or under another, or
// if, once the exchange ended unbound, it or a later call runs or is recorded
// instead of being refused.
func TestACallBeforeTheBindWaitsForIt(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.setSession("")
			c := r.wake("what is happening?")
			c.call(t, "c1", r.clock.Now())
			c.barrier(t)
			never(t, "the call ran before its session started", 100*time.Millisecond, func() bool { return len(r.tools.runsNow()) > 0 })
			r.startSession("sess-2")
			call := r.tools.waitRun(t)
			if call.SessionID != "sess-2" || call.Exchange != 1 {
				t.Errorf("the call ran as session %q exchange %d, want sess-2 exchange 1", call.SessionID, call.Exchange)
			}
			eventually(t, "the call's row", func() bool { return len(r.rec.rows("call")) == 1 })
			if row := r.rec.rows("call")[0]; row.SessionID != "sess-2" || row.Exchange != 1 || row.Name != "dispatch_read" {
				t.Errorf("the call's row is %+v, want sess-2's exchange 1", row)
			}
		})
		t.Run(lc.name+", the exchange ends unbound", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.voice.lingers = true
			r.setSession("")
			c := r.wake("what is happening?")
			c.setPending(1)
			c.call(t, "c1", r.clock.Now())
			c.barrier(t)
			r.quietPastWork()
			eventually(t, "the waiting call refused", func() bool {
				a := c.answersNow()
				return len(a) == 1 && a[0].callID == "c1" && a[0].result.Status == tools.StatusRefused && strings.Contains(a[0].result.Output, refusedUnbound)
			})
			c.call(t, "c2", r.clock.Now())
			eventually(t, "the later call refused at once", func() bool {
				a := c.answersNow()
				return len(a) == 2 && a[1].callID == "c2" && a[1].result.Status == tools.StatusRefused
			})
			r.startSession("sess-2") // too late: the exchange stays unbound
			never(t, "a call of the unbound exchange ran", 100*time.Millisecond, func() bool { return len(r.tools.runsNow()) > 0 })
			if rows := r.rec.all(); len(rows) != 0 {
				t.Errorf("rows %+v were written for an exchange with no session", rows)
			}
			if logs := r.logsNow(); !slices.ContainsFunc(logs, func(l string) bool { return strings.Contains(l, refusedUnbound) && strings.Contains(l, "2 calls") }) {
				t.Errorf("the log holds %q, want a line with the count of refused calls", logs)
			}
			c.endEvents()
		})
	}
}

// TestACancelledCallReachesToolsCancel fails if a call the voice withdraws
// does not reach the function set's Cancel, or its row does not read
// cancelled.
func TestACancelledCallReachesToolsCancel(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.tools.hold = true
			c := r.wake("what is happening?")
			c.call(t, "c1", r.clock.Now())
			r.tools.waitRun(t)
			c.send(TalkEvent{Kind: Cancelled, CallID: "c1"})
			eventually(t, "Tools.Cancel of the withdrawn call", func() bool { return slices.Contains(r.tools.cancelsNow(), "c1") })
			eventually(t, "its row to read cancelled", func() bool {
				rows := r.rec.rows("call")
				return len(rows) == 1 && rows[0].Status == "cancelled"
			})
		})
	}
}

// TestACancelledCallIsNotAnswered fails if a withdrawn call is answered or
// timed as answered, or its row changes from cancelled, or a session an
// exchange whose only call was withdrawn stays open once its exchange ended.
func TestACancelledCallIsNotAnswered(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.tools.hold = true
			c := r.wake("what is happening?")
			c.call(t, "c1", r.clock.Now())
			r.tools.waitRun(t)
			c.setPending(1)
			c.send(TalkEvent{Kind: Cancelled, CallID: "c1"})
			c.setPending(0) // the vendor's own count drops the withdrawn call
			r.tools.release("c1", okResult)
			never(t, "the withdrawn call was answered", 100*time.Millisecond, func() bool { return len(c.answersNow()) > 0 })
			if n := r.count("function_result"); n != 0 {
				t.Errorf("%d function_result lines for a withdrawn call", n)
			}
			if rows := r.rec.rows("call"); len(rows) != 1 || rows[0].Status != "cancelled" {
				t.Errorf("rows %+v, want the call's row to stay cancelled", rows)
			}
			if lc.keeps {
				return
			}
			c.say(t, "Never mind.")
			r.quiet()
			eventually(t, "the session to close once its exchange ended", c.isClosed)
		})
	}
}

// TestACallCarriesItsExchangesHeardText fails if a call does not carry what
// the room said in its exchange, from the wake word on, by the call's
// arrival, with its capture times, and nothing else; or if its Talk lacks
// what the room said after it, in its exchange and in later ones.
func TestACallCarriesItsExchangesHeardText(t *testing.T) {
	runParallel(t)
	t.Run("the wake's words arrive 1.5 s after they were said", func(t *testing.T) {
		r := newLoopRig(t, true, nil)
		tr := r.result("Okay. Wispr, what is happening?", true)
		for i := range tr.Words {
			tr.Words[i].At = tr.Words[i].At.Add(-1500 * time.Millisecond)
		}
		r.l.OnTranscript(tr)
		c := r.waitOpen()
		c.call(t, "c1", r.clock.Now())
		call := r.tools.waitRun(t)
		if call.Heard != "Wispr, what is happening?" {
			t.Errorf("Heard is %q, want the words from the wake word on", call.Heard)
		}
		if !call.HeardFrom.Equal(tr.Words[1].At) {
			t.Errorf("HeardFrom is %v, want the wake word's capture %v", call.HeardFrom, tr.Words[1].At)
		}
		last := tr.Words[len(tr.Words)-1]
		if want := last.At.Add(150 * time.Millisecond); !call.HeardTo.Equal(want) {
			t.Errorf("HeardTo is %v, want the last word's capture end %v", call.HeardTo, want)
		}
		if call.SessionID != "sess-1" || call.Exchange != 1 || !call.At.Equal(r.clock.Now()) {
			t.Errorf("the call is session %q exchange %d at %v, want sess-1 exchange 1 at its arrival", call.SessionID, call.Exchange, call.At)
		}
	})
	t.Run("a request followed by silence", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		c := r.wake("what is happening with INFRA-1027?")
		c.call(t, "c1", time.Time{})
		if call := r.tools.waitRun(t); call.Heard != "Wispr, what is happening with INFRA-1027?" {
			t.Errorf("Heard is %q, want the whole request at once", call.Heard)
		}
	})
	t.Run("words that come after the call", func(t *testing.T) {
		r := newLoopRig(t, true, nil)
		c := r.wake("file an issue:")
		c.call(t, "c1", r.clock.Now())
		call := r.tools.waitRun(t)
		talk := func(from int) []string { return talkLines(talkAt(t, &call, from)) }
		if got, want := talk(1), []string{"1 room: Wispr, file an issue:"}; !slices.Equal(got, want) {
			t.Errorf("Talk is %q, want %q while nothing more came", got, want)
		}
		r.hear("the tap leaks.", true)
		if got, want := talk(1), []string{"1 room: Wispr, file an issue:", "1 room: the tap leaks."}; !slices.Equal(got, want) || call.Heard != "Wispr, file an issue:" {
			t.Errorf("Talk is %q and Heard %q, want %q and the later words in Talk alone", got, call.Heard, want)
		}
		r.endExchange()
		if got := talk(2); len(got) != 0 || r.exchangeOpen() {
			t.Errorf("after the exchange, Talk from the next is %q; want no later one", got)
		}
		r.hear("Wispr, no, docs.", true)
		if got, want := talk(2), []string{"2 room: Wispr, no, docs."}; !slices.Equal(got, want) {
			t.Errorf("Talk from the next exchange is %q, want the words of the exchange that is open now: %q", got, want)
		}
		r.endExchange()
		if got, want := talk(2), []string{"2 room: Wispr, no, docs."}; !slices.Equal(got, want) {
			t.Errorf("Talk from the next exchange is %q, want the words of the later exchange, which has ended: %q", got, want)
		}
		r.hear("Wispr, one more thing.", true)
		if got, want := talk(2), []string{"2 room: Wispr, no, docs.", "3 room: Wispr, one more thing."}; !slices.Equal(got, want) {
			t.Errorf("Talk from the next exchange is %q, want the words of both later exchanges: %q", got, want)
		}
		if got := talk(1); len(got) != 4 || got[1] != "1 room: the tap leaks." {
			t.Errorf("Talk is %q; want the words of the call's own exchange first", got)
		}
	})
	for _, lc := range lifecycles {
		t.Run(lc.name+", a later exchange that has ended", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			r.wake("file an issue:").call(t, "c1", r.clock.Now())
			call := r.tools.waitRun(t)
			r.endExchange()
			r.hear("Wispr, no, docs.", true)
			if lc.keeps {
				r.endExchange()
			} else {
				later := r.waitOpen()
				r.endExchange()
				eventually(t, "the later exchange's session to close", later.isClosed)
			}
			if got, want := talkLines(talkAt(t, &call, 2)), []string{"2 room: Wispr, no, docs."}; !slices.Equal(got, want) {
				t.Errorf("Talk from the next exchange is %q, want the words of the later exchange, which has ended: %q", got, want)
			}
			if got := talkLines(talkAt(t, &call, 1)); len(got) != 2 || got[0] != "1 room: Wispr, file an issue:" {
				t.Errorf("Talk is %q; want the words of the call's own exchange, which has ended, first", got)
			}
		})
	}
	t.Run("results with no word timings", func(t *testing.T) {
		r := newLoopRig(t, true, nil)
		from := r.clock.Now().Add(-2 * time.Second)
		r.l.OnTranscript(&Transcript{Text: "Wispr, what is happening?", IsFinal: true, GateOpen: true, At: r.clock.Now(), From: from})
		c := r.waitOpen()
		r.clock.Advance(time.Second)
		r.l.OnTranscript(&Transcript{Text: "And the budget.", IsFinal: true, GateOpen: true, At: r.clock.Now()})
		c.call(t, "c1", r.clock.Now())
		call := r.tools.waitRun(t)
		if call.Heard != "Wispr, what is happening? And the budget." {
			t.Errorf("Heard is %q, want both untimed finals", call.Heard)
		}
		if !call.HeardFrom.Equal(from) || !call.HeardTo.Equal(r.clock.Now()) {
			t.Errorf("heard from %v to %v, want from the result's capture start %v to the last result's arrival %v", call.HeardFrom, call.HeardTo, from, r.clock.Now())
		}
	})
	t.Run("Wispr's own line heard back", func(t *testing.T) {
		r := newLoopRig(t, true, nil)
		c := r.wake("what is happening?")
		id := c.startSpeaking(t)
		c.send(TalkEvent{Kind: Said, Text: "It is in review.", Speech: id})
		r.hear("It is in review.", true)
		c.call(t, "c1", r.clock.Now())
		if call := r.tools.waitRun(t); call.Heard != "Wispr, what is happening?" {
			t.Errorf("Heard is %q, want none of Wispr's own words", call.Heard)
		}
		c.endSpeaking(t, id)
	})
	t.Run("results before the session started", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		r.setSession("")
		r.hear("Wispr, MARKER what", false)
		c := r.waitOpen()
		r.hear("Wispr, MARKER what is happening?", true)
		r.hear("And the budget?", true)
		c.call(t, "c1", time.Time{})
		c.barrier(t)
		r.startSession("sess-2")
		call := r.tools.waitRun(t)
		if call.Heard != "Wispr, MARKER what is happening? And the budget?" {
			t.Errorf("Heard is %q, want the words heard before the session started", call.Heard)
		}
	})
	for _, lc := range lifecycles {
		t.Run(lc.name+", the next exchange's wake captured before this one ended", func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			first := r.wake("what is happening?")
			handed := r.clock.Now()
			first.setPending(1)
			first.say(t, "Let me check.")
			r.clock.Advance(loopWorkWait + 500*time.Millisecond) // the exchange ended 0.5 s ago, its voice still working
			tr := r.result("Wispr, NEXT what is the budget?", true)
			shift := -tr.Words[0].At.Sub(r.clock.Now().Add(-800 * time.Millisecond))
			for i := range tr.Words {
				tr.Words[i].At = tr.Words[i].At.Add(shift)
			}
			r.l.OnTranscript(tr)
			if !lc.keeps {
				r.waitOpen()
			}
			first.call(t, "late", handed)
			call := r.tools.waitRun(t)
			if strings.Contains(call.Heard, "NEXT") || call.Heard != "Wispr, what is happening?" {
				t.Errorf("the late call of exchange 1 heard %q, want none of exchange 2's words", call.Heard)
			}
		})
	}
	t.Run("a segment delete before the call", func(t *testing.T) {
		r := newLoopRig(t, true, nil)
		c := r.wake("what is happening?")
		c.barrier(t) // the loop reads its events: the kept session is open, not still opening
		r.l.SegmentsDeleted("sess-1")
		c.call(t, "c1", r.clock.Now())
		if call := r.tools.waitRun(t); call.Heard != "" {
			t.Errorf("Heard is %q after a segment delete, want nothing", call.Heard)
		}
	})
}

// TestALateCallTakesTheExchangeOfItsHandover fails if a call is given the
// exchange open when it arrives rather than the one it was handed over in.
func TestALateCallTakesTheExchangeOfItsHandover(t *testing.T) {
	runParallel(t)
	kept := func(t *testing.T, handedBetween bool) {
		r := newLoopRig(t, true, nil)
		c := r.wake("what is happening?")
		handed := r.clock.Now()
		c.say(t, "Let me check.")
		r.quiet()
		eventually(t, "the first exchange to end", func() bool { return !r.exchangeOpen() })
		if handedBetween {
			r.clock.Advance(time.Second)
			handed = r.clock.Now()
		}
		r.clock.Advance(5 * time.Second)
		r.hear("Wispr, what is the budget?", true)
		eventually(t, "the second exchange", r.exchangeOpen)
		c.call(t, "late", handed)
		if call := r.tools.waitRun(t); call.Exchange != 1 || call.Heard != "Wispr, what is happening?" {
			t.Errorf("the late call is of exchange %d and heard %q, want exchange 1's", call.Exchange, call.Heard)
		}
		c.call(t, "now", r.clock.Now())
		if call := r.tools.waitRun(t); call.Exchange != 2 {
			t.Errorf("control: a call handed over in exchange 2 is of exchange %d", call.Exchange)
		}
	}
	t.Run("kept session, handed over in exchange 1", func(t *testing.T) { kept(t, false) })
	t.Run("kept session, handed over between exchanges", func(t *testing.T) { kept(t, true) })
	t.Run("a session an exchange", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		first := r.wake("what is happening?")
		first.setPending(1)
		first.say(t, "Let me check.")
		r.quietPastWork()
		second := r.wake("what is the budget?")
		first.call(t, "late", time.Time{})
		if call := r.tools.waitRun(t); call.Exchange != 1 {
			t.Errorf("the first session's call is of exchange %d, want 1", call.Exchange)
		}
		second.call(t, "now", time.Time{})
		if call := r.tools.waitRun(t); call.Exchange != 2 {
			t.Errorf("control: the second session's call is of exchange %d, want 2", call.Exchange)
		}
	})
}
