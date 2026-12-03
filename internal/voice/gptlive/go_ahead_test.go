package gptlive

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// heldAnswer is an issue's agent's answer, held for "Wispr, go ahead", as the
// office's was on 2026-11-30, which "Wispr, go ahead" never spoke
// (dispatch://INFRA-6916).
const heldAnswer = "I am the agent working ABC-12, and I will put the meeting's notes there once someone confirms."

// pacedDevice takes each frame as fast as a 48 kHz device plays it.
type pacedDevice struct{}

func (pacedDevice) Write(frame []int16) error {
	time.Sleep(time.Duration(len(frame)) * time.Second / 48000)
	return nil
}
func (pacedDevice) Drop() (int, error) { return 0, nil }
func (pacedDevice) Close() error       { return nil }

// heldConcierge holds one agent's answer for the Supervisor, records each
// held answer spoken, and works on any question it is asked until its
// exchange ends.
type heldConcierge struct {
	answers chan voice.PendingAnswer
	spoken  chan string
	tools   *fakeTools
}

func (c *heldConcierge) Tools(*voice.Exchange) voice.ToolRunner         { return c.tools }
func (c *heldConcierge) Heard(context.Context, *voice.Exchange, string) {}
func (c *heldConcierge) Answers() <-chan voice.PendingAnswer            { return c.answers }
func (c *heldConcierge) Spoken(_ context.Context, taskID string) error {
	c.spoken <- taskID
	return nil
}
func (c *heldConcierge) Dropped(context.Context, string) error                   { return nil }
func (c *heldConcierge) Holds(context.Context, string) bool                      { return true }
func (c *heldConcierge) QuestionsAsked() uint64                                  { return 0 }
func (c *heldConcierge) NeverMind(context.Context, string, uint64) (bool, error) { return false, nil }
func (c *heldConcierge) Answer(ctx context.Context, _ *voice.Exchange, _ string, _ voice.SayFunc) error {
	<-ctx.Done()
	return ctx.Err()
}

// officeResult is a result of Deepgram's live transcript as the office's
// arrived: its words at their socket times from start, each by its speaker
// number.
func officeResult(text string, final bool, start float64, speakers ...int) *voice.Transcript {
	now := monoclock.Now()
	t := &voice.Transcript{Text: text, IsFinal: final, SpeechFinal: final, GateOpen: true, At: now.Wall, Mono: now.Mono}
	for i, w := range strings.Fields(text) {
		at := start + 0.4*float64(i)
		speaker := 0
		if i < len(speakers) {
			speaker = speakers[i]
		}
		t.Words = append(t.Words, voice.Word{Text: w, Speaker: speaker, Start: at, End: at + 0.3})
	}
	return t
}

// TestGoAheadSpeaksTheHeldAnswerOverGPTLive fails if "Wispr, go ahead", said
// as the office said it on 2026-11-30, does not end the GPT-Live session its
// own interim "Whisper," opened and speak the held answer in a new one, with
// voice B's own client on the Live stand-in under the real Supervisor and
// speaker output (dispatch://INFRA-6916). GPT-Live delegated 1.2 s after the
// interim, before the transcript held "go ahead", and spoke its own
// acknowledgement; the final, "Whisper," by speaker 0 and "go ahead." by
// speaker 3, came after. Before the fix the go-ahead left that session open,
// no session spoke the answer, and GPT-Live took "go ahead" for a question.
func TestGoAheadSpeaksTheHeldAnswerOverGPTLive(t *testing.T) {
	srv := newLiveServer(t)
	v := newTestVoice(t, srv)
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return pacedDevice{}, 48000, nil }})
	t.Cleanup(func() { _ = out.Close() })
	c := &heldConcierge{answers: make(chan voice.PendingAnswer, 1), spoken: make(chan string, 1), tools: newFakeTools(voice.AnswerResult{})}
	ready := make(chan struct{}, 1)
	sup := voice.NewSupervisor(&voice.SupervisorConfig{
		Voice:        func() (voice.Voice, error) { return v, nil },
		Concierge:    c,
		Speaker:      voice.SpeakerOf(out),
		WakePhrases:  []string{"Wispr", "Ghost Wispr"},
		Session:      func() string { return "sess-1" },
		Red:          func() bool { return true },
		Enabled:      func() bool { return true },
		Tap:          voice.NewTap(),
		IdleWait:     time.Minute,
		FollowUpWait: time.Minute,
		Notify: func(kind, _ string) {
			if kind == voice.EventAnswerReady {
				select {
				case ready <- struct{}{}:
				default:
				}
			}
		},
		Logf: t.Logf,
	})
	t.Cleanup(sup.Close)
	// The answer says no asked time, as one a room word followed does: it
	// waits for the invitation.
	c.answers <- voice.PendingAnswer{TaskID: "t1", SessionID: "sess-1", IssueKey: "ABC-12", Text: heldAnswer}
	select {
	case <-ready:
	case <-time.After(testWait):
		t.Fatal("the Supervisor did not take the held answer")
	}

	sup.OnTranscript(officeResult("Whisper,", false, 571.25, 0))
	wake := srv.conn()
	wake.start()
	wake.delegate("item_1")
	if ev := wake.expect(evThinkingAppend); ev.DelegationID == nil || *ev.DelegationID != "item_1" {
		t.Fatalf("control: the client did not take the delegation (it cancels GPT-Live's own acknowledgement): %s", ev.raw)
	}
	wake.speak("Sure, let me check on that.") // GPT-Live's own acknowledgement plays all the same
	sup.OnTranscript(officeResult("Whisper, go ahead.", true, 571.25, 0, 3, 3))
	wake.closed()

	held := srv.conn()
	held.start()
	for {
		if ev := held.expect(evCommentaryAppend); strings.Contains(ev.Content, "I am the agent working ABC-12") {
			break
		}
	}
	held.speak(heldAnswer)
	select {
	case task := <-c.spoken:
		if task != "t1" {
			t.Fatalf("recorded %q as spoken, want the held answer's task", task)
		}
	case <-time.After(testWait):
		t.Fatal("the held answer was not recorded as spoken once GPT-Live spoke it")
	}
}
