package voice_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent/dgagenttest"
	"github.com/sjawhar/ghost-wispr/internal/voice/gptlive/gptlivetest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// These tests are of the room's notice when the voice let the room's answer
// to a filing's question pass, over each engine's real session and its fake
// server, on the real function set.

const (
	engineQuestion = "Do you mean the GARDEN project?"
	engineNotice   = "Nothing was filed. If you still want this issue, say the project's key: GARDEN."
	gateArgs       = `{"project":"GARDEN","title":"The gate sticks"}`
	// pastTheEcho is longer than the time after Wispr's words in which words
	// that are mostly Wispr's count as its own heard back: the rig's words
	// are said up to a second before their result.
	pastTheEcho = 3 * time.Second
)

// withNotice is conv with session's way to speak the loop's notice
// (voice.Sayer, voice.Instructs), which conv's wrappers hide.
func withNotice(conv, session voice.Conversation) voice.Conversation {
	switch s := session.(type) {
	case voice.Sayer:
		return sayingConversation{conv, s}
	case voice.Instructs:
		return instructingConversation{conv, s}
	}
	return conv
}

type (
	sayingConversation struct {
		voice.Conversation
		sayer voice.Sayer
	}
	instructingConversation struct {
		voice.Conversation
		instructs voice.Instructs
	}
)

func (c sayingConversation) Say(ctx context.Context, text string) error {
	return c.sayer.Say(ctx, text)
}

func (c instructingConversation) Instruct(ctx context.Context, text string) error {
	return c.instructs.Instruct(ctx, text)
}

// noticeWriter files each issue, and counts them.
type noticeWriter struct {
	tools.Writer
	mu    sync.Mutex
	filed int
}

//nolint:gocritic // hugeParam: tools.Writer passes the issue by value.
func (w *noticeWriter) CreateIssue(context.Context, dispatch.NewIssue) (dispatch.Created, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.filed++
	return dispatch.Created{Key: "TEST-9", Link: "dispatch://TEST-9"}, nil
}

func (w *noticeWriter) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.filed
}

// noticeStore takes every row of an act.
type noticeStore struct{ tools.Store }

func (noticeStore) AddVoiceItem(storage.VoiceItem) (int64, bool, error) { return 1, true, nil }
func (noticeStore) SetVoiceItem(int64, *storage.VoiceItemUpdate) error  { return nil }

// noticeSet is the real function set over writer, whose review finds the
// room named GARDEN once it said "spot on" or the key after the question, and
// is unsure before it.
func noticeSet(writer *noticeWriter) *tools.Set {
	review := func(_ context.Context, q *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
		asked := false
		for _, s := range q.Conversation {
			words := strings.ToLower(s.Words)
			switch {
			case s.Speaker == "assistant" && s.Words == engineQuestion:
				asked = true
			case asked && s.Speaker == "room" && (strings.Contains(words, "spot on") || strings.Contains(words, "garden")):
				return tools.ProjectNamed, nil
			}
		}
		return tools.ProjectUnsure, nil
	}
	return tools.New(&tools.Config{Writer: writer, Store: noticeStore{}, RequestStands: func(context.Context, *tools.ProjectQuestion) (tools.StandsVerdict, error) { return tools.Stands, nil }, NamesProject: review,
		ProjectKeys: func() []string { return []string{"GARDEN", "KITCHEN"} }})
}

// response is call id's FunctionCallResponse content; "" while none came.
func (c *dgConn) response(id string) string {
	for _, f := range c.got(dgagenttest.FunctionCallResponse) {
		var r dgagenttest.Response
		if json.Unmarshal(f.Raw, &r) == nil && r.ID == id {
			return r.Content
		}
	}
	return ""
}

