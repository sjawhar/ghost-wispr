package dgagent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent/dgagenttest"
)

const notice = "Nothing was filed. To file it, say the project's key: GARDEN."

// say runs Say on o's conversation and returns its result when it comes.
func say(t *testing.T, o *opened, text string) <-chan error {
	t.Helper()
	sayer, ok := o.conv.(voice.Sayer)
	if !ok {
		t.Fatal("the conversation cannot say words as written")
	}
	done := make(chan error, 1)
	go func() { done <- sayer.Say(context.Background(), text) }()
	return done
}

// injected reads the session's next message, an InjectAgentMessage, and
// returns its words and behavior.
func injected(t *testing.T, c *dgagenttest.Conn) (message, behavior string) {
	t.Helper()
	var m struct{ Message, Behavior string }
	if err := json.Unmarshal(c.Expect(t, dgagenttest.InjectAgentMessage).Raw, &m); err != nil {
		t.Fatal(err)
	}
	return m.Message, m.Behavior
}

func sayResult(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(testWait):
		t.Fatal("Say did not return")
		return nil
	}
}

// saidEvent returns the next Said event of text.
func saidEvent(t *testing.T, conv voice.Conversation, text string) voice.TalkEvent {
	t.Helper()
	for {
		// The words of a reply after its first come with a space before them.
		if e := waitEvent(t, conv, voice.Said); strings.TrimSpace(e.Text) == text {
			return e
		}
	}
}

// TestSayHasDeepgramSpeakTheWordsAsWritten fails if Say sends no
// InjectAgentMessage with the words and the behavior that Deepgram refuses
// while a turn is under way, returns before Deepgram's words or audio come,
// or does not return once they do. The words after an earlier reply's
// AgentAudioDone are a reply of their own, not that reply's late words.
func TestSayHasDeepgramSpeakTheWordsAsWritten(t *testing.T) {
	for _, audioFirst := range []bool{false, true} {
		name := "words first"
		if audioFirst {
			name = "audio first"
		}
		t.Run(name, func(t *testing.T) {
			o := open(t, function("dispatch_read"))
			o.conn.ConversationText("assistant", "Do you mean the GARDEN project?")
			o.conn.Audio(tone(100*time.Millisecond, 900))
			o.conn.AgentAudioDone()
			asked := saidEvent(t, o.conv, "Do you mean the GARDEN project?")
			// The question's audio and its AgentAudioDone come after its
			// words: a Say before they are read takes that audio for its own.
			waitEvent(t, o.conv, voice.SpeechEnded)
			done := say(t, o, notice)
			if message, behavior := injected(t, o.conn); message != notice || behavior != "default" {
				t.Fatalf("InjectAgentMessage %q, behavior %q; want the words, default", message, behavior)
			}
			select {
			case err := <-done:
				t.Fatalf("Say returned %v before Deepgram spoke", err)
			case <-time.After(200 * time.Millisecond):
			}
			if audioFirst {
				o.conn.Audio(tone(100*time.Millisecond, 700))
			}
			o.conn.ConversationText("assistant", notice)
			if err := sayResult(t, done); err != nil {
				t.Fatalf("Say: %v", err)
			}
			if e := saidEvent(t, o.conv, notice); e.Speech == asked.Speech {
				t.Errorf("the words are on the question's speech %d; want a reply of their own", e.Speech)
			}
		})
	}
}

// TestARefusedSayReturnsErrSayRefused fails if Say returns anything but
// ErrSayRefused when Deepgram refuses the injection, or if the refusal leaves
// the reply boundary moved: an earlier reply's late words then begin a reply
// of their own. The control is a Say that Deepgram speaks.
func TestARefusedSayReturnsErrSayRefused(t *testing.T) {
	o := open(t, function("dispatch_read"))
	o.conn.ConversationText("assistant", "Do you mean the GARDEN project?")
	o.conn.Audio(tone(100*time.Millisecond, 900))
	o.conn.AgentAudioDone()
	asked := saidEvent(t, o.conv, "Do you mean the GARDEN project?")
	waitEvent(t, o.conv, voice.SpeechEnded)
	done := say(t, o, notice)
	injected(t, o.conn)
	o.conn.InjectionRefused()
	if err := sayResult(t, done); !errors.Is(err, voice.ErrSayRefused) {
		t.Fatalf("Say: %v; want ErrSayRefused", err)
	}
	o.conn.ConversationText("assistant", "Shall I?")
	if e := saidEvent(t, o.conv, "Shall I?"); e.Speech != asked.Speech {
		t.Errorf("the question's late words are on speech %d, the question on %d; want the same reply", e.Speech, asked.Speech)
	}
	done = say(t, o, notice)
	injected(t, o.conn)
	o.conn.ConversationText("assistant", notice)
	if err := sayResult(t, done); err != nil {
		t.Fatalf("control: Say: %v", err)
	}
}

// TestSayEndsWithItsContextOrSession fails if Say waits on past its context
// or the session's end when Deepgram neither speaks nor refuses.
func TestSayEndsWithItsContextOrSession(t *testing.T) {
	o := open(t, function("dispatch_read"))
	sayer := o.conv.(voice.Sayer)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := sayer.Say(ctx, notice); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Say with a context that ended: %v; want its deadline", err)
	}
	injected(t, o.conn)
	done := say(t, o, notice)
	injected(t, o.conn)
	_ = o.conv.Close()
	if err := sayResult(t, done); !errors.Is(err, ErrClosed) {
		t.Fatalf("Say as the session closed: %v; want ErrClosed", err)
	}
}

// TestSayAsTheSessionEndsSendsNothing fails if a Say made once the session's
// end has begun, before its socket closed, sends Deepgram the words, or
// returns anything but ErrClosed.
func TestSayAsTheSessionEndsSendsNothing(t *testing.T) {
	o := open(t, function("dispatch_read"))
	hold := holdArrival(o.conv.(*session), pauseEnding, 1)
	defer hold.release()
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_ = o.conv.Close()
	}()
	hold.wait(t, "the session's end before its socket closed (pauseEnding)")
	if err := o.conv.(voice.Sayer).Say(context.Background(), notice); !errors.Is(err, ErrClosed) {
		t.Fatalf("Say as the session ended: %v; want ErrClosed", err)
	}
	if f, ok := o.conn.Next(300 * time.Millisecond); ok && f.Type == dgagenttest.InjectAgentMessage {
		t.Fatalf("Say as the session ended sent %s", f.Raw)
	}
	hold.release()
	<-closed
}

// TestASecondSayWhileOneWaitsSendsNothing fails if a Say made while another
// waits for Deepgram sends its words or waits too, or is taken for a refusal,
// which the loop would try again; or if the first Say does not still return
// once Deepgram speaks.
func TestASecondSayWhileOneWaitsSendsNothing(t *testing.T) {
	o := open(t, function("dispatch_read"))
	first := say(t, o, notice)
	injected(t, o.conn)
	if err := sayResult(t, say(t, o, "Nothing was filed.")); err == nil || errors.Is(err, voice.ErrSayRefused) {
		t.Fatalf("a Say while another waits: %v; want an error that is no refusal", err)
	}
	if f, ok := o.conn.Next(300 * time.Millisecond); ok {
		t.Fatalf("the second Say sent %s", f.Raw)
	}
	o.conn.ConversationText("assistant", notice)
	if err := sayResult(t, first); err != nil {
		t.Fatalf("the first Say: %v", err)
	}
}
