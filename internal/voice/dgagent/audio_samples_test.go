package dgagent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent/dgagenttest"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// sampleDevice records what the real Output's mixer hands to the device.
// Running at the voice rate avoids resampling, so every PCM sample can be
// compared exactly. A blocked first write has not yet been accepted.
type sampleDevice struct {
	mu      sync.Mutex
	samples []int16
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	unblock sync.Once
}

func newSampleDevice(block bool) *sampleDevice {
	d := &sampleDevice{entered: make(chan struct{}), release: make(chan struct{})}
	if !block {
		d.unblock.Do(func() { close(d.release) })
	}
	return d
}

func (d *sampleDevice) Write(frame []int16) error {
	if slices.ContainsFunc(frame, func(v int16) bool { return v != 0 }) {
		d.once.Do(func() { close(d.entered) })
		<-d.release
	}
	time.Sleep(time.Duration(len(frame)) * time.Second / OutputRate)
	d.mu.Lock()
	d.samples = append(d.samples, frame...)
	d.mu.Unlock()
	return nil
}

func (d *sampleDevice) Drop() (int, error) { return 0, nil }

// Delay is the device's account: it holds nothing it took, so 0 (#274's
// settlePlayed settles a frame once the stream wrote the history past it).
func (d *sampleDevice) Delay() (time.Duration, error) { return 0, nil }
func (d *sampleDevice) Close() error                  { return nil }

func (d *sampleDevice) openGate() { d.unblock.Do(func() { close(d.release) }) }

// played removes only mixer-inserted silence; the fixtures never contain zero.
func (d *sampleDevice) played() []int16 {
	d.mu.Lock()
	defer d.mu.Unlock()
	got := make([]int16, 0, len(d.samples))
	for _, sample := range d.samples {
		if sample != 0 {
			got = append(got, sample)
		}
	}
	return got
}

func openSampleOutput(t *testing.T, block bool, functions ...tools.Function) (*opened, *sampleDevice) {
	t.Helper()
	d := newSampleDevice(block)
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return d, OutputRate, nil
	}})
	t.Cleanup(func() { _ = out.Close() })
	o := openWith(t, Config{}, voice.Start{SessionID: "sample-test", Out: out, Functions: functions})
	// Release even after a fatal assertion, before closing the conversation/output.
	t.Cleanup(d.openGate)
	return o, d
}

func waitDevice(t *testing.T, d *sampleDevice) {
	t.Helper()
	select {
	case <-d.entered:
	case <-time.After(testWait):
		t.Fatal("device never received audio")
	}
}

// samplePattern uses both bytes of each sample, and changes within every
// frame, so swapped bytes, missing frames and frame reordering are visible.
func samplePattern(base int16, count int) []int16 {
	samples := make([]int16, count)
	for i := range samples {
		samples[i] = base + int16(i%251)
	}
	return samples
}

func sendSampleReply(o *opened, order []string, text string, samples []int16) {
	pcm := pcm16(samples...)
	for _, part := range order {
		switch part {
		case "text":
			o.conn.ConversationText("assistant", text)
		case "audio":
			// Split inside a sample and well inside a 20 ms output frame.
			o.conn.Audio(pcm[:1001])
			o.conn.Audio(pcm[1001:])
		case "done":
			o.conn.AgentAudioDone()
		}
	}
}

// TestQueuedRepliesReachTheDeviceInOrder catches byte corruption, frame loss,
// reversed reply queues, and completion announced before device acceptance.
func TestQueuedRepliesReachTheDeviceInOrder(t *testing.T) {
	orders := []struct {
		name  string
		parts []string
	}{
		{"text_audio_done", []string{"text", "audio", "done"}},
		{"audio_text_done", []string{"audio", "text", "done"}},
		{"audio_done_text", []string{"audio", "done", "text"}},
	}
	for _, order := range orders {
		t.Run(order.name, func(t *testing.T) {
			o, d := openSampleOutput(t, true)
			first := samplePattern(0x1201, OutputRate*3/10)
			second := samplePattern(0x2401, OutputRate*3/10)
			third := samplePattern(0x3601, OutputRate*3/10)
			sendSampleReply(o, order.parts, "First reply.", first)
			waitDevice(t, d)
			o.conn.ConversationText("user", "Second question.")
			sendSampleReply(o, order.parts, "Second reply.", second)
			o.conn.ConversationText("user", "Third question.")
			sendSampleReply(o, order.parts, "Third reply.", third)
			// A user message after all replies is a wire-order barrier: the
			// reader has processed every audio and done before it emits Heard.
			o.conn.ConversationText("user", "All replies queued.")
			deadline := time.NewTimer(testWait)
			defer deadline.Stop()
		awaitBarrier:
			for {
				select {
				case e, ok := <-o.conv.Events():
					if !ok {
						t.Fatal("events closed before all replies were queued")
					}
					if e.Kind == voice.SpeechEnded {
						t.Fatalf("speech ended before blocked output accepted audio: %+v", e)
					}
					if e.Kind == voice.Heard && e.Text == "All replies queued." {
						break awaitBarrier
					}
				case <-deadline.C:
					t.Fatal("no barrier after all replies were queued")
				}
			}
			noEvent(t, o.conv, voice.SpeechEnded, 200*time.Millisecond)
			if got := d.played(); len(got) != 0 {
				t.Fatalf("device accepted %d samples while blocked", len(got))
			}
			d.openGate()
			want := append(append(slices.Clone(first), second...), third...)
			eventually(t, "all reply samples at the device", func() bool { return len(d.played()) >= len(want) })
			waitEvent(t, o.conv, voice.SpeechEnded)
			if got := d.played(); !slices.Equal(got, want) {
				t.Fatalf("device samples differ: got %d, want %d; first mismatch at %d", len(got), len(want), firstMismatch(got, want))
			}
		})
	}
}