// injected is the message and behavior of every InjectAgentMessage so far.
func (c *dgConn) injected() [][2]string {
	var out [][2]string
	for _, f := range c.got(dgagenttest.InjectAgentMessage) {
		var m struct{ Message, Behavior string }
		_ = json.Unmarshal(f.Raw, &m)
		out = append(out, [2]string{m.Message, m.Behavior})
	}
	return out
}

// untilQuietHas moves the rig's clock past the exchange's quiet, then a
// second at a time, until cond holds: the voice's work ends on the wall
// clock. Each step waits for cond a while first, so that the clock does not
// run past the loop's wait for an engine's reply to what it sent. The
// loop's sounds play on the wall clock too, and no notice is said over one,
// so it first waits for them to end.
func untilQuietHas(t *testing.T, l *voice.Loop, advance func(time.Duration), what string, cond func() bool) {
	t.Helper()
	voice.WaitSounds(t, l)
	advance(voice.ExchangeQuietWait)
	for range 15 {
		for wait := time.Now().Add(200 * time.Millisecond); time.Now().Before(wait); time.Sleep(5 * time.Millisecond) {
			if cond() {
				return
			}
		}
		advance(time.Second)
	}
	waitUntil(t, what, cond)
}

// answerAs has GPT-Live say text as the answer of delegation's response, and
// returns once the loop handled the speech's end and the delegation ended.
// The response completes while the speech's quiet tail plays, so that the
// speech is the response's own: else the delegation waits for ever.
func (c *liveConn) answerAs(t *testing.T, delegation, text string) {
	t.Helper()
	n := c.obs.count(voice.SpeechEnded)
	c.timedText(text, 0)
	c.QueueAudio(tone(100 * time.Millisecond))
	c.WaitSent(t)
	c.ResponseCompleted(delegation)
	waitUntil(t, "the loop to handle the end of GPT-Live's "+text, func() bool { return c.obs.count(voice.SpeechEnded) > n })
	waitUntil(t, "the delegation to end", func() bool { return c.obs.Pending() == 0 })
}

// TestTheNoticeOnDeepgram fails if, on Deepgram's session, the room's answer
// to the question that the voice let pass does not get the notice as
// InjectAgentMessage with the words as written and the default behavior; or
// if after it the key does not file the issue once; or if the filing, which
// the model answers with no words, is not said so too: the call's answer
// then stays pending on the session. A refusal is tried once more at the
// next quiet, with no sound; after the second the error sound plays once,
// and nothing more is tried.
func TestTheNoticeOnDeepgram(t *testing.T) {
	voice.RunParallel(t)
	for _, tc := range []struct {
		name    string
		refused bool
	}{{"said", false}, {"refused twice", true}} {
		t.Run(tc.name, func(t *testing.T) {
			writer := &noticeWriter{}
			r := newDGRig(t, func(r *dgRig) { r.functions = noticeSet(writer) })
			c := r.wake("the garden gate sticks. Please file an issue.")
			c.FunctionCallRequest(dgagenttest.Call{ID: "c1", Name: "file_issue", Arguments: gateArgs, ClientSide: true})
			waitUntil(t, "the question", func() bool { return strings.Contains(c.response("c1"), engineQuestion) })
			c.answer(t, engineQuestion)
			r.hear("Spot on.")
			untilQuietHas(t, r.l, r.clock.Advance, "the notice", func() bool { return len(c.injected()) > 0 })
			if got := c.injected(); !slices.Equal(got, [][2]string{{engineNotice, "default"}}) {
				t.Fatalf("injected %q; want the notice once, default behavior", got)
			}
			if tc.refused {
				c.InjectionRefused()
				untilQuietHas(t, r.l, r.clock.Advance, "the second try", func() bool { return len(c.injected()) > 1 })
				voice.WaitSounds(t, r.l)
				if slices.Contains(r.timing(), "error_sound") {
					t.Fatal("the first refusal played the error sound")
				}
				c.InjectionRefused()
				waitUntil(t, "the error sound", func() bool { return slices.Contains(r.timing(), "error_sound") })
				voice.WaitSounds(t, r.l)
				r.clock.Advance(voice.ExchangeQuietWait)
				sounds := 0
				for _, e := range r.timing() {
					if e == "error_sound" {
						sounds++
					}
				}
				if n := len(c.injected()); n != 2 || sounds != 1 {
					t.Fatalf("%d tries, %d error sounds; want two tries, one sound", n, sounds)
				}
				return
			}
			c.answer(t, engineNotice)
			r.clock.Advance(pastTheEcho)
			r.hear("Garden.")
			c.FunctionCallRequest(dgagenttest.Call{ID: "c2", Name: "file_issue", Arguments: gateArgs, ClientSide: true})
			waitUntil(t, "the filing's answer", func() bool { return c.response("c2") != "" })
			if n := writer.count(); n != 1 || !strings.Contains(c.response("c2"), "TEST-9") {
				t.Fatalf("the key after the notice: %s, %d filed; want it filed once", c.response("c2"), n)
			}
			if slices.Contains(r.timing(), "error_sound") {
				t.Error("the error sound played beside the notice")
			}
			untilQuietHas(t, r.l, r.clock.Advance, "the filing's notice", func() bool { return len(c.injected()) > 1 })
			if got := c.injected(); !slices.Equal(got, [][2]string{{engineNotice, "default"}, {"Filed as TEST-9.", "default"}}) {
				t.Fatalf("injected %q; want the filing said after the notice, default behavior", got)
			}
		})
	}
}

