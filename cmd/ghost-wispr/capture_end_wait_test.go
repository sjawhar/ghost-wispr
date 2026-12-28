package main

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"
)

// heldEndSessions is fakeSessions whose ForceEndSessionOf logs "end-begins",
// then waits until release closes: the paused session's end runs as long as
// the test wants.
type heldEndSessions struct {
	*fakeSessions
	release chan struct{}
}

func (s *heldEndSessions) ForceEndSessionOf(ctx context.Context, id string) error {
	s.log.add("end-begins")
	<-s.release
	return s.fakeSessions.ForceEndSessionOf(ctx, id)
}

// TestAResumeOpensTheGateOnceThePausedSessionsEndWaits fails if a resume
// during a pause's settle opens the gate before the paused session's end
// waits before its clearing write (captureGate.endWaiting), or waits for the
// rest of that end once capture's own steps are done and the end waits,
// whichever came first; or if an end that stopped waiting before the gate
// closed opens it. The control is a settle whose end never waits: the gate
// opens only once the settle has ended. Here capture's own steps are done at
// once (no Deepgram); TestAnEndThatWaitsBeforeCapturesStepsAreDoneOpensNoGate
// holds them.
func TestAResumeOpensTheGateOnceThePausedSessionsEndWaits(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name string
		// before says when the end starts waiting: before the gate closes,
		// or once capture's own steps are done.
		before, waits bool
		// stopsFirst ends the wait before the gate closes.
		stopsFirst bool
	}{
		{name: "the end waits once capture's steps are done", waits: true},
		{name: "the end already waited when the gate closed", before: true, waits: true},
		{name: "control: an end that stopped waiting before the gate closed", before: true, waits: true, stopsFirst: true},
		{name: "control: no end waits"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := newCallLog()
			sessions := &heldEndSessions{fakeSessions: &fakeSessions{log: log, active: "s1"}, release: make(chan struct{})}
			free := sync.OnceFunc(func() { close(sessions.release) })
			t.Cleanup(free)
			capture := newSessionCaptureGate(context.Background(), sessions, fakePreroll{log}, func() deepgramFinalizer { return nil }, time.Hour, testEndRetry, nopLogf)
			done := func() {}
			if tc.waits && tc.before {
				done = capture.endWaiting()
				if tc.stopsFirst {
					done()
				}
			}
			capture.Pause()
			log.waitFor(t, "end-begins")
			if tc.waits && !tc.before {
				done = capture.endWaiting()
			}
			defer done()
			if err := capture.RequestResume(); err != nil {
				t.Fatal(err)
			}
			if tc.waits && !tc.stopsFirst {
				waitUntil(t, "the gate to open while the paused session's end waits", func() bool { return !capture.isClosed() })
				if slices.Contains(log.get(), "end-session") {
					t.Fatalf("calls = %v: the end ran before the gate opened, so the check proves nothing", log.get())
				}
				return
			}
			time.Sleep(50 * time.Millisecond)
			if !capture.isClosed() {
				t.Fatal("the gate opened before the paused session's end waited or the settle ended")
			}
			free()
			waitUntil(t, "control: the gate to open once the settle ended", func() bool { return !capture.isClosed() })
		})
	}
}

// TestAnEndThatWaitsBeforeCapturesStepsAreDoneOpensNoGate fails if a resume
// opens the gate once a session's end waits before its clearing write
// (captureGate.endWaiting) while the pause's settle has not yet done capture's
// own steps: here Deepgram's reply to the pause's Finalize is still out. An
// end can wait so when it began without the pause (an idle end, or the
// stop's) as the gate closed. The gate must stay closed until the reply comes,
// so no word spoken after the resume is finalized into the paused session.
// The control delivers the reply: the gate then opens while the end still
// waits.
func TestAnEndThatWaitsBeforeCapturesStepsAreDoneOpensNoGate(t *testing.T) {
	runParallel(t)
	log := newCallLog()
	sessions := &heldEndSessions{fakeSessions: &fakeSessions{log: log, active: "s1"}, release: make(chan struct{})}
	free := sync.OnceFunc(func() { close(sessions.release) })
	t.Cleanup(free)
	capture := newSessionCaptureGate(context.Background(), sessions, fakePreroll{log}, func() deepgramFinalizer { return &fakeDeepgram{log: log} }, time.Hour, testEndRetry, nopLogf)
	capture.Pause()
	log.waitFor(t, "finalize")
	done := capture.endWaiting()
	defer done()
	if err := capture.RequestResume(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if !capture.isClosed() {
		t.Fatalf("calls = %v: the gate opened while Deepgram's reply to the pause's Finalize was still out", log.get())
	}
	sessions.finalizeReply()
	waitUntil(t, "control: the gate to open once the reply came, with the end still waiting", func() bool { return !capture.isClosed() })
	if slices.Contains(log.get(), "end-session") {
		t.Fatalf("calls = %v: the end ran before the gate opened, so the control proves nothing", log.get())
	}
}

// TestAPauseEndsOnlyTheSessionItPaused fails if a pause's settle ends a
// session other than the one current when it began: a resume can open the
// gate while another end of the paused session waits before its clearing
// write, and the words after the resume then open the next session, which is
// not the pause's to end. Here the paused session is gone and a new one
// current by the time the settle ends it; the control has the paused session
// still current, which the settle ends.
func TestAPauseEndsOnlyTheSessionItPaused(t *testing.T) {
	runParallel(t)
	for _, moved := range []bool{false, true} {
		name := "control: the paused session is still current"
		if moved {
			name = "another end ended the paused session and the words after a resume opened the next"
		}
		t.Run(name, func(t *testing.T) {
			log := newCallLog()
			sessions := &fakeSessions{log: log, active: "s1"}
			dg := &fakeDeepgram{log: log, onReply: func() {
				if moved {
					sessions.mu.Lock()
					sessions.active = "s2"
					sessions.mu.Unlock()
				}
				sessions.finalizeReply()
			}}
			capture := newSessionCaptureGate(context.Background(), sessions, fakePreroll{log}, func() deepgramFinalizer { return dg }, time.Hour, testEndRetry, nopLogf)
			capture.Pause()
			capture.mu.Lock()
			settled := capture.settled
			capture.mu.Unlock()
			awaitClosed(t, settled, "the pause to settle")
			if !slices.Contains(log.get(), "end-session") {
				t.Fatalf("calls = %v, want the settle's end", log.get())
			}
			want := ""
			if moved {
				want = "s2"
			}
			if active, _ := sessions.ActiveSession(); active != want {
				t.Fatalf("after the pause of s1 settled the current session is %q, want %q", active, want)
			}
		})
	}
}
