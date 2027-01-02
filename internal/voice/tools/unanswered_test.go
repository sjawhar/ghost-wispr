package tools

import (
	"context"
	"strconv"
	"strings"
	"testing"
)

// unansweredRig is a meeting whose voice was sent to ask the room about the
// GARDEN project for one issue, and said the question.
type unansweredRig struct {
	set    *Set
	m      *meeting
	writer *actWriter
	review *switchable
	calls  int
}

const gardenQuestion = "Do you mean the GARDEN project?"

func newUnansweredRig(t *testing.T) *unansweredRig {
	t.Helper()
	g := &unansweredRig{m: newMeeting(), writer: &actWriter{}, review: &switchable{review: func(*ProjectQuestion) ProjectVerdict { return ProjectUnsure }}}
	g.set = New(&Config{Writer: g.writer, Store: &actStore{}, RequestStands: standsToAll, NamesProject: g.review.names, ProjectKeys: func() []string { return []string{"GARDEN", "KITCHEN"} }})
	g.m.room("Wispr, the gate sticks. Please file an issue for the garden.")
	if out := g.call(); !strings.Contains(out, gardenQuestion) {
		t.Fatalf("the first call: %s; want the question", out)
	}
	return g
}

// call is one more file_issue call for the gate, whose words the voice says.
func (g *unansweredRig) call() string {
	g.calls++
	r := g.set.Run(context.Background(), g.m.call("call-"+strconv.Itoa(g.calls), "GARDEN", "The gate sticks"))
	if said := spoken(r); said != "" {
		g.m.wispr(said)
	}
	return r.Output
}

// set has s give the verdicts of review from now on.
func (s *switchable) set(review func(*ProjectQuestion) ProjectVerdict) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.review = review
}

func (g *unansweredRig) unanswered() (string, bool) {
	return g.set.Unanswered("meeting-1", g.m.exchange, g.m.talk(0))
}

// TestAQuestionTheRoomAnsweredIsUnansweredOnce fails if, after the voice
// asked the room about a project and the room spoke, Unanswered does not give
// the project's key, gives it twice, or leaves a plain yes able to file after
// it: the room then hears that only the key files, so only the key files. A
// key the room says files the issue once.
func TestAQuestionTheRoomAnsweredIsUnansweredOnce(t *testing.T) {
	g := newUnansweredRig(t)
	g.m.room("Spot on.")
	if key, ok := g.unanswered(); !ok || key != "GARDEN" {
		t.Fatalf("after the room's answer: %q, %v; want GARDEN", key, ok)
	}
	if key, ok := g.unanswered(); ok {
		t.Fatalf("a second time: %q; want none", key)
	}
	g.review.set(idealJudge)
	g.m.room("Yes.")
	if out := g.call(); len(g.writer.issues) != 0 || !byKeyAlone(out, "GARDEN") {
		t.Fatalf("a yes after it: %s, writes %+v; want nothing filed and the key", out, g.writer.issues)
	}
	g.m.room("Garden.")
	if out := g.call(); len(g.writer.issues) != 1 {
		t.Fatalf("the key after it: %s, writes %+v; want one issue", out, g.writer.issues)
	}
	if key, ok := g.unanswered(); ok {
		t.Fatalf("after the issue was filed: %q; want none", key)
	}
}

