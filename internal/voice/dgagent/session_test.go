package dgagent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent/dgagenttest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// TestTheDeepgramVoiceIsPerExchange fails if the Deepgram voice is not
// voice.engine dgagent, or keeps its session between exchanges, which K1
// gives to GPT-Live alone.
func TestTheDeepgramVoiceIsPerExchange(t *testing.T) {
	a, err := New(&Config{APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	var v voice.Voice = a
	if v.Engine() != config.VoiceEngineDGAgent || v.KeepsSession() {
		t.Fatalf("Engine() = %q, KeepsSession() = %v, want %q and a session an exchange", v.Engine(), v.KeepsSession(), config.VoiceEngineDGAgent)
	}
}

// TestAFunctionCallRequestRunsAndAnswers fails if a client-side
// FunctionCallRequest does not become one Call event with the call's id,
// name, arguments as Deepgram sent them, empty ones too, and recorder
// session, or if Answer does not send one FunctionCallResponse with the
// call's id, name and result, and the request's thought_signature, or
// answers a call twice or one it never had.
func TestAFunctionCallRequestRunsAndAnswers(t *testing.T) {
	o := open(t, s1Set...)
	o.conn.FunctionCallRequest(
		dgagenttest.Call{ID: "fc_server", Name: "dispatch_read", Arguments: `{}`, ClientSide: false},
		dgagenttest.Call{ID: "fc_1", Name: "dispatch_read", Arguments: `{"query":"INFRA-1027"}`, ClientSide: true, ThoughtSignature: "sig-1"},
	)
	e := waitEvent(t, o.conv, voice.Call)
	if e.Call.ID != "fc_1" || e.Call.Name != "dispatch_read" || string(e.Call.Args) != `{"query":"INFRA-1027"}` || e.Call.SessionID != "sess-1" {
		t.Fatalf("Call = %+v, want fc_1 dispatch_read with its arguments in sess-1", e.Call)
	}
	if !e.HandedAt.IsZero() {
		t.Errorf("HandedAt = %v, want zero on a voice an exchange", e.HandedAt)
	}
	if n := o.conv.Pending(); n != 1 {
		t.Errorf("Pending() = %d with one client-side call unanswered, want 1", n)
	}
	if err := o.conv.Answer(t.Context(), "fc_1", tools.Result{Output: `{"status":"in review"}`, Status: tools.StatusOK}); err != nil {
		t.Fatalf("Answer: %v", err)
	}
	r := o.conn.ExpectResponse(t)
	if r.ID != "fc_1" || r.Name != "dispatch_read" || r.Content != `{"status":"in review"}` || r.ThoughtSignature != "sig-1" {
		t.Fatalf("FunctionCallResponse = %+v, want fc_1's result with its thought_signature", r)
	}
	if err := o.conv.Answer(t.Context(), "fc_1", tools.Result{Output: `{}`}); err == nil {
		t.Error("a second Answer for fc_1 succeeded")
	}
	if err := o.conv.Answer(t.Context(), "fc_none", tools.Result{Output: `{}`}); !errors.Is(err, ErrUnknownCall) {
		t.Errorf("Answer for a call never made = %v, want ErrUnknownCall", err)
	}
	o.conn.RequireNone(t, dgagenttest.FunctionCallResponse, 200*time.Millisecond)

	o.conn.FunctionCallRequest(dgagenttest.Call{ID: "fc_2", Name: "transcript", Arguments: "", ClientSide: true})
	if e := waitEvent(t, o.conv, voice.Call); e.Call.ID != "fc_2" || string(e.Call.Args) != "" {
		t.Fatalf("Call = %+v, want fc_2 with its empty arguments as sent", e.Call)
	}
	if err := o.conv.Answer(t.Context(), "fc_2", tools.Result{Output: `{"ok":true}`}); err != nil {
		t.Fatal(err)
	}
	if f := o.conn.Expect(t, dgagenttest.FunctionCallResponse); bytes.Contains(f.Raw, []byte("thought_signature")) {
		t.Errorf("a response to a request with no thought_signature carries one: %s", f.Raw)
	}
}

// TestFunctionCallCancelledSendsNoResponse fails if a call Deepgram cancels
// is not withdrawn with a Cancelled event, still counts as pending, or is
// answered anyway.
func TestFunctionCallCancelledSendsNoResponse(t *testing.T) {
	o := open(t, s4Set...)
	o.conn.FunctionCallRequest(dgagenttest.Call{ID: "fc_c", Name: "file_issue", Arguments: `{"query":"x"}`, ClientSide: true})
	waitEvent(t, o.conv, voice.Call)
	o.conn.FunctionCallCancelled("fc_c")
	if e := waitEvent(t, o.conv, voice.Cancelled); e.CallID != "fc_c" {
		t.Fatalf("Cancelled = %+v, want fc_c", e)
	}
	if n := o.conv.Pending(); n != 0 {
		t.Errorf("Pending() = %d after the call was cancelled, want 0", n)
	}
	if err := o.conv.Answer(t.Context(), "fc_c", tools.Result{Output: `{"key":"INFRA-1"}`}); err == nil {
		t.Error("Answer for a cancelled call succeeded")
	}
	o.conn.RequireNone(t, dgagenttest.FunctionCallResponse, 300*time.Millisecond)
}

// responseError decodes a FunctionCallResponse's content as an error.
func responseError(t *testing.T, r *dgagenttest.Response) string {
	t.Helper()
	var content struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(r.Content), &content); err != nil || content.Error == "" {
		t.Fatalf("FunctionCallResponse content = %q, want an error", r.Content)
	}
	return content.Error
}

// wireBarrier has Deepgram call a function the session was not given, which
// the session answers at once: every message Deepgram sent before the call
// has been handled once the answer comes.
func wireBarrier(t *testing.T, o *opened) {
	t.Helper()
	o.conn.FunctionCallRequest(dgagenttest.Call{ID: "fc_barrier", Name: "not_declared", Arguments: `{}`, ClientSide: true})
	o.conn.ExpectResponse(t)
}

// noEvent fails if conv sends an event of kind within d.
func noEvent(t *testing.T, conv voice.Conversation, kind voice.TalkEventKind, d time.Duration) {
	t.Helper()
	deadline := time.After(d)
	for {
		select {
		case e := <-conv.Events():
			if e.Kind == kind {
				t.Fatalf("event %+v, want none of kind %d", e, kind)
			}
		case <-deadline:
			return
		}
	}
}

// TestAnUndeclaredFunctionIsAnsweredWithAnError fails if a call to a
// function the session was not given reaches the loop, or leaves Deepgram
// waiting for its answer.
func TestAnUndeclaredFunctionIsAnsweredWithAnError(t *testing.T) {
	o := open(t, s1Set...)
	o.conn.FunctionCallRequest(dgagenttest.Call{ID: "fc_w", Name: "web_search", Arguments: `{}`, ClientSide: true})
	r := o.conn.ExpectResponse(t)
	if r.ID != "fc_w" || !strings.Contains(responseError(t, &r), "web_search") {
		t.Fatalf("FunctionCallResponse = %+v, want an error for web_search", r)
	}
	noEvent(t, o.conv, voice.Call, 200*time.Millisecond)
	if n := o.conv.Pending(); n != 0 {
		t.Errorf("Pending() = %d, want 0", n)
	}
}

// TestBadArgumentsReachTheLoopAsSent fails if the session answers a call to
// a function it was given whose arguments are not JSON, or are empty, or
// hands the loop other arguments than Deepgram sent. The function set
// refuses the call and records a write with its arguments (tools.Set.Run),
// as it does GPT-Live's.
func TestBadArgumentsReachTheLoopAsSent(t *testing.T) {
	o := open(t, s4Set...)
	for i, arguments := range []string{` {"issue":"SMOKE-1","body":"fragment`, ""} {
		id := fmt.Sprintf("fc_bad%d", i)
		o.conn.FunctionCallRequest(dgagenttest.Call{ID: id, Name: "comment", Arguments: arguments, ClientSide: true})
		if e := waitEvent(t, o.conv, voice.Call); e.Call.ID != id || string(e.Call.Args) != arguments {
			t.Fatalf("Call = %+v, want %s with its arguments %q as sent", e.Call, id, arguments)
		}
	}
	o.conn.RequireNone(t, dgagenttest.FunctionCallResponse, 200*time.Millisecond)
}

// TestFunctionCallsAreLoggedAtArrivalWithoutArguments fails if a function
// call, declared or not, is not logged at info with its name and arrival
// time, in arrival order, or if its arguments reach the log.
func TestFunctionCallsAreLoggedAtArrivalWithoutArguments(t *testing.T) {
	var logs lockedBuf
	o := openWith(t, Config{Logger: slog.New(slog.NewJSONHandler(&logs, nil))}, voice.Start{SessionID: "sess-1", Functions: s1Set})
	before := time.Now()
	o.conn.FunctionCallRequest(dgagenttest.Call{ID: "fc_valid", Name: "dispatch_search", Arguments: `{"query":"redwood-marker"}`, ClientSide: true})
	waitEvent(t, o.conv, voice.Call)
	o.conn.FunctionCallRequest(dgagenttest.Call{ID: "fc_unknown", Name: "not_declared", Arguments: `{"text":"redwood-marker"}`, ClientSide: true})
	o.conn.ExpectResponse(t)
	after := time.Now()

	var found []string
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if strings.Contains(line, "redwood-marker") {
			t.Fatalf("function arguments reached the log: %s", line)
		}
		var row struct {
			Message string    `json:"msg"`
			Level   string    `json:"level"`
			Name    string    `json:"name"`
			At      time.Time `json:"at"`
		}
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if row.Message != "dgagent function call" {
			continue
		}
		if row.Level != "INFO" || row.At.Before(before) || row.At.After(after) {
			t.Fatalf("call log level or arrival time: %+v", row)
		}
		found = append(found, row.Name)
	}
	if !slices.Equal(found, []string{"dispatch_search", "not_declared"}) {
		t.Fatalf("logged calls = %v, want both names in arrival order", found)
	}
}