// TestTheNoticeOnGPTLive fails if, on GPT-Live's session, the room's answer
// to the question that the voice let pass does not get the error sound and
// session.instructions.append, with a null delegation_id, to read the notice
// exactly; or if after it the key does not file the issue once; or if the
// filing, whose delegation then speaks no words and stays pending, is not
// told to the model to say, with no second sound.
func TestTheNoticeOnGPTLive(t *testing.T) {
	voice.RunParallel(t)
	writer := &noticeWriter{}
	r := newLiveRig(t, func(r *liveRig) { r.actTools = noticeSet(writer) })
	c := r.wake("the garden gate sticks. Please file an issue.")
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the loop's lines %q; %d delegations pending", r.timing(), c.obs.Pending())
		}
	})
	c.DelegationCreated("d1", "r1")
	c.FunctionCall("d1", "c1", "file_issue", json.RawMessage(gateArgs))
	c.waitFor(t, "the question", gptlivetest.ResponseItemCreate, 1)
	if out := c.got(gptlivetest.ResponseItemCreate)[0].Item.Output; !strings.Contains(out, engineQuestion) {
		t.Fatalf("the first call: %s; want the question", out)
	}
	c.ResponseCompleted("d1")
	c.waitFor(t, "the response continued once the call had its output", gptlivetest.ResponseCreate, 1)
	c.ResponseCreated("d1", "r2")
	c.answerAs(t, "d1", engineQuestion)
	r.hear("Spot on.")
	untilQuietHas(t, r.l, r.clock.Advance, "the notice's instruction", func() bool { return len(c.got(gptlivetest.SessionInstructions)) > 0 })
	told := c.got(gptlivetest.SessionInstructions)
	if len(told) != 1 || told[0].DelegationID != nil || !strings.Contains(told[0].Content, "<say>"+engineNotice+"</say>") {
		t.Fatalf("instructions %+v; want one, null delegation, to read the notice exactly", told)
	}
	waitUntil(t, "the error sound", func() bool { return r.count("error_sound") == 1 })
	c.answer(t, engineNotice)
	r.clock.Advance(pastTheEcho)
	r.hear("Garden.")
	c.DelegationCreated("d2", "r3")
	c.FunctionCall("d2", "c2", "file_issue", json.RawMessage(gateArgs))
	c.waitFor(t, "the filing's output", gptlivetest.ResponseItemCreate, 2)
	if out, n := c.got(gptlivetest.ResponseItemCreate)[1].Item.Output, writer.count(); n != 1 || !strings.Contains(out, "TEST-9") {
		t.Fatalf("the key after the notice: %s, %d filed; want it filed once", out, n)
	}
	c.ResponseCompleted("d2")
	c.waitFor(t, "the response continued once the filing had its output", gptlivetest.ResponseCreate, 2)
	untilQuietHas(t, r.l, r.clock.Advance, "the filing's instruction", func() bool { return len(c.got(gptlivetest.SessionInstructions)) > 1 })
	if told := c.got(gptlivetest.SessionInstructions); len(told) != 2 || !strings.Contains(told[1].Content, "<say>Filed as TEST-9.</say>") {
		t.Fatalf("instructions %+v; want the filing to read exactly after the notice", told)
	}
	voice.WaitSounds(t, r.l)
	if n := r.count("error_sound"); n != 1 {
		t.Errorf("%d error sounds; want the notice's one only", n)
	}
}

