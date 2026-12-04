package dgagent

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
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
func (d *sampleDevice) Close() error       { return nil }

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

func openSampleOutput(t *testing.T, block bool) (*opened, *sampleDevice) {
	t.Helper()
	d := newSampleDevice(block)
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
		return d, OutputRate, nil
	}})
	t.Cleanup(func() { _ = out.Close() })
	o := openWith(t, Config{}, voice.Start{SessionID: "sample-test", Out: out})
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
