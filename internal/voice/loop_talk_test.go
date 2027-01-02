package voice

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// talkAt is call's Talk from exchange from on. A call with no Talk fails the
// test.
func talkAt(t *testing.T, call *tools.Call, from int) tools.Talk {
	t.Helper()
	if call.Talk == nil {
		t.Fatalf("call %s has no Talk", call.ID)
	}
	return call.Talk(from)
}

// talkLines is talk's lines as "exchange speaker: words".
func talkLines(talk tools.Talk) []string {
	out := []string{}
	for _, l := range talk.Lines {
		out = append(out, fmt.Sprintf("%d %s: %s", l.Exchange, speakerName(l.Speaker), l.Words))
	}
	return out
}

func speakerName(s tools.Speaker) string {
	switch s {
	case tools.SpeakerRoom:
		return "room"
	case tools.SpeakerWispr:
		return "wispr"
	case tools.SpeakerEcho:
		return "echo"
	}
	return fmt.Sprintf("speaker %d", s)
}

// fileIssueEvent is a file_issue call of the voice, handed now.
func fileIssueEvent(r *loopRig, id string) TalkEvent {
	return TalkEvent{Kind: Call, HandedAt: r.clock.Now(), Call: tools.Call{ID: id, Name: "file_issue", Args: json.RawMessage(`{"project":"GARDEN","title":"The gate sticks"}`)}}
}

// holdCalls makes each call of the rig's function set run until it is
// released or cancelled.
func holdCalls(r *loopRig) {
	r.tools.mu.Lock()
	defer r.tools.mu.Unlock()
	r.tools.hold = true
}