// TestDuplicateFunctionCallsReachTheToolBoundary fails if a call whose id
// repeats a running one does not reach the loop as a call of its own, where
// the function set's guard refuses it (tools.Set.Run).
func TestDuplicateFunctionCallsReachTheToolBoundary(t *testing.T) {
	o := open(t, writes("ask_person"))
	for range 2 {
		o.conn.FunctionCallRequest(dgagenttest.Call{ID: "same-call", Name: "ask_person", Arguments: `{"person":"Sam"}`, ClientSide: true})
	}
	first := waitEvent(t, o.conv, voice.Call)
	second := waitEvent(t, o.conv, voice.Call)
	if first.Call.ID != "same-call" || second.Call.ID != "same-call" {
		t.Fatalf("duplicate requests became calls %q and %q", first.Call.ID, second.Call.ID)
	}
}

// speak has Deepgram say text in d of audio of sample v, the text first,
// and end the reply.
func speak(c *dgagenttest.Conn, text string, d time.Duration, v int16) {
	c.ConversationText("assistant", text)
	c.Audio(tone(d, v))
	c.AgentAudioDone()
}

// TestAPlainModelAnswerPlays fails if the model's own answer, with no
// function call, does not play on the speaker and is not reported said, as
// the shared functions leave the model to word its answers.
func TestAPlainModelAnswerPlays(t *testing.T) {
	o := open(t, s1Set...)
	speak(o.conn, "It is in review.", 100*time.Millisecond, 3000)
	got := awaitAll(t, o.conv, voice.SpeechStarted, voice.Said, voice.SpeechEnded)
	started, said := got[voice.SpeechStarted], got[voice.Said]
	if said.Text != "It is in review." {
		t.Fatalf("Said = %q", said.Text)
	}
	if owners := o.speaker.starts(); !slices.Equal(owners, []any{started.Speech}) {
		t.Fatalf("the speaker began %v, want the answer's speech %d", owners, started.Speech)
	}
}

