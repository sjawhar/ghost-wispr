package speakertrace

import (
	"bytes"
	"context"
	"fmt"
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
)

// traced runs f under an execution trace and returns the trace.
func traced(t *testing.T, f func()) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	if err := trace.Start(&buf); err != nil {
		t.Fatal(err)
	}
	f()
	trace.Stop()
	return &buf
}

// regionFault marks the injected stall, so the test finds its cycle among the
// slow ones a loaded machine makes on its own.
const regionFault = "speaker.fault"

// fakeMixer writes frames as the speaker's mixer marks them: each write a
// speaker.write region of a 5 ms sleep, each turn a take of mu inside
// speaker.lock; its turn after write 10 also runs stall, inside regionFault.
func fakeMixer(mu *sync.Mutex, stall func()) {
	ctx := context.Background()
	for i := range 20 {
		r := trace.StartRegion(ctx, RegionLock)
		mu.Lock()
		r.End()
		mu.Unlock()
		w := trace.StartRegion(ctx, RegionWrite)
		time.Sleep(5 * time.Millisecond)
		if i == 10 {
			trace.WithRegion(ctx, regionFault, stall)
		}
		w.End()
	}
}

// holdIt holds mu for d, once locked is closed.
func holdIt(mu *sync.Mutex, d time.Duration, locked chan<- struct{}) {
	mu.Lock()
	close(locked)
	time.Sleep(d)
	mu.Unlock()
}

// passIt waits for mu, yields once while it holds it, and lets it go: a
// waiter queued ahead of the mixer, through which the lock passes to it.
func passIt(mu *sync.Mutex) {
	mu.Lock()
	runtime.Gosched()
	mu.Unlock()
}