func firstMismatch(got, want []int16) int {
	for i := range min(len(got), len(want)) {
		if got[i] != want[i] {
			return i
		}
	}
	return min(len(got), len(want))
}

func countPatternSamples(samples []int16, base int16) int {
	n := 0
	for _, sample := range samples {
		if sample >= base && sample <= base+250 {
			n++
		}
	}
	return n
}

// TestInterruptedReplyDiscardsAudioAfterLateText catches a late assistant
// sentence resetting the interruption before the old audio's done message.
func TestInterruptedReplyDiscardsAudioAfterLateText(t *testing.T) {
	o, d := openSampleOutput(t, false)
	old := samplePattern(0x1101, OutputRate)
	late := samplePattern(0x3301, OutputRate/10)
	next := samplePattern(0x5501, OutputRate/5)
	o.conn.ConversationText("assistant", "A long answer.")
	o.conn.Audio(pcm16(old...))
	started := waitEvent(t, o.conv, voice.SpeechStarted)
	o.conn.UserStartedSpeaking()
	ended := waitEvent(t, o.conv, voice.SpeechEnded)
	if ended.Speech != started.Speech {
		t.Fatalf("cut ended speech %d, want %d", ended.Speech, started.Speech)
	}
	o.conn.ConversationText("assistant", "Late words from that answer.")
	lateSaid := waitEvent(t, o.conv, voice.Said)
	if lateSaid.Speech != started.Speech || lateSaid.Text != " Late words from that answer." {
		t.Fatalf("late Said = %+v, want words on interrupted speech %d", lateSaid, started.Speech)
	}
	o.conn.Audio(pcm16(late...))
	o.conn.AgentAudioDone()
	o.conn.ConversationText("user", "A real new question.")
	if e := waitEvent(t, o.conv, voice.Heard); e.Text != "A real new question." {
		t.Fatalf("Heard = %q", e.Text)
	}
	// Let the old in-flight audio reach the device if it was wrongly queued.
	time.Sleep(350 * time.Millisecond)
	sendSampleReply(o, []string{"text", "audio", "done"}, "A new answer.", next)
	eventually(t, "the next reply at the device", func() bool {
		return countPatternSamples(d.played(), 0x5501) >= len(next)
	})
	waitEvent(t, o.conv, voice.SpeechEnded)
	got := d.played()
	for i, sample := range got {
		if sample >= 0x3301 && sample <= 0x3301+250 {
			t.Fatalf("interrupted reply's late sample %#x played at sample %d", sample, i)
		}
	}
	if len(got) < len(next) || !slices.Equal(got[len(got)-len(next):], next) {
		t.Fatalf("subsequent reply did not play completely and in order: got %d samples", len(got))
	}
}

// AudioDone also ends the cut when no user transcript is delivered: ordinary
// model speech after that boundary must not stay muted.
func TestAudioDoneReleasesInterruptedReply(t *testing.T) {
	o, d := openSampleOutput(t, false)
	old := samplePattern(0x1101, OutputRate)
	late := samplePattern(0x3301, OutputRate/10)
	next := samplePattern(0x5501, OutputRate/5)
	o.conn.ConversationText("assistant", "Interrupted.")
	o.conn.Audio(pcm16(old...))
	waitEvent(t, o.conv, voice.SpeechStarted)
	o.conn.UserStartedSpeaking()
	waitEvent(t, o.conv, voice.SpeechEnded)
	o.conn.ConversationText("assistant", "Late words.")
	o.conn.Audio(pcm16(late...))
	o.conn.AgentAudioDone()
	sendSampleReply(o, []string{"audio", "text", "done"}, "A new reply.", next)
	eventually(t, "the reply after audio done", func() bool {
		return countPatternSamples(d.played(), 0x5501) >= len(next)
	})
	waitEvent(t, o.conv, voice.SpeechEnded)
	got := d.played()
	if countPatternSamples(got, 0x3301) != 0 {
		t.Fatal("the interrupted reply's late audio played")
	}
	if len(got) < len(next) || !slices.Equal(got[len(got)-len(next):], next) {
		t.Fatal("the reply after audio done did not play completely")
	}
}

