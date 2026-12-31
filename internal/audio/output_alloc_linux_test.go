//go:build linux

package audio

import (
	"context"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"runtime"
	"runtime/trace"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestTheMixerAndWriteAllocateNothing fails if the Output's code allocates
// while speech at 24 kHz and a chime at 48 kHz are written and mixed in steady
// state, through the ALSA stream, with a trace off and with one running. A
// goroutine that allocates during a collection's mark phase is made to help
// mark and to wait for the phase to end, so a mixer that allocates can stall
// for as long as the collector takes. It counts, by stack, what the non-test
// code of this package allocated in 100 turns of 20 ms with no speech event
// (steadyAllocations), so another test's goroutine cannot pass or fail it.
func TestTheMixerAndWriteAllocateNothing(t *testing.T) {
	defer func(rate int) { runtime.MemProfileRate = rate }(runtime.MemProfileRate)
	runtime.MemProfileRate = 1
	for _, traced := range []bool{false, true} {
		out := NewOutput(OutputConfig{IdleClose: time.Hour, Open: func(string) (PlaybackStream, int, error) {
			return newALSAStream(&sinkPCM{buffer: 3840}, "sink", alsaParams{rate: 48000, channels: 1, period: 480, buffer: 3840}), 48000, nil
		}})
		ctx := context.Background()
		voice, chime := out.Begin(InputVoice, nil), out.Begin(InputChime, nil)
		speech := sine(24000, 20*time.Millisecond, 440, 8000)
		ring := sine(48000, 20*time.Millisecond, 880, 4000)
		turn := func() {
			if err := voice.Write(ctx, speech, AudioFormat{SampleRate: 24000, Channels: 1}); err != nil {
				t.Fatal(err)
			}
			if err := chime.Write(ctx, ring, mono48k); err != nil {
				t.Fatal(err)
			}
		}
		if traced {
			if err := trace.Start(io.Discard); err != nil {
				t.Fatal(err)
			}
		}
		for range 50 { // the buffers grow to their size
			turn()
		}
		sites := steadyAllocations(t, out, turn)
		if traced {
			trace.Stop()
		}
		_ = out.Close()
		if len(sites) > 0 {
			t.Errorf("with a trace running %t, the Output allocated in 100 turns of 20 ms of speech and chime: %q", traced, sites)
		}
	}
}

// TestCallInputMixesWithoutAllocating fails if the call input's code
// allocates while a call plays in steady state through the ALSA stream: a
// frame of the call mix pushed every 20 ms, its depth and level read, alone
// and then under speech at 24 kHz and a chime at 48 kHz that duck it. Like
// TestTheMixerAndWriteAllocateNothing, it counts by stack what the non-test
// code of this package allocated, the call's jitter buffer, drift control
// and resampler below it included, in 100 turns of each with no speech
// event (steadyAllocations). Each is counted on its own, after its warm-up,
// so that no speech of the voice or the chime starts or ends while it
// counts.
func TestCallInputMixesWithoutAllocating(t *testing.T) {
	defer func(rate int) { runtime.MemProfileRate = rate }(runtime.MemProfileRate)
	runtime.MemProfileRate = 1
	out := NewOutput(OutputConfig{IdleClose: time.Hour, Open: func(string) (PlaybackStream, int, error) {
		return newALSAStream(&sinkPCM{buffer: 3840}, "sink", alsaParams{rate: 48000, channels: 1, period: 480, buffer: 3840}), 48000, nil
	}})
	defer func() { _ = out.Close() }()
	c := out.CallInput(CallInputConfig{})
	defer c.Close()
	ctx := context.Background()
	voice, chime := out.Begin(InputVoice, nil), out.Begin(InputChime, nil)
	speech := sine(24000, 20*time.Millisecond, 440, 8000)
	ring := sine(48000, 20*time.Millisecond, 880, 4000)
	mix := make([]int16, 480)
	for i := range mix {
		mix[i] = int16(3000 * math.Sin(2*math.Pi*300*float64(i)/24000))
	}
	level := c.Level()
	var seq uint32
	push := func() {
		c.Push(seq, mix)
		seq++
		_ = c.Depth()
		now := time.Now()
		_ = level.AudibleBetween(now.Add(-2*time.Second), now)
	}
	ducked := func() { // the voice's queue paces it to real time
		if err := voice.Write(ctx, speech, AudioFormat{SampleRate: 24000, Channels: 1}); err != nil {
			t.Fatal(err)
		}
		if err := chime.Write(ctx, ring, mono48k); err != nil {
			t.Fatal(err)
		}
		push()
	}
	alone := func() {
		time.Sleep(20 * time.Millisecond)
		push()
	}
	var sites []string
	for _, phase := range []struct {
		name string
		turn func()
	}{{"alone", alone}, {"under speech and a chime", ducked}} {
		for range 50 { // the buffers grow to their size
			phase.turn()
		}
		for _, site := range steadyAllocations(t, out, phase.turn) {
			sites = append(sites, phase.name+": "+site)
		}
	}
	if st := c.Stats(); st.Played == 0 {
		t.Fatalf("control: the call never played (stats %+v)", st)
	}
	if len(sites) > 0 {
		t.Errorf("the call input allocated in 100 turns of 20 ms: %q", sites)
	}
}

// steadyTries is how many counts of 100 turns steadyAllocations makes, at
// most, to find one with no speech event.
const steadyTries = 5

// steadyAllocations gives, as allocationsHere counts them, the stacks of the
// non-test code of this package that allocated in 100 turns, and how many
// objects each allocated. The Output's speech and audible events come once a
// speech, not once a frame, and their queue is new for each delivery: in
// steady state no speech starts or ends. One does only if the test's writer
// fell behind the stream and an input ran dry, as on a busy host; such a count
// is not of the steady state, so steadyAllocations counts 100 turns again. It
// fails the test if each of steadyTries counts had an event.
func steadyAllocations(t *testing.T, out *Output, turn func()) (sites []string) {
	t.Helper()
	var events atomic.Int64
	defer out.OnSpeech(func(SpeechEvent) { events.Add(1) })()
	defer out.OnAudible(func(AudibleEvent) { events.Add(1) })()
	for try := 1; ; try++ {
		out.FlushSpeech()
		events.Store(0)
		before := allocationsHere()
		for range 100 {
			turn()
		}
		after := allocationsHere()
		out.FlushSpeech() // an event queued in the turns is now counted
		if n := events.Load(); n > 0 {
			if try < steadyTries {
				continue
			}
			t.Errorf("each of %d counts of 100 turns had a speech or audible event, %d in the last: the writer fell behind the stream each time, or the Output makes events in steady state", steadyTries, n)
			return nil
		}
		for stack, n := range after {
			if d := n - before[stack]; d > 0 {
				sites = append(sites, fmt.Sprintf("%d at %s", d, stack))
			}
		}
		return sites
	}
}

// allocationsHere counts, by stack, the objects allocated so far from the
// non-test code of this package (the memory profile). It leaves out two
// caches of the runtime's own: the records for waiting goroutines (sudogs),
// which a select fills now and then, and the timer a goroutine gets at its
// first time.Sleep. The mixer's pacer sleeps only once the mixer is ahead of
// the stream, so a mixer that a busy host keeps behind through the warm-up
// gets its timer while the test counts.
func allocationsHere() map[string]int64 {
	runtime.GC()
	runtime.GC() // the profile can be two collections old
	n, _ := runtime.MemProfile(nil, true)
	recs := make([]runtime.MemProfileRecord, n+64)
	n, _ = runtime.MemProfile(recs, true)
	counts := map[string]int64{}
	for i := range recs[:n] {
		r := &recs[i]
		var stack []string
		ours, runtimeCache := false, false
		frames := runtime.CallersFrames(r.Stack())
		for {
			f, more := frames.Next()
			runtimeCache = runtimeCache || f.Function == "runtime.acquireSudog" || f.Function == "time.Sleep"
			if filepath.Base(filepath.Dir(f.File)) == "audio" && !strings.HasSuffix(f.File, "_test.go") {
				ours = true
				stack = append(stack, fmt.Sprintf("%s:%d", filepath.Base(f.File), f.Line))
			}
			if !more {
				break
			}
		}
		if ours && !runtimeCache {
			counts[strings.Join(stack, " < ")] += r.AllocObjects
		}
	}
	return counts
}

// sinkPCM is a PCM that takes every frame at once and holds nothing: the
// mixer's pacer holds it to real time.
type sinkPCM struct{ buffer int }

func (p *sinkPCM) writei(_ []int16, frames int) int { return frames }
func (p *sinkPCM) recover(rc int) int               { return rc }
func (p *sinkPCM) resume() int                      { return 0 }
func (p *sinkPCM) avail() int                       { return p.buffer }
func (p *sinkPCM) delay() (int, int)                { return 0, 0 }
func (p *sinkPCM) rewindable() int                  { return 0 }
func (p *sinkPCM) rewind(int) int                   { return 0 }
func (p *sinkPCM) status() pcmStatus                { return pcmStatus{running: true, avail: p.buffer} }
func (p *sinkPCM) dropAfterStatus() (pcmStatus, time.Duration, int) {
	return p.status(), 0, 0
}
func (p *sinkPCM) prepare() int { return 0 }
func (p *sinkPCM) close() int   { return 0 }
