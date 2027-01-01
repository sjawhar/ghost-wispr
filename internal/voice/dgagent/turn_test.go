package dgagent

import (
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// The phone judges Sami's yes, his refusal and his undo only on a whole
// turn of his, begun after the proposal played to its end (round 6 of
// sjawhar/ghost-wispr #361, INFRA-10431). These tests pin what the Deepgram
// voice gives it.

// TestEachUserTurnIsOneWholeHeard fails if one turn of the room's words
// (Deepgram's ConversationText with role "user", one for each finished
// turn) is given as more than one Heard, or as less than its whole text, or
// if the voice does not say it gives whole turns (voice.WholeTurns). The
// control: the next turn is a Heard of its own.
func TestEachUserTurnIsOneWholeHeard(t *testing.T) {
	o := open(t, s1Set...)
	l := newTalkLog(t, o)
	const turn = "Yes, but don't send it."
	l.through(turn)
	l.through("Barrier.")
	var heard []string
	for i := range l.events {
		if l.events[i].Kind == voice.Heard {
			heard = append(heard, l.events[i].Text)
		}
	}
	if !slices.Equal(heard, []string{turn, "Barrier."}) {
		t.Fatalf("the voice gave the turns %q as the Heard events %q; want each whole, once", []string{turn, "Barrier."}, heard)
	}
	if w, ok := any(&Agent{}).(voice.WholeTurns); !ok || !w.WholeTurns() {
		t.Error("the Deepgram voice does not say it gives whole turns (voice.WholeTurns): the phone offers it no write")
	}
}

// TestUserStartedSpeakingIsReportedBeforeTheTurn fails unless Deepgram's
// UserStartedSpeaking is given once as a UserSpeechStarted, with its time,
// after the Delivered of a reply that played to its end before it and
// before the Heard of the turn: the phone takes a yes only from a turn that
// began after its proposal played to its end. The control: the reply's
// Delivered and the turn's Heard come.
func TestUserStartedSpeakingIsReportedBeforeTheTurn(t *testing.T) {
	o := open(t, s1Set...)
	l := newTalkLog(t, o)
	l.through("What is happening?")
	speak(o.conn, "It is in review.", 60*time.Millisecond, 3000)
	if got := l.decided("It is in review."); got != voice.OutcomeConfirmed {
		t.Fatalf("control: the reply is %s, want confirmed", outcomeName(got))
	}
	o.conn.UserStartedSpeaking()
	l.through("Yes.")
	index := func(kind voice.TalkEventKind, text string) int {
		for i := range l.events {
			if l.events[i].Kind == kind && (text == "" || l.events[i].Text == text) {
				return i
			}
		}
		return -1
	}
	delivered, started, heard := index(voice.Delivered, ""), index(voice.UserSpeechStarted, ""), index(voice.Heard, "Yes.")
	if delivered < 0 || heard < 0 {
		t.Fatalf("control: the reply's Delivered is at %d and the turn's Heard at %d of %d events", delivered, heard, len(l.events))
	}
	if started < 0 || started < delivered || started > heard {
		t.Fatalf("UserSpeechStarted is at %d, the reply's Delivered at %d and the turn's Heard at %d; want it between them", started, delivered, heard)
	}
	if n := l.count(voice.UserSpeechStarted); n != 1 {
		t.Errorf("%d UserSpeechStarted events for one UserStartedSpeaking, want 1", n)
	}
	if l.events[started].At.IsZero() {
		t.Error("the UserSpeechStarted has no time")
	}
}