// TestTheOutputAndSaidEventsNameTheSameSpeech fails if the speech id on a
// reply's SpeechStarted, Said and SpeechEnded events is not the owner of the
// speaker's speech that played it, or two replies share one.
func TestTheOutputAndSaidEventsNameTheSameSpeech(t *testing.T) {
	o := open(t, s1Set...)
	var ids []uint64
	for i, text := range []string{"The first answer.", "The second answer."} {
		o.conn.Audio(tone(60*time.Millisecond, int16(1000*(i+1)))) // audio before its text, as Deepgram sends it
		o.conn.ConversationText("assistant", text)
		o.conn.AgentAudioDone()
		got := awaitAll(t, o.conv, voice.SpeechStarted, voice.Said, voice.SpeechEnded)
		started, said, ended := got[voice.SpeechStarted], got[voice.Said], got[voice.SpeechEnded]
		if started.Speech == 0 || said.Speech != started.Speech || ended.Speech != started.Speech || said.Text != text {
			t.Fatalf("reply %d: start %d, said %d %q, end %d, want one nonzero id", i, started.Speech, said.Speech, said.Text, ended.Speech)
		}
		ids = append(ids, started.Speech)
	}
	if ids[0] == ids[1] {
		t.Fatalf("both replies are speech %d", ids[0])
	}
	if owners := o.speaker.starts(); !slices.Equal(owners, []any{ids[0], ids[1]}) {
		t.Fatalf("the speaker's speeches are owned by %v, want %v", owners, ids)
	}
}

// saidOf reads conv's events until it has n Said events, and returns the
// text of each speech's Said events joined as the loop's record joins them,
// with no separator of its own.
func saidOf(t *testing.T, conv voice.Conversation, n int) map[uint64]string {
	t.Helper()
	joined := map[uint64]string{}
	for range n {
		e := waitEvent(t, conv, voice.Said)
		joined[e.Speech] += e.Text
	}
	return joined
}

// TestTheSentencesOfASpeechJoinWithSpaces fails if a reply Deepgram reports
// a sentence at a time reads, joined as the loop's record joins a speech's
// Said events, with its sentences run together, or if a reply's first
// sentence starts with a space. Its words come in each place a reply's
// words can: before its audio, during it, and after its AgentAudioDone.
func TestTheSentencesOfASpeechJoinWithSpaces(t *testing.T) {
	o := open(t, s1Set...)
	o.conn.ConversationText("assistant", "It is in review.")
	o.conn.Audio(tone(60*time.Millisecond, 3000))
	o.conn.ConversationText("assistant", "PR 84 holds it.")
	o.conn.AgentAudioDone()
	o.conn.ConversationText("assistant", "Ada reviews it.")
	o.conn.ConversationText("user", "And the budget?")
	o.conn.Audio(tone(60*time.Millisecond, 2000))
	o.conn.ConversationText("assistant", "It is fine.")
	o.conn.AgentAudioDone()
	got := slices.Sorted(maps.Values(saidOf(t, o.conv, 4)))
	want := []string{"It is fine.", "It is in review. PR 84 holds it. Ada reviews it."}
	if !slices.Equal(got, want) {
		t.Fatalf("the replies' Said events join to %q, want %q", got, want)
	}
}