// TestACallsTalkIsWhatWasSaidInOrder fails if Call.Talk does not give the
// exchange's lines in the order they came: the room's, from the wake word on,
// Wispr's and the echoes. A result of the recorder replaces the words and the
// speaker of the interim before it and keeps its Seq; Wispr's words stay on
// one line until another line comes, two speeches' words apart.
func TestACallsTalkIsWhatWasSaidInOrder(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	wake := r.result("Okay. Wispr, file", false)
	r.l.OnTranscript(wake)
	c := r.waitOpen()
	c.call(t, "c1", r.clock.Now())
	call := r.tools.waitRun(t)
	atWake := talkAt(t, &call, 0)
	final := r.result("Okay. Wispr, file an issue:", true)
	for i := range wake.Words { // the same words, captured when the interim's were
		final.Words[i].At = wake.Words[i].At
	}
	r.l.OnTranscript(final)
	r.hear("the menu", false)
	interim := talkAt(t, &call, 0)
	c.say(t, "One moment.")
	r.hear("the menu is cut off.", true) // the interim's final, after Wispr's words
	id := c.startSpeaking(t)
	if !c.send(TalkEvent{Kind: Said, Text: "Do you mean the WEB project?", Speech: id}) {
		t.Fatal("the loop did not take the question")
	}
	r.hear("no", false) // few of Wispr's words: the room's
	roomInterim := talkAt(t, &call, 0)
	r.hear("No, not the WEB project.", true) // most of them, over its voice: an echo
	c.endSpeaking(t, id)
	r.clock.Advance(3 * time.Second)
	r.hear("Put it in docs.", true)
	id = c.startSpeaking(t)
	for _, text := range []string{"Filing it ", "in DOCS."} {
		if !c.send(TalkEvent{Kind: Said, Text: text, Speech: id}) {
			t.Fatalf("the loop did not take %q", text)
		}
	}
	c.endSpeaking(t, id)
	id = c.startSpeaking(t)
	if !c.send(TalkEvent{Kind: Said, Text: "Done.", Speech: id}) {
		t.Fatal("the loop did not take the second speech")
	}
	c.endSpeaking(t, id)

	talk := talkAt(t, &call, 0)
	want := []string{
		"1 room: Wispr, file an issue:",
		"1 room: the menu is cut off.",
		"1 wispr: One moment.",
		"1 wispr: Do you mean the WEB project?",
		"1 echo: No, not the WEB project.",
		"1 room: Put it in docs.",
		"1 wispr: Filing it in DOCS. Done.",
	}
	if got := talkLines(talk); !slices.Equal(got, want) {
		t.Fatalf("Talk is\n%q\nwant\n%q", got, want)
	}
	if talk.Erased != 0 {
		t.Errorf("Erased is %d with no delete", talk.Erased)
	}
	for i := 1; i < len(talk.Lines); i++ {
		if talk.Lines[i].Seq <= talk.Lines[i-1].Seq {
			t.Errorf("Seq %d after %d: the lines are not in Seq order", talk.Lines[i].Seq, talk.Lines[i-1].Seq)
		}
	}
	if got := talkLines(atWake); !slices.Equal(got, []string{"1 room: Wispr, file"}) {
		t.Errorf("Talk at the wake's interim is %q, want its words from the wake word on", got)
	} else if atWake.Lines[0].Seq != talk.Lines[0].Seq {
		t.Errorf("the wake's final has Seq %d, its interim %d: want the interim's", talk.Lines[0].Seq, atWake.Lines[0].Seq)
	}
	if got := talkLines(interim); !slices.Equal(got, []string{"1 room: Wispr, file an issue:", "1 room: the menu"}) {
		t.Errorf("Talk with the interim is %q", got)
	} else if interim.Lines[1].Seq != talk.Lines[1].Seq {
		t.Errorf("the final has Seq %d, its interim %d: want the interim's", talk.Lines[1].Seq, interim.Lines[1].Seq)
	}
	if n := len(roomInterim.Lines); n != 5 || talkLines(roomInterim)[4] != "1 room: no" {
		t.Errorf("Talk with the room's interim is %q", talkLines(roomInterim))
	} else if roomInterim.Lines[4].Seq != talk.Lines[4].Seq {
		t.Errorf("the echo has Seq %d, the room's interim before it %d: want the interim's", talk.Lines[4].Seq, roomInterim.Lines[4].Seq)
	}
	c.call(t, "c2", r.clock.Now())
	if heard := r.tools.waitRun(t).Heard; heard != "Wispr, file an issue: the menu is cut off. Put it in docs." {
		t.Errorf("Heard is %q: want the room's words from the wake word on, and no echo", heard)
	}
}

// TestAFragmentTheRoomDidNotHearLeavesItsLine fails if words of Wispr's that
// were decided held (the room did not hear them) stay in Talk, if words not
// decided yet or left unknown leave it, or if a line whose words all were held
// is still given.
func TestAFragmentTheRoomDidNotHearLeavesItsLine(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	c := r.wake("is the bridge up?")
	c.call(t, "c1", r.clock.Now())
	call := r.tools.waitRun(t)
	send := func(e TalkEvent) {
		t.Helper()
		if !c.send(e) {
			t.Fatalf("the loop did not take %+v", e)
		}
	}
	send(TalkEvent{Kind: SpeechStarted, Speech: 21})
	send(TalkEvent{Kind: Said, Speech: 21, Fragment: "a", Text: "The bridge "})
	send(TalkEvent{Kind: Said, Speech: 21, Fragment: "b", Text: "is down"})
	send(TalkEvent{Kind: Said, Speech: 21, Fragment: "c", Text: " today."})
	if got, want := talkLines(talkAt(t, &call, 0)), []string{"1 room: Wispr, is the bridge up?", "1 wispr: The bridge is down today."}; !slices.Equal(got, want) {
		t.Fatalf("before a decision Talk is %q, want %q", got, want)
	}
	send(TalkEvent{Kind: Delivered, Speech: 21, Fragments: []string{"a"}, Outcome: OutcomeConfirmed})
	send(TalkEvent{Kind: Delivered, Speech: 21, Fragments: []string{"b"}, Outcome: OutcomeHeld})
	send(TalkEvent{Kind: Delivered, Speech: 21, Fragments: []string{"c"}, Outcome: OutcomeUnknown})
	if got, want := talkLines(talkAt(t, &call, 0)), []string{"1 room: Wispr, is the bridge up?", "1 wispr: The bridge today."}; !slices.Equal(got, want) {
		t.Errorf("once the middle was held Talk is %q, want %q", got, want)
	}
	send(TalkEvent{Kind: SpeechEnded, Speech: 21})
	r.clock.Advance(3 * time.Second)
	r.hear("And the ferry?", true)
	send(TalkEvent{Kind: SpeechStarted, Speech: 22})
	send(TalkEvent{Kind: Said, Speech: 22, Fragment: "d", Text: "The ferry "})
	send(TalkEvent{Kind: Said, Speech: 22, Fragment: "e", Text: "runs."})
	send(TalkEvent{Kind: Delivered, Speech: 22, Fragments: []string{"d", "e"}, Outcome: OutcomeHeld})
	send(TalkEvent{Kind: SpeechEnded, Speech: 22})
	if got, want := talkLines(talkAt(t, &call, 0)), []string{"1 room: Wispr, is the bridge up?", "1 wispr: The bridge today.", "1 room: And the ferry?"}; !slices.Equal(got, want) {
		t.Errorf("once a whole line was held Talk is %q, want %q", got, want)
	}
}

