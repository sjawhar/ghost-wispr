//go:build linux

package audio

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"runtime/trace"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/speakertrace"
)

// injectStream is the speaker's ALSA stream on a fake device, with a fault
// injected into the mixer's path at its at'th write.
type injectStream struct {
	*alsaStream
	writes atomic.Int64
	at     int64
	fault  func()
}

func (s *injectStream) Write(frame []int16) error {
	if s.writes.Add(1) == s.at {
		s.fault()
	}
	return s.alsaStream.Write(frame)
}

// spin computes for d.
func spin(d time.Duration) {
	for deadline := time.Now().Add(d); time.Now().Before(deadline); {
	}
}

// crowd readies a crowd that keeps the mixer runnable but not run, once the
// fault it returns runs: sixteen goroutines for each of Go's processors,
// computing until the fault ends, beside the mixer, which computes a tenth of
// a millisecond at a time and yields after each. With the crowd the mixer
// waits behind it for a processor after each yield, runnable; with no crowd
// it computes nearly the whole fault, which the reader names running, so its
// runnable time comes from the crowd.
//
// Linux can take the mixer's thread away while Go counts the mixer running,
// and the trace records that time as running: Go cannot tell it apart. So the
// crowd lets the processors go only once the mixer has waited at its yields
// for at least d in all, and for at least twice as long as all the rest of
// the fault, which it counts as running, whatever Linux took of it; or else
// after crowdLimit. Time Linux takes while the mixer computes only makes the
// fault longer, and so does a wait after Go preempts the mixer, which the
// mixer does not count. The crowd, not the mixer, ends the fault: the mixer
// learns its wait is long enough only when a processor takes it again, and
// one such wait outlasted the speaker trace's 3 s window. What the crowd
// cannot see is time the mixer's thread loses just after Go hands the mixer a
// processor, before the mixer can note it: counted here as waiting, it is
// running in the trace. With Go on crowdProcs processors, below, that time is
// a wait for a CPU, a few milliseconds.
//
// Each of the crowd looks at the mixer's state once a millisecond. Under the
// race detector, every look goes through the detector along with the mixer's
// own notes of its state, and a crowd that looked without pause kept the
// mixer from running for 0.2 to 0.8 s at a time, which the trace counts as
// running, on a machine with no load added. Without the race detector the
// mixer ran 2 to 3 ms of such a fault; looking once a millisecond, it runs 5
// to 8 ms with it.
//
// The goroutines start here, before the trace, and wait for the fault:
// started inside it, they were the mixer computing, thousands of them on a
// machine with many processors, and under a heavy load a fault's turn that
// failed was named running. t's cleanup lets them go, if the fault never ran,
// and waits for them to leave, so none is left behind. internal/speakertrace's
// control crowds its mixer the same way.
//
// Go has at most crowdProcs processors where a crowd runs: the subtest that
// uses it runs in a process of its own (inProcs). With all of a large
// machine's, the crowd was one computing thread for each processor, and with a CPU hog
// on every core most of the test process's threads slept in the kernel for up
// to 0.8 s at a time, waiting on the lock that guards the process's memory
// map to map memory or to take a page fault, many of them until the crowd
// stopped. The mixer's thread was among them just after Go handed it a
// processor: in one such stretch Go counted the mixer running for 719 ms
// while its thread slept 528 ms, waited 196 ms for a CPU and ran 23 ms. A
// turn stalled so was named running in 2 of 350 runs. With two processors,
// the longest any thread of the process slept so in 150 runs was 5.2 ms.
func crowd(t *testing.T, d time.Duration) (fault func()) {
	start := make(chan struct{})
	release := sync.OnceFunc(func() { close(start) })
	var (
		began time.Time
		done  atomic.Bool
		// yielded is, while the mixer waits for a processor, how long it
		// had run since began when it yielded; 0 while it runs.
		yielded atomic.Int64
	)
	var spinning sync.WaitGroup
	for range 16 * runtime.GOMAXPROCS(0) {
		spinning.Go(func() {
			<-start
			for !done.Load() {
				for end := time.Now().Add(time.Millisecond); time.Now().Before(end); {
				}
				elapsed := time.Since(began)
				ran := time.Duration(yielded.Load())
				waited := elapsed - ran
				if elapsed >= crowdLimit || ran != 0 && waited >= d && waited >= 2*ran && yielded.Load() == int64(ran) {
					done.Store(true)
				}
			}
		})
	}
	t.Cleanup(func() {
		done.Store(true)
		release()
		spinning.Wait()
	})
	return func() {
		began = time.Now()
		release() // readying the crowd is the mixer running
		var waited time.Duration
		for !done.Load() && time.Since(began) < crowdLimit {
			for end := time.Now().Add(100 * time.Microsecond); time.Now().Before(end); {
			}
			ran := time.Since(began) - waited
			yielded.Store(int64(ran))
			runtime.Gosched()
			yielded.Store(0)
			waited = time.Since(began) - ran
		}
		done.Store(true)
	}
}