// TestBlockedOutputCancellationAndClose ensures the player's blocked writes
// stop and the queued audio does not leak after cancellation or Close.
func TestBlockedOutputCancellationAndClose(t *testing.T) {
	for _, action := range []string{"interrupt", "close"} {
		t.Run(action, func(t *testing.T) {
			o, d := openSampleOutput(t, true)
			old := samplePattern(0x1201, OutputRate)
			o.conn.ConversationText("assistant", "Long answer.")
			o.conn.Audio(pcm16(old...))
			waitDevice(t, d)
			if action == "interrupt" {
				o.conn.UserStartedSpeaking()
				o.conn.ConversationText("user", "Stop and answer again.")
				waitEvent(t, o.conv, voice.Heard)
			} else {
				closed := make(chan error, 1)
				go func() { closed <- o.conv.Close() }()
				select {
				case err := <-closed:
					if err != nil {
						t.Fatalf("Close: %v", err)
					}
				case <-time.After(testWait):
					t.Fatal("Close waited for the blocked device")
				}
			}
			d.openGate()
			if action == "interrupt" {
				next := samplePattern(0x5401, OutputRate/5)
				sendSampleReply(o, []string{"text", "audio", "done"}, "New reply.", next)
				eventually(t, "the new reply at the device", func() bool { return countPatternSamples(d.played(), 0x5401) >= len(next) })
				waitEvent(t, o.conv, voice.SpeechEnded)
				got := d.played()
				if len(got) < len(next) || !slices.Equal(got[len(got)-len(next):], next) {
					t.Fatalf("new reply was incomplete or reordered: %d samples", len(got))
				}
				got = got[:len(got)-len(next)]
				if len(got) > OutputRate/100 || !slices.Equal(got, old[:len(got)]) {
					t.Fatalf("interrupted audio leaked past its in-flight device frame: %d samples", len(got))
				}
			} else {
				// The one write already handed to the device may complete;
				// no later queued frame may follow it.
				time.Sleep(350 * time.Millisecond)
				got := d.played()
				if len(got) > OutputRate/100 || !slices.Equal(got, old[:len(got)]) {
					t.Fatalf("closed audio leaked past its in-flight device frame: %d samples", len(got))
				}
			}
		})
	}
}

// TestAnInterruptedReplyWithNoTextIsNotPlayedLater fails if a reply whose
// audio came before any of its words, cut when the room spoke over it,
// plays its audio still in flight, or takes the words or the audio of the
// reply after the room's turn and its AgentAudioDone: the next reply must
// play whole, as a speech of its own, with its words on that speech.
func TestAnInterruptedReplyWithNoTextIsNotPlayedLater(t *testing.T) {
	o, d := openSampleOutput(t, false)
	old := samplePattern(0x1101, OutputRate)
	late := samplePattern(0x3301, OutputRate/10)
	next := samplePattern(0x5501, OutputRate/5)
	o.conn.Audio(pcm16(old...)) // its audio, before any of its words
	cut := waitEvent(t, o.conv, voice.SpeechStarted)
	o.conn.UserStartedSpeaking()
	if ended := waitEvent(t, o.conv, voice.SpeechEnded); ended.Speech != cut.Speech {
		t.Fatalf("the cut ended speech %d, want %d", ended.Speech, cut.Speech)
	}
	o.conn.Audio(pcm16(late...)) // in flight when the room spoke
	o.conn.ConversationText("user", "Wait.")
	if e := waitEvent(t, o.conv, voice.Heard); e.Text != "Wait." {
		t.Fatalf("Heard = %q", e.Text)
	}
	o.conn.AgentAudioDone()
	sendSampleReply(o, []string{"text", "audio", "done"}, "The next reply.", next)
	said := waitEvent(t, o.conv, voice.Said)
	if said.Speech == cut.Speech || said.Text != "The next reply." {
		t.Fatalf("the next reply's words came as %q on speech %d, want them alone on a speech other than the cut %d", said.Text, said.Speech, cut.Speech)
	}
	if started := waitEvent(t, o.conv, voice.SpeechStarted); started.Speech != said.Speech {
		t.Fatalf("the next reply played as speech %d, want its words' speech %d", started.Speech, said.Speech)
	}
	waitEvent(t, o.conv, voice.SpeechEnded)
	got := d.played()
	if n := countPatternSamples(got, 0x3301); n != 0 {
		t.Fatalf("%d samples of the cut reply's audio in flight played", n)
	}
	if len(got) < len(next) || !slices.Equal(got[len(got)-len(next):], next) {
		t.Fatalf("the next reply did not play whole and in order: %d samples", len(got))
	}
	if played := got[:len(got)-len(next)]; len(played) >= len(old) || !slices.Equal(played, old[:len(played)]) {
		t.Fatalf("the device played %d samples before the next reply, want only the start of the cut reply's", len(played))
	}
}

