package voice

import (
	"slices"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// meetingsNow is the recorder sessions whose lines the loop holds.
func meetingsNow(r *loopRig) []string {
	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	var ids []string
	for id := range r.l.meetings {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// TestTheLoopForgetsAMeetingsLinesOnceNoCallCanReadThem fails if the lines of a
// meeting that ended, or was deleted, stay in the loop once its last
// conversation is gone, if they go while a conversation of it still runs, or
// if a Talk kept past its call still reads them once they went. A meeting
// whose end the loop was not told ends when another one starts. A delete
// also clears the lines of an exchange that ended before its session started,
// which no Talk reads.
func TestTheLoopForgetsAMeetingsLinesOnceNoCallCanReadThem(t *testing.T) {
	runParallel(t)
	t.Run("the meeting ends while a call of it runs", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		holdCalls(r)
		c := r.wake("file an issue: the tap leaks.")
		c.call(t, "c1", r.clock.Now())
		call := r.tools.waitRun(t)
		r.endSession()
		if got := meetingsNow(r); !slices.Equal(got, []string{"sess-1"}) {
			t.Fatalf("while its call runs the loop holds the lines of %q, want sess-1", got)
		}
		r.tools.release("c1", tools.Result{Output: `{"ok":true}`, Status: tools.StatusOK})
		eventually(t, "the conversation to close", func() bool {
			r.clock.Advance(loopCheckEvery) // its check for work done
			return c.isClosed()
		})
		eventually(t, "the meeting's lines to go", func() bool { return len(meetingsNow(r)) == 0 })
		if talk := talkAt(t, &call, 0); len(talk.Lines) != 0 || talk.Erased != 1 {
			t.Errorf("a Talk kept past its call reads %q, erased %d; want none, erased 1", talkLines(talk), talk.Erased)
		}
	})
	t.Run("the meeting ends after its conversations closed", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		c := r.wake("file an issue: the tap leaks.")
		c.call(t, "c1", r.clock.Now())
		call := r.tools.waitRun(t)
		eventually(t, "the conversation to close", func() bool {
			r.clock.Advance(loopCheckEvery) // its check for work done
			return c.isClosed()
		})
		if got := meetingsNow(r); !slices.Equal(got, []string{"sess-1"}) {
			t.Fatalf("while its session records the loop holds the lines of %q, want sess-1", got)
		}
		r.endSession()
		if got := meetingsNow(r); len(got) != 0 {
			t.Errorf("once the meeting ended with no conversation left the loop holds the lines of %q", got)
		}
		if talk := talkAt(t, &call, 0); len(talk.Lines) != 0 || talk.Erased != 1 {
			t.Errorf("a Talk kept past its call reads %q, erased %d; want none, erased 1", talkLines(talk), talk.Erased)
		}
	})
	t.Run("another meeting starts with no end told", func(t *testing.T) {
		r := newLoopRig(t, true, nil)
		c := r.wake("file an issue: the tap leaks.")
		c.call(t, "c1", r.clock.Now())
		call := r.tools.waitRun(t)
		r.endExchange()
		r.setSession("sess-2")
		next := r.wake("what is happening?")
		if next == c {
			t.Fatal("control: the kept conversation of the first meeting went on in the second")
		}
		eventually(t, "the first meeting's conversation to close", c.isClosed)
		eventually(t, "the first meeting's lines to go", func() bool { return slices.Equal(meetingsNow(r), []string{"sess-2"}) })
		if talk := talkAt(t, &call, 0); len(talk.Lines) != 0 || talk.Erased != 1 {
			t.Errorf("a Talk kept past its call reads %q, erased %d; want none, erased 1", talkLines(talk), talk.Erased)
		}
	})
	t.Run("another meeting, begun by an exchange that ended before it, starts with no end told", func(t *testing.T) {
		r := newLoopRig(t, true, nil)
		c := r.wake("file an issue: the tap leaks.")
		c.call(t, "c1", r.clock.Now())
		r.tools.waitRun(t)
		r.endExchange()
		r.setSession("") // the next start has not settled
		next := r.wake("when does it ship?")
		for _, e := range []TalkEvent{
			{Kind: SpeechStarted, Speech: 41},
			{Kind: Said, Speech: 41, Fragment: "h", Text: "It ships soon."},
			{Kind: Delivered, Speech: 41, Fragments: []string{"h"}, Outcome: OutcomeHeld}, // its words wait
			{Kind: SpeechEnded, Speech: 41},
		} {
			if !next.send(e) {
				t.Fatalf("the loop did not take %+v", e)
			}
		}
		r.endExchange()
		r.hear("Wispr, and the ferry?", true)
		eventually(t, "the open exchange", r.exchangeOpen)
		r.startSession("sess-2")
		r.l.mu.Lock()
		first, second := r.l.meetings["sess-1"], r.l.meetings["sess-2"]
		firstEnded := first == nil || first.ended
		taken := second != nil && slices.ContainsFunc(second.lines, func(l *loopLine) bool { return l.Words == "Wispr, when does it ship?" })
		r.l.mu.Unlock()
		if !taken {
			t.Fatal("control: the exchange that ended did not take the second meeting")
		}
		if !firstEnded {
			t.Error("the first meeting did not end when the open exchange took the second")
		}
	})
	t.Run("a meeting delete", func(t *testing.T) {
		r := newLoopRig(t, false, nil)
		c := r.wake("file an issue: the tap leaks.")
		c.call(t, "c1", r.clock.Now())
		r.tools.waitRun(t)
		r.l.SessionsDeleted([]string{"sess-1"})
		eventually(t, "the conversation to close", c.isClosed)
		eventually(t, "the deleted meeting's lines to go", func() bool { return len(meetingsNow(r)) == 0 })
	})
	t.Run("an exchange that ended before its session started", func(t *testing.T) {
		r := newLoopRig(t, true, nil)
		r.setSession("")
		r.wake("the gate code is KESTREL-MARK.")
		r.l.mu.Lock()
		ex := r.l.ex
		r.l.mu.Unlock()
		r.endExchange()
		r.setSession("sess-2")
		lines := func() (int, string) {
			r.l.mu.Lock()
			defer r.l.mu.Unlock()
			return len(ex.meeting.lines), ex.sessionID
		}
		if n, id := lines(); n != 1 || id != "" {
			t.Fatalf("control: the exchange of session %q holds %d lines of its own, want one and none", id, n)
		}
		r.l.SegmentsDeleted("sess-2")
		if n, _ := lines(); n != 0 {
			t.Errorf("after its meeting's delete the exchange holds %d lines of its own", n)
		}
	})
}