// crowdProcs is how many processors Go has where a crowd runs: two, so the
// crowd still holds every one of them, and the mixer and the rest of the test
// still have more than one to run on before the fault.
const crowdProcs = 2

// inProcs runs t, by its full name, in a new process of this test binary in
// which Go has procs processors, when Go here has more, and reports whether
// it did. Go's processors are set when that process starts. Changing them in
// this one instead, before the trace and back after it, would change them
// under the tests that run after t, and with Go 1.25 the trace the next
// subtest started was broken ("failed to advance") in each of 10 runs; Go
// 1.26 fixed that.
func inProcs(t *testing.T, procs int) bool {
	t.Helper()
	if runtime.GOMAXPROCS(0) <= procs {
		return false
	}
	var run []string
	for name := range strings.SplitSeq(t.Name(), "/") {
		run = append(run, "^"+regexp.QuoteMeta(name)+"$")
	}
	args := []string{"-test.run=" + strings.Join(run, "/"), "-test.count=1", "-test.v"}
	if deadline, ok := t.Deadline(); ok {
		args = append(args, "-test.timeout="+time.Until(deadline).String())
	}
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), fmt.Sprintf("GOMAXPROCS=%d", procs))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s, in a process with %d processors: %v\n%s", t.Name(), procs, err, out)
	}
	if !bytes.Contains(out, []byte("--- PASS: "+t.Name()+" (")) {
		t.Fatalf("%s did not run in the process with %d processors:\n%s", t.Name(), procs, out)
	}
	return true
}

// crowdLimit ends a crowd's fault in which the mixer never waited enough: one
// with no crowd, or one Go preempted it in. Its turn, and the 250 ms before
// its capture is saved, fit the speaker trace's 3 s window with room for the
// crowd to leave: with a 2 s limit and two CPU hogs on every core, it took up
// to 0.67 s, and a fault lasted 2.67 s.
const crowdLimit = 1500 * time.Millisecond

// liveHeap is a heap that takes long to mark: eight arrays of a million
// pointers, each to the same small object. Each runtime.GC call runs part of
// the collection on its caller, running (it starts the collection and stops
// the world, and sweeps after the mark), and waits for the rest, the mark.
// A heap of a million small objects took about 20 ms a collection, eight or
// nine collections in the fault's 150 ms, and on a loaded machine their
// running parts once made most of the fault's turn, which the reader rightly
// named running. This heap takes 75 to 150 ms to mark, one to three
// collections in the fault, so its turn is mostly the mark the calling
// goroutine waits for. It is built once, before any fault runs: building it
// is computing, which is not what the collector control injects.
var liveHeap = sync.OnceValue(func() [][]*[16]byte {
	target := new([16]byte)
	live := make([][]*[16]byte, 8)
	for i := range live {
		live[i] = make([]*[16]byte, 1<<20)
		for j := range live[i] {
			live[i][j] = target
		}
	}
	return live
})

// collect keeps the calling goroutine in the garbage collector for about d,
// asking for one collection of liveHeap after another and waiting for each.
func collect(d time.Duration) {
	live := liveHeap()
	for start := time.Now(); time.Since(start) < d; {
		runtime.GC()
	}
	runtime.KeepAlive(live)
}

// holdTheLock takes out's lock, says so on locked, and holds it for d.
func holdTheLock(out *Output, d time.Duration, locked chan<- struct{}) {
	out.mu.Lock()
	close(locked)
	time.Sleep(d)
	out.mu.Unlock()
}

