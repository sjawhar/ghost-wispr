package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// openingVoice is a voice whose Open hands the test its session's context
// and holds until that context ends.
type openingVoice struct{ opened chan context.Context }

func (openingVoice) Engine() string     { return "gptlive" }
func (openingVoice) KeepsSession() bool { return true }
func (v openingVoice) Open(ctx context.Context, _ *voice.Start) (voice.Conversation, error) {
	v.opened <- ctx
	<-ctx.Done()
	return nil, ctx.Err()
}

// answeringVoice is a voice that keeps its session, and whose Open hands the
// test its conversation.
type answeringVoice struct{ opened chan *answeringConversation }

func (answeringVoice) Engine() string     { return "gptlive" }
func (answeringVoice) KeepsSession() bool { return true }
func (v answeringVoice) Open(ctx context.Context, _ *voice.Start) (voice.Conversation, error) {
	c := &answeringConversation{session: ctx, events: make(chan voice.TalkEvent, 8), answered: make(chan error, 1)}
	v.opened <- c
	return c, nil
}

// answeringConversation is a conversation with nothing pending, whose
// Answer tells the test whether its session had ended by then.
type answeringConversation struct {
	session  context.Context
	events   chan voice.TalkEvent
	answered chan error // the session context's Err as the answer came
	once     sync.Once
}

func (*answeringConversation) Mute(bool) error                       { return nil }
func (*answeringConversation) Context(context.Context, string) error { return nil }
func (*answeringConversation) HoldAudio(bool)                        {}
func (c *answeringConversation) Events() <-chan voice.TalkEvent      { return c.events }
func (*answeringConversation) Pending() int                          { return 0 }
func (*answeringConversation) Saved() []voice.SeedTurn               { return nil }
func (c *answeringConversation) Answer(context.Context, string, tools.Result) error {
	select {
	case c.answered <- c.session.Err():
	default:
	}
	return nil
}
func (c *answeringConversation) Close() error {
	c.once.Do(func() { close(c.events) })
	return nil
}

// heldCall is a function set whose every call runs until the test releases
// it.
type heldCall struct {
	ran     chan tools.Call
	release chan struct{}
}

func (*heldCall) Functions() []tools.Function { return nil }

//nolint:gocritic // voice.Tools takes the call by value.
func (h *heldCall) Run(ctx context.Context, call tools.Call) tools.Result {
	h.ran <- call
	select {
	case <-h.release:
	case <-ctx.Done():
	}
	return tools.Result{Output: `{"ok":true}`, Status: tools.StatusOK}
}
func (*heldCall) Sending() bool { return false }
func (*heldCall) Cancel(string) {}

// wakeInAMeeting builds the voice as startVoice builds it, over a session
// manager whose stream of meeting facts reaches it as main wires it, starts
// a meeting, and has the room wake the voice in it. It returns the manager
// and the meeting's id.
func wakeInAMeeting(t *testing.T, live voice.Voice, functions voice.Tools, timing func(string, string, monoclock.Stamp, ...any)) (*session.Manager, string) {
	t.Helper()
	output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return nil, 0, context.Canceled }})
	t.Cleanup(func() { _ = output.Close() })
	var link voiceLink
	manager := meetingManager(t)
	tell := wireVoiceMeetingFacts(manager, &link)
	if err := startVoice(&voiceDeps{
		output: output, tap: voice.NewTap(), link: &link,
		live:      func() (voice.Voice, error) { return live, nil },
		functions: functions, timing: timing,
		enabled: func() bool { return true }, wakePhrases: []string{"Wispr"},
		red: func() bool { return true }, notify: func(string, string) {},
	}, manager); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(link.Close)
	tell()
	id, err := manager.ManualStartSession(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	callback := transcriptCallback{manager: manager, voice: &link}
	if err := callback.Message(deepgramResult(t, `{"is_final":true,"speech_final":true,"channel":{"alternatives":[{"transcript":"Wispr, what is the status of the release?","words":[
		{"word":"wispr","punctuated_word":"Wispr,","start":1.0,"end":1.3},
		{"word":"what","punctuated_word":"what","start":1.4,"end":1.6},
		{"word":"is","punctuated_word":"is","start":1.6,"end":1.7},
		{"word":"the","punctuated_word":"the","start":1.7,"end":1.8},
		{"word":"status","punctuated_word":"status","start":1.8,"end":2.2},
		{"word":"of","punctuated_word":"of","start":2.2,"end":2.3},
		{"word":"the","punctuated_word":"the","start":2.3,"end":2.4},
		{"word":"release","punctuated_word":"release?","start":2.4,"end":2.9}]}]}}`)); err != nil {
		t.Fatal(err)
	}
	return manager, id
}

