package voice_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tts"
)

// gatedEngine synthesises 20 ms of audio for each text, firstFrames times
// as much for the text first (once, when set), then holds the text's
// synthesis open until its gate closes: first's gate for the text first,
// later's for every other; a nil gate holds nothing.
type gatedEngine struct {
	first         string
	firstFrames   int
	first_, later <-chan struct{}
	once          sync.Once
}

func (*gatedEngine) Name() string { return "gated" }
func (*gatedEngine) Format() audio.AudioFormat {
	return audio.AudioFormat{SampleRate: 24000, Channels: 1, Encoding: audio.EncodingPCM16}
}

func (e *gatedEngine) Stream(ctx context.Context, text string, emit func([]byte) error) error {
	pcm := make([]byte, 960) // 20 ms at 24 kHz mono
	for i := 0; i < len(pcm); i += 2 {
		pcm[i], pcm[i+1] = 0x20, 0x03
	}
	frames, gate := 1, e.later
	if text == e.first {
		isFirst := false
		e.once.Do(func() { isFirst = true })
		if isFirst {
			frames, gate = max(e.firstFrames, 1), e.first_
		}
	}
	for range frames {
		if err := emit(pcm); err != nil {
			return err
		}
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// beganSpeaker is the unit's speaker that hands each playback begun on the
// voice input to began.
type beganSpeaker struct {
	voice.Speaker
	out   *audio.Output
	began chan *audio.Playback
}

func (s *beganSpeaker) Begin(input string, owner any) voice.Playback {
	pb := s.Speaker.Begin(input, owner)
	if input == audio.InputVoice {
		s.began <- pb.(*audio.Playback)
	}
	return pb
}

// heldScript is the Concierge whose answer takes held answer first (task
// firstID) and says it as a holder's answer, then, when second is set, says
// it too (taken as task secondID, when set, and said with secondMode), and
// works on until its context ends.
type heldScript struct {
	first, second     string
	firstID, secondID string
	secondMode        voice.SayMode
	asks              chan string
	xs                chan *voice.Exchange
	queued            chan error
	answers           chan voice.PendingAnswer
	mu                sync.Mutex
	spoken            []string
}

func newHeldScript(first, firstID string) *heldScript {
	return &heldScript{first: first, firstID: firstID, asks: make(chan string, 8), xs: make(chan *voice.Exchange, 8), queued: make(chan error, 8), answers: make(chan voice.PendingAnswer, 8)}
}

func (*heldScript) Heard(context.Context, *voice.Exchange, string)          {}
func (c *heldScript) Answers() <-chan voice.PendingAnswer                   { return c.answers }
func (*heldScript) QuestionsAsked() uint64                                  { return 0 }
func (*heldScript) NeverMind(context.Context, string, uint64) (bool, error) { return false, nil }
func (*heldScript) Dropped(context.Context, string) error                   { return nil }
func (*heldScript) Holds(context.Context, string) bool                      { return true }
func (c *heldScript) Spoken(_ context.Context, id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.spoken = append(c.spoken, id)
	return nil
}

func (c *heldScript) spokenIDs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.spoken)
}

func (c *heldScript) Answer(ctx context.Context, x *voice.Exchange, turn string, say voice.SayFunc) error {
	c.asks <- turn
	c.xs <- x
	x.TakeHeld(voice.PendingAnswer{TaskID: c.firstID, SessionID: x.SessionID, Text: c.first})
	err := say(ctx, c.first, voice.Answer)
	c.queued <- err
	if err != nil {
		return err
	}
	if c.second != "" {
		if c.secondID != "" {
			x.TakeHeld(voice.PendingAnswer{TaskID: c.secondID, SessionID: x.SessionID, Text: c.second})
		}
		err := say(ctx, c.second, c.secondMode)
		c.queued <- err
		if err != nil {
			return err
		}
	}
	<-ctx.Done()
	return ctx.Err()
}

// waitingIDs is the held answers on the floor, by task.
func waitingIDs(f voice.Floor) []string {
	var ids []string
	for _, w := range f.Waiting {
		if !w.Hand {
			ids = append(ids, w.TaskID)
		}
	}
	slices.Sort(ids)
	return ids
}

