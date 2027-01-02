package main

import (
	"context"
	"slices"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// stubConversation is a conversation with events and nothing else; the
// others add a voice's way to speak the loop's notice.
type (
	stubConversation struct {
		voice.Conversation
		events chan voice.TalkEvent
	}
	sayingStub struct {
		stubConversation
		said *[]string
	}
	instructingStub struct {
		stubConversation
		told *[]string
	}
)

func (c stubConversation) Events() <-chan voice.TalkEvent { return c.events }

func (c sayingStub) Say(_ context.Context, text string) error {
	*c.said = append(*c.said, text)
	return nil
}

func (c instructingStub) Instruct(_ context.Context, text string) error {
	*c.told = append(*c.told, text)
	return nil
}

// stubVoice opens conv.
type stubVoice struct {
	voice.Voice
	conv voice.Conversation
}

func (stubVoice) KeepsSession() bool { return false }

func (v stubVoice) Open(context.Context, *voice.Start) (voice.Conversation, error) {
	return v.conv, nil
}

// TestTheReplaysConversationKeepsTheVoicesWayToSpeakTheNotice fails if the
// replay's logged conversation hides a voice's Say or Instruct from the loop,
// or gives one that the voice lacks.
func TestTheReplaysConversationKeepsTheVoicesWayToSpeakTheNotice(t *testing.T) {
	for _, tc := range []struct {
		name            string
		conv            func(stubConversation, *[]string) voice.Conversation
		says, instructs bool
	}{
		{"Say", func(c stubConversation, got *[]string) voice.Conversation { return sayingStub{c, got} }, true, false},
		{"Instruct", func(c stubConversation, got *[]string) voice.Conversation { return instructingStub{c, got} }, false, true},
		{"neither", func(c stubConversation, _ *[]string) voice.Conversation { return c }, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := make(chan voice.TalkEvent)
			t.Cleanup(func() { close(events) })
			var got []string
			v := newLoggedVoice(stubVoice{conv: tc.conv(stubConversation{events: events}, &got)}, &replayLog{})
			conv, err := v.Open(t.Context(), &voice.Start{})
			if err != nil {
				t.Fatal(err)
			}
			sayer, says := conv.(voice.Sayer)
			instructs, told := conv.(voice.Instructs)
			if says != tc.says || told != tc.instructs {
				t.Fatalf("Sayer %v, Instructs %v; want %v, %v", says, told, tc.says, tc.instructs)
			}
			switch {
			case says:
				_ = sayer.Say(t.Context(), "words")
			case told:
				_ = instructs.Instruct(t.Context(), "words")
			}
			if want := tc.says || tc.instructs; want != slices.Equal(got, []string{"words"}) {
				t.Fatalf("the voice got %q", got)
			}
		})
	}
}