// TestTheRoomsCutOutlastsAnAnswer fails if a reply the room spoke over plays
// its audio still in flight because a call's answer went to Deepgram while
// the reply played (Sol's re-review at 48bd222a): the answer begins the next
// reply, it does not end the one the room then cut. It also fails if the
// reply after the room's turn does not play whole. Its control sends the
// same audio after an answer with no cut: it must play, so the check sees
// the audio in flight at all.
func TestTheRoomsCutOutlastsAnAnswer(t *testing.T) {
	for _, c := range []struct {
		name        string
		answer, cut bool
	}{
		{"the room's cut", false, true},
		{"an answer, then the room's cut", true, true},
		{"control: an answer and no cut", true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			o, d := openSampleOutput(t, false, function("dispatch_read"))
			old := samplePattern(0x1101, OutputRate)
			tail := samplePattern(0x5501, OutputRate/5)
			next := samplePattern(0x7701, OutputRate/5)
			o.conn.ConversationText("assistant", "Let me check.")
			o.conn.Audio(pcm16(old...))
			started := waitEvent(t, o.conv, voice.SpeechStarted)
			if c.answer {
				o.conn.FunctionCallRequest(dgagenttest.Call{ID: "fc_1", Name: "dispatch_read", Arguments: `{}`, ClientSide: true})
				waitEvent(t, o.conv, voice.Call)
				if err := o.conv.Answer(t.Context(), "fc_1", tools.Result{Output: `{}`}); err != nil {
					t.Fatal(err)
				}
				o.conn.ExpectResponse(t)
			}
			if c.cut {
				o.conn.UserStartedSpeaking()
				if e := waitEvent(t, o.conv, voice.SpeechEnded); e.Speech != started.Speech {
					t.Fatalf("the cut ended speech %d, want %d", e.Speech, started.Speech)
				}
				// Words while the cut stands are the cut reply's, an answer
				// or not (they cannot begin the answer: Deepgram stopped).
				o.conn.ConversationText("assistant", "Late words.")
				if e := waitEvent(t, o.conv, voice.Said); e.Speech != started.Speech {
					t.Errorf("words while the cut stood came on speech %d, want the cut reply's %d", e.Speech, started.Speech)
				}
			}
			o.conn.Audio(pcm16(tail...)) // in flight when the room spoke
			o.conn.AgentAudioDone()
			o.conn.ConversationText("user", "Barrier.")
			waitEvent(t, o.conv, voice.Heard)
			// The next reply plays after whatever was queued before it: once
			// it has played whole, the audio in flight would have too.
			sendSampleReply(o, []string{"text", "audio", "done"}, "The next reply.", next)
			eventually(t, "the next reply at the device", func() bool { return countPatternSamples(d.played(), 0x7701) >= len(next) })
			got := d.played()
			n := countPatternSamples(got, 0x5501)
			if !c.cut {
				if n != len(tail) {
					t.Fatalf("control: %d of the %d samples after the answer played, so the check cannot see audio in flight", n, len(tail))
				}
				return
			}
			if n != 0 {
				t.Fatalf("%d samples of the cut reply's audio in flight played", n)
			}
			if !slices.Equal(got[len(got)-len(next):], next) {
				t.Fatalf("the reply after the room's turn did not play whole and in order: %d samples", len(got))
			}
		})
	}
}

// TestAnAnswerBeginsItsReplyInEveryOrder fails if the reply that answers a
// call, in any order of its words, audio and AgentAudioDone, after a reply
// that ended with or without its AgentAudioDone, held or not, is not a
// speech of its own that its words name: held, it must not play; else it
// must play whole and start and end as that speech. These are Sol's
// re-review cases at 48bd222a, kept here: they pass at that head, and catch
// an answer that does not begin a reply for audio or for words.
func TestAnAnswerBeginsItsReplyInEveryOrder(t *testing.T) {
	orders := [][]string{{"text", "audio", "done"}, {"audio", "text", "done"}, {"audio", "done", "text"}}
	for _, done := range []bool{false, true} {
		for _, held := range []bool{false, true} {
			for _, order := range orders {
				t.Run(fmt.Sprintf("done %v, held %v, %s", done, held, strings.Join(order, "-")), func(t *testing.T) {
					o, d := openSampleOutput(t, false, function("dispatch_read"))
					first := samplePattern(0x1101, OutputRate/10)
					next := samplePattern(0x5501, OutputRate/10)
					o.conn.ConversationText("assistant", "Let me check.")
					firstSaid := waitEvent(t, o.conv, voice.Said)
					o.conn.Audio(pcm16(first...))
					waitEvent(t, o.conv, voice.SpeechStarted)
					waitEvent(t, o.conv, voice.SpeechEnded)
					if done {
						o.conn.AgentAudioDone()
					}
					o.conv.HoldAudio(held)
					o.conn.FunctionCallRequest(dgagenttest.Call{ID: "fc_1", Name: "dispatch_read", Arguments: `{}`, ClientSide: true})
					waitEvent(t, o.conv, voice.Call)
					if err := o.conv.Answer(t.Context(), "fc_1", tools.Result{Output: `{"budget":"Friday"}`}); err != nil {
						t.Fatal(err)
					}
					o.conn.ExpectResponse(t)
					sendSampleReply(o, order, "The budget is due.", next)
					o.conn.ConversationText("user", "Barrier.")
					var said voice.TalkEvent
					var starts, ends []uint64
					count := func(e *voice.TalkEvent) {
						switch e.Kind {
						case voice.SpeechStarted:
							starts = append(starts, e.Speech)
						case voice.SpeechEnded:
							ends = append(ends, e.Speech)
						}
					}
					deadline := time.After(testWait)
				barrier:
					for {
						select {
						case e := <-o.conv.Events():
							count(&e)
							switch {
							case e.Kind == voice.Said:
								said = e
							case e.Kind == voice.Heard && e.Text == "Barrier.":
								break barrier
							}
						case <-deadline:
							t.Fatal("no barrier after the answer")
						}
					}
					if said.Text != "The budget is due." || said.Speech == firstSaid.Speech {
						t.Fatalf("the answer %q came on speech %d, the first reply's %d", said.Text, said.Speech, firstSaid.Speech)
					}
					if held {
						if len(starts) != 0 || !slices.Equal(d.played(), first) {
							t.Fatalf("the held answer played: speeches %v, %d samples", starts, len(d.played()))
						}
						return
					}
					for len(ends) == 0 {
						select {
						case e := <-o.conv.Events():
							count(&e)
						case <-deadline:
							t.Fatal("the answer did not end at the speaker")
						}
					}
					if !slices.Equal(starts, []uint64{said.Speech}) || !slices.Equal(ends, []uint64{said.Speech}) {
						t.Fatalf("the answer's words are speech %d, the speaker played %v and ended %v", said.Speech, starts, ends)
					}
					if got, want := d.played(), slices.Concat(first, next); !slices.Equal(got, want) {
						t.Fatalf("device samples differ: got %d, want %d; first mismatch at %d", len(got), len(want), firstMismatch(got, want))
					}
				})
			}
		}
	}
}

