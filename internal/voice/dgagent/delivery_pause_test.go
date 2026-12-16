package dgagent

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// Deterministic pauses: the real session and Output, held at each handoff
// of a reply's audio where a goroutine can be overtaken, and a hold or the
// room's cut let in there.

// pauser holds the player, or a settle watch, the first time it reaches
// point.
type pauser struct {
	once, released sync.Once
	reached        chan uint64
	resume         chan struct{}
}

func pauseOnce(t *testing.T, o *opened, point pausePoint) *pauser {
	p := &pauser{reached: make(chan uint64, 1), resume: make(chan struct{})}
	fn := pauseFunc(func(at pausePoint, sp *speech) {
		if at == point {
			p.once.Do(func() { p.reached <- sp.id; <-p.resume })
		}
	})
	o.conv.(*session).pause.Store(&fn)
	t.Cleanup(p.release)
	return p
}

func (p *pauser) wait(t *testing.T, what string) uint64 {
	t.Helper()
	select {
	case id := <-p.reached:
		return id
	case <-time.After(testWait):
		t.Fatalf("the session never reached %s", what)
		return 0
	}
}

func (p *pauser) release() { p.released.Do(func() { close(p.resume) }) }

// holdCase is what a pause test lets in while the session is held: nothing,
// a plain hold, an act's hold, or the room's cut; and the outcome it wants.
type holdCase struct {
	name string
	do   func(t *testing.T, o *opened)
	want voice.Outcome
}

var holdCases = []holdCase{
	{"control", nil, voice.OutcomeConfirmed},
	{"plain hold", func(_ *testing.T, o *opened) { o.conv.HoldAudio(true) }, voice.OutcomeHeld},
	{"act hold", func(_ *testing.T, o *opened) { o.conv.(voice.AudioHoldMode).HoldAudioMode(true, true) }, voice.OutcomeUnknown},
}

// TestAHoldAtEachHandoffOfTheAudioIsDecidedOnce fails if, with the player
// held after next() took the reply's audio from the queue and before its
// Playback begins, after the Playback begins and before the first write, or
// between two writes of one message, a plain hold does not make the sealed
// reply held, an act's hold does not make it unknown before the player
// writes again, or with neither the reply is not confirmed once it played;
// or if a decision is made twice (talkLog), or the held reply's audio plays
// past the hold.
func TestAHoldAtEachHandoffOfTheAudioIsDecidedOnce(t *testing.T) {
	const words = "The paused reply."
	for _, point := range []struct {
		name  string
		point pausePoint
	}{
		{"after next before the Playback", pauseTaken},
		{"before the first write", pauseBegun},
		{"between two writes", pauseWrote},
	} {
		for _, c := range holdCases {
			t.Run(point.name+"/"+c.name, func(t *testing.T) {
				o, d := openSampleOutput(t, false)
				pause := pauseOnce(t, o, point.point)
				l := newTalkLog(t, o)
				reply := samplePattern(0x3301, OutputRate*6/100) // three writes of 20 ms
				o.conn.ConversationText("assistant", words)
				o.conn.Audio(pcm16(reply...))
				o.conn.AgentAudioDone()
				id := pause.wait(t, point.name)
				l.barrier()
				if got := replyOutcome(o, id); got != 0 {
					t.Fatalf("the reply is %s while the player is held, want undecided", outcomeName(got))
				}
				if c.do == nil {
					pause.release()
				} else {
					// A hold waits for the write the player is in; its
					// decision does not.
					held := make(chan struct{})
					go func() { c.do(t, o); close(held) }()
					if c.want == voice.OutcomeUnknown {
						eventually(t, "the act's hold to decide before the player writes again", func() bool { return replyOutcome(o, id) == voice.OutcomeUnknown })
					}
					pause.release()
					<-held
				}
				if got := l.decided(words); got != c.want {
					t.Fatalf("the reply is %s, want %s", outcomeName(got), outcomeName(c.want))
				}
				if savedHolds(o.conv, words) != (c.want == voice.OutcomeConfirmed) {
					t.Fatalf("Saved() = %+v; want the words in it only when confirmed", o.conv.Saved())
				}
				played := countPatternSamples(d.played(), 0x3301)
				switch {
				case c.do == nil && played != len(reply):
					t.Fatalf("control: %d of %d samples played", played, len(reply))
				case c.do != nil && point.point != pauseWrote && played != 0:
					t.Fatalf("%d samples played after the hold", played)
				case c.do != nil && played > speechFrame/2:
					t.Fatalf("%d samples played after the hold, more than the write before it", played)
				}
			})
		}
	}
}

