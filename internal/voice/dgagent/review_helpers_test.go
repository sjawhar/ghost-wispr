package dgagent

import (
	"fmt"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent/dgagenttest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The helpers the review's ported probes (review_r3_test.go) read the session
// through. They ask what the probes ask, whether the room is taken to have
// heard words, in terms each revision can answer: on the delivery contract,
// a fragment's one Delivered; before it, the Said's Uncertain flag and a
// SpeechUncertain for its speech. Running a probe at the commit its review
// names puts the earlier revision's answer in place of this file.

// rvLog reads a conversation's events for a ported probe.
type rvLog struct {
	l *talkLog
}

func newRV(t *testing.T, o *opened) *rvLog { return &rvLog{l: newTalkLog(t, o)} }

// barrier reads every event until a call of a function the session was not
// given comes back answered.
func (r *rvLog) barrier() { r.l.barrier() }

// through reads every event until the room's turn text comes back.
func (r *rvLog) through(text string) { r.l.through(text) }

// waitKind reads events until one of kind comes, and returns it.
func (r *rvLog) waitKind(kind voice.TalkEventKind) voice.TalkEvent {
	r.l.t.Helper()
	n := r.l.count(kind)
	r.l.until(fmt.Sprintf("an event of kind %d", kind), func() bool { return r.l.count(kind) > n })
	for i := len(r.l.events) - 1; ; i-- {
		if r.l.events[i].Kind == kind {
			return r.l.events[i]
		}
	}
}

// answer has Deepgram call dispatch_read, and answers it.
func (r *rvLog) answer(id string) {
	r.l.t.Helper()
	r.l.o.conn.FunctionCallRequest(dgagenttest.Call{ID: id, Name: "dispatch_read", Arguments: `{}`, ClientSide: true})
	r.waitKind(voice.Call)
	if err := r.l.o.conv.Answer(r.l.t.Context(), id, tools.Result{Output: `{}`}); err != nil {
		r.l.t.Fatal(err)
	}
	r.l.o.conn.ExpectResponse(r.l.t)
}

// outcome is what the session has decided of the words so far: 0 while
// undecided, or before any Said carried them.
func (r *rvLog) outcome(words string) voice.Outcome {
	r.l.drain()
	return r.l.outcomeOf(words)
}

// decided waits until the words are decided, and returns their outcome.
func (r *rvLog) decided(words string) voice.Outcome {
	r.l.t.Helper()
	return r.l.decided(words)
}

// ended reads every event until the events end, and returns the last one and
// how many Closed came.
func (r *rvLog) ended() (voice.TalkEvent, int) {
	r.l.t.Helper()
	r.l.ended()
	return r.l.events[len(r.l.events)-1], r.l.count(voice.Closed)
}

// speechOf is the speech the words were reported under.
func (r *rvLog) speechOf(words string) uint64 {
	e, _ := r.l.fragment(words)
	return e.Speech
}

// saved says the conversation's Saved holds the words.
func (r *rvLog) saved(words string) bool { return savedHolds(r.l.o.conv, words) }

// rvState is the session's state of one reply, as a probe's fixture reads it.
type rvState struct {
	id              uint64
	sealed, current bool
	written         int64
}

// rvReply is the state of the session's reply i, in the order they began.
func rvReply(o *opened, i int) rvState {
	s := o.conv.(*session)
	s.mu.Lock()
	defer s.mu.Unlock()
	if i >= len(s.speeches) {
		return rvState{}
	}
	sp := s.speeches[i]
	return rvState{id: sp.id, sealed: sp.sealed, current: s.current == sp, written: sp.written.Load()}
}

// rvSession is the session's own state a probe's fixture reads: whether the
// room's cut stands, and whether the next audio begins a call's answer.
func rvSession(o *opened) (cut, answerNext bool) {
	s := o.conv.(*session)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cut, s.newAudio
}
