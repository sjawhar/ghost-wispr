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

// fakeConv gives the call the events the test sends, and keeps the answers,
// the facts (Context) and the prompts (Prompt) the call gives it.
type fakeConv struct {
	events           chan voice.TalkEvent
	mu               sync.Mutex
	answers          map[string]tools.Result
	contexts, prompt []string
}

func (c *fakeConv) Mute(bool) error { return nil }
func (c *fakeConv) Context(_ context.Context, text string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.contexts = append(c.contexts, text)
	return nil
}

func (c *fakeConv) Prompt(_ context.Context, text string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prompt = append(c.prompt, text)
	return nil
}

func (c *fakeConv) Answer(_ context.Context, id string, r tools.Result) error { //nolint:gocritic // voice.Conversation fixes Result as a value argument.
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
	c.events <- voice.TalkEvent{Kind: voice.Call, CallID: id, Call: tools.Call{ID: id, Name: name, Args: json.RawMessage(args)}}
}

func (c *fakeConv) hear(text string) {
	c.events <- voice.TalkEvent{Kind: voice.UserSpeechStarted, At: time.Now()}
	c.events <- voice.TalkEvent{Kind: voice.Heard, Text: text}
}

// speak has the voice say text from start to end.
func (c *fakeConv) speak(speech uint64, text string) {
	c.events <- voice.TalkEvent{Kind: voice.Said, Speech: speech, Fragment: text, Text: text}
	c.events <- voice.TalkEvent{Kind: voice.SpeechStarted, Speech: speech}
	c.events <- voice.TalkEvent{Kind: voice.SpeechEnded, Speech: speech}
}

// answered is call id's result, and whether the voice was given one.
func (c *fakeConv) answered(id string) (tools.Result, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.answers[id]
	return r, ok
}

func (c *fakeConv) answer(t *testing.T, id string) tools.Result {
	t.Helper()
	waitFor(t, "the answer to call "+id, func() bool { _, ok := c.answered(id); return ok })
	r, _ := c.answered(id)
	return r
}

// told and prompted count the facts and the prompts that hold text.
func (c *fakeConv) told(text string) int     { return c.count(&c.contexts, text) }
func (c *fakeConv) prompted(text string) int { return c.count(&c.prompt, text) }