// TestNothingConfirmsWhileTheDeviceWriteIsUnderWay fails if a sealed reply,
// all of whose audio the Output holds, is decided while the device's write
// of its first frame has not returned, though the mixer has taken it; or if
// a hold then decides it other than a plain hold's held and an act's
// unknown, or the control does not confirm once the write returns.
func TestNothingConfirmsWhileTheDeviceWriteIsUnderWay(t *testing.T) {
	const words = "A reply the device has not taken yet."
	for _, c := range holdCases {
		t.Run(c.name, func(t *testing.T) {
			o, d := openSampleOutput(t, true)
			l := newTalkLog(t, o)
			o.conn.ConversationText("assistant", words)
			o.conn.Audio(pcm16(samplePattern(0x3301, OutputRate*6/100)...))
			o.conn.AgentAudioDone()
			waitDevice(t, d)
			l.barrier()
			e, _ := l.fragment(words)
			eventually(t, "the Output to hold all of the reply", func() bool { return rvReply(o, 0).written == OutputRate*6/100 })
			time.Sleep(200 * time.Millisecond)
			if got := replyOutcome(o, e.Speech); got != 0 {
				t.Fatalf("the reply is %s while the device's write is under way, want undecided", outcomeName(got))
			}
			if c.do != nil {
				c.do(t, o)
			}
			d.openGate()
			if got := l.decided(words); got != c.want {
				t.Fatalf("the reply is %s, want %s", outcomeName(got), outcomeName(c.want))
			}
		})
	}
}

// silenceGate is a device that takes every frame at the voice rate, but
// holds the first silent frame after a voiced one until it is opened: the
// Output's written position stops just past the reply, so none of the
// reply's last frames passes the history a Drop can give back.
type silenceGate struct {
	*sampleDevice
	mu      sync.Mutex
	voiced  bool
	blocked chan struct{}
	open    chan struct{}
	once    sync.Once
	opened  sync.Once
}

func (g *silenceGate) Write(frame []int16) error {
	voiced := slices.ContainsFunc(frame, func(v int16) bool { return v != 0 })
	g.mu.Lock()
	hold := !voiced && g.voiced
	g.voiced = g.voiced || voiced
	g.mu.Unlock()
	if hold {
		g.once.Do(func() { close(g.blocked) })
		<-g.open
	}
	return g.sampleDevice.Write(frame)
}

func (g *silenceGate) release() { g.opened.Do(func() { close(g.open) }) }

// TestNothingConfirmsBeforeATakeBackSettles fails if a sealed reply whose
// every frame the device took, but within the history a Cancel's Drop can
// give back, is confirmed before the stream writes past it; or if a Cancel
// of the voice input then, its take-back still to come, lets it confirm: it
// is unknown. An act's hold makes it unknown too. A plain hold cuts nothing
// of a reply the mixer has all taken, so the control and the plain hold
// confirm once the stream goes on.
func TestNothingConfirmsBeforeATakeBackSettles(t *testing.T) {
	const words = "A reply the device may still give back."
	cases := []holdCase{
		holdCases[0],
		{"plain hold", holdCases[1].do, voice.OutcomeConfirmed},
		holdCases[2],
		{"the voice input's Cancel", func(_ *testing.T, o *opened) { o.conv.(*session).out.Cancel(audio.InputVoice) }, voice.OutcomeUnknown},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := &silenceGate{sampleDevice: newSampleDevice(false), blocked: make(chan struct{}), open: make(chan struct{})}
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return g, OutputRate, nil }})
			t.Cleanup(func() { _ = out.Close() })
			t.Cleanup(g.release)
			o := openWith(t, Config{}, voice.Start{SessionID: "take-back", Out: out})
			l := newTalkLog(t, o)
			reply := samplePattern(0x3301, OutputRate*6/100)
			o.conn.ConversationText("assistant", words)
			o.conn.Audio(pcm16(reply...))
			o.conn.AgentAudioDone()
			select {
			case <-g.blocked:
			case <-time.After(testWait):
				t.Fatal("the device never took the frame after the reply")
			}
			l.barrier()
			if n := countPatternSamples(g.played(), 0x3301); n != len(reply) {
				t.Fatalf("fixture: the device took %d of %d samples", n, len(reply))
			}
			e, _ := l.fragment(words)
			time.Sleep(100 * time.Millisecond)
			if got := replyOutcome(o, e.Speech); got != 0 {
				t.Fatalf("the reply is %s within the device's history, want undecided", outcomeName(got))
			}
			if c.do != nil {
				c.do(t, o)
				if got := replyOutcome(o, e.Speech); got == voice.OutcomeConfirmed {
					t.Fatal("the reply is confirmed with a take-back still to come")
				}
			}
			g.release()
			if got := l.decided(words); got != c.want {
				t.Fatalf("the reply is %s, want %s", outcomeName(got), outcomeName(c.want))
			}
		})
	}
}