// TestTheVoiceEndsWithTheRecordersMeeting fails if, with the voice as
// startVoice builds it and the session manager's stream of meeting facts as
// main wires it, the recorder's end of its meeting leaves the voice's session
// open: at once when its exchange had ended, else once the answer under way
// in it reached the room. A voice that keeps its session and serves a live
// exchange of the meeting runs on past the meeting's end until its work is
// done, so that an answer under way is not dropped in silence.
func TestTheVoiceEndsWithTheRecordersMeeting(t *testing.T) {
	runParallel(t)
	t.Run("its exchange ended by quiet", func(t *testing.T) {
		runParallel(t)
		opened := make(chan context.Context, 1)
		ends := make(chan string, 4)
		manager, id := wakeInAMeeting(t, openingVoice{opened: opened}, nil, func(event, _ string, _ monoclock.Stamp, kv ...any) {
			if event != "exchange_end" {
				return
			}
			for i := 0; i+1 < len(kv); i += 2 {
				if kv[i] == "reason" {
					reason, _ := kv[i+1].(string)
					ends <- reason
				}
			}
		})
		var voiceSession context.Context
		select {
		case voiceSession = <-opened:
		case <-time.After(testWait):
			t.Fatal("control: the wake opened no session of the voice")
		}
		select {
		case reason := <-ends:
			if reason != "quiet" {
				t.Fatalf("control: the wake's exchange ended (%s), want by quiet", reason)
			}
		case <-time.After(voice.ExchangeQuietWait + testWait):
			t.Fatal("control: the wake's exchange never ended by quiet")
		}
		select {
		case <-voiceSession.Done():
			t.Fatal("control: the voice's session ended while its meeting records on")
		case <-time.After(200 * time.Millisecond):
		}
		if err := manager.StopSession(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		select {
		case <-voiceSession.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("the voice's session outlived the recorder's end of its meeting")
		}
	})
	t.Run("an answer under way reaches the room first", func(t *testing.T) {
		runParallel(t)
		opened := make(chan *answeringConversation, 1)
		calls := &heldCall{ran: make(chan tools.Call, 1), release: make(chan struct{})}
		manager, id := wakeInAMeeting(t, answeringVoice{opened: opened}, calls, nil)
		var c *answeringConversation
		select {
		case c = <-opened:
		case <-time.After(testWait):
			t.Fatal("control: the wake opened no session of the voice")
		}
		c.events <- voice.TalkEvent{Kind: voice.Call, Call: tools.Call{ID: "call-1", Name: "wispr_state"}}
		select {
		case <-calls.ran:
		case <-time.After(testWait):
			close(calls.release)
			t.Fatal("control: the voice's call never ran")
		}
		if err := manager.StopSession(t.Context(), id); err != nil {
			close(calls.release)
			t.Fatal(err)
		}
		told := make(chan struct{})
		manager.Barrier(func() { close(told) })
		select {
		case <-told:
		case <-time.After(testWait):
			close(calls.release)
			t.Fatal("control: the voice was never told the meeting's end")
		}
		select {
		case <-c.session.Done():
			close(calls.release)
			t.Fatal("the voice's session ended with its meeting while its call still ran: the answer under way is dropped")
		case <-time.After(200 * time.Millisecond):
		}
		close(calls.release)
		select {
		case err := <-c.answered:
			if err != nil {
				t.Fatalf("the voice's session had ended (%v) when its answer came", err)
			}
		case <-time.After(testWait):
			t.Fatal("the call's answer never reached the voice after its meeting ended")
		}
		select {
		case <-c.session.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("the voice's session outlived its work after the recorder's end of its meeting")
		}
	})
}