// TestRoomAudioReachesTheAgentWhileItSpeaks fails if the room's audio does
// not go to Deepgram as it is while the agent's speech plays, so the room
// can cut in: the session used to send silence in its place.
func TestRoomAudioReachesTheAgentWhileItSpeaks(t *testing.T) {
	o := open(t, s1Set...)
	speak(o.conn, "Here is a long answer.", 2*time.Second, 3000)
	waitEvent(t, o.conv, voice.SpeechStarted)
	room := []int16{1200, -1200, 900, -900}
	o.audio <- audio.Frame{PCM: room, Rate: InputRate, Channels: 1}
	if got := nextAudio(t, o.conn); !bytes.Equal(got, pcm16(room...)) {
		t.Fatalf("while the agent spoke Deepgram got %v, want the room's %v", got, pcm16(room...))
	}
}

// TestMuteStopsTheRoomAudio fails if Mute(true) does not stop the room's
// audio reaching Deepgram, or Mute(false) does not start it again.
func TestMuteStopsTheRoomAudio(t *testing.T) {
	o := open(t, s1Set...)
	if err := o.conv.Mute(true); err != nil {
		t.Fatal(err)
	}
	o.audio <- audio.Frame{PCM: []int16{5, 5}, Rate: InputRate, Channels: 1}
	noAudio(t, o.conn, 300*time.Millisecond)
	if err := o.conv.Mute(false); err != nil {
		t.Fatal(err)
	}
	o.audio <- audio.Frame{PCM: []int16{6, 6}, Rate: InputRate, Channels: 1}
	if got := nextAudio(t, o.conn); !bytes.Equal(got, pcm16(6, 6)) {
		t.Fatalf("unmuted, Deepgram got %v, want the room's", got)
	}
}

// TestKeepAliveDefaultIsWithin8s fails if the shipped session lets more than
// the 8 s Deepgram's Agent Keep Alive page allows pass with no KeepAlive
// while no room audio flows: muted, with a call pending.
func TestKeepAliveDefaultIsWithin8s(t *testing.T) {
	if keepAlive > 8*time.Second {
		t.Fatalf("the default KeepAlive is every %v, want at most 8 s", keepAlive)
	}
	o := open(t, s1Set...)
	if err := o.conv.Mute(true); err != nil {
		t.Fatal(err)
	}
	o.conn.FunctionCallRequest(dgagenttest.Call{ID: "fc_k", Name: "dispatch_read", Arguments: `{}`, ClientSide: true})
	waitEvent(t, o.conv, voice.Call)
	since := time.Now()
	deadline := time.After(8 * time.Second)
	for {
		select {
		case f := <-o.conn.Frames():
			if f.Binary {
				t.Fatal("a muted session sent room audio")
			}
			if f.Type == dgagenttest.KeepAlive {
				t.Logf("KeepAlive %v after the call", time.Since(since))
				return
			}
		case <-deadline:
			t.Fatal("no KeepAlive within 8 s while muted with a call pending")
		}
	}
}

// TestIdleSessionSendsKeepAlive fails if a session with no room audio to
// send lets Deepgram time it out (CLIENT_MESSAGE_TIMEOUT).
func TestIdleSessionSendsKeepAlive(t *testing.T) {
	o := openWith(t, Config{keepAlive: 50 * time.Millisecond}, voice.Start{SessionID: "sess-1"})
	n := 0
	deadline := time.After(2 * time.Second)
	for n < 3 {
		select {
		case f := <-o.conn.Frames():
			if f.Type == dgagenttest.KeepAlive {
				n++
			}
		case <-deadline:
			t.Fatalf("%d KeepAlives in 2 s, want one every 50 ms", n)
		}
	}
}

