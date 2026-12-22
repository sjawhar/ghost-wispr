package voice_test

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// noWork is a conversation that reports no pending work: the control of a
// loop that ends an exchange while its voice still works.
type noWork struct{ *observed }

func (noWork) Pending() int { return 0 }

// liveAnswerAfterWork has GPT-Live hand the room's question to its backend,
// say "Let me check." while the backend calls a function, and speak the
// backend's answer 15 s after that sentence's last audio, as in the office
// test of 2026-12-22 (INFRA-4592, exchange 1 of recording session
// 20261222020642): it says what kept the answer from the room, or "" when
// the exchange stayed open while the backend worked and the answer played.
func liveAnswerAfterWork(t *testing.T, r *liveRig) string {
	t.Helper()
	c := r.wake("what is happening with INFRA-1027?")
	c.DelegationCreated("d1", "r1")
	c.speak(t, "Let me check.", time.Second)
	c.FunctionCall("d1", "c1", "dispatch_read", json.RawMessage(`{"ref":"dispatch://INFRA-1027"}`))
	r.tools.waitRun(t)
	c.waitFor(t, "the function's output while the acknowledgement plays", gptlivetest.ResponseItemCreate, 1)
	c.ResponseCompleted("d1")
	c.waitFor(t, "the response continued once the call had its output", gptlivetest.ResponseCreate, 1)
	waitWithin(t, speechEndWait, "the end of the acknowledgement", func() bool { return c.obs.count(voice.SpeechEnded) > 0 })
	r.clock.Advance(15 * time.Second)
	if slices.Contains(r.timing(), "exchange_end") {
		return "the exchange ended while GPT-Live's backend worked on the answer"
	}
	c.ResponseCreated("d1", "r2")
	c.timedAnswer(t, " It ships on Friday.", voice.OutcomeConfirmed)
	c.ResponseCompleted("d1")
	return ""
}

// dgAnswerAfterWork has the Deepgram agent call a function, say "Let me
// check.", get the function's result 12 s after that sentence's last audio
// and speak its answer 15 s after it: it says what kept the answer from the
// room, or "" when the exchange stayed open and the answer played.
func dgAnswerAfterWork(t *testing.T, r *dgRig) string {
	t.Helper()
	c := r.wake("what is happening with INFRA-1027?")
	c.call("fc_1")
	r.tools.waitRun(t)
	c.answer(t, "Let me check.")
	r.clock.Advance(12 * time.Second)
	r.tools.answer("fc_1")
	waitUntil(t, "fc_1's result at Deepgram", func() bool { return slices.Contains(c.responses(), "fc_1") })
	r.clock.Advance(3 * time.Second)
	if slices.Contains(r.timing(), "exchange_end") {
		return "the exchange ended while the agent worked on the answer"
	}
	started := r.voiceStarts()
	c.answer(t, "It ships on Friday.")
	waitUntil(t, "the answer to play", func() bool { return r.voiceStarts() > started })
	return ""
}

// liveWriteAfterWork has GPT-Live hand the room's request for a comment to
// its backend, which calls comment, and say "I'll post it." while the
// comment's Dispatch write runs inside the call; the write ends 15 s after
// that sentence's last audio, and GPT-Live says the outcome: it says what
// kept the outcome from the room, or "" when the exchange stayed open while
// the write ran and the outcome played.
func liveWriteAfterWork(t *testing.T, r *liveRig, writer *liveActWriter) string {
	t.Helper()
	c := r.wake("comment on LINUX-1622 that the fixture is local")
	c.DelegationCreated("d1", "r1")
	c.FunctionCall("d1", "c1", "comment", json.RawMessage(`{"issue":"LINUX-1622","body":"The fixture is local."}`))
	c.answer(t, "I'll post it.")
	r.clock.Advance(15 * time.Second)
	if slices.Contains(r.timing(), "exchange_end") {
		return "the exchange ended while the write ran"
	}
	select {
	case <-writer.writes:
	case <-time.After(liveWait):
		t.Fatal("the write never reached Dispatch")
	}
	c.waitFor(t, "the write's output", gptlivetest.ResponseItemCreate, 1)
	c.ResponseCompleted("d1")
	c.waitFor(t, "the response continued once the call had its output", gptlivetest.ResponseCreate, 1)
	c.ResponseCreated("d1", "r2")
	c.timedAnswer(t, " Posted on LINUX-1622.", voice.OutcomeConfirmed)
	c.ResponseCompleted("d1")
	return ""
}

// TestAnAnswerAfterWorkPlays fails if an exchange ends while its voice still
// works on the room's question, so that an answer that comes 15 s after the
// voice's last audio is held rather than played: a backend still composing,
// a call still running, or a Dispatch write still running inside its call.
// Its control is a GPT-Live session that reports no pending work, whose held
// answer the check must name; the slow write runs on such a session too, so
// the running call alone keeps its exchange open.
func TestAnAnswerAfterWorkPlays(t *testing.T) {
	voice.RunParallel(t)
	t.Run("GPT-Live", func(t *testing.T) {
		if got := liveAnswerAfterWork(t, newLiveRig(t, nil)); got != "" {
			t.Fatal(got)
		}
	})
	t.Run("Deepgram", func(t *testing.T) {
		if got := dgAnswerAfterWork(t, newDGRig(t, nil)); got != "" {
			t.Fatal(got)
		}
	})
	t.Run("GPT-Live, a slow write with no pending work reported", func(t *testing.T) {
		store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "voice.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		if err := store.CreateSession("sess-1", time.Now()); err != nil {
			t.Fatal(err)
		}
		writer := &liveActWriter{writes: make(chan struct{})} // the write blocks until the test takes it
		r := newLiveRig(t, func(r *liveRig) {
			r.rec = store
			r.actTools = tools.New(&tools.Config{Store: store, Writer: writer})
			r.wrap = func(o *observed) voice.Conversation { return noWork{o} }
		})
		if got := liveWriteAfterWork(t, r, writer); got != "" {
			t.Fatal(got)
		}
	})
	t.Run("control: a GPT-Live session that reports no pending work", func(t *testing.T) {
		got := liveAnswerAfterWork(t, newLiveRig(t, func(r *liveRig) {
			r.wrap = func(o *observed) voice.Conversation { return noWork{o} }
		}))
		if !strings.Contains(got, "exchange ended") {
			t.Fatalf("the check passed a loop that ended the exchange while GPT-Live worked: %q", got)
		}
	})
}