func until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for " + what)
		}
	}
}

// TestAHeldReplyIsHeardOnceItsOwnLastFramePlayed (real voice A over a real
// audio.Output) fails if a held reply whose 20 ms played to its end is heard
// only when the later speech in voice A's speech group ends, a fact or a
// second held reply after it, so that a stop during that later speech puts
// the reply the room heard back on the floor (Sol's third review of #225,
// finding 2). Its completion is its own playback's: Played past its own
// offset and length. The control: no later speech.
func TestAHeldReplyIsHeardOnceItsOwnLastFramePlayed(t *testing.T) {
	for _, next := range []string{"control: no later speech", "a later fact", "a second held reply"} {
		t.Run(next, func(t *testing.T) {
			const first = "The first reply is ready."
			c := newHeldScript(first, "first")
			switch next {
			case "a later fact":
				c.second, c.secondMode = "The second reply is ready.", voice.Fact
			case "a second held reply":
				c.second, c.secondMode, c.secondID = "The second reply is ready.", voice.Answer, "second"
			}
			firstGate, laterGate := make(chan struct{}), make(chan struct{})
			releaseFirst, releaseLater := sync.OnceFunc(func() { close(firstGate) }), sync.OnceFunc(func() { close(laterGate) })
			engine := &gatedEngine{first: first, first_: firstGate, later: laterGate}
			opening := make(chan struct{})
			open := sync.OnceFunc(func() { close(opening) })
			stream := &countingStream{}
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
				<-opening
				return stream, 24000, nil
			}})
			speaker := &beganSpeaker{Speaker: voice.SpeakerOf(out), out: out, began: make(chan *audio.Playback, 8)}
			ready := make(chan struct{}, 8)
			v := tts.New(engine)
			sup := voice.NewSupervisor(&voice.SupervisorConfig{
				Voice: func() (voice.Voice, error) { return v, nil }, Concierge: c, Speaker: speaker,
				WakePhrases: []string{"Wispr"}, Session: func() string { return "meeting-1" }, Red: func() bool { return true },
				ReplayWindow: time.Minute, FollowUpWait: time.Minute, TurnWait: time.Minute,
				Notify: func(event, _ string) {
					if event == voice.EventAnswerReady {
						ready <- struct{}{}
					}
				},
				Logf: t.Logf,
			})
			t.Cleanup(func() {
				releaseFirst()
				releaseLater()
				open()
				sup.Close()
				if err := out.Close(); err != nil {
					t.Errorf("Output.Close: %v", err)
				}
			})
			c.answers <- voice.PendingAnswer{TaskID: c.firstID, SessionID: "meeting-1", Text: c.first}
			within(t, "the first held answer's announcement", ready)
			if c.secondID != "" {
				c.answers <- voice.PendingAnswer{TaskID: c.secondID, SessionID: "meeting-1", Text: c.second}
				within(t, "the second held answer's announcement", ready)
			}
			captured := time.Now().Add(-10 * time.Second)
			sup.OnTranscript(capturedFinal("Wispr, read the replies and check the budget.", captured, 10))
			within(t, "the turn", c.asks)
			x := within(t, "the exchange", c.xs)
			if err := within(t, "the first reply queued", c.queued); err != nil {
				t.Fatal(err)
			}
			pb := within(t, "the voice's playback", speaker.began)
			releaseFirst()
			later, wantLater := pb, 20*time.Millisecond
			if c.second != "" {
				if err := within(t, "the later speech queued", c.queued); err != nil {
					t.Fatal(err)
				}
				select {
				case later = <-speaker.began:
				default:
					wantLater = 40 * time.Millisecond // in the same playback
				}
			}
			open()
			until(t, "the first reply's audio, and the later speech's first frame, taken by the output", func() bool {
				return pb.Played() >= 20*time.Millisecond && later.Played() >= wantLater
			})
			until(t, "the first reply recorded heard while the later speech plays on", func() bool { return slices.Contains(c.spokenIDs(), "first") })
			sup.OnTranscript(capturedFinal("Wispr, stop.", captured.Add(4*time.Second), 30))
			var want []string
			if c.secondID != "" {
				want = []string{"second"}
			}
			until(t, "the floor after the stop", func() bool { return slices.Equal(waitingIDs(x.Floor()), want) })
			time.Sleep(100 * time.Millisecond)
			if got := waitingIDs(x.Floor()); !slices.Equal(got, want) {
				t.Errorf("after the stop, %q wait, want %q: the reply the room heard came back", got, want)
			}
			if got := c.spokenIDs(); !slices.Equal(got, []string{"first"}) {
				t.Errorf("recorded heard %q, want the first reply once", got)
			}
		})
	}
}