// TestNoUnansweredQuestionWithoutTheRoomsWordsOrAfterItsIssue fails if
// Unanswered gives a key when the room said nothing after the question, when
// a call filed the issue after the room's answer (a slow call), when a later
// answer told the voice something else about the same issue, or about one in
// the same project that can be the same because the room spoke between, when
// the question is two exchanges old, or when words of the meeting were deleted.
// The control is the same meeting with the room's answer and no more.
func TestNoUnansweredQuestionWithoutTheRoomsWordsOrAfterItsIssue(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after func(g *unansweredRig)
		want  bool
	}{
		{"control: the room answered", func(g *unansweredRig) { g.m.room("Spot on.") }, true},
		{"the room said nothing", func(*unansweredRig) {}, false},
		{"the voice said more, and the room nothing", func(g *unansweredRig) { g.m.wispr("Shall I?") }, false},
		{"a slow call filed the issue", func(g *unansweredRig) {
			g.m.room("Spot on.")
			g.review.set(yesToAll)
			g.call()
		}, false},
		{"the voice was then told that nobody asked for the issue", func(g *unansweredRig) {
			g.review.set(func(*ProjectQuestion) ProjectVerdict { return ProjectUnasked })
			g.call()
			g.m.room("Spot on.")
		}, false},
		{"the room answered, and then the same under another title", func(g *unansweredRig) {
			g.m.room("Spot on.")
			g.review.set(func(*ProjectQuestion) ProjectVerdict { return ProjectUnasked })
			g.set.Run(context.Background(), g.m.call("call-2", "GARDEN", "Gate is sticking"))
			g.m.room("Hm.")
		}, false},
		{"the question is two exchanges old", func(g *unansweredRig) { g.m.next(); g.m.next(); g.m.room("Spot on.") }, false},
		{"the next exchange", func(g *unansweredRig) { g.m.next(); g.m.room("Spot on.") }, true},
		{"the room's words were deleted", func(g *unansweredRig) { g.m.room("Spot on."); g.m.erase() }, false},
		{"a delete before the answer", func(g *unansweredRig) { g.m.deleteLast(); g.m.room("Spot on.") }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newUnansweredRig(t)
			tc.after(g)
			if key, ok := g.unanswered(); ok != tc.want || ok && key != "GARDEN" {
				t.Errorf("%q, %v; want %v", key, ok, tc.want)
			}
		})
	}
}

// TestAFilingEndsWhatTheVoiceWasToldToAsk fails if, after the room answered
// the question, a call filed the issue and the voice said so, the room's next
// words still make the notice that nothing was filed due. The control is the
// row "control: the room answered" above: the room's words after the question,
// with no filing, make it due.
func TestAFilingEndsWhatTheVoiceWasToldToAsk(t *testing.T) {
	g := newUnansweredRig(t)
	g.m.room("Spot on.")
	g.review.set(yesToAll)
	if out := g.call(); len(g.writer.issues) != 1 {
		t.Fatalf("the call after the room's answer: %s, writes %+v; want one issue", out, g.writer.issues)
	}
	g.m.room("Thanks.")
	if key, ok := g.unanswered(); ok {
		t.Fatalf("the room's words after the filing: %q; want no notice", key)
	}
}

// TestTheKeyTheVoiceWasToAskForIsUnansweredToo fails if Unanswered gives
// nothing after the voice was sent to tell the room that only the key files,
// and the room spoke: here after a refusal, and the next call, which is told
// the key. A call for another issue that tells the voice no key leaves it as
// it is.
func TestTheKeyTheVoiceWasToAskForIsUnansweredToo(t *testing.T) {
	g := newUnansweredRig(t)
	g.review.set(func(q *ProjectQuestion) ProjectVerdict {
		if q.Chosen == "KITCHEN" {
			return ProjectNotNamed
		}
		return ProjectRefused
	})
	g.m.room("Not that one.")
	if out := g.call(); !strings.Contains(out, "the room said no") {
		t.Fatalf("the refusal: %s; want the room's no first", out)
	}
	if out := g.call(); !byKeyAlone(out, "GARDEN") {
		t.Fatalf("the next call: %s; want the key", out)
	}
	g.set.Run(context.Background(), g.m.call("other", "KITCHEN", "The tap drips"))
	g.m.room("Right.")
	if key, ok := g.unanswered(); !ok || key != "GARDEN" {
		t.Fatalf("after the room spoke: %q, %v; want GARDEN", key, ok)
	}
}

// TestWordsThatCanBeWisprsOwnAreAnAnswerButNotTheKey fails if Unanswered gives
// nothing when the only words after the voice's question can be Wispr's own
// heard back, as the key alone said right after it is; or if those words
// file the issue after it: they are never the room's key. The room's key then
// files it once. The control is the table's "the voice said more, and the
// room nothing".
func TestWordsThatCanBeWisprsOwnAreAnAnswerButNotTheKey(t *testing.T) {
	g := newUnansweredRig(t)
	g.m.echo("Garden.")
	if key, ok := g.unanswered(); !ok || key != "GARDEN" {
		t.Fatalf("after the key heard as possibly Wispr's own: %q, %v; want GARDEN", key, ok)
	}
	g.review.set(yesToAll)
	if out := g.call(); len(g.writer.issues) != 0 || !byKeyAlone(out, "GARDEN") {
		t.Fatalf("a call after it: %s, writes %+v; want nothing filed and the key", out, g.writer.issues)
	}
	g.m.room("Garden.")
	if out := g.call(); len(g.writer.issues) != 1 {
		t.Fatalf("the room's key: %s, writes %+v; want one issue", out, g.writer.issues)
	}
}