// TestPendingCountsACallUntilItsAnswerAudioEnds fails if a call stops
// counting as pending before its answer has ended: Deepgram's AgentAudioDone
// after the FunctionCallResponse, and the answer's words, which Deepgram may
// send after it, a sentence at a time. A session closed at the first
// sentence would lose the second from the held answer.
func TestPendingCountsACallUntilItsAnswerAudioEnds(t *testing.T) {
	o := openWith(t, Config{textSettle: 300 * time.Millisecond}, voice.Start{SessionID: "sess-1", Functions: s1Set})
	o.conv.HoldAudio(true) // past the exchange's end
	pending := func(step string, want int) {
		t.Helper()
		if n := o.conv.Pending(); n != want {
			t.Fatalf("Pending() = %d %s, want %d", n, step, want)
		}
	}
	o.conn.FunctionCallRequest(dgagenttest.Call{ID: "fc_p", Name: "dispatch_read", Arguments: `{}`, ClientSide: true})
	waitEvent(t, o.conv, voice.Call)
	pending("at the call", 1)
	if err := o.conv.Answer(t.Context(), "fc_p", tools.Result{Output: `{"status":"in review"}`}); err != nil {
		t.Fatal(err)
	}
	o.conn.ExpectResponse(t)
	pending("once answered", 1)
	o.conn.Audio(tone(300*time.Millisecond, 3000))
	o.conn.AgentAudioDone()
	// A call made and withdrawn: its events show the AgentAudioDone before
	// them was read.
	o.conn.FunctionCallRequest(dgagenttest.Call{ID: "fc_barrier", Name: "transcript", Arguments: `{}`, ClientSide: true})
	waitEvent(t, o.conv, voice.Call)
	o.conn.FunctionCallCancelled("fc_barrier")
	waitEvent(t, o.conv, voice.Cancelled)
	pending("after AgentAudioDone, before the answer's words", 1)
	o.conn.ConversationText("assistant", "It is in review.")
	first := waitEvent(t, o.conv, voice.Said)
	pending("after the answer's first sentence", 1)
	o.conn.ConversationText("assistant", "PR 84 holds it.")
	second := waitEvent(t, o.conv, voice.Said)
	if first.Speech == 0 || second.Speech != first.Speech {
		t.Errorf("the answer's sentences are speeches %d and %d, want one", first.Speech, second.Speech)
	}
	eventually(t, "the call to end once the answer's words settled", func() bool { return o.conv.Pending() == 0 })
	if starts := o.speaker.starts(); len(starts) != 0 {
		t.Errorf("the held answer played: %v", starts)
	}
	if !slices.ContainsFunc(o.conv.Saved(), func(turn voice.SeedTurn) bool {
		return turn.Role == "assistant" && strings.Contains(turn.Text, "It is in review.") && strings.Contains(turn.Text, "PR 84 holds it.")
	}) {
		t.Errorf("Saved() = %+v, want the whole held answer", o.conv.Saved())
	}
	t.Run("words before AgentAudioDone", func(t *testing.T) {
		o := openWith(t, Config{textSettle: 100 * time.Millisecond}, voice.Start{SessionID: "sess-1", Functions: s1Set})
		o.conn.FunctionCallRequest(dgagenttest.Call{ID: "fc_q", Name: "dispatch_read", Arguments: `{}`, ClientSide: true})
		waitEvent(t, o.conv, voice.Call)
		if err := o.conv.Answer(t.Context(), "fc_q", tools.Result{Output: `{}`}); err != nil {
			t.Fatal(err)
		}
		o.conn.ExpectResponse(t)
		o.conn.ConversationText("assistant", "It is in review.")
		o.conn.Audio(tone(2*time.Second, 3000))
		waitEvent(t, o.conv, voice.Said)
		time.Sleep(300 * time.Millisecond)
		if n := o.conv.Pending(); n != 1 {
			t.Fatalf("Pending() = %d with the answer's audio not yet done, want 1", n)
		}
		o.conn.AgentAudioDone()
		eventually(t, "the call to end after AgentAudioDone", func() bool { return o.conv.Pending() == 0 })
	})
}

// TestContextGoesInWithUpdatePrompt fails if Context does not add its text
// to the prompt with Deepgram's UpdatePrompt, which speaks nothing.
func TestContextGoesInWithUpdatePrompt(t *testing.T) {
	o := open(t, s1Set...)
	const note = "The room has not heard this answer; say it only when someone asks for it."
	if err := o.conv.Context(t.Context(), note); err != nil {
		t.Fatal(err)
	}
	var m struct{ Prompt string }
	if err := json.Unmarshal(o.conn.Expect(t, dgagenttest.UpdatePrompt).Raw, &m); err != nil || !strings.Contains(m.Prompt, note) {
		t.Fatalf("UpdatePrompt prompt = %q, want the context", m.Prompt)
	}
}

// TestHeldAudioIsDroppedAndItsWordsReported fails if the agent's speech
// plays while its audio is held, or is not reported said, with a speech id,
// so the loop can hold its words as a result.
func TestHeldAudioIsDroppedAndItsWordsReported(t *testing.T) {
	o := open(t, s1Set...)
	o.conv.HoldAudio(true)
	speak(o.conn, "It ships on Friday.", 100*time.Millisecond, 3000)
	said := waitEvent(t, o.conv, voice.Said)
	if said.Speech == 0 || said.Text != "It ships on Friday." {
		t.Fatalf("Said = %+v, want the held words with a speech id", said)
	}
	time.Sleep(300 * time.Millisecond)
	if starts := o.speaker.starts(); len(starts) != 0 {
		t.Fatalf("held speech played: %v", starts)
	}
	o.conv.HoldAudio(false)
	speak(o.conn, "Released.", 60*time.Millisecond, 3000)
	waitEvent(t, o.conv, voice.SpeechStarted)
}