// TestAHeldReplyStaysDroppedAfterTheHold fails if the rest of a reply the
// loop held while it played plays once the hold ends, its next words or
// not, before its AgentAudioDone: only the reply after the room's next turn
// plays. Its control sends the same audio with no hold, which must play, so
// the check sees it at all.
func TestAHeldReplyStaysDroppedAfterTheHold(t *testing.T) {
	for _, c := range []struct {
		name        string
		hold, words bool
	}{
		{"held, no words after", true, false},
		{"held, words after", true, true},
		{"control: not held", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			o, d := openSampleOutput(t, false)
			old := samplePattern(0x1101, OutputRate)
			rest := samplePattern(0x5501, OutputRate/5)
			next := samplePattern(0x7701, OutputRate/5)
			o.conn.ConversationText("assistant", "A long answer.")
			o.conn.Audio(pcm16(old...))
			started := waitEvent(t, o.conv, voice.SpeechStarted)
			if c.hold {
				o.conv.HoldAudio(true)
				if e := waitEvent(t, o.conv, voice.SpeechEnded); e.Speech != started.Speech {
					t.Fatalf("the hold ended speech %d, want %d", e.Speech, started.Speech)
				}
				o.conv.HoldAudio(false)
			}
			if c.words {
				o.conn.ConversationText("assistant", "Its next sentence.")
				waitEvent(t, o.conv, voice.Said)
			}
			o.conn.Audio(pcm16(rest...))
			o.conn.AgentAudioDone()
			o.conn.ConversationText("user", "Barrier.")
			waitEvent(t, o.conv, voice.Heard)
			// The next reply plays after whatever was queued before it: once
			// it has played whole, the rest would have too.
			sendSampleReply(o, []string{"text", "audio", "done"}, "The next reply.", next)
			eventually(t, "the next reply at the device", func() bool { return countPatternSamples(d.played(), 0x7701) >= len(next) })
			n := countPatternSamples(d.played(), 0x5501)
			if !c.hold {
				if n != len(rest) {
					t.Fatalf("control: %d of the %d samples of the rest played, so the check cannot see them", n, len(rest))
				}
				return
			}
			if n != 0 {
				t.Fatalf("%d samples of the held reply's rest played after the hold", n)
			}
		})
	}
}

// TestAReplyBeginningInsideASampleKeepsItsSamplesWhole fails if audio that
// Deepgram's stream splits inside a sample, with a call's answer between the
// two messages so that the second begins a reply of its own, reaches the
// device other than sample for sample: the second reply's samples shifted by
// a byte are noise, whose values can even fall among an earlier reply's
// (Sol's rebase review of PR #270 at a8433a44 counted 721 of a reply's 720
// samples at the device). The control has no answer between the messages.
func TestAReplyBeginningInsideASampleKeepsItsSamplesWhole(t *testing.T) {
	for _, answered := range []bool{false, true} {
		name := "control: one reply"
		if answered {
			name = "an answer between the halves"
		}
		t.Run(name, func(t *testing.T) {
			o, d := openSampleOutput(t, false, function("dispatch_read"))
			first := samplePattern(0x1101, OutputRate*3/100)
			o.conn.ConversationText("assistant", "The first reply.")
			o.conn.Audio(pcm16(first...))
			o.conn.AgentAudioDone()
			eventually(t, "the first reply at the device", func() bool { return countPatternSamples(d.played(), 0x1101) == len(first) })
			o.conn.ConversationText("user", "And then?")
			waitEvent(t, o.conv, voice.Heard)
			split := samplePattern(0x2201, OutputRate*3/100)
			pcm := pcm16(split...)
			half := len(pcm)/2 | 1 // inside a sample
			o.conn.Audio(pcm[:half])
			if answered {
				answerCall(t, o, "fc_split")
			}
			o.conn.Audio(pcm[half:])
			o.conn.AgentAudioDone()
			// The next reply plays after whatever was queued before it: once
			// it is all at the device, so is the split audio.
			o.conn.ConversationText("user", "Barrier.")
			waitEvent(t, o.conv, voice.Heard)
			next := samplePattern(0x3301, OutputRate*3/100)
			sendSampleReply(o, []string{"text", "audio", "done"}, "The next reply.", next)
			eventually(t, "the next reply at the device", func() bool { return countPatternSamples(d.played(), 0x3301) >= len(next) })
			want := slices.Concat(first, split, next)
			if got := d.played(); !slices.Equal(got, want) {
				t.Fatalf("device samples differ: got %d, want %d; first mismatch at %d", len(got), len(want), firstMismatch(got, want))
			}
		})
	}
}