// TestTheKeysSentenceAfterAQuestionWithNoWords fails if, on each engine's
// real session, a question result that the voice's model answers with no
// words, which stays pending on the session, does not get the key's
// sentence: Deepgram says it as written, and GPT-Live's model is told to.
// On Deepgram a refusal is tried once more, and after the second the error
// sound plays once.
func TestTheKeysSentenceAfterAQuestionWithNoWords(t *testing.T) {
	voice.RunParallel(t)
	t.Run("Deepgram", func(t *testing.T) {
		r := newDGRig(t, func(r *dgRig) { r.functions = noticeSet(&noticeWriter{}) })
		c := r.wake("the garden gate sticks. Please file an issue.")
		c.FunctionCallRequest(dgagenttest.Call{ID: "c1", Name: "file_issue", Arguments: gateArgs, ClientSide: true})
		waitUntil(t, "the question", func() bool { return strings.Contains(c.response("c1"), engineQuestion) })
		untilQuietHas(t, r.l, r.clock.Advance, "the key's sentence", func() bool { return len(c.injected()) > 0 })
		if got := c.injected(); !slices.Equal(got, [][2]string{{engineNotice, "default"}}) {
			t.Fatalf("injected %q; want the key's sentence once", got)
		}
		c.InjectionRefused()
		untilQuietHas(t, r.l, r.clock.Advance, "the second try", func() bool { return len(c.injected()) > 1 })
		c.InjectionRefused()
		waitUntil(t, "the error sound", func() bool { return slices.Contains(r.timing(), "error_sound") })
		voice.WaitSounds(t, r.l)
		sounds := 0
		for _, e := range r.timing() {
			if e == "error_sound" {
				sounds++
			}
		}
		if n := len(c.injected()); n != 2 || sounds != 1 {
			t.Fatalf("%d tries, %d error sounds; want two tries, one sound", n, sounds)
		}
	})
	t.Run("GPT-Live", func(t *testing.T) {
		r := newLiveRig(t, func(r *liveRig) { r.actTools = noticeSet(&noticeWriter{}) })
		c := r.wake("the garden gate sticks. Please file an issue.")
		c.DelegationCreated("d1", "r1")
		c.FunctionCall("d1", "c1", "file_issue", json.RawMessage(gateArgs))
		c.waitFor(t, "the question", gptlivetest.ResponseItemCreate, 1)
		c.ResponseCompleted("d1")
		c.waitFor(t, "the response continued once the call had its output", gptlivetest.ResponseCreate, 1)
		untilQuietHas(t, r.l, r.clock.Advance, "the key's instruction", func() bool { return len(c.got(gptlivetest.SessionInstructions)) > 0 })
		if told := c.got(gptlivetest.SessionInstructions); len(told) != 1 || !strings.Contains(told[0].Content, "<say>"+engineNotice+"</say>") {
			t.Fatalf("instructions %+v; want the key's sentence to read exactly", told)
		}
		waitUntil(t, "the error sound", func() bool { return r.count("error_sound") == 1 })
	})
}