// TestHoldingCutsTheSpeechPlaying fails if HoldAudio(true) leaves the
// agent's speech that plays on the speaker, or its audio still to come.
func TestHoldingCutsTheSpeechPlaying(t *testing.T) {
	o := open(t, s1Set...)
	o.conn.ConversationText("assistant", "Here is a long answer.")
	o.conn.Audio(tone(2*time.Second, 3000))
	started := waitEvent(t, o.conv, voice.SpeechStarted)
	o.conv.HoldAudio(true)
	eventually(t, "the speaker to cut the speech", func() bool { return o.speaker.cancelled(started.Speech) })
	n := len(o.speaker.starts())
	o.conn.Audio(tone(200*time.Millisecond, 3000)) // the rest of the reply
	o.conn.AgentAudioDone()
	time.Sleep(400 * time.Millisecond)
	if got := len(o.speaker.starts()); got != n {
		t.Fatalf("the held reply's rest began %d speeches", got-n)
	}
}

// TestAnActsHoldDropsTheAgentsWords fails if, while an act's hold lasts
// (HoldAudioMode with discard), the agent's words are reported or saved; if
// the reply the hold cut is not reported uncertain, nor the words that go on
// with it after the hold; or if the answer to a call after the hold is
// uncertain. A plain hold still reports the words
// (TestHeldAudioIsDroppedAndItsWordsReported).
func TestAnActsHoldDropsTheAgentsWords(t *testing.T) {
	o := open(t, s1Set...)
	mode, ok := o.conv.(voice.AudioHoldMode)
	if !ok {
		t.Fatal("the session has no hold mode for an act's hold")
	}
	o.conn.ConversationText("assistant", "Here is a long answer.")
	o.conn.Audio(tone(2*time.Second, 3000))
	started := waitEvent(t, o.conv, voice.SpeechStarted)
	mode.HoldAudioMode(true, true)
	if e := waitEvent(t, o.conv, voice.SpeechUncertain); e.Speech != started.Speech {
		t.Fatalf("SpeechUncertain = %+v, want the cut reply %d", e, started.Speech)
	}
	o.conn.ConversationText("assistant", "I will write that.")
	o.conn.Audio(tone(200*time.Millisecond, 3000))
	// The session answers a function it was not given at once, after what
	// came before it.
	o.conn.FunctionCallRequest(dgagenttest.Call{ID: "fc_barrier", Name: "not_declared", Arguments: `{}`, ClientSide: true})
	o.conn.ExpectResponse(t)
	noEvent(t, o.conv, voice.Said, 200*time.Millisecond)

	mode.HoldAudioMode(false, false)
	o.conn.ConversationText("assistant", "It is done.")
	if e := waitEvent(t, o.conv, voice.Said); !e.Uncertain || e.Speech == started.Speech || e.Text != "It is done." {
		t.Fatalf("Said after the hold = %+v, want the held reply's rest, uncertain, on a speech of its own", e)
	}
	o.conn.FunctionCallRequest(dgagenttest.Call{ID: "fc_1", Name: "dispatch_read", Arguments: `{}`, ClientSide: true})
	waitEvent(t, o.conv, voice.Call)
	if err := o.conv.Answer(t.Context(), "fc_1", tools.Result{Output: `{}`}); err != nil {
		t.Fatal(err)
	}
	o.conn.ExpectResponse(t)
	speak(o.conn, "It ships on Friday.", 60*time.Millisecond, 2000)
	if e := waitEvent(t, o.conv, voice.Said); e.Uncertain || e.Text != "It ships on Friday." {
		t.Fatalf("the answer's Said = %+v, want it certain", e)
	}
	for _, turn := range o.conv.Saved() {
		if strings.Contains(turn.Text, "I will write that.") || strings.Contains(turn.Text, "It is done.") {
			t.Fatalf("Saved() keeps words the room did not hear: %+v", o.conv.Saved())
		}
	}
}

// TestAnActsCutStaysUncertainAfterItsAudioDone fails if the words of a reply
// an act's hold cut, which come once the hold has ended, are reported
// certain or saved, when they come after the reply's AgentAudioDone as when
// they come before it; or if the room's next reply, after its turn, is not
// a certain reply of its own. The words before AgentAudioDone are the
// control, which passed at 2dc8d02b (Sol's review of PR #270, finding 1).
func TestAnActsCutStaysUncertainAfterItsAudioDone(t *testing.T) {
	for _, done := range []bool{false, true} {
		name := "words before AgentAudioDone"
		if done {
			name = "AgentAudioDone before the words"
		}
		t.Run(name, func(t *testing.T) {
			o := open(t, s1Set...)
			mode := o.conv.(voice.AudioHoldMode)
			o.conn.ConversationText("assistant", "The answer begins.")
			waitEvent(t, o.conv, voice.Said)
			o.conn.Audio(tone(2*time.Second, 3000))
			waitEvent(t, o.conv, voice.SpeechStarted)
			mode.HoldAudioMode(true, true)
			waitEvent(t, o.conv, voice.SpeechUncertain)
			if done {
				o.conn.AgentAudioDone()
			}
			wireBarrier(t, o)
			mode.HoldAudioMode(false, false)
			o.conn.ConversationText("assistant", "The withheld remainder.")
			rest := waitEvent(t, o.conv, voice.Said)
			if !rest.Uncertain {
				t.Fatalf("the cut reply's rest = %+v, want it uncertain", rest)
			}
			if !done {
				o.conn.AgentAudioDone()
			}
			for _, turn := range o.conv.Saved() {
				if strings.Contains(turn.Text, "The withheld remainder.") {
					t.Fatalf("Saved() keeps the cut reply's rest: %+v", o.conv.Saved())
				}
			}
			o.conn.ConversationText("user", "And next?")
			waitEvent(t, o.conv, voice.Heard)
			o.conn.ConversationText("assistant", "The next reply.")
			next := waitEvent(t, o.conv, voice.Said)
			if next.Uncertain || next.Speech == rest.Speech || next.Text != "The next reply." {
				t.Fatalf("the next reply's Said = %+v, want it certain on a speech of its own", next)
			}
			o.conn.Audio(tone(60*time.Millisecond, 2000))
			if e := waitEvent(t, o.conv, voice.SpeechStarted); e.Speech != next.Speech {
				t.Fatalf("SpeechStarted = %+v, want the next reply %d", e, next.Speech)
			}
		})
	}
}