// TestNoUnansweredQuestionWhileACallRuns fails if Unanswered gives a key while
// a file_issue call of the session runs, whose answer can still be the voice's
// reply to the room; or, once that call, for another issue, has ended with the
// review's refused, which tells the voice that only KITCHEN's key files it,
// gives any other key than KITCHEN (the control).
func TestNoUnansweredQuestionWhileACallRuns(t *testing.T) {
	g := newUnansweredRig(t)
	started, release := make(chan struct{}), make(chan struct{})
	g.review.set(func(q *ProjectQuestion) ProjectVerdict {
		if q.Chosen == "KITCHEN" {
			close(started)
			<-release
		}
		return ProjectRefused
	})
	g.m.room("Spot on. And the tap drips.")
	done := make(chan Result)
	go func() { done <- g.set.Run(context.Background(), g.m.call("tap", "KITCHEN", "The tap drips")) }()
	<-started
	if key, ok := g.unanswered(); ok {
		t.Fatalf("while a call ran: %q; want none", key)
	}
	close(release)
	if r := <-done; r.Status != StatusRefused {
		t.Fatalf("the tap: %+v; want a refusal", r)
	}
	if key, ok := g.unanswered(); !ok || key != "KITCHEN" {
		t.Fatalf("control, after the call: %q, %v; want KITCHEN", key, ok)
	}
}

// TestNoNoticeWhileACallRuns fails if Notice gives the project's key, or ends
// the question, while a file_issue call of the session runs, as Unanswered
// does not: that call's answer can still be the voice's reply to the room.
// The control is Notice once the call, for another issue, has ended with the
// review's refused.
func TestNoNoticeWhileACallRuns(t *testing.T) {
	g := newUnansweredRig(t)
	started, release := make(chan struct{}), make(chan struct{})
	g.review.set(func(q *ProjectQuestion) ProjectVerdict {
		if q.Chosen == "KITCHEN" {
			close(started)
			<-release
		}
		return ProjectRefused
	})
	g.m.room("Spot on. And the tap drips.")
	done := make(chan Result)
	go func() { done <- g.set.Run(context.Background(), g.m.call("tap", "KITCHEN", "The tap drips")) }()
	<-started
	if n, ok := g.set.Notice("meeting-1", g.m.exchange, g.m.talk(0), false); ok {
		t.Fatalf("while a call ran: %+v; want nothing", n)
	}
	close(release)
	if r := <-done; r.Status != StatusRefused {
		t.Fatalf("the tap: %+v; want a refusal", r)
	}
	if n, ok := g.set.Notice("meeting-1", g.m.exchange, g.m.talk(0), false); !ok || n.Key != "KITCHEN" {
		t.Fatalf("control, after the call: %+v, %v; want KITCHEN", n, ok)
	}
}

// TestNoticeGivesNoKeyAfterTheVoiceReplied fails if Notice, told that the
// voice replied after the room's words, as in a speech whose words the
// meeting does not hold yet, gives the project's key or ends the question:
// that reply can answer the room. The control is Notice with no reply, asked
// next.
func TestNoticeGivesNoKeyAfterTheVoiceReplied(t *testing.T) {
	g := newUnansweredRig(t)
	g.m.room("Spot on.")
	if n, ok := g.set.Notice("meeting-1", g.m.exchange, g.m.talk(0), true); ok || n.Key != "" {
		t.Fatalf("after a reply: %+v, %v; want nothing", n, ok)
	}
	if n, ok := g.set.Notice("meeting-1", g.m.exchange, g.m.talk(0), false); !ok || n.Key != "GARDEN" {
		t.Fatalf("control, with no reply: %+v, %v; want GARDEN", n, ok)
	}
}

