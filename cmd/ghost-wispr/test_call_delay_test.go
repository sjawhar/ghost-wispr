package main

import (
	"context"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// callDelayRig is the meeting voice's function set as voiceLoopConfig builds
// it from a session manager of its own (loop), the function set it wraps
// (inner), and the session that manager records.
type callDelayRig struct {
	loop    voice.Tools
	inner   *tools.Set
	session string
}

// newCallDelayRig starts a session on a new session manager: with arm, in a
// test span armed with callDelay (the persistent controls' test resume, as
// the manager sees it), and then, with ordinary, after a person's resume
// that ends that span before any session started in it.
func newCallDelayRig(t *testing.T, arm bool, callDelay time.Duration, ordinary bool) callDelayRig {
	t.Helper()
	store := voiceStore(t)
	manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0)
	if arm {
		manager.PauseCapture()
		if err := manager.ArmTestSessions(callDelay); err != nil {
			t.Fatalf("arm the test span: %v", err)
		}
		manager.ResumeCapture()
	}
	if ordinary {
		manager.PauseCapture()
		manager.EndTestSessions()
		manager.ResumeCapture()
	}
	id, err := manager.ManualStartSession(t.Context(), "")
	if err != nil {
		t.Fatalf("start a session: %v", err)
	}
	test, err := store.TestSession(id)
	if err != nil || test != (arm && !ordinary) {
		t.Fatalf("control: session %s is a test session: %t (%v), want %t", id, test, err, arm && !ordinary)
	}
	inner := tools.New(&tools.Config{Store: store})
	cfg := voiceLoopConfig(&voiceDeps{functions: inner, wakePhrases: []string{"Wispr"}}, manager)
	if cfg.Tools == nil {
		t.Fatal("the loop has no function set")
	}
	return callDelayRig{loop: cfg.Tools, inner: inner, session: id}
}

// delayedCall is a transcript call of session id, as GPT-Live's backend makes one.
func delayedCall(id string) tools.Call {
	return tools.Call{ID: "call-1", Name: "transcript", Args: []byte(`{}`), SessionID: id}
}

// run runs the call of session id on the loop's function set, as the loop
// does, on a goroutine of its own, and gives its result once the call returns.
func (rig callDelayRig) run(ctx context.Context, id string) <-chan tools.Result {
	done := make(chan tools.Result, 1)
	go func() { done <- rig.loop.Run(ctx, delayedCall(id)) }()
	return done
}

// sameResult fails t unless r is the result the wrapped function set gives
// the call of session id itself: the delay holds a result, never changes it.
func (rig callDelayRig) sameResult(t *testing.T, what, id string, r tools.Result) {
	t.Helper()
	if want := rig.inner.Run(t.Context(), delayedCall(id)); r.Status != want.Status || r.Output != want.Output {
		t.Errorf("%s: the call's result = %+v, want the function's own %+v", what, r, want)
	}
}

// answeredAtOnce fails t unless the call of session id is answered, with the
// function's own result, within 5 s: far less than the ten minutes that a
// leaked call delay would hold it for.
func (rig callDelayRig) answeredAtOnce(t *testing.T, what, id string) {
	t.Helper()
	select {
	case r := <-rig.run(t.Context(), id):
		rig.sameResult(t, what, id, r)
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: the call was not answered within 5 s: a test span's call delay held it", what)
	}
}

// TestATestSpansCallDelayHoldsOnlyItsOwnSessionsCalls fails unless the
// meeting voice's function set, as voiceLoopConfig builds it from the session
// manager, holds the result of each call of a test session whose span was
// armed with a call delay (POST /api/resume?test_session=true&test_call_delay)
// until that delay passed, or until the call's context ended, as a pause ends
// it; and answers at once every call of any other session: a meeting before
// any test span, a meeting after a person's resume ended a span armed with a
// delay, a test session of a span armed with none, and a call that names
// another session than the span's. A delay there would hold every answer of a
// meeting's voice. It breaks if voiceLoopConfig does not wrap the function
// set, if the wrapper reads the delay of another session or none, or if the
// delay outlives its call's context.
func TestATestSpansCallDelayHoldsOnlyItsOwnSessionsCalls(t *testing.T) {
	runParallel(t)
	const long = 10 * time.Minute

	rig := newCallDelayRig(t, false, 0, false)
	rig.answeredAtOnce(t, "a meeting before any test span", rig.session)
	rig = newCallDelayRig(t, true, long, true)
	rig.answeredAtOnce(t, "a meeting after a person's resume ended a span armed with a delay", rig.session)
	rig = newCallDelayRig(t, true, 0, false)
	rig.answeredAtOnce(t, "a test session of a span armed with no delay", rig.session)

	rig = newCallDelayRig(t, true, long, false)
	rig.answeredAtOnce(t, "a call that names another session than the test span's", "20250101000000")
	ctx, cancel := context.WithCancel(t.Context())
	done := rig.run(ctx, rig.session)
	select {
	case r := <-done:
		cancel()
		t.Fatalf("a test session's call was answered before its span's %v call delay passed: %+v", long, r)
	case <-time.After(500 * time.Millisecond):
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a held call was not answered within 5 s of its context's end: its delay outlives the call")
	}

	const short = 300 * time.Millisecond
	rig = newCallDelayRig(t, true, short, false)
	began := time.Now()
	select {
	case r := <-rig.run(t.Context(), rig.session):
		if took := time.Since(began); took < short {
			t.Errorf("a test session's call with a %v delay was answered after %v", short, took)
		}
		rig.sameResult(t, "a held call", rig.session, r)
	case <-time.After(10 * time.Second):
		t.Fatalf("a test session's call with a %v delay was not answered within 10 s", short)
	}
}