// answerCall has Deepgram call dispatch_read as id, and answers it.
func answerCall(t *testing.T, o *opened, id string) {
	t.Helper()
	o.conn.FunctionCallRequest(dgagenttest.Call{ID: id, Name: "dispatch_read", Arguments: `{}`, ClientSide: true})
	waitEvent(t, o.conv, voice.Call)
	if err := o.conv.Answer(t.Context(), id, tools.Result{Output: `{}`}); err != nil {
		t.Fatal(err)
	}
	o.conn.ExpectResponse(t)
}

// TestAnActsCutLeavesTheNextSessionsSeed fails if the words of a reply an
// act's hold cut stay in Saved, and so in the next session's History as
// words the room heard; or if the cut takes out words the room heard, or a
// result the loop held, which Saved joins with the cut reply's words in one
// turn of the agent's. The reply played whole is the control: its words
// stay (Sol's review of PR #270, finding 2; GPT-Live's
// TestActHoldMarksInterruptedSpeechUncertainAndForgetsItsHistory).
func TestAnActsCutLeavesTheNextSessionsSeed(t *testing.T) {
	const heard, held, cut = "Let me check.", "It is in review.", "The requested deployment has definitely completed."
	for _, cutting := range []bool{false, true} {
		name := "played whole"
		if cutting {
			name = "cut by an act"
		}
		t.Run(name, func(t *testing.T) {
			o := open(t, s1Set...)
			speak(o.conn, heard, 60*time.Millisecond, 2000)
			waitEvent(t, o.conv, voice.SpeechEnded)
			// An answer the loop holds: a result the room has not heard.
			o.conv.HoldAudio(true)
			answerCall(t, o, "fc_held")
			speak(o.conn, held, 60*time.Millisecond, 2000)
			waitEvent(t, o.conv, voice.Said)
			o.conv.HoldAudio(false)
			answerCall(t, o, "fc_cut")
			o.conn.ConversationText("assistant", cut)
			said := waitEvent(t, o.conv, voice.Said)
			d := 60 * time.Millisecond
			if cutting {
				d = 2 * time.Second
			}
			o.conn.Audio(tone(d, 3000))
			if e := waitEvent(t, o.conv, voice.SpeechStarted); e.Speech != said.Speech {
				t.Fatalf("SpeechStarted = %+v, want the reply %d", e, said.Speech)
			}
			if cutting {
				o.conv.(voice.AudioHoldMode).HoldAudioMode(true, true)
				if e := waitEvent(t, o.conv, voice.SpeechUncertain); e.Speech != said.Speech {
					t.Fatalf("SpeechUncertain = %+v, want the cut reply %d", e, said.Speech)
				}
			} else {
				waitEvent(t, o.conv, voice.SpeechEnded)
				o.conn.AgentAudioDone()
				wireBarrier(t, o)
			}
			saved := o.conv.Saved()
			next := openWith(t, Config{}, voice.Start{SessionID: "next-seed", Seed: voice.Seed{Turns: saved}})
			var history strings.Builder
			for _, m := range next.settings.Agent.Context.Messages {
				history.WriteString(m.Content + "\n")
			}
			if !strings.Contains(history.String(), heard) || !strings.Contains(history.String(), held) {
				t.Fatalf("the next session's History lost words the room heard or a held result: %+v", saved)
			}
			if strings.Contains(history.String(), cut) == cutting {
				t.Fatalf("cut=%v, and the next session's History holds the reply: %v; Saved() = %+v", cutting, !cutting, saved)
			}
		})
	}
}