// TestADelayedSettleWatchAfterNewerActivityKeepsTheConfirmation fails if a
// reply whose audio has all settled, but whose settle watch is held after it
// woke and before it decides, is made unknown by an act's hold, the room's
// cut or a plain hold that comes meanwhile: each reads the Output's own
// account first and confirms it, and the watch, when it goes on, decides
// nothing twice. While the watch is held, the reply is undecided.
func TestADelayedSettleWatchAfterNewerActivityKeepsTheConfirmation(t *testing.T) {
	const words = "A reply that played whole."
	for _, c := range []struct {
		name string
		do   func(t *testing.T, o *opened)
	}{
		{"control", nil},
		{"act hold", func(_ *testing.T, o *opened) { o.conv.(voice.AudioHoldMode).HoldAudioMode(true, true) }},
		{"room cut", func(t *testing.T, o *opened) { o.conn.UserStartedSpeaking(); wireBarrier(t, o) }},
		{"plain hold", func(_ *testing.T, o *opened) { o.conv.HoldAudio(true) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			o, d := openSampleOutput(t, false)
			pause := pauseOnce(t, o, pauseSettled)
			l := newTalkLog(t, o)
			reply := samplePattern(0x3301, OutputRate*6/100)
			o.conn.ConversationText("assistant", words)
			o.conn.Audio(pcm16(reply...))
			o.conn.AgentAudioDone()
			id := pause.wait(t, "the settle watch's wake")
			if n := countPatternSamples(d.played(), 0x3301); n != len(reply) {
				t.Fatalf("fixture: %d of %d samples at the device", n, len(reply))
			}
			l.barrier()
			if got := replyOutcome(o, id); got != 0 {
				t.Fatalf("the reply is %s with its watch held, want undecided", outcomeName(got))
			}
			if c.do != nil {
				c.do(t, o)
			}
			pause.release()
			if got := l.decided(words); got != voice.OutcomeConfirmed {
				t.Fatalf("the reply is %s, want confirmed", outcomeName(got))
			}
			l.barrier()
			if !savedHolds(o.conv, words) {
				t.Fatalf("Saved() lost the confirmed reply: %+v", o.conv.Saved())
			}
		})
	}
}

// TestARoomCutBeforeTheAgentAudioDoneIsUnknownWhateverPlayed fails if a
// reply the room spoke over once all of its audio so far had played, but
// before its AgentAudioDone, is anything but unknown when that
// AgentAudioDone then comes with no more audio: Deepgram stopped it, and a
// reply the room cuts is unknown as a whole (decision 8). Nothing restores
// it. The control's AgentAudioDone comes before the cut: it is confirmed.
func TestARoomCutBeforeTheAgentAudioDoneIsUnknownWhateverPlayed(t *testing.T) {
	const words = "A reply the room spoke over."
	for _, sealed := range []bool{true, false} {
		name := "control: AgentAudioDone before the cut"
		if !sealed {
			name = "the cut before AgentAudioDone"
		}
		t.Run(name, func(t *testing.T) {
			o, d := openSampleOutput(t, false)
			l := newTalkLog(t, o)
			reply := samplePattern(0x3301, OutputRate*6/100)
			o.conn.ConversationText("assistant", words)
			o.conn.Audio(pcm16(reply...))
			eventually(t, "the device to take the whole reply", func() bool { return countPatternSamples(d.played(), 0x3301) == len(reply) })
			if sealed {
				o.conn.AgentAudioDone()
			}
			o.conn.UserStartedSpeaking()
			if !sealed {
				o.conn.AgentAudioDone()
			}
			l.barrier()
			want := voice.OutcomeConfirmed
			if !sealed {
				want = voice.OutcomeUnknown
			}
			if got := l.decided(words); got != want || savedHolds(o.conv, words) != sealed {
				t.Fatalf("the reply is %s, saved %v; want %s", outcomeName(got), savedHolds(o.conv, words), outcomeName(want))
			}
		})
	}
}
