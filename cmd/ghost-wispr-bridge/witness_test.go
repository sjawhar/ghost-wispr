package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"
)

// A test that judges how late the bridge is must tell two things apart: the
// bridge held itself (it computed, slept, or was in a system call), or the
// host kept the test's process from running. The witness tells them apart. It
// is a second process, so nothing the bridge does can hold it, and it sees
// from outside what the host does to the first: that it is stopped, that its
// threads wait for a CPU or for memory that the kernel reads back from the
// disk, and, by its own late wake-ups, that the whole machine stood still.

// witnessOf is set in the environment of the witness alone: the ID of the
// process it watches.
const witnessOf = "GHOST_WISPR_TEST_WITNESS_OF"

// witnessLook is how often the witness looks. What it says of an interval can
// be off by one look at each end.
const witnessLook = 10 * time.Millisecond

func TestMain(m *testing.M) {
	if pid := os.Getenv(witnessOf); pid != "" {
		witnessRun(pid, os.Stdin, os.Stdout)
		return
	}
	stop, err := theWitness.start()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start the witness of the host:", err)
		os.Exit(1)
	}
	code := m.Run()
	stop()
	os.Exit(code)
}

// hostClock reads the machine's clock. It is the same in every process, and
// it runs on in a testing/synctest bubble, whose own clock stands still while
// a goroutine computes or is in a system call.
func hostClock() time.Duration {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		panic(err)
	}
	return time.Duration(ts.Nano())
}

// hostClockAt gives what hostClock read at at, a time read off the wall clock
// and not in a bubble.
func hostClockAt(at time.Time) time.Duration { return hostClock() - time.Since(at) }

// witness is the test's side of the witness: it asks, and the witness answers.
type witness struct {
	mu     sync.Mutex
	ask    io.WriteCloser
	answer *bufio.Reader
	asking [][2]time.Duration // when the test waited for an answer
}

var theWitness witness

func (w *witness) start() (stop func(), err error) {
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), witnessOf+"="+strconv.Itoa(os.Getpid()))
	cmd.Stderr = os.Stderr
	if w.ask, err = cmd.StdinPipe(); err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	w.answer = bufio.NewReader(out)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	// Its first answer says that it looks.
	if _, err := w.took(0, 0); err != nil {
		return nil, err
	}
	return func() { _ = w.ask.Close(); _ = cmd.Wait() }, nil
}

func (w *witness) took(from, to time.Duration) (time.Duration, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	asked := hostClock()
	if _, err := fmt.Fprintln(w.ask, int64(from), int64(to)); err != nil {
		return 0, err
	}
	var took int64
	if _, err := fmt.Fscanln(w.answer, &took); err != nil {
		return 0, err
	}
	d := time.Duration(took)
	for _, a := range w.asking {
		d += max(0, min(a[1], to)-max(a[0], from))
	}
	w.asking = append(w.asking, [2]time.Duration{asked, hostClock()})
	return min(d, to-from), nil
}

// hostTook gives how much of the time between two readings of hostClock the
// host kept the test's process from running, as the witness saw it.
func hostTook(t testing.TB, from, to time.Duration) time.Duration {
	t.Helper()
	d, err := theWitness.took(from, to)
	if err != nil {
		t.Fatalf("ask the witness what the host did: %v", err)
	}
	return d
}

// busyFor gives how much of the time between two readings of hostClock the
// test's process had for itself.
func busyFor(t testing.TB, from, to time.Duration) time.Duration {
	t.Helper()
	d := to - from
	if d < witnessLook {
		return d
	}
	return d - hostTook(t, from, to)
}

// witnessSight is what the witness saw up to one look: how long the process
// was stopped so far, and how long a thread of it waited for the host.
type witnessSight struct{ at, stopped, waited time.Duration }

// witnessRun watches the process pid and answers each question on in, until
// in ends, which it does with the process.
func witnessRun(pid string, in io.Reader, out io.Writer) {
	asks := make(chan [2]time.Duration)
	go func() {
		defer close(asks)
		r := bufio.NewReader(in)
		for {
			var from, to int64
			if _, err := fmt.Fscanln(r, &from, &to); err != nil {
				return
			}
			asks <- [2]time.Duration{time.Duration(from), time.Duration(to)}
		}
	}()
	it, self := waitsOf(pid), waitsOf("self")
	now := witnessSight{at: hostClock()}
	it.more(0)
	self.more(0)
	var seen []witnessSight
	wasStopped := false
	look := func() {
		at := hostClock()
		gap := at - now.at
		isStopped := stoppedNow(pid)
		// A stop of the whole machine stops the witness too. Its own waits
		// for a CPU or for memory say nothing of the process.
		late := gap - witnessLook - self.more(gap)
		switch {
		case wasStopped || isStopped:
			now.stopped += gap
		case late > witnessLook/5:
			now.stopped += late
		}
		now.at, wasStopped = at, isStopped
		now.waited += it.more(gap)
		seen = append(seen, now)
	}
	for {
		look()
		select {
		case ask, ok := <-asks:
			if !ok {
				return
			}
			look()
			_, _ = fmt.Fprintln(out, int64(witnessTook(seen, ask[0], ask[1])))
		case <-time.After(witnessLook):
		}
	}
}