// TestTheMixersRegionsAreTheReadersRegions fails if the regions the mixer
// marks are not the ones internal/speakertrace reads.
func TestTheMixersRegionsAreTheReadersRegions(t *testing.T) {
	if regionWrite != speakertrace.RegionWrite || regionPacer != speakertrace.RegionPacer || regionLock != speakertrace.RegionLock {
		t.Fatalf("the mixer marks %q, %q and %q; the reader reads %q, %q and %q", regionWrite, regionPacer, regionLock,
			speakertrace.RegionWrite, speakertrace.RegionPacer, speakertrace.RegionLock)
	}
}

// nopStream is a stream whose writes do nothing.
type nopStream struct{ PlaybackStream }

func (nopStream) Write([]int16) error { return nil }

// TestTheMixersRegionsAllocateNothing fails if marking the mixer's regions
// allocates while a trace runs: a mixer that allocates during a collection's
// mark phase is made to help mark and to wait for the phase to end, so the
// trace would put it in waits it never has without one.
func TestTheMixersRegionsAllocateNothing(t *testing.T) {
	if err := trace.Start(io.Discard); err != nil {
		t.Fatal(err)
	}
	defer trace.Stop()
	out := &Output{}
	frame := make([]int16, 480)
	for name, f := range map[string]func(){
		"the lock":  func() { out.lockForMix(); out.mu.Unlock() },
		"the write": func() { _ = writeFrame(nopStream{}, frame) },
		"the pacer": func() { pacerSleep(0) },
	} {
		if n := testing.AllocsPerRun(100, f); n != 0 {
			t.Errorf("%s's region allocates %v times while a trace runs, want 0", name, n)
		}
	}
}

// TestTheMixersStreamCheckWaitsInsideTheLockRegion fails if the mixer's check
// that Close has not given its stream up (Output.gone), which it makes before
// every write, waits for the Output's lock outside regionLock: a trace then
// reads a writer that held the lock between two writes as "a lock outside the
// speaker's regions", not as the Output's lock and who held it (the review
// of #285, round 11). Between two writes another goroutine holds the lock for
// 150 ms. The control is the mixer's other take of the lock (lockForMix).
func TestTheMixersStreamCheckWaitsInsideTheLockRegion(t *testing.T) {
	for _, control := range []bool{true, false} {
		name := "the check"
		if control {
			name = "control: the mixer's take of the lock"
		}
		t.Run(name, func(t *testing.T) {
			var capture bytes.Buffer
			if err := trace.Start(&capture); err != nil {
				t.Fatal(err)
			}
			stopped := false
			defer func() {
				if !stopped {
					trace.Stop()
				}
			}()
			out := &Output{}
			frame := make([]int16, 240)
			_ = writeFrame(nopStream{}, frame)
			locked := make(chan struct{})
			go holdTheLock(out, 150*time.Millisecond, locked)
			<-locked
			if control {
				out.lockForMix()
				out.mu.Unlock()
			} else {
				_ = out.gone()
			}
			_ = writeFrame(nopStream{}, frame)
			trace.Stop()
			stopped = true
			cycles, err := speakertrace.Read(bytes.NewReader(capture.Bytes()), 40*time.Millisecond)
			if err != nil {
				t.Fatal(err)
			}
			seen := false
			for i := range cycles {
				c := &cycles[i]
				if c.Length() < 120*time.Millisecond {
					continue
				}
				seen = true
				got := c.Classify()
				t.Logf("%v: %s; %v", c.Length(), got, c.Spent)
				if !containsAll(got, []string{"the Output's lock", "holdTheLock"}) {
					t.Errorf("the %v cycle with the lock held does not name the Output's lock and its holder: %s", c.Length(), got)
				}
			}
			if !seen {
				t.Fatal("control: the trace has no cycle of 120 ms or more, the lock's hold")
			}
		})
	}
}

// regionFault marks an injected fault in the trace, so the test finds the
// fault's cycle among the slow ones a loaded machine makes on its own. Its
// name starts with "speaker.", so the reader counts time in it as time in it.
const regionFault = "speaker.fault"

