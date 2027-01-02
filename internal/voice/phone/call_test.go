package phone

import (
	"context"
	"encoding/json"
	"slices"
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
	closed           sync.Once
	// atEnd, when set, runs as the ended call closes the conversation: an
	// event it sends comes after the call took its last.
	atEnd func()
	// sending, when set, runs as an answer is sent, before it arrives.
	sending func(id string)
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
	if c.sending != nil {
		c.sending(id)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.answers[id] = r
	return nil
}
func (c *fakeConv) HoldAudio(bool)                 {}
func (c *fakeConv) Events() <-chan voice.TalkEvent { return c.events }
func (c *fakeConv) Pending() int                   { return 0 }
func (c *fakeConv) Saved() []voice.SeedTurn        { return nil }
func (c *fakeConv) Close() error {
	c.closed.Do(func() {
		if c.atEnd != nil {
			c.atEnd()
		}
		close(c.events)
	})
	return nil
}

func (c *fakeConv) call(id, name, args string) {
	c.events <- voice.TalkEvent{Kind: voice.Call, CallID: id, Call: tools.Call{ID: id, Name: name, Args: json.RawMessage(args)}}
}

func (c *fakeConv) hear(text string) {
	c.events <- voice.TalkEvent{Kind: voice.UserSpeechStarted, At: time.Now()}
	c.events <- voice.TalkEvent{Kind: voice.Heard, Text: text}
}

// speak has the voice say text from start to end, and Sami hear it.
func (c *fakeConv) speak(speech uint64, text string) {
	c.say(speech, text, voice.OutcomeConfirmed)
}

// say has the voice say text, with outcome whether Sami heard it.
func (c *fakeConv) say(speech uint64, text string, outcome voice.Outcome) {
	c.events <- voice.TalkEvent{Kind: voice.Said, Speech: speech, Fragment: text, Text: text}
	c.events <- voice.TalkEvent{Kind: voice.SpeechStarted, Speech: speech}
	c.events <- voice.TalkEvent{Kind: voice.Delivered, Speech: speech, Fragment: text, Outcome: outcome}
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
	return testCallPage(t, f, func(bool, []byte) error { return nil })
}

// testCallPage is testCall with a page that takes its messages with send.
func testCallPage(t *testing.T, f *Functions, send func(text bool, data []byte) error) (*fakeConv, *Call) {
	t.Helper()
	conv := &fakeConv{events: make(chan voice.TalkEvent, 16), answers: map[string]tools.Result{}}
	c, err := StartCall(t.Context(), &CallConfig{Voice: &fakeVoice{conv: conv}, Functions: f, Audit: f.cfg.Audit,
		Send: send, SessionID: "test", Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return conv, c
}

const tellWatch = `{"agent":"watcher","text":"Stop the watch."}`

// TestAMessageGoesOutWithNoYes fails if a message the voice sends, with no
// word of Sami's after it and the voice saying nothing first, does not
// reach the agent and come back to the voice as done (INFRA-10431).
func TestAMessageGoesOutWithNoYes(t *testing.T) {
	s := newStandIn()
	conv, _ := testCall(t, testFunctions(t, s))
	conv.hear("Tell the watcher to stop.")
	conv.call("c1", "tell_agent", tellWatch)
	if r := conv.answer(t, "c1"); r.Status != tools.StatusOK || !strings.Contains(r.Output, `"delivery":"delivered"`) {
		t.Fatalf("tell_agent = %+v, want it delivered", r)
	}
	if took := s.took(); len(took) != 1 {
		t.Fatalf("Dispatch took %+v, want the one message", took)
	}
}

// TestAWriteTakenBackAsItWasAnsweredIsTold fails if the voice is not told
// that a write was made when it took the call back just as it was answered:
// to the voice it was cancelled, and it says so to Sami. The control: a
// write whose answer the voice kept is not told again.
func TestAWriteTakenBackAsItWasAnsweredIsTold(t *testing.T) {
	for _, crossed := range []bool{true, false} {
		conv, c := testCall(t, testFunctions(t, newStandIn()))
		conv.hear("Tell each watcher to stop.")
		conv.call("c1", "tell_agent", tellWatch)
		conv.answer(t, "c1")
		waitFor(t, "the call to end", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.running == 0 })
		want := 0
		if crossed {
			conv.events <- voice.TalkEvent{Kind: voice.Cancelled, CallID: "c1"}
			want = 1
		}
		conv.hear("And thank you.")
		conv.speak(1, "You're welcome.")
		if crossed {
			waitFor(t, "the voice to be asked to go on", func() bool { return conv.prompted("more parts that are not done, do them now") == 1 })
		}
		time.Sleep(2 * quietWait)
		if told, asked := conv.told("do not say that it was cancelled"), conv.prompted("Sami was not told how this ended. tell_agent"); told != want || asked != want {
			t.Errorf("taken back %v: the voice was told %d times and asked %d times, want %d", crossed, told, asked, want)
		}
	}
}

// TestAReadNotGivenDoesNotCount fails if an answer takes the revision of an
// ask from a read that has ended, and whose result the voice does not have
// yet. The control: once it has it, a new answer does.
func TestAReadNotGivenDoesNotCount(t *testing.T) {
	s := newStandIn()
	held, release := make(chan struct{}), make(chan struct{})
	conv, _ := testCallPage(t, testFunctions(t, s), func(text bool, data []byte) error {
		if text && strings.Contains(string(data), `"type":"result","id":"c2"`) {
			close(held)
			<-release
		}
		return nil
	})
	conv.call("c1", "inbox", `{}`)
	conv.answer(t, "c1")
	later := "2026-12-31T10:00:00Z"
	s.mu.Lock()
	s.asks[1].EditedAt = &later
	s.mu.Unlock()
	conv.call("c2", "read_ask", `{"ask":"a2"}`)
	<-held
	const approve = `{"ask":"a2","option":"approve"}`
	conv.call("c3", "answer_ask", approve)
	if r := conv.answer(t, "c3"); r.Status == tools.StatusOK || !strings.Contains(r.Output, "changed since you read it") {
		t.Errorf("answer_ask = %+v, want it refused: the ask changed", r)
	}
	close(release)
	conv.answer(t, "c2")
	time.Sleep(50 * time.Millisecond)
	conv.call("c4", "answer_ask", approve)
	if r := conv.answer(t, "c4"); r.Status != tools.StatusOK {
		t.Errorf("control: answer_ask after the read = %+v, want it done", r)
	}
}

// TestSentIsOfThisConversation fails if sent lists what an earlier call
// sent, also when that call's last write is asked for only as the next call
// is on, or leaves out what the call that this one resumes sent.
func TestSentIsOfThisConversation(t *testing.T) {
	f := testFunctions(t, newStandIn())
	start := func(session string, seed voice.Seed) *Call {
		conv := &fakeConv{events: make(chan voice.TalkEvent, 16), answers: map[string]tools.Result{}}
		c, err := StartCall(t.Context(), &CallConfig{Voice: &fakeVoice{conv: conv}, Functions: f, Audit: f.cfg.Audit, Seed: seed,
			Send: func(bool, []byte) error { return nil }, SessionID: session, Logf: t.Logf})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	comment := func(session string) {
		t.Helper()
		if r := f.Run(t.Context(), &tools.Call{Name: "comment", Args: json.RawMessage(`{"issue":"ISSUE-1","body":"No."}`), SessionID: session}); r.Status != tools.StatusOK {
			t.Fatalf("comment = %+v", r)
		}
	}
	// sentStates' own call has no session: what it reads does not hang on it.
	first := start("one", voice.Seed{})
	comment("one")
	first.Close()
	resumed := start("two", voice.Seed{Turns: []voice.SeedTurn{{Role: "user", Text: "Say no."}}})
	comment("two")
	comment("one")
	if got, want := sentStates(t, f), []string{"comment done", "comment done", "comment done"}; !slices.Equal(got, want) {
		t.Errorf("after a reconnect: sent = %q, want %q", got, want)
	}
	resumed.Close()
	t.Cleanup(start("three", voice.Seed{}).Close)
	comment("two")
	if got := sentStates(t, f); len(got) != 0 {
		t.Errorf("in a new call: sent = %q, want nothing", got)
	}
}

// TestAReadBeingSentDoesNotCount fails if an answer that the voice asked for
// while a read's result was on its way takes the revision of that read, once
// it arrived.
func TestAReadBeingSentDoesNotCount(t *testing.T) {
	s := newStandIn()
	sending, send := make(chan struct{}), make(chan struct{})
	asking, ask := make(chan struct{}), make(chan struct{})
	conv := &fakeConv{events: make(chan voice.TalkEvent, 16), answers: map[string]tools.Result{}, sending: func(id string) {
		if id == "c2" {
			close(sending)
			<-send
		}
	}}
	f := testFunctions(t, s)
	c, err := StartCall(t.Context(), &CallConfig{Voice: &fakeVoice{conv: conv}, Functions: f, Audit: f.cfg.Audit,
		Send: func(bool, []byte) error { return nil }, SessionID: "test", Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	conv.call("c1", "inbox", `{}`)
	conv.answer(t, "c1")
	later := "2026-12-31T10:00:00Z"
	s.mu.Lock()
	s.asks[1].EditedAt = &later
	s.mu.Unlock()
	conv.call("c2", "read_ask", `{"ask":"a2"}`)
	<-sending
	s.mu.Lock()
	s.beforeRead = func(string) { close(asking); <-ask }
	s.mu.Unlock()
	conv.call("c3", "answer_ask", `{"ask":"a2","option":"approve"}`)
	<-asking
	close(send)
	waitFor(t, "the read to be given", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.reads) == 0 })
	close(ask)
	if r := conv.answer(t, "c3"); r.Status == tools.StatusOK || !strings.Contains(r.Output, "changed since you read it") {
		t.Errorf("answer_ask = %+v, want it refused: the ask changed", r)
	}
}

// TestUndoWaitsForTheLastWrite fails if "undo that", said while the last
// write still looks up what it is on, takes back the write before it.
func TestUndoWaitsForTheLastWrite(t *testing.T) {
	s := newStandIn()
	conv, _ := testCall(t, testFunctions(t, s))
	conv.call("c0", "inbox", `{}`)
	conv.answer(t, "c0")
	conv.call("c1", "comment", `{"issue":"ISSUE-1","body":"Keep this."}`)
	conv.answer(t, "c1")
	release := make(chan struct{})
	s.mu.Lock()
	s.beforeRead = func(string) { <-release }
	s.mu.Unlock()
	conv.call("c2", "answer_ask", `{"ask":"a1","option":"1"}`)
	conv.call("c3", "undo", `{}`)
	if r := conv.answer(t, "c3"); r.Status != tools.StatusRefused || !strings.Contains(r.Output, "still being made") {
		t.Errorf("undo = %+v, want it to wait for the answer", r)
	}
	close(release)
	conv.answer(t, "c2")
	if took := s.took(); len(took) != 2 || took[1].Method == "DELETE" {
		t.Errorf("Dispatch took %+v, want the comment and the answer", took)
	}
}

// TestUndoLeavesOutReads fails if undo takes a read of Dispatch's API for
// the last write.
func TestUndoLeavesOutReads(t *testing.T) {
	s := newStandIn()
	conv, _ := testCall(t, testFunctions(t, s))
	conv.call("c1", "comment", `{"issue":"ISSUE-1","body":"No."}`)
	conv.answer(t, "c1")
	release := make(chan struct{})
	s.mu.Lock()
	s.beforeRead = func(string) { <-release }
	s.mu.Unlock()
	conv.call("c2", "dispatch_api", `{"method":"get","path":"/api/v1/people"}`)
	conv.call("c3", "undo", `{}`)
	if r := conv.answer(t, "c3"); r.Status != tools.StatusOK {
		t.Errorf("undo = %+v, want the comment taken back", r)
	}
	close(release)
}

// tellWatchAgain is tellWatch with its arguments in another order.
const tellWatchAgain = `{"text": "Stop the watch.", "agent": "watcher"}`

// TestAWriteGoesOnWhenSamiSpeaks fails if a write is lost when Sami speaks
// while it runs and the voice takes its call back, or if the voice is not
// told that it was made, or is not asked to say so.
func TestAWriteGoesOnWhenSamiSpeaks(t *testing.T) {
	s := newStandIn()
	s.hold = make(chan struct{})
	conv, _ := testCall(t, testFunctions(t, s))
	conv.hear("Tell the watcher to stop.")
	conv.call("c1", "tell_agent", tellWatch)
	conv.events <- voice.TalkEvent{Kind: voice.Cancelled, CallID: "c1"}
	conv.hear("And thanks.")
	close(s.hold)
	waitFor(t, "the voice to be told that the write was made", func() bool { return conv.told("do not say that it was cancelled") == 1 })
	conv.speak(1, "You're welcome.")
	waitFor(t, "the voice to be asked to say so", func() bool { return conv.prompted("Sami was not told how this ended. tell_agent") == 1 })
	if _, ok := conv.answered("c1"); ok {
		t.Error("the call the voice took back was answered")
	}
	if took := s.took(); len(took) != 1 {
		t.Fatalf("Dispatch took %+v, want the message once", took)
	}
}

// TestTheRepeatOfAWriteTakenBackIsNotMade fails if the write the voice took
// back is made twice when the voice asks for it again on the words that
// interrupted it. The control: on later words it is a new order, and is
// made.
func TestTheRepeatOfAWriteTakenBackIsNotMade(t *testing.T) {
	for _, later := range []bool{false, true} {
		s := newStandIn()
		s.hold = make(chan struct{})
		conv, _ := testCall(t, testFunctions(t, s))
		conv.hear("Tell the watcher to stop.")
		conv.call("c1", "tell_agent", tellWatch)
		conv.events <- voice.TalkEvent{Kind: voice.Cancelled, CallID: "c1"}
		conv.hear("And thanks.")
		want := 1
		if later {
			conv.hear("Tell the watcher the same once more.")
			want = 2
		}
		conv.call("c2", "tell_agent", tellWatchAgain)
		time.Sleep(50 * time.Millisecond)
		close(s.hold)
		if r := conv.answer(t, "c2"); r.Status != tools.StatusOK {
			t.Fatalf("the second call = %+v, want it done", r)
		}
		waitFor(t, "the writes", func() bool { return len(s.took()) >= want })
		if took := s.took(); len(took) != want {
			t.Errorf("later words %v: Dispatch took %d messages, want %d", later, len(took), want)
		}
	}
}

// TestAWriteOutlivesItsCall fails if the end of the phone call stops a
// write under way, or one the voice had asked for and the call had not
// begun; or if the next call is not told how the first ended.
func TestAWriteOutlivesItsCall(t *testing.T) {
	s := newStandIn()
	s.hold = make(chan struct{})
	f := testFunctions(t, s)
	conv, c := testCall(t, f)
	conv.call("c1", "tell_agent", tellWatch)
	waitFor(t, "the write to begin", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.running == 1 })
	// The voice asks for the comment as the ended call closes the
	// conversation, after the call took its last event. It comes through
	// atEnd, in the goroutine that closes the events, as a real
	// conversation sends them: a send from here could meet the close.
	conv.atEnd = func() { conv.call("c2", "comment", `{"issue":"ISSUE-1","body":"Hi."}`) }
	c.Close()
	close(s.hold)
	waitFor(t, "the message and the comment", func() bool { return len(s.took()) == 2 })
	next, _ := testCall(t, f)
	waitFor(t, "the next call to hear of it", func() bool { return next.prompted("Sami was not told how this ended. tell_agent") == 1 })
}

// TestAWriteTakenBackAsTheCallEndsIsMadeOnce fails if a write the voice
// took back and asked for again, all after the call ended, is made twice.
// The control: on later words it is a new order, and is made.
func TestAWriteTakenBackAsTheCallEndsIsMadeOnce(t *testing.T) {
	for _, later := range []bool{false, true} {
		s := newStandIn()
		f := testFunctions(t, s)
		conv, c := testCall(t, f)
		want := 1
		if later {
			want = 2
		}
		conv.atEnd = func() {
			const comment = `{"issue":"ISSUE-1","body":"Hi."}`
			conv.call("c1", "comment", comment)
			conv.events <- voice.TalkEvent{Kind: voice.Cancelled, CallID: "c1"}
			conv.hear("And thanks.")
			if later {
				conv.hear("Write the same once more.")
			}
			conv.call("c2", "comment", comment)
		}
		c.Close()
		f.Close()
		if took := s.took(); len(took) != want {
			t.Errorf("later words %v: Dispatch took %d comments, want %d", later, len(took), want)
		}
	}
}

// TestCloseWaitsForAWriteTakenLate fails if the Functions' Close returns
// while a write the voice had asked for as the call ended is not yet made,
// as the process then ends without it.
func TestCloseWaitsForAWriteTakenLate(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	stalled, release := make(chan struct{}), make(chan struct{})
	conv, c := testCallPage(t, f, func(text bool, data []byte) error {
		if text && strings.Contains(string(data), `"type":"call"`) {
			close(stalled)
			<-release
		}
		return nil
	})
	conv.atEnd = func() { conv.call("c1", "comment", `{"issue":"ISSUE-1","body":"Hi."}`) }
	c.Close()
	<-stalled
	closed := make(chan struct{})
	go func() { f.Close(); close(closed) }()
	select {
	case <-closed:
		t.Error("Close returned with the write not made")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	<-closed
	if took := s.took(); len(took) != 1 {
		t.Errorf("Dispatch took %+v, want the comment", took)
	}
}

// TestOtherWordsDoNotTellAReply fails if an agent's reply that the voice was
// given to say is lost when Sami heard other words of the voice, and the
// call ends. The control: one whose words Sami heard is not said again.
func TestOtherWordsDoNotTellAReply(t *testing.T) {
	for said, again := range map[string]bool{"Let me check.": true, "Watch says that the build is stopped.": false} {
		f := testFunctions(t, newStandIn())
		conv, c := testCall(t, f)
		f.note(&Note{Kind: "agent_reply", Title: "WATCH", Text: "The build is stopped."})
		waitFor(t, "the reply's prompt", func() bool { return conv.prompted("The build is stopped.") == 1 })
		conv.speak(1, said)
		waitFor(t, "the words' delivery", func() bool {
			c.mu.Lock()
			defer c.mu.Unlock()
			_, awaitingDelivery := c.fragments[said]
			return !c.speaking && len(c.recent) == 1 && !awaitingDelivery
		})
		c.Close()
		f.mu.Lock()
		untold := len(f.untold)
		f.mu.Unlock()
		if (untold == 1) != again {
			t.Errorf("after %q the reply waits for the next call: %v, want %v", said, untold == 1, again)
		}
	}
}

// TestAReplyIsAskedForUntilItIsSaid fails if an agent's reply is lost when
// the voice, asked to say it, says something else to the end and the call
// goes on, or if the voice is asked without end. The control: one that it
// said is not asked for again.
func TestAReplyIsAskedForUntilItIsSaid(t *testing.T) {
	for said, want := range map[string]int{"Let me check.": maxTries, "Watch says that the build is stopped.": 1} {
		f := testFunctions(t, newStandIn())
		conv, _ := testCall(t, f)
		f.note(&Note{Kind: "agent_reply", Title: "WATCH", Text: "The build is stopped."})
		for i := range want {
			waitFor(t, "the reply's prompt", func() bool { return conv.prompted("The build is stopped.") == i+1 })
			conv.speak(uint64(i+1), said)
		}
		time.Sleep(3 * quietWait)
		if n := conv.prompted("The build is stopped."); n != want {
			t.Errorf("after %q the voice was asked %d times, want %d", said, n, want)
		}
	}
}

// TestEarlierWordsDoNotTellAReply fails if words the voice said before it
// was asked to say an agent's reply count as the reply, because they hold
// some of its words.
func TestEarlierWordsDoNotTellAReply(t *testing.T) {
	f := testFunctions(t, newStandIn())
	conv, c := testCall(t, f)
	const said, reply = "The build and the tests are running.", "The build and the tests failed."
	conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: 1, Fragment: "f1", Text: said}
	conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: 1, Fragment: "f2", Text: said}
	conv.events <- voice.TalkEvent{Kind: voice.SpeechStarted, Speech: 1}
	waitFor(t, "the voice to speak", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.speaking })
	f.note(&Note{Kind: "agent_reply", Title: "BUILD", Text: reply})
	conv.events <- voice.TalkEvent{Kind: voice.Delivered, Speech: 1, Fragment: "f1", Outcome: voice.OutcomeConfirmed}
	conv.events <- voice.TalkEvent{Kind: voice.SpeechEnded, Speech: 1}
	waitFor(t, "the reply's prompt", func() bool { return conv.prompted(reply) == 1 })
	conv.events <- voice.TalkEvent{Kind: voice.Delivered, Speech: 1, Fragment: "f2", Outcome: voice.OutcomeConfirmed}
	waitFor(t, "the words' delivery", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return len(c.fragments) == 0 })
	c.Close()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.untold) != 1 {
		t.Errorf("%d replies wait for the next call, want the one Sami did not hear", len(f.untold))
	}
}