// TestSpeechEndsWhenDeepgramStopsSending fails if a reply whose audio stops
// with no AgentAudioDone stays the reply that takes the agent's audio and
// words: the next reply, after the room's turn or after the answer to a
// call, must play whole as a speech of its own, with its words on that
// speech, and the stopped reply's speech must neither stay under way nor
// begin again.
func TestSpeechEndsWhenDeepgramStopsSending(t *testing.T) {
	for _, after := range []string{"the room's turn", "the answer to a call"} {
		t.Run(after, func(t *testing.T) {
			o, d := openSampleOutput(t, false, function("dispatch_read"))
			first := samplePattern(0x1101, OutputRate/5)
			next := samplePattern(0x5501, OutputRate/5)
			o.conn.ConversationText("assistant", "Let me check.")
			firstSaid := waitEvent(t, o.conv, voice.Said)
			o.conn.Audio(pcm16(first...)) // and no AgentAudioDone
			if e := waitEvent(t, o.conv, voice.SpeechStarted); e.Speech != firstSaid.Speech {
				t.Fatalf("the first reply played as speech %d, want %d", e.Speech, firstSaid.Speech)
			}
			if e := waitEvent(t, o.conv, voice.SpeechEnded); e.Speech != firstSaid.Speech {
				t.Fatalf("speech %d ended, want the first reply's %d", e.Speech, firstSaid.Speech)
			}
			if after == "the room's turn" {
				o.conn.UserStartedSpeaking()
				o.conn.ConversationText("user", "And the budget?")
				waitEvent(t, o.conv, voice.Heard)
			} else {
				o.conn.FunctionCallRequest(dgagenttest.Call{ID: "fc_1", Name: "dispatch_read", Arguments: `{}`, ClientSide: true})
				waitEvent(t, o.conv, voice.Call)
				if err := o.conv.Answer(t.Context(), "fc_1", tools.Result{Output: `{"budget":"due Friday"}`}); err != nil {
					t.Fatal(err)
				}
				o.conn.ExpectResponse(t)
			}
			sendSampleReply(o, []string{"text", "audio", "done"}, "The budget is due.", next)
			said := waitEvent(t, o.conv, voice.Said)
			if said.Speech == firstSaid.Speech || said.Text != "The budget is due." {
				t.Fatalf("the next reply's words came as %q on speech %d, want them alone on a speech other than the stopped %d", said.Text, said.Speech, firstSaid.Speech)
			}
			if e := waitEvent(t, o.conv, voice.SpeechStarted); e.Speech != said.Speech {
				t.Fatalf("the next reply played as speech %d, want its words' speech %d", e.Speech, said.Speech)
			}
			if e := waitEvent(t, o.conv, voice.SpeechEnded); e.Speech != said.Speech {
				t.Fatalf("speech %d ended, want the next reply's %d", e.Speech, said.Speech)
			}
			if got, want := d.played(), append(slices.Clone(first), next...); !slices.Equal(got, want) {
				t.Fatalf("device samples differ: got %d, want %d; first mismatch at %d", len(got), len(want), firstMismatch(got, want))
			}
		})
	}
}

// replyEvent is one of a reply's three messages on the wire.
type replyEvent struct {
	reply int
	kind  string // "audio", "done" or "text"
}

// everyTrailingTextInterleaving yields each order of the messages of
// replies replies whose words come after their AgentAudioDone, the order on
// the wire allows: audio frames carry no reply, so a reply's audio begins
// after the AgentAudioDone before it; ConversationText carries none either,
// so the words keep the replies' order, though a reply's words may come
// after the next reply's audio began.
func everyTrailingTextInterleaving(replies int, yield func([]replyEvent)) {
	order := [...]string{"audio", "done", "text"}
	next := make([]int, replies)
	trace := make([]replyEvent, 0, replies*len(order))
	var visit func()
	visit = func() {
		if len(trace) == cap(trace) {
			yield(slices.Clone(trace))
			return
		}
		for r := range next {
			switch {
			case next[r] == len(order):
				continue
			case next[r] == 0 && r > 0 && next[r-1] < 2: // audio after the last AgentAudioDone
				continue
			case next[r] == 2 && r > 0 && next[r-1] < 3: // words in the replies' order
				continue
			}
			trace = append(trace, replyEvent{reply: r, kind: order[next[r]]})
			next[r]++
			visit()
			next[r]--
			trace = trace[:len(trace)-1]
		}
	}
	visit()
}