// TestAHeldReplyNoneOfWhichPlayedIsNeverHeard (real voice A over a real
// audio.Output, whose stream is still opening) fails if a held reply with no
// frame played is recorded heard when a stop comes past ReplayWindow from
// when its audio was queued: the window counts the reply's played audio, not
// the time since its queueing (Sol's third review of #225, finding 3). It
// goes back on the floor, and its announcement adds no second entry. The
// control: a stop inside the window.
func TestAHeldReplyNoneOfWhichPlayedIsNeverHeard(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(map[bool]string{false: "control: a stop inside the window", true: "a stop past the window"}[late], func(t *testing.T) {
			const first = "The first reply is ready."
			c := newHeldScript(first, "first")
			opening := make(chan struct{})
			open := sync.OnceFunc(func() { close(opening) })
			stream := &countingStream{}
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
				<-opening
				return stream, 24000, nil
			}})
			speaker := &beganSpeaker{Speaker: voice.SpeakerOf(out), out: out, began: make(chan *audio.Playback, 8)}
			v := tts.New(&gatedEngine{first: first})
			window := time.Minute
			if late {
				window = 50 * time.Millisecond
			}
			sup := voice.NewSupervisor(&voice.SupervisorConfig{
				Voice: func() (voice.Voice, error) { return v, nil }, Concierge: c, Speaker: speaker,
				WakePhrases: []string{"Wispr"}, Session: func() string { return "meeting-1" }, Red: func() bool { return true },
				ReplayWindow: window, FollowUpWait: time.Minute, TurnWait: time.Minute, Logf: t.Logf,
			})
			t.Cleanup(func() {
				open()
				sup.Close()
				if err := out.Close(); err != nil {
					t.Errorf("Output.Close: %v", err)
				}
			})
			captured := time.Now().Add(-10 * time.Second)
			sup.OnTranscript(capturedFinal("Wispr, read the first reply.", captured, 10))
			within(t, "the turn", c.asks)
			x := within(t, "the exchange", c.xs)
			if err := within(t, "the reply queued", c.queued); err != nil {
				t.Fatal(err)
			}
			pb := within(t, "the voice's playback", speaker.began)
			if late {
				time.Sleep(3 * window)
			}
			if pb.Played() != 0 || stream.writes.Load() != 0 {
				t.Fatalf("control: %v played and %d writes before the stream opened", pb.Played(), stream.writes.Load())
			}
			sup.OnTranscript(capturedFinal("Wispr, stop.", captured.Add(3*time.Second), 30))
			until(t, "the reply back on the floor", func() bool { return slices.Equal(waitingIDs(x.Floor()), []string{"first"}) })
			time.Sleep(100 * time.Millisecond)
			if got := c.spokenIDs(); len(got) != 0 {
				t.Errorf("no frame of it played, and it was recorded heard: %v", got)
			}
			c.answers <- voice.PendingAnswer{TaskID: "first", SessionID: "meeting-1", Text: first}
			time.Sleep(100 * time.Millisecond)
			if got := waitingIDs(x.Floor()); !slices.Equal(got, []string{"first"}) {
				t.Errorf("after its announcement, %q wait, want the one reply", got)
			}
		})
	}
}

// fastStream is a playback stream that takes each write at once, so the
// output runs as far ahead of the wall clock as it may.
type fastStream struct{}

func (fastStream) Write([]int16) error { return nil }
func (fastStream) Drop() (int, error)  { return 0, nil }
func (fastStream) Close() error        { return nil }

