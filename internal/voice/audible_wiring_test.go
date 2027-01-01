package voice

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
)

// TestNewLoopHearsItsOutputsAudibleEvents fails if the loop NewLoop builds,
// with no test hook, does not subscribe to the audible events of the Output
// it is given, or does not turn each into an "audible" timing line, which the
// acceptance driver reads to time the answer against the chime (K4); or if
// its Close leaves the subscription. No stream a test binary may open
// reports its play position, so the test watches the subscription
// (outputAudible), which passes on to the Output's own OnAudible, and sends
// the event through the function the loop gave it. It must not run in
// parallel: it changes outputAudible.
func TestNewLoopHearsItsOutputsAudibleEvents(t *testing.T) {
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return nil, 0, context.Canceled }})
	t.Cleanup(func() { _ = out.Close() })
	var mu sync.Mutex
	var subscribed []*audio.Output
	var hear func(audio.AudibleEvent)
	removed := false
	subscribe := outputAudible
	t.Cleanup(func() { outputAudible = subscribe })
	outputAudible = func(o *audio.Output, fn func(audio.AudibleEvent)) func() {
		mu.Lock()
		defer mu.Unlock()
		subscribed, hear = append(subscribed, o), fn
		remove := subscribe(o, fn)
		return func() {
			mu.Lock()
			removed = true
			mu.Unlock()
			remove()
		}
	}
	lines := make(chan timingLine, 4)
	loop := NewLoop(&LoopConfig{
		Output:               out,
		SessionMarkAndStarts: func(seqs ...uint64) (string, uint64, []string) { return "meeting", 0, make([]string, len(seqs)) },
		Timing: func(event, sessionID string, at monoclock.Stamp, kv ...any) {
			if event == "audible" {
				lines <- timingLine{event: event, sessionID: sessionID, at: at, kv: kv}
			}
		},
	})
	mu.Lock()
	got, fn := subscribed, hear
	mu.Unlock()
	if len(got) != 1 || got[0] != out || fn == nil {
		loop.Close()
		t.Fatalf("NewLoop subscribed to the audible events of %v, want once to its own Output", got)
	}
	at := monoclock.Stamp{Wall: time.Now(), Mono: 123456789}
	fn(audio.AudibleEvent{Input: audio.InputChime, Speech: 7, At: at, Lead: 2, Err: 3})
	select {
	case line := <-lines:
		kv := map[any]any{}
		for i := 0; i+1 < len(line.kv); i += 2 {
			kv[line.kv[i]] = line.kv[i+1]
		}
		if line.sessionID != "meeting" || line.at.Mono != at.Mono || kv["input"] != audio.InputChime || kv["speech"] != uint64(7) || kv["audible_mono_ns"] != at.Mono {
			t.Errorf("the audible line is %+v, want the chime's speech 7 at %d in session meeting", line, at.Mono)
		}
	case <-time.After(testWait):
		t.Fatal("an audible event of the Output wrote no audible timing line")
	}
	loop.Close()
	mu.Lock()
	defer mu.Unlock()
	if !removed {
		t.Error("the closed loop still hears the Output's audible events")
	}
}