func traceName(trace []replyEvent) string {
	parts := make([]string, len(trace))
	for i, e := range trace {
		parts[i] = fmt.Sprintf("%s%d", e.kind, e.reply+1)
	}
	return strings.Join(parts, "-")
}

// TestCrossReplyInterleavingsKeepEachOrder fails if, in any interleaving of
// two or three replies whose words come after their AgentAudioDone and may
// come after the next reply's audio began, a reply's audio is lost,
// corrupted, reordered or left playing, or a reply's words are lost or come
// out of order, or on a speech older than an earlier reply's words. Every
// reply plays: the session holds back no reply of the model's.
//
// It does not check which speech each reply's words name. Deepgram's audio
// frames and ConversationText carry no reply id, so words that trail into
// the next reply's audio cannot be told from that reply's first words: the
// session names them with the speech that takes words then. Where the
// naming decides whether the room heard the words, TestUnheardAnswerWordsAreHeld
// and TestAnAnswerBeginsItsReplyInEveryOrder check it.
func TestCrossReplyInterleavingsKeepEachOrder(t *testing.T) {
	for _, replies := range []int{2, 3} {
		t.Run(fmt.Sprintf("%d replies", replies), func(t *testing.T) {
			n := 0
			everyTrailingTextInterleaving(replies, func(trace []replyEvent) {
				n++
				t.Run(traceName(trace), func(t *testing.T) {
					t.Parallel()
					runTrailingTextInterleaving(t, replies, trace)
				})
			})
			if want := map[int]int{2: 3, 3: 12}[replies]; n != want {
				t.Fatalf("%d interleavings of %d replies, want %d", n, replies, want)
			}
		})
	}
}

func runTrailingTextInterleaving(t *testing.T, replies int, trace []replyEvent) {
	t.Helper()
	// The device takes nothing until every message is in: the replies wait
	// in the session's queue, longer together than the Output holds.
	o, d := openSampleOutput(t, true)
	var want []int16
	samples := make([][]int16, replies)
	for r := range samples {
		samples[r] = samplePattern(int16(0x1101+0x1100*r), OutputRate*3/20)
		want = append(want, samples[r]...)
	}
	for _, e := range trace {
		switch e.kind {
		case "audio":
			// Three messages, split inside a sample: several wait in the
			// queue at once behind the blocked device.
			pcm := pcm16(samples[e.reply]...)
			third := len(pcm)/3 | 1
			o.conn.Audio(pcm[:third])
			o.conn.Audio(pcm[third : 2*third])
			o.conn.Audio(pcm[2*third:])
		case "done":
			o.conn.AgentAudioDone()
		case "text":
			o.conn.ConversationText("assistant", fmt.Sprintf("Reply %d.", e.reply+1))
		}
	}
	// The reader emits in wire order: every Said is in before this Heard.
	o.conn.ConversationText("user", "Barrier.")
	var words []string
	var speeches []uint64
	starts, ends := 0, 0
	count := func(e *voice.TalkEvent) {
		switch e.Kind {
		case voice.SpeechStarted:
			starts++
		case voice.SpeechEnded:
			ends++
		}
	}
	deadline := time.After(testWait)
barrier:
	for {
		select {
		case e := <-o.conv.Events():
			count(&e)
			switch {
			case e.Kind == voice.Said:
				words, speeches = append(words, strings.TrimSpace(e.Text)), append(speeches, e.Speech)
			case e.Kind == voice.Heard && e.Text == "Barrier.":
				break barrier
			}
		case <-deadline:
			t.Fatal("no barrier after the replies")
		}
	}
	d.openGate()
	eventually(t, "every reply's samples at the device", func() bool { return len(d.played()) >= len(want) })
	for starts == 0 || ends < starts {
		select {
		case e := <-o.conv.Events():
			count(&e)
		case <-deadline:
			t.Fatalf("%d speeches began and %d ended: a speech is left playing", starts, ends)
		}
	}
	if got := d.played(); !slices.Equal(got, want) {
		t.Fatalf("device samples differ: got %d, want %d; first mismatch at %d", len(got), len(want), firstMismatch(got, want))
	}
	var wantWords []string
	for r := range replies {
		wantWords = append(wantWords, fmt.Sprintf("Reply %d.", r+1))
	}
	if !slices.Equal(words, wantWords) {
		t.Fatalf("the words came as %q, want %q", words, wantWords)
	}
	if !slices.IsSorted(speeches) {
		t.Fatalf("the words came on speeches %v: a later reply's words on an older speech", speeches)
	}
}