// TestTalkCoversTheLaterExchangesAndEndedOnes fails if Call.Talk does not give
// each line its exchange's number, does not start at from, lacks the
// exchanges after the call's, or stops working once the call's exchange or
// conversation ended.
func TestTalkCoversTheLaterExchangesAndEndedOnes(t *testing.T) {
	runParallel(t)
	for _, lc := range lifecycles {
		t.Run(lc.name, func(t *testing.T) {
			r := newLoopRig(t, lc.keeps, nil)
			c := r.wake("file an issue: the tap leaks.")
			c.call(t, "c1", r.clock.Now())
			first := r.tools.waitRun(t)
			c.say(t, "Which project?")
			r.endExchange()
			next := c
			if lc.keeps {
				r.hear("Wispr, the garden project.", true)
				eventually(t, "the next exchange", r.exchangeOpen)
			} else {
				eventually(t, "the first conversation to close", c.isClosed)
				next = r.wake("the garden project.")
			}
			next.call(t, "c2", r.clock.Now())
			second := r.tools.waitRun(t)
			next.say(t, "Filing it.")
			r.endExchange()
			if !lc.keeps {
				eventually(t, "the second conversation to close", next.isClosed)
			}
			all := []string{"1 room: Wispr, file an issue: the tap leaks.", "1 wispr: Which project?", "2 room: Wispr, the garden project.", "2 wispr: Filing it."}
			if first.Exchange != 1 || second.Exchange != 2 {
				t.Fatalf("the calls are of exchanges %d and %d, want 1 and 2", first.Exchange, second.Exchange)
			}
			for _, tc := range []struct {
				call *tools.Call
				from int
				want []string
			}{
				{&first, 0, all}, {&first, 1, all}, {&first, 2, all[2:]}, {&first, 3, []string{}},
				{&second, 1, all}, {&second, 2, all[2:]},
			} {
				if got := talkLines(talkAt(t, tc.call, tc.from)); !slices.Equal(got, tc.want) {
					t.Errorf("Talk(%d) of %s is %q, want %q", tc.from, tc.call.ID, got, tc.want)
				}
			}
		})
	}
}