// TestTheSpeakerTraceSaysWhatKeptTheMixerFromTheDevice fails unless the speaker
// trace, saved on the underrun that a fault in the mixer's path causes on a
// device that plays in real time from an 80 ms buffer, names that fault as
// what kept the mixer from the device: a sleep inside the stream's write,
// computing inside it, the Output's lock held by another goroutine, which it
// names, Go running other goroutines while the mixer could run, and the
// garbage collector, which the runtime calls "sync" as it does a lock. These are
// the instrument's controls: a capture of a real underrun is read only as far
// as these are named right. The fault runs inside regionFault, so a slow
// cycle the machine makes on its own, which can be longer, is not taken for it.
func TestTheSpeakerTraceSaysWhatKeptTheMixerFromTheDevice(t *testing.T) {
	const stall = 150 * time.Millisecond
	for _, tc := range []struct {
		name  string
		fault func(out *Output)
		// ready, when set, readies the fault on the subtest's t before the
		// trace starts, and returns it.
		ready func(t *testing.T) (fault func())
		// procs, when set, is how many processors Go may have in the
		// process that runs the subtest (inProcs).
		procs int
		want  []string
	}{
		{name: "a sleep in the write", fault: func(*Output) { time.Sleep(stall) }, want: []string{"a sleep inside " + regionFault}},
		{name: "computing in the write", fault: func(*Output) { spin(stall) }, want: []string{"running", "inside " + regionFault}},
		{name: "the Output's lock held", fault: func(out *Output) {
			locked := make(chan struct{})
			go holdTheLock(out, stall, locked)
			<-locked // the write returns, and the mixer's next take of the lock waits
		}, want: []string{"the Output's lock", "holdTheLock"}},
		{name: "no processor free", ready: func(t *testing.T) func() { return crowd(t, stall) }, procs: crowdProcs, want: []string{"runnable but not run", "inside " + regionFault}},
		{name: "garbage collection", fault: func(*Output) { collect(stall) }, want: []string{"garbage collection", "inside " + regionFault}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.procs != 0 && inProcs(t, tc.procs) {
				return
			}
			liveHeap() // built before the fault, not in it
			fault := tc.fault
			if tc.ready != nil {
				ready := tc.ready(t)
				fault = func(*Output) { ready() }
			}
			st, err := StartSpeakerTrace(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			// A process runs one flight recorder at a time: a subtest that
			// fails before it stops its own must not fail the next one's start.
			t.Cleanup(st.Stop)
			st.every = 0 // save on every underrun: a stray one must not take the fault's capture's place
			saved := make(chan string, 64)
			st.saved = func(path string) { saved <- path }
			pcm := newFakePCM(48000, 48000*int(alsaBuffer/time.Millisecond)/1000)
			stream := &injectStream{alsaStream: streamOn(pcm), at: 50}
			var out *Output
			stream.fault = func() { trace.WithRegion(traceRegions, regionFault, func() { fault(out) }) }
			out = NewOutput(OutputConfig{IdleClose: 100 * time.Millisecond, Underrun: st.Underrun, Open: func(string) (PlaybackStream, int, error) {
				return stream, pcm.rate, nil
			}})
			t.Cleanup(func() { _ = out.Close() })
			ctx := testContext(t)
			voice := out.Begin(InputVoice, nil)
			if err := voice.WriteAll(ctx, sine(48000, 2*time.Second, 440, 8000), mono48k); err != nil {
				t.Fatal(err)
			}
			if err := voice.Drain(ctx); err != nil {
				t.Fatal(err)
			}
			_ = out.Close()
			st.Stop()
			if stream.writes.Load() < stream.at {
				t.Fatalf("control: the mixer wrote %d frames, fewer than the %d the fault needs", stream.writes.Load(), stream.at)
			}
			close(saved)
			files := 0
			var slow []string
			for path := range saved {
				files++
				f, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				cycles, err := speakertrace.Read(f, 40*time.Millisecond)
				_ = f.Close()
				if err != nil {
					t.Fatalf("read %s: %v", path, err)
				}
				for i := range cycles {
					c := &cycles[i]
					got := c.Classify()
					slow = append(slow, fmt.Sprintf("%v: %s %v", c.Length().Round(time.Millisecond), got, c.Spent))
					if c.Length() >= stall*4/5 && containsAll(got, tc.want) {
						t.Logf("the fault's cycle: %v: %s; all: %v", c.Length(), got, c.Spent)
						return
					}
				}
			}
			if files == 0 {
				t.Fatal("control: the fault's underrun saved no capture")
			}
			t.Fatalf("no slow cycle of at least %v in %d captures names %q; the slow cycles: %q", stall*4/5, files, tc.want, slow)
		})
	}
}

func containsAll(s string, subs []string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
}
