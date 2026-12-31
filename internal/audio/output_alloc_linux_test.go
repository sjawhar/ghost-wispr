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
// state, on an open stream, with no Cancel: through the ALSA stream, with a
// trace off and with one running. A Cancel (retake) and a stream that opens
// after an idle close still allocate, and the test makes neither. A
// goroutine that allocates during a collection's mark phase is made to help
// mark and to wait for the phase to end, so a mixer that allocates can stall
// for as long as the collector takes. It counts, by stack, what the non-test
// code of this package allocated in 100 turns of 20 ms (the memory profile at
// rate 1, allocated), so another test's goroutine cannot pass or fail it. The
// count holds four ends of each input's speech, each followed by a new start
// that a second playback's audio joins: after 60 counted turns, four times,
// the writer stops until the speech of each input has ended, as a writer that
// a busy host holds up does, the next turn starts each again, and the second
// playback's audio then joins the voice's speech. So the input's two lists of
// a speech's joins, which trade arrays at each end (joins, endJoins), are each
// used and then used again in the count.
func TestTheMixerAndWriteAllocateNothing(t *testing.T) {
	defer func(rate int) { runtime.MemProfileRate = rate }(runtime.MemProfileRate)
	runtime.MemProfileRate = 1
	for _, traced := range []bool{false, true} {
		if sites := speechAndChimeAllocations(t, traced); len(sites) > 0 {
			t.Errorf("with a trace running %t, the Output allocated in 100 turns of 20 ms of speech and chime, in which the speech and the chime each ended and started again four times and a playback joined each new speech: %q", traced, sites)
		}
	}
}

// speechAndChimeAllocations makes one count of
// TestTheMixerAndWriteAllocateNothing and gives what allocated in it
// (allocated). The trace and the Output stop as it returns, after a fixture
// failure too.
func speechAndChimeAllocations(t *testing.T, traced bool) []string {
	out := NewOutput(OutputConfig{IdleClose: time.Hour, Open: func(string) (PlaybackStream, int, error) {
		return newALSAStream(&sinkPCM{buffer: 3840}, "sink", alsaParams{rate: 48000, channels: 1, period: 480, buffer: 3840}), 48000, nil
	}})
	defer func() { _ = out.Close() }()
	// speaking is whether each input's speech is under way, as its events
	// tell; starts counts its starts, and joins the joins reported, since
	// the writer first stopped.
	speaking := map[string]*atomic.Bool{InputVoice: new(atomic.Bool), InputChime: new(atomic.Bool)}
	starts := map[string]*atomic.Int64{InputVoice: new(atomic.Int64), InputChime: new(atomic.Int64)}
	var joins atomic.Int64
	defer out.OnSpeech(func(e SpeechEvent) {
		speaking[e.Input].Store(e.Started)
		if e.Started {
			starts[e.Input].Add(1)
		}
	})()
	defer out.OnJoin(func(JoinEvent) { joins.Add(1) })()
	ctx := context.Background()
	voice, chime := out.Begin(InputVoice, nil), out.Begin(InputChime, nil)
	joiner := out.Begin(InputVoice, "joiner")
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
	join := func() { // the joiner's audio joins the voice's speech under way
		if err := joiner.Write(ctx, speech, AudioFormat{SampleRate: 24000, Channels: 1}); err != nil {
			t.Fatal(err)
		}
	}
	stop := func() { // the writer stops until the speech of each input has ended
		deadline := time.Now().Add(10 * time.Second)
		for {
			out.FlushSpeech() // speaking holds every event queued so far
			if !speaking[InputVoice].Load() && !speaking[InputChime].Load() {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("fixture: the writer stopped, and in 10 s the speech did not end (voice under way %t, chime %t)", speaking[InputVoice].Load(), speaking[InputChime].Load())
			}
			time.Sleep(10 * time.Millisecond)
		}
		out.FlushSpeech() // a delivery under way has ended (deliverMu): its joins are reported
	}
	if traced {
		if err := trace.Start(io.Discard); err != nil {
			t.Fatal(err)
		}
		defer trace.Stop()
	}
	for i := range 50 { // the buffers grow to their size
		if i == 10 {
			join()
		}
		turn()
	}
	before := allocationsHere()
	for range 60 {
		turn()
	}
	const restarts = 4
	for r := range restarts {
		stop()
		if r == 0 { // count from the first stop, which reports the warm-up's join
			for _, n := range starts {
				n.Store(0)
			}
			joins.Store(0)
		}
		for i := range 10 {
			if i == 5 {
				join()
			}
			turn()
		}
	}
	after := allocationsHere()
	stop() // the speech under way ends, and with it the last join's report
	for in, n := range starts {
		if got := n.Load(); got < restarts {
			t.Fatalf("fixture: the speech on %s started %d times after the writer first stopped, want %d", in, got, restarts)
		}
	}
	if got := joins.Load(); got < restarts {
		t.Fatalf("fixture: %d playbacks' audio joined a speech after the writer first stopped, want %d", got, restarts)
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

// allocationsHere counts, by stack, the objects allocated so far by the
// non-test code of this package (the memory profile), and gives each stack
// as that code's frames, innermost first. An allocation made under a
// listener that deliver calls is the test's: it is not counted, even where
// the listener calls this code again. Under any other call into test code,
// such as cfg.Open or the stream's PCM, this code's allocations are
// counted. It leaves out, too, the runtime's own cache of records for
// waiting goroutines (sudogs), which a select fills now and then. Without
// -race it can miss an object under 16 bytes that holds no pointers: the
// runtime packs such an object into a 16-byte block it already has and does
// not profile it (mallocgcTiny, runtime/malloc.go). A race build, as CI runs,
// gives each such object a block of its own and profiles it.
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
		ours, sudog, inTest, listener := false, false, false, false
		frames := runtime.CallersFrames(r.Stack())
		for {
			f, more := frames.Next()
			sudog = sudog || f.Function == "runtime.acquireSudog"
			switch {
			case strings.HasSuffix(f.File, "_test.go"):
				inTest = true
			case filepath.Base(filepath.Dir(f.File)) == "audio":
				// deliver called the test code below: a listener
				listener = listener || inTest && strings.HasSuffix(f.Function, ".(*Output).deliver")
				ours = true
				if !inTest {
					stack = append(stack, fmt.Sprintf("%s:%d", filepath.Base(f.File), f.Line))
				}
			}
			if !more {
				break
			}
		}
		if ours && !listener && !sudog {
			counts[strings.Join(stack, " < ")] += r.AllocObjects
		}
	}
	return counts
}