// TestAReplySamiDidNotHearIsSaidAgain fails if an agent's reply is lost
// when Sami speaks over the first of it, or when the call ends before the
// voice says it. The control: one Sami heard is not said again.
func TestAReplySamiDidNotHearIsSaidAgain(t *testing.T) {
	f := testFunctions(t, newStandIn())
	conv, c := testCall(t, f)
	const reply = "The watch is stopped."
	f.note(&Note{Kind: "agent_reply", Title: "WATCH", Text: reply})
	waitFor(t, "the reply's prompt", func() bool { return conv.prompted(reply) == 1 })
	conv.say(1, "The watch", voice.OutcomeUnknown)
	conv.hear("Hold on.")
	conv.speak(2, "Yes?")
	waitFor(t, "the reply's second prompt", func() bool { return conv.prompted(reply) == 2 })
	c.Close()
	next, _ := testCall(t, f)
	waitFor(t, "the reply's prompt in the next call", func() bool { return next.prompted(reply) == 1 })
	next.speak(1, "The watch is stopped.")
	time.Sleep(3 * quietWait)
	if n := next.prompted(reply); n != 1 {
		t.Errorf("control: the voice was asked %d times to say a reply that Sami heard, want 1", n)
	}
}

// TestAReplyIsSaidOnceTheCallIsQuiet fails if an agent's reply is not given
// to the voice to say, or is given while the voice speaks. One that comes
// with no call on waits for the next.
func TestAReplyIsSaidOnceTheCallIsQuiet(t *testing.T) {
	s := newStandIn()
	f := testFunctions(t, s)
	conv, c := testCall(t, f)
	conv.call("c1", "tell_agent", tellWatch)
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