// TestAResultTheVoiceNeverSaidIsUnanswered fails if Unanswered gives nothing
// when the voice said nothing at all after the result that sent it to ask the
// room, and the room said nothing either: the request ended in silence. The
// control, where the voice said the question, is the table's "the room said
// nothing".
func TestAResultTheVoiceNeverSaidIsUnanswered(t *testing.T) {
	m := newMeeting()
	set := New(&Config{Writer: &actWriter{}, Store: &actStore{}, RequestStands: standsToAll, NamesProject: always(ProjectUnsure), ProjectKeys: func() []string { return []string{"GARDEN", "KITCHEN"} }})
	m.room("Wispr, the gate sticks. Please file an issue for the garden.")
	if r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks")); !strings.Contains(r.Output, gardenQuestion) {
		t.Fatalf("the call: %s; want the question", r.Output)
	}
	if key, ok := set.Unanswered("meeting-1", m.exchange, m.talk(0)); !ok || key != "GARDEN" {
		t.Fatalf("with no word of the voice's: %q, %v; want GARDEN", key, ok)
	}
}

// TestNoUnansweredQuestionFromAnEarlierExchange fails if Unanswered, asked
// for an exchange before the one of the result that had the voice ask the
// room, gives the key or ends the question. The control is the question's
// own exchange, asked next.
func TestNoUnansweredQuestionFromAnEarlierExchange(t *testing.T) {
	g := newUnansweredRig(t)
	g.m.room("Spot on.")
	if key, ok := g.set.Unanswered("meeting-1", g.m.exchange-1, g.m.talk(0)); ok {
		t.Fatalf("for the exchange before the question's: %q; want none", key)
	}
	if key, ok := g.unanswered(); !ok || key != "GARDEN" {
		t.Fatalf("for the question's exchange: %q, %v; want GARDEN", key, ok)
	}
}

// TestACancelledCallLeavesTheQuestionUnanswered fails if a file_issue call
// for the same issue that was cancelled before it ran ends the question the
// voice said: that call told the room nothing, so the room's answer still
// gets the key.
func TestACancelledCallLeavesTheQuestionUnanswered(t *testing.T) {
	g := newUnansweredRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if r := g.set.Run(ctx, g.m.call("cancelled", "GARDEN", "The gate sticks")); r.Status != StatusCancelled {
		t.Fatalf("the cancelled call: %+v; want it cancelled", r)
	}
	g.m.room("Spot on.")
	if key, ok := g.unanswered(); !ok || key != "GARDEN" {
		t.Fatalf("after the cancelled call: %q, %v; want GARDEN", key, ok)
	}
}

// TestAfterTheNoticeAnotherProjectGetsItsOwnQuestion fails if, once
// Unanswered gave the key of a question the voice never said, the question
// still waits for the room: then an unsure call for the same issue in
// another project is refused as one project at a time, when it should get
// its own question, which a yes then answers with one issue.
func TestAfterTheNoticeAnotherProjectGetsItsOwnQuestion(t *testing.T) {
	m := newMeeting()
	writer := &actWriter{}
	review := &switchable{review: func(*ProjectQuestion) ProjectVerdict { return ProjectUnsure }}
	set := New(&Config{Writer: writer, Store: &actStore{}, RequestStands: standsToAll, NamesProject: review.names, ProjectKeys: func() []string { return []string{"GARDEN", "KITCHEN"} }})
	m.room("Wispr, the gate sticks. Please file an issue for the garden.")
	if r := set.Run(context.Background(), m.call("call-1", "GARDEN", "The gate sticks")); !strings.Contains(r.Output, gardenQuestion) {
		t.Fatalf("the call: %s; want the question", r.Output)
	}
	if key, ok := set.Unanswered("meeting-1", m.exchange, m.talk(0)); !ok || key != "GARDEN" {
		t.Fatalf("with no word of the voice's: %q, %v; want GARDEN", key, ok)
	}
	r := set.Run(context.Background(), m.call("call-2", "KITCHEN", "The gate sticks"))
	if !strings.Contains(r.Output, "Do you mean the KITCHEN project?") || strings.Contains(r.Output, "first about GARDEN") {
		t.Fatalf("the KITCHEN call after the notice: %s; want its own question", r.Output)
	}
	m.wispr(spoken(r))
	m.room("Yes.")
	review.set(yesToAll)
	if r := set.Run(context.Background(), m.call("call-3", "KITCHEN", "The gate sticks")); r.Status != StatusOK || len(writer.issues) != 1 {
		t.Fatalf("the yes: %+v, writes %+v; want one issue", r, writer.issues)
	}
}