// TestRepliesPlayInWireOrder fails if the agent's replies, each after a turn
// of the room's, do not each play, in the order Deepgram sent them, with
// each reply's words on its own speech, whatever the order of a reply's
// words, audio and AgentAudioDone: its words may come after its audio is
// done.
func TestRepliesPlayInWireOrder(t *testing.T) {
	orders := map[string][]string{
		"text, audio, done": {"text", "audio", "done"},
		"audio, text, done": {"audio", "text", "done"},
		"audio, done, text": {"audio", "done", "text"},
	}
	for name, order := range orders {
		t.Run(name, func(t *testing.T) {
			o := open(t, s1Set...)
			texts := []string{"Reply one.", "Reply two.", "Reply three."}
			said := map[string]uint64{}
			for i, text := range texts {
				o.conn.ConversationText("user", "Question "+text)
				for _, step := range order {
					switch step {
					case "text":
						o.conn.ConversationText("assistant", text)
					case "audio":
						o.conn.Audio(tone(60*time.Millisecond, int16(1000*(i+1))))
					case "done":
						o.conn.AgentAudioDone()
					}
				}
				e := awaitAll(t, o.conv, voice.Said, voice.SpeechEnded)[voice.Said]
				said[e.Text] = e.Speech
			}
			if len(said) != len(texts) || said[texts[0]] == said[texts[1]] || said[texts[1]] == said[texts[2]] {
				t.Fatalf("the replies' words are on speeches %v, want one each", said)
			}
			var want []any
			for _, text := range texts {
				want = append(want, said[text])
			}
			if got := o.speaker.starts(); !slices.Equal(got, want) {
				t.Fatalf("the speaker played %v, want each reply in order as its words name it: %v", got, want)
			}
		})
	}
}

// TestUserSpeechCancelsTheReply fails if the agent's reply keeps playing
// once Deepgram says the room spoke over it (UserStartedSpeaking: "stop
// playback immediately and discard all of its buffered agent audio"), if its
// audio still in flight then plays, or if the next reply does not.
func TestUserSpeechCancelsTheReply(t *testing.T) {
	o := open(t, s1Set...)
	o.conn.ConversationText("assistant", "Here is a long answer.")
	o.conn.Audio(tone(2*time.Second, 3000))
	started := waitEvent(t, o.conv, voice.SpeechStarted)
	o.conn.UserStartedSpeaking()
	eventually(t, "the speaker to cut the reply", func() bool { return o.speaker.cancelled(started.Speech) })
	n := len(o.speaker.starts())
	o.conn.Audio(tone(200*time.Millisecond, 3000)) // the stopped reply's audio in flight
	time.Sleep(300 * time.Millisecond)
	if got := len(o.speaker.starts()); got != n {
		t.Fatalf("the stopped reply's audio in flight began %d speeches", got-n)
	}
	o.conn.ConversationText("user", "Wait, who holds it?")
	waitEvent(t, o.conv, voice.Heard)
	speak(o.conn, "Ada holds it.", 60*time.Millisecond, 2000)
	next := waitEvent(t, o.conv, voice.SpeechStarted)
	if next.Speech == started.Speech {
		t.Fatalf("the next reply played as the stopped speech %d", next.Speech)
	}
}

// TestUserTurnIsHeard fails if the room's words Deepgram heard are not a
// Heard event.
func TestUserTurnIsHeard(t *testing.T) {
	o := open(t, s1Set...)
	o.conn.UserStartedSpeaking()
	o.conn.ConversationText("user", "What is happening with INFRA-1027?")
	if e := waitEvent(t, o.conv, voice.Heard); e.Text != "What is happening with INFRA-1027?" {
		t.Fatalf("Heard = %q", e.Text)
	}
}

// TestSavedHoldsTheConversation fails if Saved does not give the next
// session the seed's turns and what this one heard and said, a turn of each
// role at a time.
func TestSavedHoldsTheConversation(t *testing.T) {
	at := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	o := openWith(t, Config{}, voice.Start{SessionID: "sess-1", Seed: voice.Seed{Turns: []voice.SeedTurn{{Role: "user", Text: "SEED turn.", At: at}}}})
	o.conn.ConversationText("user", "What is happening?")
	waitEvent(t, o.conv, voice.Heard)
	speak(o.conn, "It is in review.", 60*time.Millisecond, 3000)
	o.conn.ConversationText("assistant", "PR 84 holds it.")
	waitEvent(t, o.conv, voice.Said)
	waitEvent(t, o.conv, voice.Said)
	var got []string
	for _, turn := range o.conv.Saved() {
		got = append(got, turn.Role+": "+turn.Text)
	}
	want := []string{"user: SEED turn.", "user: What is happening?", "assistant: It is in review. PR 84 holds it."}
	if !slices.Equal(got, want) {
		t.Fatalf("Saved() = %q, want %q", got, want)
	}
}

// TestAudioWaitsForTheFirstHold fails if the agent's speech plays before the
// loop installs the conversation and says whether its audio is held, as K1
// asks of a new conversation.
func TestAudioWaitsForTheFirstHold(t *testing.T) {
	o := dial(t, Config{}, voice.Start{SessionID: "sess-1"})
	speak(o.conn, "Too early.", 100*time.Millisecond, 3000)
	waitEvent(t, o.conv, voice.Said)
	time.Sleep(200 * time.Millisecond)
	if starts := o.speaker.starts(); len(starts) != 0 {
		t.Fatalf("speech played before the first HoldAudio: %v", starts)
	}
	o.conv.HoldAudio(false)
	waitEvent(t, o.conv, voice.SpeechStarted)
}