// witnessTook gives the time that the host took between from and to: the
// stops, and the waits for a CPU or for memory, from the last look before to
// the first after.
func witnessTook(seen []witnessSight, from, to time.Duration) time.Duration {
	i, _ := slices.BinarySearchFunc(seen, from, func(s witnessSight, at time.Duration) int { return int(s.at - at) })
	j, _ := slices.BinarySearchFunc(seen, to, func(s witnessSight, at time.Duration) int { return int(s.at - at) })
	a, b := seen[max(0, i-1)], seen[min(j, len(seen)-1)]
	return max(0, min(b.stopped-a.stopped+b.waited-a.waited, to-from))
}

// statOf gives the fields of a stat file of /proc from the state on.
func statOf(path string) []string {
	stat, err := os.ReadFile(path)
	if err != nil {
		return nil // it ended
	}
	return strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
}

// stoppedNow tells whether a signal holds the process pid stopped.
func stoppedNow(pid string) bool {
	stat := statOf("/proc/" + pid + "/stat")
	return len(stat) > 0 && stat[0] == "T"
}

// hostWaits reads how long the threads of a process waited for the host.
type hostWaits struct {
	tasks string
	of    map[string]threadWaits
}

// threadWaits is what the kernel counted of one thread so far.
type threadWaits struct {
	ran, queued time.Duration // on a CPU, and waiting for one
	pageIns     int64         // faults that read the disk
	// onDisk is how long the thread has now been in a wait for the disk. Only
	// its end shows whether it was a page-in or a file of the thread's own.
	onDisk time.Duration
}

func waitsOf(pid string) *hostWaits {
	return &hostWaits{tasks: "/proc/" + pid + "/task", of: map[string]threadWaits{}}
}

// more gives the longest that one of the threads waited since the last call,
// gap ago: several wait at the same time.
func (h *hostWaits) more(gap time.Duration) time.Duration {
	threads, _ := os.ReadDir(h.tasks)
	var most time.Duration
	for _, thread := range threads {
		dir := filepath.Join(h.tasks, thread.Name())
		sched, _ := os.ReadFile(filepath.Join(dir, "schedstat"))
		stat := statOf(filepath.Join(dir, "stat"))
		var ran, queued int64
		if n, _ := fmt.Sscan(string(sched), &ran, &queued); n < 2 || len(stat) < 10 {
			continue // the thread ended
		}
		was, now := h.of[thread.Name()], threadWaits{ran: time.Duration(ran), queued: time.Duration(queued)}
		now.pageIns, _ = strconv.ParseInt(stat[9], 10, 64)
		waited := now.queued - was.queued
		switch {
		case now.pageIns > was.pageIns:
			// It waited for memory in all the time that it did not run.
			waited = was.onDisk + gap - (now.ran - was.ran)
		case stat[0] == "D":
			now.onDisk = was.onDisk + gap
		}
		most = max(most, waited)
		h.of[thread.Name()] = now
	}
	return most
}

const (
	// bubbleBusy is how long the goroutines of a bubble may compute or be in
	// system calls within one bubbleSlice of its clock. The least time that a
	// test in a bubble allows the bridge is the Pi's 250 ms with no message.
	bubbleBusy  = 200 * time.Millisecond
	bubbleSlice = 20 * time.Millisecond
	// bubbleWatched is how far the bubble's clock may go. The watch keeps the
	// clock moving, so a test whose goroutines all wait for ever is found out
	// only once the watch has ended.
	bubbleWatched = time.Hour
)

// bubble runs f in a testing/synctest bubble. The bubble's clock stands still
// while a goroutine computes or is in a system call, so on it a bridge that is
// late that way is not late at all: bubble fails the test when that took
// bubbleBusy or more, less what the host took. A test does its own work with
// files before the bubble: a loaded disk can hold a write for a second, and
// the witness takes that for the bridge's.
func bubble(t *testing.T, f func(t *testing.T)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		quit, done := make(chan struct{}), make(chan struct{})
		type slice struct {
			at       time.Duration // on the bubble's clock
			from, to time.Duration // on the host's
		}
		var long []slice
		began, last := time.Now(), hostClock()
		look := func() {
			now := hostClock()
			if now-last >= bubbleBusy {
				long = append(long, slice{time.Since(began), last, now})
			}
			last = now
		}
		go func() {
			defer close(done)
			for time.Since(began) < bubbleWatched {
				select {
				case <-quit:
					return
				case <-time.After(bubbleSlice):
					look()
				}
			}
		}()
		// This cleanup is the first, so it runs after all of f's.
		t.Cleanup(func() {
			close(quit)
			<-done
			look()
			for _, s := range long {
				if busy := busyFor(t, s.from, s.to); busy >= bubbleBusy {
					t.Errorf("%v into the test, its goroutines computed or were in system calls for %v within %v of the bubble's clock; want less than %v",
						s.at, busy, bubbleSlice, bubbleBusy)
				}
			}
			if d := time.Since(began); d >= bubbleWatched {
				t.Errorf("the bubble's clock went %v; bubble watches %v of it", d, bubbleWatched)
			}
		})
		f(t)
	})
}

// runInBubble runs f as a subtest in a testing/synctest bubble. f runs no
// subtest of its own.
func runInBubble(t *testing.T, name string, f func(t *testing.T)) {
	t.Helper()
	t.Run(name, func(t *testing.T) { bubble(t, f) })
}
