package dgagent

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// talkLog reads a conversation's events and keeps what the delivery
// contract (K1) is about: each Said fragment, and the one Delivered that
// decides it. It fails the test on a fragment decided twice, a Delivered for
// a fragment no Said reported, one that names the session's close (AtClose) in
// a session that goes on, or a Said with no key.
type talkLog struct {
	t       *testing.T
	o       *opened
	events  []voice.TalkEvent
	said    []voice.TalkEvent          // in order
	byKey   map[string]voice.TalkEvent // Said by fragment key
	outcome map[string]voice.Outcome   // by fragment key
	speech  map[string]uint64          // the Delivered's speech, by fragment key
	closed  bool
	fences  int
}

func newTalkLog(t *testing.T, o *opened) *talkLog {
	t.Helper()
	return &talkLog{t: t, o: o, byKey: map[string]voice.TalkEvent{}, outcome: map[string]voice.Outcome{}, speech: map[string]uint64{}}
}

// take records one event.
func (l *talkLog) take(e *voice.TalkEvent) {
	l.t.Helper()
	l.events = append(l.events, *e)
	switch e.Kind {
	case voice.Said:
		if e.Fragment == "" {
			l.t.Errorf("Said %q has no fragment key", e.Text)
		}
		if _, dup := l.byKey[e.Fragment]; dup {
			l.t.Errorf("fragment %q reported twice", e.Fragment)
		}
		l.said = append(l.said, *e)
		l.byKey[e.Fragment] = *e
	case voice.Delivered:
		if e.Outcome < voice.OutcomeConfirmed || e.Outcome > voice.OutcomeUnknown {
			l.t.Errorf("Delivered %+v has no valid outcome", e)
		}
		s := l.o.conv.(*session)
		s.mu.Lock()
		ended := s.ended
		s.mu.Unlock()
		if e.AtClose && (!ended || e.Outcome != voice.OutcomeUnknown) {
			l.t.Errorf("Delivered %+v names the session's close, want it unknown at the close alone (ended: %v)", e, ended)
		}
		for _, key := range e.Fragments {
			if _, ok := l.byKey[key]; !ok {
				l.t.Errorf("Delivered decides fragment %q before any Said reported it", key)
			}
			if got, ok := l.outcome[key]; ok {
				l.t.Errorf("fragment %q decided twice: %d, then %d", key, got, e.Outcome)
			}
			l.outcome[key] = e.Outcome
			l.speech[key] = e.Speech
		}
	case voice.Closed:
		l.closed = true
	}
}

// next takes the next event, failing after testWait; false once the events
// have ended.
func (l *talkLog) next(deadline <-chan time.Time) (voice.TalkEvent, bool) {
	l.t.Helper()
	select {
	case e, ok := <-l.o.conv.Events():
		if ok {
			l.take(&e)
		}
		return e, ok
	case <-deadline:
		l.t.Fatal("no event came in time")
		return voice.TalkEvent{}, false
	}
}

// through has Deepgram send the room's turn text and reads every event
// before it comes back: the reader emits in wire order, so each message sent
// before it has been handled. The room's turn is a boundary of the agent's
// words: send it only where one belongs.
func (l *talkLog) through(text string) {
	l.t.Helper()
	l.o.conn.ConversationText("user", text)
	deadline := time.After(testWait)
	for {
		e, ok := l.next(deadline)
		if !ok {
			l.t.Fatal("the events ended before the room's turn came back")
		}
		if e.Kind == voice.Heard && e.Text == text {
			return
		}
	}
}

// barrier reads every event until Deepgram's answer to a call of a function
// the session was not given: each message sent before it has been handled,
// and it changes no reply. Then fence reads every event the session queued
// while it handled them.
func (l *talkLog) barrier() {
	l.t.Helper()
	wireBarrier(l.t, l.o)
	l.fence()
}

// fence reads every event the session has queued so far: a marker pushed
// through the session's own event queue (emit) comes back after them all.
// The marker has no kind; nothing but the log reads it.
func (l *talkLog) fence() {
	l.t.Helper()
	l.fences++
	marker := fmt.Sprintf("talkLog fence %d", l.fences)
	l.o.conv.(*session).emit(&voice.TalkEvent{Text: marker})
	l.until("the event fence", func() bool {
		n := len(l.events)
		return n > 0 && l.events[n-1].Kind == 0 && l.events[n-1].Text == marker
	})
}

// drain takes the events already queued, without waiting for more.
func (l *talkLog) drain() {
	l.t.Helper()
	for {
		select {
		case e, ok := <-l.o.conv.Events():
			if !ok {
				return
			}
			l.take(&e)
		default:
			return
		}
	}
}

// until reads events until cond holds, for at most testWait.
func (l *talkLog) until(what string, cond func() bool) {
	l.t.Helper()
	l.untilFor(what, testWait, cond)
}

// untilFor reads events until cond holds, for at most d.
func (l *talkLog) untilFor(what string, d time.Duration, cond func() bool) {
	l.t.Helper()
	deadline := time.After(d)
	for !cond() {
		if _, ok := l.next(deadline); !ok && !cond() {
			l.t.Fatalf("the events ended before %s", what)
		}
	}
}

// ended reads every event until the events end.
func (l *talkLog) ended() {
	l.t.Helper()
	deadline := time.After(testWait)
	for {
		if _, ok := l.next(deadline); !ok {
			return
		}
	}
}

// count is how many events of kind came so far.
func (l *talkLog) count(kind voice.TalkEventKind) int {
	n := 0
	for i := range l.events {
		if l.events[i].Kind == kind {
			n++
		}
	}
	return n
}

// replyOutcome is the session's decision on the reply with id speech now: 0
// while it is undecided, or when no reply has that id.
func replyOutcome(o *opened, speech uint64) voice.Outcome {
	s := o.conv.(*session)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sp := range s.speeches {
		if sp.id == speech {
			return sp.outcome
		}
	}
	return 0
}

// fragment is the Said that carried words, and whether one did.
func (l *talkLog) fragment(words string) (voice.TalkEvent, bool) {
	for i := range l.said {
		if strings.TrimSpace(l.said[i].Text) == words {
			return l.said[i], true
		}
	}
	return voice.TalkEvent{}, false
}

// outcomeOf is the outcome of the fragment that carried words: 0 while it is
// undecided or no Said carried them.
func (l *talkLog) outcomeOf(words string) voice.Outcome {
	e, ok := l.fragment(words)
	if !ok {
		return 0
	}
	return l.outcome[e.Fragment]
}

// decided waits until the fragment that carried words is decided, and
// returns its outcome.
func (l *talkLog) decided(words string) voice.Outcome {
	l.t.Helper()
	l.until("the words "+words+" are decided", func() bool { return l.outcomeOf(words) != 0 })
	return l.outcomeOf(words)
}

// savedHolds reports whether a turn of conv's Saved holds text.
func savedHolds(conv voice.Conversation, text string) bool {
	for _, turn := range conv.Saved() {
		if strings.Contains(turn.Text, text) {
			return true
		}
	}
	return false
}

// outcomeName names an outcome for a failure message.
func outcomeName(o voice.Outcome) string {
	switch o {
	case voice.OutcomeConfirmed:
		return "confirmed"
	case voice.OutcomeHeld:
		return "held"
	case voice.OutcomeUnknown:
		return "unknown"
	case 0:
		return "undecided"
	default:
		return "invalid"
	}
}