// heldReads is the real function set over writer, whose review finds the
// room named GARDEN at once; its transcript calls wait for gate, if set, and
// then give a fixed answer, and its file_issue calls wait for filings, if
// set.
type heldReads struct {
	*tools.Set
	gate, filings chan struct{}
}

func newHeldReads(writer *noticeWriter, gate, filings chan struct{}) heldReads {
	named := func(context.Context, *tools.ProjectQuestion) (tools.ProjectVerdict, error) {
		return tools.ProjectNamed, nil
	}
	return heldReads{tools.New(&tools.Config{Writer: writer, Store: noticeStore{}, RequestStands: func(context.Context, *tools.ProjectQuestion) (tools.StandsVerdict, error) { return tools.Stands, nil }, NamesProject: named,
		ProjectKeys: func() []string { return []string{"GARDEN", "KITCHEN"} }}), gate, filings}
}

//nolint:gocritic // hugeParam: Tools.Run's contract passes the call by value.
func (h heldReads) Run(ctx context.Context, call tools.Call) tools.Result {
	if call.Name == "file_issue" && h.filings != nil {
		select {
		case <-h.filings:
		case <-ctx.Done():
			return tools.Result{Status: tools.StatusCancelled}
		}
	}
	if call.Name != "transcript" {
		return h.Set.Run(ctx, call)
	}
	if h.gate != nil {
		select {
		case <-h.gate:
		case <-ctx.Done():
			return tools.Result{Status: tools.StatusCancelled}
		}
	}
	return tools.Result{Output: `{"lines":[]}`}
}

// TestAnExchangeWithOnlyPendingWorkEndsAtTheMinute fails if, on GPT-Live's
// session, an exchange whose voice has a delegation pending and made no call
// does not end at the minute after the last speech, as with no notice: the
// wait past the minute is for a call's answer only.
func TestAnExchangeWithOnlyPendingWorkEndsAtTheMinute(t *testing.T) {
	voice.RunParallel(t)
	r := newLiveRig(t, func(r *liveRig) { r.actTools = noticeSet(&noticeWriter{}) })
	c := r.wake("what did we say about the gate?")
	c.DelegationCreated("d1", "r1")
	stepClock(t, r.l, r.clock.Advance, 58*time.Second)
	if slices.Contains(r.timing(), "exchange_end") {
		t.Fatal("the exchange ended before the minute while its voice worked")
	}
	stepClock(t, r.l, r.clock.Advance, 3*time.Second)
	if !slices.Contains(r.timing(), "exchange_end") {
		t.Fatal("the exchange went on past the minute with no call; want it to end there")
	}
	if told := c.got(gptlivetest.SessionInstructions); len(told) != 0 {
		t.Fatalf("instructions %+v with nothing owed; want none", told)
	}
}

