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
// code of this package allocated in 100 turns of 20 ms (the memory profile at
// rate 1, allocated), so another test's goroutine cannot pass or fail it. The
// count holds the end of each input's speech and its next start: after 50
// counted turns the writer stops until the speech of each has ended, as a
// writer that a busy host holds up does, and the next turn starts each again.
func TestTheMixerAndWriteAllocateNothing(t *testing.T) {
	defer func(rate int) { runtime.MemProfileRate = rate }(runtime.MemProfileRate)
	runtime.MemProfileRate = 1
	for _, traced := range []bool{false, true} {
		if sites := speechAndChimeAllocations(t, traced); len(sites) > 0 {
			t.Errorf("with a trace running %t, the Output allocated in 100 turns of 20 ms of speech and chime, each of which ended and started again: %q", traced, sites)
		}
	}
}

// speechAndChimeAllocations makes one count of TestTheMixerAndWriteAllocateNothing and
// gives what allocated in it (allocated). The trace and the Output stop as it
// returns, after a fixture failure too.
func speechAndChimeAllocations(t *testing.T, traced bool) []string {
	t.Helper()
	out := NewOutput(OutputConfig{IdleClose: time.Hour, Open: func(string) (PlaybackStream, int, error) {
		return newALSAStream(&sinkPCM{buffer: 3840}, "sink", alsaParams{rate: 48000, channels: 1, period: 480, buffer: 3840}), 48000, nil
	}})
	defer func() { _ = out.Close() }()
	ended := make(chan string, 4)
	starts := map[string]*atomic.Int64{InputVoice: new(atomic.Int64), InputChime: new(atomic.Int64)}
	defer out.OnSpeech(func(e SpeechEvent) {
		if e.Started {
			if n := starts[e.Input]; n != nil {
				n.Add(1)
			}
			return
		}
		select {
		case ended <- e.Input:
		default:
		}
	})()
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
	stop := func() { // the writer stops until the speech of each input ends
		out.FlushSpeech() // an event that came before the stop is not waited for
		for len(ended) > 0 {
			<-ended
		}
		left := map[string]bool{InputVoice: true, InputChime: true}
		deadline := time.After(10 * time.Second)
		for len(left) > 0 {
			select {
			case in := <-ended:
				delete(left, in)
			case <-deadline:
				t.Fatalf("fixture: the writer stopped, and in 10 s the speech did not end on %v", left)
			}
		}
		for _, n := range starts {
			n.Store(0)
		}
	}
	if traced {
		if err := trace.Start(io.Discard); err != nil {
			t.Fatal(err)
		}
		defer trace.Stop()
	}
	for range 50 { // the buffers grow to their size
		turn()
	}
	before := allocationsHere()
	for i := range 100 {
		if i == 50 {
			stop()
		}
		turn()
	}
	after := allocationsHere()
	out.FlushSpeech()
	for in, n := range starts {
		if n.Load() == 0 {
			t.Fatalf("fixture: the speech on %s did not start again after the writer stopped", in)
		}
	}
	return allocated(before, after)
}

// TestCallInputMixesWithoutAllocating fails if the call input's code
// allocates while a call plays in steady state through the ALSA stream: a
// frame of the call mix pushed every 20 ms, its depth and level read, alone
// and then under speech at 24 kHz and a chime at 48 kHz that duck it. Like
// TestTheMixerAndWriteAllocateNothing, it counts by stack what the non-test
// code of this package allocated, the call's jitter buffer, drift control
// and resampler below it included, in 100 turns of each (allocated). Each is
// counted on its own, after a warm-up in which its buffers grow to their
// size.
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
		before := allocationsHere()
		for range 100 {
			phase.turn()
		}
		after := allocationsHere()
		for _, site := range allocated(before, after) {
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

// allocationsHere counts, by stack, the objects allocated so far from the
// non-test code of this package (the memory profile). It leaves out the
// runtime's own cache of records for waiting goroutines (sudogs), which a
// select fills now and then, and marks a stack in the time.Sleep of
// pacerSleep (pacerTimer).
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
		ours, sudog, sleep, pacer := false, false, false, false
		frames := runtime.CallersFrames(r.Stack())
		for {
			f, more := frames.Next()
			sudog = sudog || f.Function == "runtime.acquireSudog"
			pacer = pacer || sleep && strings.HasSuffix(f.Function, "/audio.pacerSleep.func1")
			sleep = f.Function == "time.Sleep"
			if filepath.Base(filepath.Dir(f.File)) == "audio" && !strings.HasSuffix(f.File, "_test.go") {
				ours = true
				stack = append(stack, fmt.Sprintf("%s:%d", filepath.Base(f.File), f.Line))
			}
			if !more {
				break
			}
		}
		if ours && !sudog {
			key := strings.Join(stack, " < ")
			if pacer {
				key = pacerTimer + key
			}
			counts[key] += r.AllocObjects
		}
	}
	return counts
}

// pacerTimer starts the key of a stack that allocationsHere found in the
// time.Sleep that pacerSleep calls.
const pacerTimer = "pacerSleep's time.Sleep < "

// allocated gives the stacks that allocated between two counts of
// allocationsHere, each with how many objects it allocated. It allows one
// object in the time.Sleep of pacerSleep: the runtime gives a goroutine a
// timer at its first sleep and keeps it until the goroutine exits
// (runtime.timeSleep). The mixer is the one goroutine that paces, and it
// sleeps only while it is more than outputAhead ahead of the clock, so a host
// that keeps the mixer from getting that far ahead through the warm-up moves
// its timer into the count. A second object there is a second goroutine that
// paces, and the first sleep of any other goroutine is counted as any other
// allocation.
func allocated(before, after map[string]int64) (sites []string) {
	var timers []string
	var inPacer int64
	for stack, n := range after {
		d := n - before[stack]
		if d <= 0 {
			continue
		}
		site := fmt.Sprintf("%d at %s", d, stack)
		if strings.HasPrefix(stack, pacerTimer) {
			inPacer += d
			timers = append(timers, site)
		} else {
			sites = append(sites, site)
		}
	}
	if inPacer > 1 {
		sites = append(sites, timers...)
	}
	return sites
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