// crowd readies a crowd that keeps the mixer runnable but not run, once the
// stall it returns runs: sixteen goroutines for each of Go's processors,
// computing until the stall ends, beside the mixer, which computes a tenth of
// a millisecond at a time and yields after each. With the crowd the mixer
// waits behind it for a processor after each yield, runnable; with no crowd
// it computes nearly the whole stall, which the reader names running, so its
// runnable time comes from the crowd. Two other mixers fail one way or the
// other: one that yields at once in a loop has a turn mostly runnable with no
// crowd at all, from its own scheduling; one that computes without yielding
// holds a processor for Go's whole 10 ms slice each time, and under load
// Linux took its thread away for long enough to make the turn mostly
// running.
//
// Linux can take the mixer's thread away while Go counts the mixer running,
// and the trace records that time as running: Go cannot tell it apart. So the
// crowd lets the processors go only once the mixer has waited at its yields
// for at least d in all, and for at least twice as long as all the rest of
// the stall, which it counts as running, whatever Linux took of it; or else
// after crowdLimit. Time Linux takes while the mixer computes only makes the
// stall longer, and so does a wait after Go preempts the mixer, which the
// mixer does not count. The crowd, not the mixer, ends the stall: the mixer
// learns its wait is long enough only when a processor takes it again, and
// one such wait outlasted the speaker trace's 3 s window in internal/audio.
// What the crowd cannot see is time the mixer's thread loses just after Go
// hands the mixer a processor, before the mixer can note it: counted here as
// waiting, it is running in the trace. With Go on crowdProcs processors,
// below, that time is a wait for a CPU, a few milliseconds.
//
// Each of the crowd looks at the mixer's state once a millisecond. Under the
// race detector, every look goes through the detector along with the mixer's
// own notes of its state, and a crowd that looked without pause kept
// internal/audio's mixer from running for 0.2 to 0.8 s at a time, which the
// trace counts as running, on a machine with no load added.
//
// The goroutines start here, before the trace, and wait for the stall:
// started inside it, they were the mixer computing, thousands of them on a
// machine with many processors, and under a heavy load a turn that failed spent
// 94 of its 188 ms running. t's cleanup lets them go, if the stall never ran,
// and waits for them to leave, so none is left behind. internal/audio's
// speaker trace control crowds its mixer the same way.
//
// Go has at most crowdProcs processors where a crowd runs: the subtest that
// uses it runs in a process of its own (inProcs). With all of a large
// machine's, the crowd was one computing thread for each processor, and with a CPU hog
// on every core most of internal/audio's test process's threads slept in the
// kernel for up to 0.8 s at a time, waiting on the lock that guards the
// process's memory map, its mixer's thread among them while the trace counted
// the mixer running.
func crowd(t *testing.T, d time.Duration) (stall func()) {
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

// crowdProcs, crowdLimit and inProcs are internal/audio's: the processors Go
// has where a crowd runs; the end of a stall in which the mixer never waited
// enough, whose turn must fit the speaker trace's 3 s window there; and how a
// subtest runs in a process of its own whose Go has that many processors.
const (
	crowdProcs = 2
	crowdLimit = 1500 * time.Millisecond
)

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

// liveHeap is a heap that takes long to mark: eight arrays of a million
// pointers, each to the same small object. Each runtime.GC call runs part of
// the collection on its caller, running (it starts the collection and stops
// the world, and sweeps after the mark), and waits for the rest, the mark.
// A heap of a million small objects took about 20 ms a collection, eight or
// nine collections in the fault's 150 ms, and on a loaded machine their
// running parts once made most of the fault's turn, which the reader rightly
// named running. This heap takes 75 to 150 ms to mark, one to three
// collections in the fault, so its turn is mostly the mark the mixer waits
// for. It is built once, before any stall runs: building it is computing,
// which is not what the collector control injects.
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

// collect keeps the mixer in the garbage collector for about d, asking for
// one collection of liveHeap after another and waiting for each.
func collect(d time.Duration) {
	live := liveHeap()
	for start := time.Now(); time.Since(start) < d; {
		runtime.GC()
	}
	runtime.KeepAlive(live)
}

// TestReadNamesWhatHeldTheMixer fails if the stalled turn of the mixer is not
// found and named for what held it: the speaker's lock held by another
// goroutine, which it names, also when the lock reaches the mixer through a
// waiter queued ahead of it; a sleep inside the write; Go running other
// goroutines while the mixer could run; and the garbage collector, which the
// runtime calls "sync" as it does a mutex. It also fails if a turn no longer
// than the bound is returned as slow. On a loaded machine an unstalled turn
// can be slow too, so the stall's turn is found by its region and its cause.
func TestReadNamesWhatHeldTheMixer(t *testing.T) {
	const slow = 40 * time.Millisecond
	for _, tc := range []struct {
		name  string
		stall func(mu *sync.Mutex)
		// ready, when set, readies the stall on the subtest's t before the
		// trace starts, and returns it.
		ready func(t *testing.T) (stall func())
		// procs, when set, is how many processors Go may have in the
		// process that runs the subtest (inProcs).
		procs int
		want  []string
	}{
		{name: "the lock held", stall: func(mu *sync.Mutex) {
			locked := make(chan struct{})
			go holdIt(mu, 150*time.Millisecond, locked)
			<-locked // the next turn's take of the lock waits
		}, want: []string{"the Output's lock", "holdIt"}},
		{name: "the lock held, passed on by a waiter", stall: func(mu *sync.Mutex) {
			locked := make(chan struct{})
			go holdIt(mu, 250*time.Millisecond, locked)
			<-locked
			go passIt(mu)
			time.Sleep(20 * time.Millisecond) // passIt queues for the lock before the mixer does
		}, want: []string{"the Output's lock", "passIt", "holdIt"}},
		{name: "a sleep in the write", stall: func(*sync.Mutex) { time.Sleep(150 * time.Millisecond) }, want: []string{"a sleep inside " + regionFault}},
		{name: "no processor free", ready: func(t *testing.T) func() { return crowd(t, 150*time.Millisecond) }, procs: crowdProcs, want: []string{"runnable but not run", "inside " + regionFault}},
		{name: "garbage collection", stall: func(*sync.Mutex) { collect(150 * time.Millisecond) }, want: []string{"garbage collection", "inside " + regionFault, "the collector marked for"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.procs != 0 && inProcs(t, tc.procs) {
				return
			}
			liveHeap() // built before the stall, not in it
			stall := tc.stall
			if tc.ready != nil {
				ready := tc.ready(t)
				stall = func(*sync.Mutex) { ready() }
			}
			var mu sync.Mutex
			buf := traced(t, func() { fakeMixer(&mu, func() { stall(&mu) }) })
			cycles, err := Read(buf, slow)
			if err != nil {
				t.Fatal(err)
			}
			var found []string
			stalled := false
			for i := range cycles {
				c := &cycles[i]
				if c.Length() <= slow {
					t.Fatalf("a cycle of %v returned as longer than %v", c.Length(), slow)
				}
				got := c.Classify()
				found = append(found, fmt.Sprintf("%v: %s %v", c.Length().Round(time.Millisecond), got, c.Spent))
				if c.Length() >= 120*time.Millisecond && containsAll(got, tc.want) { // four fifths of the stall: a stall that ends a turn early
					stalled = true
				}
			}
			if !stalled {
				t.Fatalf("no slow cycle of at least 120ms names %q; the slow cycles: %q", tc.want, found)
			}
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

// TestATraceWithNoWriteSaysSo fails if a trace taken while the speaker did
// not play reads as one with no slow cycle, a clean result, instead of an
// error.
func TestATraceWithNoWriteSaysSo(t *testing.T) {
	buf := traced(t, func() { time.Sleep(10 * time.Millisecond) })
	if _, err := Read(buf, 40*time.Millisecond); err == nil || !strings.Contains(err.Error(), "no speaker.write region") {
		t.Fatalf("Read = %v, want an error that the trace holds no speaker.write region", err)
	}
}