// stepClock moves the rig's clock d ahead a second at a time, and gives the
// loop a moment to run what each second starts.
func stepClock(t *testing.T, l *voice.Loop, advance func(time.Duration), d time.Duration) {
	t.Helper()
	voice.WaitSounds(t, l)
	for ; d > 0; d -= time.Second {
		advance(min(d, time.Second))
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
}

// TestAFilingWithNoWordsIsSaidOnlyAfterTheVoicesSilence fails if, on
// Deepgram's session, the loop says that an issue is filed while the voice
// can still answer it: before 15 s after the filing's answer, while another
// call of the exchange runs, or before 15 s after that call's answer; or if
// it does not say it 15 s after the last answer with no words, also after an
// earlier ask found nothing owed, and after a call that ran when those 15 s
// ended was withdrawn with no answer; or if, with nothing owed, the exchange
// does not wait on its voice up to the minute, as it would with no notice. A
// refused try is tried again 10 s later, as at a quiet end, with no sound. A
// result that comes close to the minute's end gets its 15 s too, past the
// minute, and the exchange goes on after the notice; while a call still runs
// at the minute's end, the exchange ends there, and calls again and again
// with no words hold it at most 15 s past the minute.
func TestAFilingWithNoWordsIsSaidOnlyAfterTheVoicesSilence(t *testing.T) {
	voice.RunParallel(t)
	const filed = "Filed as TEST-9."
	fileGate := func(t *testing.T, c *dgConn, id string) {
		t.Helper()
		c.FunctionCallRequest(dgagenttest.Call{ID: id, Name: "file_issue", Arguments: gateArgs, ClientSide: true})
		waitUntil(t, "the filing's answer", func() bool { return strings.Contains(c.response(id), "TEST-9") })
	}
	read := func(t *testing.T, c *dgConn, id string) {
		t.Helper()
		c.FunctionCallRequest(dgagenttest.Call{ID: id, Name: "transcript", Arguments: `{}`, ClientSide: true})
	}
	ended := func(r *dgRig) bool { return slices.Contains(r.timing(), "exchange_end") }
	t.Run("the voice answers after 12 s", func(t *testing.T) {
		r := newDGRig(t, func(r *dgRig) { r.functions = newHeldReads(&noticeWriter{}, nil, nil) })
		c := r.wake("the garden gate sticks. Please file it in garden.")
		fileGate(t, c, "c1")
		stepClock(t, r.l, r.clock.Advance, 12*time.Second)
		if got := c.injected(); len(got) != 0 {
			t.Fatalf("injected %q 12 s after the answer; want nothing yet", got)
		}
		c.answer(t, filed)
		untilQuietHas(t, r.l, r.clock.Advance, "the exchange's end", func() bool { return ended(r) })
		if got := c.injected(); len(got) != 0 {
			t.Fatalf("injected %q after the voice said the key; want nothing", got)
		}
	})
	t.Run("a call runs at 15 s", func(t *testing.T) {
		gate := make(chan struct{})
		r := newDGRig(t, func(r *dgRig) { r.functions = newHeldReads(&noticeWriter{}, gate, nil) })
		c := r.wake("the garden gate sticks. Please file it in garden.")
		fileGate(t, c, "c1")
		read(t, c, "c2")
		stepClock(t, r.l, r.clock.Advance, 20*time.Second)
		if got := c.injected(); len(got) != 0 {
			t.Fatalf("injected %q while a call ran; want nothing", got)
		}
		close(gate)
		waitUntil(t, "the read's answer", func() bool { return c.response("c2") != "" })
		stepClock(t, r.l, r.clock.Advance, 10*time.Second)
		if got := c.injected(); len(got) != 0 {
			t.Fatalf("injected %q 10 s after the read's answer; want nothing yet", got)
		}
		untilQuietHas(t, r.l, r.clock.Advance, "the filing's notice", func() bool { return len(c.injected()) > 0 })
		if got := c.injected(); !slices.Equal(got, [][2]string{{filed, "default"}}) {
			t.Fatalf("injected %q; want the filing once", got)
		}
	})
	t.Run("a call withdrawn after 15 s", func(t *testing.T) {
		gate := make(chan struct{})
		t.Cleanup(func() { close(gate) })
		r := newDGRig(t, func(r *dgRig) { r.functions = newHeldReads(&noticeWriter{}, gate, nil) })
		c := r.wake("the garden gate sticks. Please file it in garden.")
		fileGate(t, c, "c1")
		read(t, c, "c2")
		stepClock(t, r.l, r.clock.Advance, 20*time.Second)
		if got := c.injected(); len(got) != 0 {
			t.Fatalf("injected %q while a call ran; want nothing", got)
		}
		c.FunctionCallCancelled("c2")
		for i := 0; i < 10 && len(c.injected()) == 0; i++ {
			stepClock(t, r.l, r.clock.Advance, time.Second)
		}
		if got := c.injected(); !slices.Equal(got, [][2]string{{filed, "default"}}) {
			t.Fatalf("injected %q 10 s after the call was withdrawn; want the filing once", got)
		}
	})
	t.Run("nothing owed, then a filing", func(t *testing.T) {
		r := newDGRig(t, func(r *dgRig) { r.functions = newHeldReads(&noticeWriter{}, nil, nil) })
		c := r.wake("the garden gate sticks. Please file it in garden.")
		read(t, c, "c1")
		waitUntil(t, "the read's answer", func() bool { return c.response("c1") != "" })
		stepClock(t, r.l, r.clock.Advance, 20*time.Second)
		if got := c.injected(); len(got) != 0 || ended(r) {
			t.Fatalf("injected %q, ended %v with nothing owed; want nothing, and the exchange open", got, ended(r))
		}
		fileGate(t, c, "c2")
		untilQuietHas(t, r.l, r.clock.Advance, "the filing's notice", func() bool { return len(c.injected()) > 0 })
		if got := c.injected(); !slices.Equal(got, [][2]string{{filed, "default"}}) {
			t.Fatalf("injected %q; want the filing once", got)
		}
	})
	t.Run("refused once", func(t *testing.T) {
		r := newDGRig(t, func(r *dgRig) { r.functions = newHeldReads(&noticeWriter{}, nil, nil) })
		c := r.wake("the garden gate sticks. Please file it in garden.")
		fileGate(t, c, "c1")
		untilQuietHas(t, r.l, r.clock.Advance, "the filing's notice", func() bool { return len(c.injected()) > 0 })
		c.InjectionRefused()
		stepClock(t, r.l, r.clock.Advance, 8*time.Second)
		if got := c.injected(); len(got) != 1 {
			t.Fatalf("injected %q 8 s after the refusal; want the first try only", got)
		}
		untilQuietHas(t, r.l, r.clock.Advance, "the second try", func() bool { return len(c.injected()) > 1 })
		if got := c.injected(); !slices.Equal(got, [][2]string{{filed, "default"}, {filed, "default"}}) {
			t.Fatalf("injected %q; want the filing twice", got)
		}
		voice.WaitSounds(t, r.l)
		if slices.Contains(r.timing(), "error_sound") {
			t.Error("the error sound played for a filing")
		}
	})
	// slowFiling is a rig whose filing's answer reaches the voice at after
	// the wake, past most of the voice's minute.
	slowFiling := func(t *testing.T, at time.Duration) (*dgRig, *dgConn) {
		t.Helper()
		filings := make(chan struct{})
		r := newDGRig(t, func(r *dgRig) { r.functions = newHeldReads(&noticeWriter{}, nil, filings) })
		c := r.wake("the garden gate sticks. Please file it in garden.")
		c.FunctionCallRequest(dgagenttest.Call{ID: "c1", Name: "file_issue", Arguments: gateArgs, ClientSide: true})
		stepClock(t, r.l, r.clock.Advance, at)
		close(filings)
		waitUntil(t, "the filing's answer", func() bool { return strings.Contains(c.response("c1"), "TEST-9") })
		return r, c
	}
	for _, at := range []time.Duration{50 * time.Second, 58 * time.Second} {
		t.Run(fmt.Sprintf("a slow call answered at %v", at), func(t *testing.T) {
			r, c := slowFiling(t, at)
			stepClock(t, r.l, r.clock.Advance, 13*time.Second)
			if got := c.injected(); len(got) != 0 || ended(r) {
				t.Fatalf("injected %q, ended %v 13 s after the answer; want nothing yet, and the exchange open", got, ended(r))
			}
			for i := 0; i < 5 && len(c.injected()) == 0; i++ {
				stepClock(t, r.l, r.clock.Advance, time.Second)
			}
			if got := c.injected(); !slices.Equal(got, [][2]string{{filed, "default"}}) {
				t.Fatalf("injected %q 18 s after the answer; want the filing once", got)
			}
			stepClock(t, r.l, r.clock.Advance, 2*time.Second)
			if ended(r) {
				t.Fatal("the exchange ended right after the notice; want it to go on as after an answer")
			}
		})
	}
	t.Run("a slow call, and the voice says the key 12 s after it", func(t *testing.T) {
		r, c := slowFiling(t, 50*time.Second)
		stepClock(t, r.l, r.clock.Advance, 12*time.Second)
		c.answer(t, filed)
		untilQuietHas(t, r.l, r.clock.Advance, "the exchange's end", func() bool { return ended(r) })
		if got := c.injected(); len(got) != 0 {
			t.Fatalf("injected %q after the voice said the key; want nothing", got)
		}
	})
	t.Run("a call runs at the minute's end", func(t *testing.T) {
		gate := make(chan struct{})
		t.Cleanup(func() { close(gate) })
		filings := make(chan struct{})
		r := newDGRig(t, func(r *dgRig) { r.functions = newHeldReads(&noticeWriter{}, gate, filings) })
		c := r.wake("the garden gate sticks. Please file it in garden.")
		c.FunctionCallRequest(dgagenttest.Call{ID: "c1", Name: "file_issue", Arguments: gateArgs, ClientSide: true})
		stepClock(t, r.l, r.clock.Advance, 50*time.Second)
		close(filings)
		waitUntil(t, "the filing's answer", func() bool { return strings.Contains(c.response("c1"), "TEST-9") })
		read(t, c, "c2")
		stepClock(t, r.l, r.clock.Advance, 9*time.Second)
		if ended(r) {
			t.Fatal("the exchange ended before the minute's end")
		}
		stepClock(t, r.l, r.clock.Advance, 2*time.Second)
		if !ended(r) {
			t.Fatal("the exchange went on past the minute while a call ran; want it to end there, as with no notice")
		}
	})
	t.Run("a call every 10 s and no words", func(t *testing.T) {
		r := newDGRig(t, func(r *dgRig) { r.functions = newHeldReads(&noticeWriter{}, nil, nil) })
		c := r.wake("what did we say about the gate?")
		for s := 0; s <= 70; s += 10 {
			if ended(r) {
				t.Fatalf("the exchange ended %d s after the wake; want it open up to 75 s", s)
			}
			id := fmt.Sprintf("c%d", s)
			read(t, c, id)
			waitUntil(t, "the read's answer", func() bool { return c.response(id) != "" })
			if s < 70 {
				stepClock(t, r.l, r.clock.Advance, 10*time.Second)
			}
		}
		stepClock(t, r.l, r.clock.Advance, 4*time.Second)
		if ended(r) {
			t.Fatal("the exchange ended 74 s after the wake; want it open up to 75 s")
		}
		stepClock(t, r.l, r.clock.Advance, 2*time.Second)
		if !ended(r) {
			t.Fatal("the exchange is open 76 s after the wake; want it ended 15 s after the minute at most")
		}
	})
	t.Run("nothing owed", func(t *testing.T) {
		r := newDGRig(t, func(r *dgRig) { r.functions = newHeldReads(&noticeWriter{}, nil, nil) })
		c := r.wake("what did we say about the gate?")
		read(t, c, "c1")
		waitUntil(t, "the read's answer", func() bool { return c.response("c1") != "" })
		stepClock(t, r.l, r.clock.Advance, 40*time.Second)
		if ended(r) {
			t.Fatal("the exchange ended 40 s after the wake while its voice worked; want it open up to the minute")
		}
		r.quietPastWork()
		waitUntil(t, "the exchange's end after the minute", func() bool { return ended(r) })
		if got := c.injected(); len(got) != 0 {
			t.Fatalf("injected %q with nothing owed; want nothing", got)
		}
	})
}