func (c *fakeConv) count(in *[]string, text string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, s := range *in {
		if strings.Contains(s, text) {
			n++
		}
	}
	return n
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func testCall(t *testing.T, f *Functions) (*fakeConv, *Call) {
	t.Helper()
	conv := &fakeConv{events: make(chan voice.TalkEvent, 16), answers: map[string]tools.Result{}}
	c, err := StartCall(t.Context(), &CallConfig{Voice: &fakeVoice{conv: conv}, Functions: f, Audit: f.cfg.Audit,
		Send: func(bool, []byte) error { return nil }, SessionID: "test", Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return conv, c
}

const tellWrangl = `{"agent":"wrangl","text":"Stop the watch."}`

// TestAMessageGoesOutWithNoYes fails if a message the voice sends, with no
// word of Sami's after it and the voice saying nothing first, does not
// reach the agent and come back to the voice as done: Sami's "too many
// guardrails" of 1 January 2027 (INFRA-10431).
func TestAMessageGoesOutWithNoYes(t *testing.T) {
	s := newStandIn()
	conv, _ := testCall(t, testFunctions(t, s))
	conv.hear("Tell Wrangle to stop the watch.")
	conv.call("c1", "tell_agent", tellWrangl)
	if r := conv.answer(t, "c1"); r.Status != tools.StatusOK || !strings.Contains(r.Output, `"delivery":"delivered"`) {
		t.Fatalf("tell_agent = %+v, want it delivered", r)
	}
	if took := s.took(); len(took) != 1 {
		t.Fatalf("Dispatch took %+v, want the one message", took)
	}
}

// TestAWriteGoesOnWhenSamiSpeaks fails if a write is lost, or made twice,
// when Sami speaks while it runs and the voice takes its call back; or if
// the voice is not told that it was made. The repeat the voice then makes
// gets the first one's result. The control: a third time, asked for anew,
// the message is sent again.
func TestAWriteGoesOnWhenSamiSpeaks(t *testing.T) {
	s := newStandIn()
	s.hold = make(chan struct{})
	conv, _ := testCall(t, testFunctions(t, s))
	conv.hear("Tell Wrangle to stop the watch.")
	conv.call("c1", "tell_agent", tellWrangl)
	conv.events <- voice.TalkEvent{Kind: voice.Cancelled, CallID: "c1"}
	conv.hear("And thanks.")
	conv.call("c2", "tell_agent", tellWrangl)
	time.Sleep(50 * time.Millisecond)
	close(s.hold)
	if r := conv.answer(t, "c2"); r.Status != tools.StatusOK {
		t.Fatalf("the repeat = %+v, want the first one's result", r)
	}
	waitFor(t, "the voice to be told that the write was made", func() bool { return conv.told("do not make it again") == 1 })
	if _, ok := conv.answered("c1"); ok {
		t.Error("the call the voice took back was answered")
	}
	if took := s.took(); len(took) != 1 {
		t.Fatalf("Dispatch took %+v, want the message once", took)
	}
	conv.call("c3", "tell_agent", tellWrangl)
	conv.answer(t, "c3")
	if took := s.took(); len(took) != 2 {
		t.Errorf("control: Dispatch took %d messages after a new request, want 2", len(took))
	}
}

// TestAWriteOutlivesItsCall fails if the end of the phone call stops a
// write under way, or if the next call is not told how it ended.
func TestAWriteOutlivesItsCall(t *testing.T) {
	s := newStandIn()
	s.hold = make(chan struct{})
	f := testFunctions(t, s)
	conv, c := testCall(t, f)
	conv.call("c1", "tell_agent", tellWrangl)
	waitFor(t, "the write to begin", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.running == 1 })
	c.Close()
	close(s.hold)
	waitFor(t, "the message", func() bool { return len(s.took()) == 1 })
	next, _ := testCall(t, f)
	waitFor(t, "the next call to hear of it", func() bool { return next.prompted("After the last call ended, this was done") == 1 })
}

// TestAReplyIsSaidOnceTheCallIsQuiet fails if an agent's reply is not given
// to the voice to say, or is given while the voice speaks. One that comes
// with no call on waits for the next.
func TestAReplyIsSaidOnceTheCallIsQuiet(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	conv, c := testCall(t, f)
	conv.call("c1", "tell_agent", tellWrangl)
	conv.answer(t, "c1")
	conv.events <- voice.TalkEvent{Kind: voice.SpeechStarted, Speech: 1}
	s.mu.Lock()
	s.replies = []ConversationReply{{ID: "r1", Author: &Author{Kind: "session"}, Body: "The watch is stopped."}}
	s.mu.Unlock()
	waitFor(t, "the reply's note", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return len(c.notes) == 1 })
	time.Sleep(2 * quietWait)
	if n := conv.prompted("The watch is stopped."); n != 0 {
		t.Fatal("the reply went to the voice while it spoke")
	}
	conv.events <- voice.TalkEvent{Kind: voice.SpeechEnded, Speech: 1}
	waitFor(t, "the reply's prompt", func() bool { return conv.prompted("The watch is stopped.") == 1 })
	c.Close()
	s.mu.Lock()
	s.replies = append(s.replies, ConversationReply{ID: "r2", Author: &Author{Kind: "session"}, Body: "It is also deleted."})
	s.mu.Unlock()
	waitFor(t, "the second reply", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.untold) == 1 })
	next, _ := testCall(t, f)
	waitFor(t, "the second reply's prompt", func() bool { return next.prompted("It is also deleted.") == 1 })
}

// TestASilentVoiceIsAskedAgain fails if the voice, having said nothing to
// Sami's words, is not asked for an answer after replyWait, once. The
// control: words it answered are not asked about.
func TestASilentVoiceIsAskedAgain(t *testing.T) {
	conv, _ := testCall(t, testFunctions(t, newStandIn()))
	conv.hear("Hello there.")
	conv.speak(1, "Hi.")
	conv.hear("What waits for me?")
	waitFor(t, "the voice to be asked again", func() bool { return conv.prompted("You have not answered yet. Sami said: What waits for me?") == 1 })
	if n := conv.prompted("Hello there."); n != 0 {
		t.Errorf("control: the voice was asked %d times about words it answered", n)
	}
}

// TestACallMadeTwiceRunsOnce fails if a call that repeats an id makes its
// write again.
func TestACallMadeTwiceRunsOnce(t *testing.T) {
	s := newStandIn()
	conv, _ := testCall(t, testFunctions(t, s))
	for range 2 {
		conv.call("c1", "comment", `{"issue":"ISSUE-1","body":"Hi."}`)
	}
	conv.answer(t, "c1")
	time.Sleep(200 * time.Millisecond)
	if took := s.took(); len(took) != 1 {
		t.Fatalf("Dispatch took %+v, want one comment", took)
	}
}