// TestLinesSaidBeforeTheSessionStartedAreTheExchanges fails if what was said in
// an exchange before it had its recorder session is not in its calls' Talk, or
// lacks the exchange's number once it has one, or if what is said after that
// is not in the same Talk.
func TestLinesSaidBeforeTheSessionStartedAreTheExchanges(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	r.setSession("")
	c := r.wake("file an issue:")
	r.hear("the tap leaks.", true)
	c.say(t, "Which project?")
	c.call(t, "c1", r.clock.Now())
	r.startSession("sess-2")
	call := r.tools.waitRun(t)
	r.hear("The garden one.", true)
	want := []string{"1 room: Wispr, file an issue:", "1 room: the tap leaks.", "1 wispr: Which project?", "1 room: The garden one."}
	if got := talkLines(talkAt(t, &call, 1)); call.SessionID != "sess-2" || call.Exchange != 1 || !slices.Equal(got, want) {
		t.Errorf("the call of session %q exchange %d has Talk %q, want sess-2, 1 and %q", call.SessionID, call.Exchange, got, want)
	}
}

// TestWisprsLateWordsAfterAnotherLineBeginOne fails if words of Wispr's that
// come after another exchange's line join the line of Wispr's words before
// it: they begin a line, at the end, of their own exchange.
func TestWisprsLateWordsAfterAnotherLineBeginOne(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	c := r.wake("when does it ship?")
	c.call(t, "c1", r.clock.Now())
	call := r.tools.waitRun(t)
	for _, e := range []TalkEvent{
		{Kind: SpeechStarted, Speech: 31},
		{Kind: Said, Speech: 31, Fragment: "a", Text: "It ships"},
		{Kind: Delivered, Speech: 31, Fragments: []string{"a"}, Outcome: OutcomeConfirmed},
		{Kind: SpeechEnded, Speech: 31},
	} {
		if !c.send(e) {
			t.Fatalf("the loop did not take %+v", e)
		}
	}
	r.endExchange()
	r.hear("Wispr, and the ferry?", true)
	eventually(t, "the next exchange", r.exchangeOpen)
	if !c.send(TalkEvent{Kind: Said, Speech: 31, Fragment: "b", Text: " on Friday."}) {
		t.Fatal("the loop did not take the late words")
	}
	want := []string{"1 room: Wispr, when does it ship?", "1 wispr: It ships", "2 room: Wispr, and the ferry?", "1 wispr: on Friday."}
	if got := talkLines(talkAt(t, &call, 0)); !slices.Equal(got, want) {
		t.Errorf("Talk is %q, want %q", got, want)
	}
}

// TestLinesOfExchangesThatWaitedForOneStartStayInOrder fails if the lines of
// two exchanges that waited for one start are not in the order they came once
// both have its session: one that ended with words that wait (held) and takes
// the session first, and the open one, with Wispr's late words of the first
// said between the room's lines of the second.
func TestLinesOfExchangesThatWaitedForOneStartStayInOrder(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	r.setSession("") // a start that has not settled
	c := r.wake("when does it ship?")
	for _, e := range []TalkEvent{
		{Kind: SpeechStarted, Speech: 31},
		{Kind: Said, Speech: 31, Fragment: "a", Text: "It ships"},
		{Kind: Said, Speech: 31, Fragment: "h", Text: " soon,"},
		{Kind: Delivered, Speech: 31, Fragments: []string{"a"}, Outcome: OutcomeConfirmed},
		{Kind: Delivered, Speech: 31, Fragments: []string{"h"}, Outcome: OutcomeHeld},
		{Kind: SpeechEnded, Speech: 31},
	} {
		if !c.send(e) {
			t.Fatalf("the loop did not take %+v", e)
		}
	}
	r.endExchange()
	r.hear("Wispr, and the ferry?", true)
	eventually(t, "the next exchange", r.exchangeOpen)
	if !c.send(TalkEvent{Kind: Said, Speech: 31, Fragment: "b", Text: " on Friday."}) {
		t.Fatal("the loop did not take the late words")
	}
	r.hear("And the bus?", true)
	c.call(t, "c2", r.clock.Now())
	r.startSession("sess-2")
	call := r.tools.waitRun(t)
	want := []string{"1 room: Wispr, when does it ship?", "1 wispr: It ships", "2 room: Wispr, and the ferry?", "1 wispr: on Friday.", "2 room: And the bus?"}
	if got := talkLines(talkAt(t, &call, 0)); call.SessionID != "sess-2" || call.Exchange != 2 || !slices.Equal(got, want) {
		t.Errorf("the call of session %q exchange %d has Talk %q, want sess-2, 2 and %q", call.SessionID, call.Exchange, got, want)
	}
}

