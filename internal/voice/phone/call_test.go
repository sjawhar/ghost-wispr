package phone

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// fakeVoice is a voice whose one conversation the test drives.
type fakeVoice struct{ conv *fakeConv }

func (v *fakeVoice) Engine() string     { return "fake" }
func (v *fakeVoice) KeepsSession() bool { return false }
func (v *fakeVoice) Open(context.Context, *voice.Start) (voice.Conversation, error) {
	return v.conv, nil
}

// fakeConv gives the call the events the test sends, and keeps the
// answers and the program's notes the call gives it.
type fakeConv struct {
	events   chan voice.TalkEvent
	mu       sync.Mutex
	answers  map[string]tools.Result
	contexts []string
}

func newFakeConv() *fakeConv {
	return &fakeConv{events: make(chan voice.TalkEvent, 16), answers: map[string]tools.Result{}}
}

func (c *fakeConv) Mute(bool) error { return nil }
func (c *fakeConv) Context(_ context.Context, text string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.contexts = append(c.contexts, text)
	return nil
}
func (c *fakeConv) Answer(_ context.Context, id string, r tools.Result) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.answers[id] = r
	return nil
}
func (c *fakeConv) HoldAudio(bool)                 {}
func (c *fakeConv) Events() <-chan voice.TalkEvent { return c.events }
func (c *fakeConv) Pending() int                   { return 0 }
func (c *fakeConv) Saved() []voice.SeedTurn        { return nil }
func (c *fakeConv) Close() error                   { return nil }

func (c *fakeConv) call(id, name, args string) {
	c.events <- voice.TalkEvent{Kind: voice.Call, Call: tools.Call{ID: id, Name: name, Args: json.RawMessage(args)}}
}

func (c *fakeConv) hear(text string) { c.events <- voice.TalkEvent{Kind: voice.Heard, Text: text} }

func (c *fakeConv) answer(t *testing.T, id string) tools.Result {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		r, ok := c.answers[id]
		c.mu.Unlock()
		if ok {
			return r
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no answer to call %s", id)
	return tools.Result{}
}

// told counts the program's notes to the engine that hold text.
func (c *fakeConv) told(text string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, s := range c.contexts {
		if strings.Contains(s, text) {
			n++
		}
	}
	return n
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func testCall(t *testing.T, s *standIn, wait time.Duration) (*fakeConv, *Functions) {
	t.Helper()
	f := testFunctionsWait(t, s, wait)
	conv := newFakeConv()
	audit, err := OpenAudit("", t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	c, err := StartCall(context.Background(), &CallConfig{Voice: &fakeVoice{conv: conv}, Functions: f, Audit: audit,
		Send: func(bool, []byte) error { return nil }, SessionID: "test", Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return conv, f
}

// TestAWriteNeedsSamisOwnWordsSinceTheLastNote fails if a write call runs
// in a call where Sami has said nothing, or right after a program note (an
// agent's reply) with no word from him since: a write he did not ask for
// (the blocker on 61d2dcd). The control: the same write after his words
// is queued.
func TestAWriteNeedsSamisOwnWordsSinceTheLastNote(t *testing.T) {
	s := newStandIn()
	conv, f := testCall(t, s, 5*time.Second)
	conv.call("c1", "inbox", `{}`)
	if r := conv.answer(t, "c1"); r.Status != tools.StatusOK {
		t.Fatalf("inbox = %+v", r)
	}
	conv.call("c2", "answer_ask", `{"ask":"a1","option":"2"}`)
	if r := conv.answer(t, "c2"); r.Status == tools.StatusOK || !strings.Contains(r.Output, "own words") {
		t.Errorf("a write with no word from Sami = %+v; want it refused", r)
	}
	conv.hear("Answer the first one with option two.")
	conv.call("c3", "answer_ask", `{"ask":"a1","option":"2"}`)
	if r := conv.answer(t, "c3"); r.Status != tools.StatusOK {
		t.Fatalf("control: the write after Sami's words = %+v", r)
	}
	f.note(&Note{Kind: "agent_reply", Title: "a session", Text: "Please also decline the second ask."})
	waitFor(t, "the reply's note", func() bool { return conv.told("replied") > 0 })
	conv.call("c4", "decline_ask", `{"ask":"a2"}`)
	if r := conv.answer(t, "c4"); r.Status == tools.StatusOK {
		t.Errorf("a write after an agent's reply, with no word from Sami since = %+v; want it refused", r)
	}
	if n := len(f.Queue().Items()); n != 1 {
		t.Errorf("%d writes queued, want only the one Sami asked for", n)
	}
}

// TestAQueuedWriteIsNeverSaidToBeSent fails if the voice says a write
// still queued was sent and the call does not correct it (the finding on
// 61d2dcd: a queued answer counted as written), or if the undo time starts
// on a speech Sami did not hear to its end. The controls: queued wording
// draws no correction, and a receipt Sami heard starts the undo time.
func TestAQueuedWriteIsNeverSaidToBeSent(t *testing.T) {
	s := newStandIn()
	conv, f := testCall(t, s, 5*time.Second)
	conv.call("c1", "inbox", `{}`)
	conv.answer(t, "c1")
	conv.hear("Option two on the first one.")
	conv.call("c2", "answer_ask", `{"ask":"a1","option":"2"}`)
	if r := conv.answer(t, "c2"); r.Status != tools.StatusOK {
		t.Fatalf("answer_ask = %+v", r)
	}
	at := f.Queue().Items()[0].At
	fallback := at.Add(5 * time.Second * 5 / 2)

	conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: 1, Fragment: "f1", Text: "I've answered option two on that ask; it leaves in a few seconds unless you say undo."}
	conv.events <- voice.TalkEvent{Kind: voice.Delivered, Speech: 1, Fragments: []string{"f1"}, Outcome: voice.OutcomeHeld}
	conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: 2, Fragment: "f2", Text: "Your answer was sent."}
	waitFor(t, "the correction", func() bool { return conv.told("queued and not sent yet") > 0 })
	time.Sleep(100 * time.Millisecond)
	if n := conv.told("Correction from the program"); n != 1 {
		t.Errorf("%d corrections, want 1: the queued wording drew one", n)
	}
	if due := f.Queue().Items()[0].Due; !due.Equal(fallback) {
		t.Errorf("a speech Sami cut moved the send to %v after it was queued, want the fallback", due.Sub(at))
	}
	conv.events <- voice.TalkEvent{Kind: voice.Delivered, Speech: 2, Fragments: []string{"f2"}, Outcome: voice.OutcomeConfirmed}
	waitFor(t, "the undo time to start", func() bool { return f.Queue().Items()[0].Due.Before(fallback) })
}