// TestAStopSettlesAHeldReplyThatPlayedToItsEnd (real voice A over a real
// audio.Output) fails if a held reply whose last frame has played goes back
// on the floor when a stop comes while the Supervisor's own wait for its end
// still runs: the output may take audio up to 100 ms ahead of the wall
// clock, and the wait sleeps the audio time left. The stop reads the reply's
// end against what played (Sol's fourth review of #225, finding 3). The case
// holds that wait until the test ends (HoldHeldWaits), so the stop lands in
// it on every run. The control: with the real wait, a stop after the reply
// was recorded heard.
func TestAStopSettlesAHeldReplyThatPlayedToItsEnd(t *testing.T) {
	for _, held := range []bool{false, true} {
		t.Run(map[bool]string{false: "control: a stop once it was recorded heard", true: "a stop while the wait for its end runs"}[held], func(t *testing.T) {
			const first = "The first reply is ready."
			var waits <-chan time.Duration
			if held {
				waits = voice.HoldHeldWaits(t)
			}
			c := newHeldScript(first, "first")
			c.second, c.secondMode = "The later fact is ready.", voice.Fact
			firstGate, laterGate := make(chan struct{}), make(chan struct{})
			releaseFirst, releaseLater := sync.OnceFunc(func() { close(firstGate) }), sync.OnceFunc(func() { close(laterGate) })
			opening := make(chan struct{})
			open := sync.OnceFunc(func() { close(opening) })
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
				<-opening
				return fastStream{}, 24000, nil
			}})
			speaker := &beganSpeaker{Speaker: voice.SpeakerOf(out), out: out, began: make(chan *audio.Playback, 8)}
			v := tts.New(&gatedEngine{first: first, firstFrames: 8, first_: firstGate, later: laterGate})
			sup := voice.NewSupervisor(&voice.SupervisorConfig{
				Voice: func() (voice.Voice, error) { return v, nil }, Concierge: c, Speaker: speaker,
				WakePhrases: []string{"Wispr"}, Session: func() string { return "meeting-1" }, Red: func() bool { return true },
				ReplayWindow: time.Minute, FollowUpWait: time.Minute, TurnWait: time.Minute, Logf: t.Logf,
			})
			t.Cleanup(func() {
				releaseFirst()
				releaseLater()
				open()
				sup.Close()
				if err := out.Close(); err != nil {
					t.Errorf("Output.Close: %v", err)
				}
			})
			captured := time.Now().Add(-10 * time.Second)
			sup.OnTranscript(capturedFinal("Wispr, read the reply and check the budget.", captured, 10))
			within(t, "the turn", c.asks)
			x := within(t, "the exchange", c.xs)
			if err := within(t, "the reply queued", c.queued); err != nil {
				t.Fatal(err)
			}
			pb := within(t, "the voice's playback", speaker.began)
			releaseFirst() // its 160 ms are written: its last frame's offset is known
			if err := within(t, "the later fact queued", c.queued); err != nil {
				t.Fatal(err)
			}
			if held {
				// The wait for the reply's end began with nothing played: it
				// waits the reply's whole 160 ms, and holds past the stop.
				if d := within(t, "the wait for the reply's end", waits); d != 160*time.Millisecond {
					t.Fatalf("control: the wait began with %v left, want the reply's 160 ms", d)
				}
			}
			open()
			until(t, "the reply's 160 ms taken by the output", func() bool { return pb.Played() >= 160*time.Millisecond })
			if !held {
				until(t, "the reply recorded heard", func() bool { return slices.Equal(c.spokenIDs(), []string{"first"}) })
			}
			sup.OnTranscript(capturedFinal("Wispr, stop.", captured.Add(4*time.Second), 30))
			time.Sleep(200 * time.Millisecond)
			if got := waitingIDs(x.Floor()); len(got) != 0 {
				t.Errorf("after the stop, %q wait: the reply that played to its end came back", got)
			}
			if got := c.spokenIDs(); !slices.Equal(got, []string{"first"}) {
				t.Errorf("recorded heard %q, want the reply once", got)
			}
		})
	}
}