// TestNoDeletedWordReachesTheNextExchangesTalk fails if, after a segment delete
// between the voice's question and the room's answer, the Talk of the call in
// the next exchange still has a word said before the delete (the review probe of
// #356, with the function set's Talk as the review's words), or if, with no
// delete, it lacks them (the control).
func TestNoDeletedWordReachesTheNextExchangesTalk(t *testing.T) {
	runParallel(t)
	const marker = "KESTREL-MARK"
	for _, deleted := range []bool{false, true} {
		name := "control: no delete"
		if deleted {
			name = "a segment delete between the question and the answer"
		}
		t.Run(name, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			c := r.wake("the garden gate sticks, " + marker + ". Please file an issue.")
			if !c.send(fileIssueEvent(r, "c1")) {
				t.Fatal("the loop did not take the first call")
			}
			r.tools.waitRun(t)
			c.say(t, "Do you mean the GARDEN project?")
			next := c
			if deleted {
				r.l.SegmentsDeleted("sess-1")
				r.endExchange()
				next = r.wake("yes.") // the delete closed the conversation: the wake opens another
			} else {
				r.endExchange()
				r.hear("Wispr, yes.", true)
				eventually(t, "the next exchange", r.exchangeOpen)
			}
			if !next.send(fileIssueEvent(r, "c2")) {
				t.Fatal("the loop did not take the second call")
			}
			second := r.tools.waitRun(t)
			talk := talkAt(t, &second, second.Exchange-1)
			got := talkLines(talk)
			if deleted {
				if want := []string{"2 room: Wispr, yes."}; !slices.Equal(got, want) || talk.Erased != 1 {
					t.Errorf("after the delete the next exchange's Talk is %q, erased %d; want %q, erased 1", got, talk.Erased, want)
				}
				return
			}
			want := []string{"1 room: Wispr, the garden gate sticks, " + marker + ". Please file an issue.", "1 wispr: Do you mean the GARDEN project?", "2 room: Wispr, yes."}
			if !slices.Equal(got, want) || talk.Erased != 0 {
				t.Errorf("control: the next exchange's Talk is %q, erased %d; want %q, erased 0", got, talk.Erased, want)
			}
		})
	}
}