// allocated gives the stacks that allocated between two counts of
// allocationsHere, each with how many objects it allocated.
func allocated(before, after map[string]int64) (sites []string) {
	for stack, n := range after {
		if d := n - before[stack]; d > 0 {
			sites = append(sites, fmt.Sprintf("%d at %s", d, stack))
		}
	}
	return sites
}

// TestTheTimedAudibleEventsKeepTheirRoom fails if the Output allocates to
// time the speeches of 17 inputs that wait together, the second time they do.
// Its list of timed audible events (timed) has room for 16 (queuedEvents),
// grows the first time 17 wait together, and keeps the room it grew to,
// whether the stream's close drops the events (dropTimed) or a settle does
// (settleAudibles).
func TestTheTimedAudibleEventsKeepTheirRoom(t *testing.T) {
	defer func(rate int) { runtime.MemProfileRate = rate }(runtime.MemProfileRate)
	runtime.MemProfileRate = 1
	out := NewOutput(OutputConfig{IdleClose: time.Hour})
	_ = out.Close() // the mixer ends, and the delivery touches neither order nor timed: the test alone drives them
	if room := cap(out.timed); room != queuedEvents {
		t.Fatalf("fixture: NewOutput gave the timed events room for %d, want %d", room, queuedEvents)
	}
	for i := range queuedEvents + 1 {
		out.order = append(out.order, &outputInput{name: fmt.Sprintf("input %d", i)})
	}
	round := func(end func()) { // each input's speech waits, is timed, and is dropped
		for _, in := range out.order {
			in.audiblePending = true
		}
		out.timeAudible(runningPosition{}, 48000)
		if len(out.timed) != len(out.order) {
			t.Fatalf("fixture: %d of %d speeches timed", len(out.timed), len(out.order))
		}
		end()
		if len(out.timed) != 0 {
			t.Fatalf("fixture: %d timed events left", len(out.timed))
		}
	}
	round(func() { // the list grows to hold 17, and the stream's close drops them
		if room := cap(out.timed); room <= queuedEvents {
			t.Fatalf("fixture: 17 speeches timed together left the timed events room for %d: the list did not grow", room)
		}
		out.dropTimed()
	})
	before := allocationsHere()
	round(func() { out.settleAudibles(nil, true) })
	round(out.dropTimed)
	after := allocationsHere()
	if sites := allocated(before, after); len(sites) > 0 {
		t.Errorf("the Output allocated to time 17 speeches that waited together, after 17 had: %q", sites)
	}
}

// runningPosition is a stream that runs, and whose account reads 0.
type runningPosition struct{}

func (runningPosition) playPosition() (playPosition, bool) {
	return playPosition{running: true}, true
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