// TestCloseBeginsNoQueuedReply fails if, at Close, a reply that waits behind
// another still draining to a blocked device reaches the device: the one
// frame already handed to the device may finish, and nothing after it.
func TestCloseBeginsNoQueuedReply(t *testing.T) {
	o, d := openSampleOutput(t, true)
	// Longer than the Output holds, so the second reply waits in the
	// session's queue; short enough that a player going on after Close
	// reaches the second within the wait below.
	first := samplePattern(0x1201, OutputRate/4)
	second := samplePattern(0x4401, OutputRate/2)
	sendSampleReply(o, []string{"text", "audio", "done"}, "First reply.", first)
	waitDevice(t, d)
	o.conn.ConversationText("user", "And the second?")
	sendSampleReply(o, []string{"text", "audio"}, "Second reply.", second)
	// The reader emits in wire order: the second reply's audio is queued
	// once this Heard comes.
	o.conn.ConversationText("user", "Barrier.")
	queued := false
	deadline := time.After(testWait)
barrier:
	for {
		select {
		case e := <-o.conv.Events():
			switch {
			case e.Kind == voice.Said && e.Text == "Second reply.":
				queued = true
			case e.Kind == voice.Heard && e.Text == "Barrier.":
				break barrier
			}
		case <-deadline:
			t.Fatal("no barrier after the second reply")
		}
	}
	if !queued {
		t.Fatal("the second reply's words did not come as a reply of their own")
	}
	closed := make(chan error, 1)
	go func() { closed <- o.conv.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(testWait):
		t.Fatal("Close waited for the blocked device")
	}
	d.openGate()
	time.Sleep(600 * time.Millisecond)
	got := d.played()
	if n := countPatternSamples(got, 0x4401); n != 0 {
		t.Fatalf("%d samples of the queued reply reached the device after Close", n)
	}
	if len(got) > OutputRate/100 || !slices.Equal(got, first[:len(got)]) {
		t.Fatalf("the draining reply leaked past its in-flight device frame: %d samples", len(got))
	}
}

// TestCloseCutsAReplyItsEndingWriterDropped fails if Close returns with the
// Output still holding audio of a reply whose write was waiting for room.
// Cancelling the session's context wakes that write: it fails, and the
// player drops the reply (playFailed), which cuts nothing at the Output. If
// that drop comes before the session's end has dropped its speeches, the end
// does not stop the reply and its audio plays after Close returned, the
// interleaving INFRA-7852 recorded for TestCloseBeginsNoQueuedReply and for
// the Close test now named TestReviewR3CloseWithTheDeviceBlocked. The test
// holds the end just after its cancel (pauseEnding) until the woken write has
// returned and the reply is dropped. A run that never reached that state
// proves nothing and fails as such.
func TestCloseCutsAReplyItsEndingWriterDropped(t *testing.T) {
	o, d := openSampleOutput(t, true)
	s := o.conv.(*session)
	// Longer than the Output holds, so a write waits for room at the end.
	reply := samplePattern(0x1101, OutputRate/2)
	o.conn.ConversationText("assistant", "The reply the Output still holds.")
	o.conn.Audio(pcm16(reply...))
	waitDevice(t, d)
	first := func() *speech {
		s.mu.Lock()
		defer s.mu.Unlock()
		if len(s.speeches) == 0 {
			return nil
		}
		return s.speeches[0]
	}
	// failedAndDropped: the reply's write returned and the reply is dropped.
	failedAndDropped := func() bool {
		sp := first()
		if sp == nil {
			return false
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return sp.dropped && !sp.writing
	}
	eventually(t, "the reply's audio queued at the Output", func() bool {
		sp := first()
		return sp != nil && sp.written.Load() >= OutputRate/10
	})
	reached := false
	// Close performs the end itself and defers a finish that runs it again,
	// so this point comes twice; the forcing and its verdict are the first
	// arrival's, which is Close's own, before it defers anything.
	var forcing sync.Once
	fn := pauseFunc(func(at pausePoint, _ *speech) {
		if at != pauseEnding {
			return
		}
		forcing.Do(func() {
			deadline := time.Now().Add(testWait / 4)
			for !failedAndDropped() {
				if time.Now().After(deadline) {
					return
				}
				time.Sleep(time.Millisecond)
			}
			reached = true
		})
	})
	s.pause.Store(&fn)
	closed := make(chan error, 1)
	go func() { closed <- o.conv.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(testWait):
		t.Fatal("Close waited for the blocked device")
	}
	if !reached {
		t.Fatal("the forcing did not reach its state: after the end's cancel, the reply's write did not return with the reply dropped")
	}
	d.openGate()
	// Close cut the reply's Playback if its Drain ends in ErrCancelled;
	// else it drains once the device has taken what the Output kept of it.
	sp := first()
	s.mu.Lock()
	pb := sp.pb
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), testWait)
	defer cancel()
	if err := pb.Drain(ctx); !errors.Is(err, audio.ErrCancelled) {
		t.Fatalf("Close did not cut the reply the woken write dropped: its Playback drained with %v, %d samples at the device", err, len(d.played()))
	}
	if got := d.played(); len(got) > OutputRate/100 || !slices.Equal(got, reply[:len(got)]) {
		t.Fatalf("the reply the woken write dropped played past its in-flight device frame: %d samples", len(got))
	}
}