// TestADeleteReachesTheTalkOfACallInFlight fails if a call that took its Talk
// before a delete reads a deleted word after it, also when the meeting ended
// before the delete; if Erased does not count the delete; if Talk stops working
// when the meeting ends while a call of it runs; or if what the room and Wispr
// say in the exchange after a segment delete is lost, or kept after a meeting
// delete. A delete that replaces the meeting's lines instead of clearing them,
// as fault V05 did to the heard words, fails it.
func TestADeleteReachesTheTalkOfACallInFlight(t *testing.T) {
	runParallel(t)
	const marker = "KESTREL-MARK"
	for _, tc := range []struct {
		name  string
		keeps bool
		ended bool // the meeting ends before the delete
		del   func(r *loopRig)
		after []string // Talk once the room and Wispr said more in the exchange
	}{
		{"a segment delete", true, false, func(r *loopRig) { r.l.SegmentsDeleted("sess-1") }, []string{"1 room: The code is new now.", "1 wispr: Noted."}},
		{"a meeting delete", true, false, func(r *loopRig) { r.l.SessionsDeleted([]string{"sess-1"}) }, []string{}},
		{"a segment delete once the meeting ended", false, true, func(r *loopRig) { r.l.SegmentsDeleted("sess-1") }, nil},
		{"a meeting delete once the meeting ended", false, true, func(r *loopRig) { r.l.SessionsDeleted([]string{"sess-1"}) }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLoopRig(t, tc.keeps, nil)
			holdCalls(r)
			c := r.wake("the gate code is " + marker + ".")
			c.say(t, "I will file that.")
			if !c.send(fileIssueEvent(r, "c1")) {
				t.Fatal("the loop did not take the call")
			}
			call := r.tools.waitRun(t)
			r.hear("The code is "+marker, false) // an interim, open at the delete
			before := []string{"1 room: Wispr, the gate code is " + marker + ".", "1 wispr: I will file that.", "1 room: The code is " + marker}
			if got := talkLines(talkAt(t, &call, 0)); !slices.Equal(got, before) {
				t.Fatalf("control: before the delete Talk is %q, want %q", got, before)
			}
			if tc.ended {
				r.endSession()
				if got := talkLines(talkAt(t, &call, 0)); !slices.Equal(got, before) {
					t.Fatalf("once the meeting ended, with its call still running, Talk is %q, want %q", got, before)
				}
			}
			tc.del(r)
			talk := talkAt(t, &call, 0)
			if got := talkLines(talk); len(got) != 0 || talk.Erased != 1 {
				t.Fatalf("after the delete the call's Talk is %q, erased %d; want none, erased 1", got, talk.Erased)
			}
			if tc.after == nil {
				return
			}
			r.hear("The code is new now.", true) // the interim's final comes after the delete
			c.say(t, "Noted.")
			talk = talkAt(t, &call, 0)
			if got := talkLines(talk); !slices.Equal(got, tc.after) || talk.Erased != 1 {
				t.Errorf("what was said after the delete: Talk is %q, erased %d; want %q, erased 1", got, talk.Erased, tc.after)
			}
		})
	}
}

// TestWisprsWordsAfterADeleteBeginALine fails if the words Wispr says after a
// segment delete, in the speech it was saying when the delete came, are lost
// to Talk, or if its words before the delete stay.
func TestWisprsWordsAfterADeleteBeginALine(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	holdCalls(r)
	c := r.wake("what is the gate code?")
	c.call(t, "c1", r.clock.Now())
	call := r.tools.waitRun(t)
	send := func(e TalkEvent) {
		t.Helper()
		if !c.send(e) {
			t.Fatalf("the loop did not take %+v", e)
		}
	}
	send(TalkEvent{Kind: SpeechStarted, Speech: 51})
	send(TalkEvent{Kind: Said, Speech: 51, Fragment: "a", Text: "The code is KESTREL-MARK"})
	r.l.SegmentsDeleted("sess-1")
	send(TalkEvent{Kind: Said, Speech: 51, Fragment: "b", Text: " and it is noted."})
	talk := talkAt(t, &call, 0)
	if got, want := talkLines(talk), []string{"1 wispr: and it is noted."}; !slices.Equal(got, want) || talk.Erased != 1 {
		t.Errorf("Talk is %q, erased %d; want %q, erased 1", got, talk.Erased, want)
	}
}

// TestTheRoomsAnswerOverWisprIsAnEcho fails if a room result that the
// own-voice filter takes for Wispr's words is lost to Call.Talk or given as the
// room's: the red team's "No, not the WEB project.", said over Wispr's voice or
// within 1.5 s after it, is an echo, and so are Wispr's own words heard back
// alone. Past the echo window, with the voice silent, or with few of its words,
// the answer is the room's. Call.Heard still has no echo.
func TestTheRoomsAnswerOverWisprIsAnEcho(t *testing.T) {
	runParallel(t)
	const (
		filing   = "I am filing that in the WEB project now."
		question = "Do you mean the WEB project?"
		no       = "No, not the WEB project."
	)
	for _, tc := range []struct {
		name, voice, room string
		after             time.Duration // after the voice's speech ended; 0: over it
		want              tools.Speaker
	}{
		{"the voice is silent", "", no, 0, tools.SpeakerRoom},
		{"over the voice, few of its words", filing, "No, docs.", 0, tools.SpeakerRoom},
		{"over the voice while it says where it files", filing, no, 0, tools.SpeakerEcho},
		{"its own words alone, over it", filing, filing, 0, tools.SpeakerEcho},
		{"1 s after the question", question, no, time.Second, tools.SpeakerEcho},
		{"its own words alone, 1 s after", question, question, time.Second, tools.SpeakerEcho},
		{"3 s after the question", question, no, 3 * time.Second, tools.SpeakerRoom},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLoopRig(t, true, nil)
			c := r.wake("file an issue in web: the menu is cut off.")
			if !c.send(fileIssueEvent(r, "c1")) {
				t.Fatal("the loop did not take the call")
			}
			call := r.tools.waitRun(t)
			lines := []string{"1 room: Wispr, file an issue in web: the menu is cut off."}
			if tc.voice != "" {
				id := c.startSpeaking(t)
				if !c.send(TalkEvent{Kind: Said, Text: tc.voice, Speech: id}) {
					t.Fatal("the loop did not take the voice's words")
				}
				lines = append(lines, "1 wispr: "+tc.voice)
				if tc.after == 0 {
					r.clock.Advance(300 * time.Millisecond)
					r.hear(tc.room, true)
					c.endSpeaking(t, id)
				} else {
					c.endSpeaking(t, id)
					r.clock.Advance(tc.after)
					r.hear(tc.room, true)
				}
			} else {
				r.clock.Advance(300 * time.Millisecond)
				r.hear(tc.room, true)
			}
			lines = append(lines, "1 "+speakerName(tc.want)+": "+tc.room)
			if got := talkLines(talkAt(t, &call, 0)); !slices.Equal(got, lines) {
				t.Errorf("Talk is %q, want %q", got, lines)
			}
			c.call(t, "c2", r.clock.Now())
			if heard := r.tools.waitRun(t).Heard; strings.HasSuffix(heard, tc.room) != (tc.want == tools.SpeakerRoom) {
				t.Errorf("Heard is %q: want the room's words in it only when they are the room's", heard)
			}
		})
	}
}

// TestCallsReadTheirTalkWhileDeletesCome fails under -race if Call.Talk reads
// the lines apart from the loop's lock, and at any speed if a Talk read after
// the meeting's delete still has a line, or Erased missed a delete.
func TestCallsReadTheirTalkWhileDeletesCome(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	holdCalls(r)
	c := r.wake("the first words.")
	var calls []tools.Call
	for i := range 3 {
		if !c.send(fileIssueEvent(r, fmt.Sprintf("c%d", i))) {
			t.Fatal("the loop did not take a call")
		}
		call := r.tools.waitRun(t)
		talkAt(t, &call, 0) // fails the test for a call with no Talk
		calls = append(calls, call)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for _, call := range calls {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				for _, line := range call.Talk(0).Lines {
					_ = len(line.Words)
				}
			}
		})
	}
	const rounds = 20
	for i := range rounds {
		r.hear(fmt.Sprintf("secret %d", i), false)
		if !c.send(TalkEvent{Kind: Said, Text: fmt.Sprintf("Noted %d.", i)}) {
			t.Fatal("the loop did not take the voice's words")
		}
		r.hear(fmt.Sprintf("secret %d said.", i), true)
		if i%2 == 0 {
			r.l.SegmentsDeleted("sess-1")
		}
	}
	r.l.SessionsDeleted([]string{"sess-1"})
	close(stop)
	wg.Wait()
	for _, call := range calls {
		if talk := call.Talk(0); len(talk.Lines) != 0 || talk.Erased < rounds/2+1 {
			t.Errorf("after the meeting's delete, the Talk of %s is %q, erased %d; want none, erased %d or more", call.ID, talkLines(talk), talk.Erased, rounds/2+1)
		}
	}
}
