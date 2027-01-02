package main

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
// disk, and, by a heartbeat on each CPU, that the machine or a CPU of it stood
// still. It also passes the tests' output on, so that no write of it waits for
// a reader (takeOutput).
// A bridge that reads a file through a memory mapping would wait for the disk
// in the same way, and the witness would take that for the host's: this one
// maps none.

// witnessOf is set in the environment of the witness alone: the ID of the
// process it watches.
const witnessOf = "GHOST_WISPR_TEST_WITNESS_OF"

// witnessLook is how often the witness looks. What it says of an interval can
// be off by one look at each end.
const witnessLook = 10 * time.Millisecond

// leastStop is the least time by which a CPU's clock wakes a thread late that
// counts as a stop of the CPU.
const leastStop = 2 * time.Millisecond

// longWait is longer than a thread that slept waits for its turn on a CPU that
// goes on.
const longWait = 20 * time.Millisecond

func TestMain(m *testing.M) {
	if pid := os.Getenv(witnessOf); pid != "" {
		// It ends after the tests' process, however that ends: an interrupt
		// from a terminal goes to both, and what the one wrote last is here.
		signal.Ignore(unix.SIGHUP, unix.SIGINT, unix.SIGQUIT, unix.SIGTERM, unix.SIGPIPE)
		relays := relayPipes(os.Args[1:])
		if err := witnessRun(pid, os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "the witness of the host:", err)
			os.Exit(1)
		}
		relays.Wait()
		return
	}
	// What a process reads from the disk once, at the first use, can else be
	// read in a bubble: the machine's time zone, and the client certificate that
	// the first of Google's clients looks for.
	_, _ = time.Now().Zone()
	if err := os.Setenv("GOOGLE_API_USE_CLIENT_CERTIFICATE", "false"); err != nil {
		fmt.Fprintln(os.Stderr, "keep Google's clients off the disk:", err)
		os.Exit(1)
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
	asked  span // when the test last waited for an answer
}

var theWitness witness

func (w *witness) start() (stop func(), err error) {
	letChildrenWatch()
	pipes, err := takeOutput()
	defer func() {
		if err != nil {
			giveBackOutput(pipes)
		}
	}()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), witnessOf+"="+strconv.Itoa(os.Getpid()))
	for _, p := range pipes {
		cmd.Args, cmd.ExtraFiles = append(cmd.Args, p.name), append(cmd.ExtraFiles, p.from, p.to)
		cmd.Stderr = p.to
	}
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
	for _, p := range pipes {
		_ = p.from.Close()
	}
	// Its first answer says that it looks.
	if _, err := w.took(0, 0, false); err != nil {
		return nil, err
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_ = cmd.Wait()
		giveBackOutput(pipes) // also when it ended too early: a test that asks it says so
	}()
	return func() { giveBackOutput(pipes); _ = w.ask.Close(); <-ended }, nil
}

func (w *witness) took(from, to time.Duration, inBubble bool) (time.Duration, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	began := hostClock()
	if _, err := fmt.Fprintln(w.ask, int64(from), int64(to), inBubble, int64(w.asked.from), int64(w.asked.to)); err != nil {
		return 0, err
	}
	var took int64
	if _, err := fmt.Fscanln(w.answer, &took); err != nil {
		return 0, err
	}
	w.asked = span{began, hostClock()}
	return time.Duration(took), nil
}

// hostTook gives how much of the time between two readings of hostClock the
// host kept the test's process from running, as the witness saw it. A stop of
// one CPU counts whichever the process was on, since a goroutine that slept on
// it wakes late too, and the witness cannot tell that from outside: a bridge
// that holds itself on one CPU while another stands still is excused for that
// long.
func hostTook(t testing.TB, from, to time.Duration) time.Duration {
	t.Helper()
	return askWitness(t, from, to, false)
}

// busyFor gives how much of the time between two readings of hostClock the
// goroutines of a bubble had for themselves. None of them sleeps by the
// machine's clock, so a CPU that stands still takes time from them only while a
// thread of the process ran on it or was about to.
func busyFor(t testing.TB, from, to time.Duration) time.Duration {
	t.Helper()
	d := to - from
	if d < witnessLook {
		return d
	}
	return d - askWitness(t, from, to, true)
}

func askWitness(t testing.TB, from, to time.Duration, inBubble bool) time.Duration {
	t.Helper()
	d, err := theWitness.took(from, to, inBubble)
	if err != nil {
		t.Fatalf("ask the witness what the host did: %v", err)
	}
	return d
}

// moment is a time on the clock that the test reads, a bubble's in a bubble, and
// on the host's.
type moment struct {
	at   time.Time
	host time.Duration
}

func momentNow() moment { return moment{at: time.Now(), host: hostClock()} }

// after gives how long after from the moment m came, in a bubble, as a clock of
// the machine would. The bubble's clock stands still while a goroutine computes
// or is in a system call, so that time is added, less what the host took. Every
// limit that a test in a bubble holds the bridge to, and that a wait alone does
// not reach exactly, is on this time: on the bubble's clock a bridge that waits
// 600 ms and is then 160 ms in a system call would keep a limit of 750 ms.
//
// limit is what the test holds that time to. The host can take a CPU from one
// thread while the bridge is in a system call on another, which goes on all the
// same, and the witness cannot tell that from outside. So a time that is within
// the limit only by what the host took says nothing, and the bubble goes again
// (keepsLimits).
func (m moment) after(t testing.TB, from moment, limit time.Duration) time.Duration {
	t.Helper()
	waited, own := m.at.Sub(from.at), busyFor(t, from.host, m.host)
	judge(t, waited, own, m.host-from.host, limit)
	return waited + own
}

// bubbles holds the tests that run in a bubble now, each with its *bubbleRun.
var bubbles sync.Map

// bubbleRun is what one run of a bubble says of the limits that it kept.
type bubbleRun struct {
	unsure atomic.Bool // it kept one only by what the host took
	near   atomic.Bool // and the bridge came near that one by itself
	past   atomic.Bool // it may have broken one by its own time, by too little to be sure
}

// judge notes in the run of t's bubble what it says of a limit (unsureOf).
func judge(t testing.TB, waited, own, host, limit time.Duration) {
	note(t, func() (unsure, near, past bool) {
		unsure, near = unsureOf(waited, own, host, limit)
		return unsure, near, false
	})
}

// note notes in the run of t's bubble, if t runs in one, whether the run is
// unsure of a limit, near it, and maybe past it.
func note(t testing.TB, says func() (unsure, near, past bool)) {
	b, ok := bubbles.Load(t)
	if !ok {
		return
	}
	unsure, near, past := says()
	if unsure {
		b.(*bubbleRun).unsure.Store(true)
	}
	if near {
		b.(*bubbleRun).near.Store(true)
	}
	if past {
		b.(*bubbleRun).past.Store(true)
	}
}

// unsureOf tells whether a time says nothing of its limit: the bubble's clock
// went waited, and in the time host of the host's clock the bridge had own for
// itself. It kept the limit with own, and would not have with host. It was near
// the limit when own is more than half of what waited left of it.
func unsureOf(waited, own, host, limit time.Duration) (unsure, near bool) {
	room := limit - waited
	unsure = own <= room && host > room
	return unsure, unsure && own > room/2
}

// tookOver tells whether more than limit went by since from (after), and how
// much. It is false outside a bubble, where the clock itself counts all. It asks
// the witness only when the host's clock leaves room for that.
func tookOver(t testing.TB, from moment, limit time.Duration) (time.Duration, bool) {
	t.Helper()
	now := momentNow()
	if _, ok := bubbles.Load(t); !ok || now.at.Sub(from.at)+now.host-from.host <= limit {
		return 0, false
	}
	took := now.after(t, from, limit)
	return took, took > limit
}

// span is a time between two readings of hostClock.
type span struct{ from, to time.Duration }

// clipped gives what of the spans lies between from and to.
func clipped(spans []span, from, to time.Duration) []span {
	var out []span
	for _, s := range spans {
		if s = (span{max(s.from, from), min(s.to, to)}); s.from < s.to {
			out = append(out, s)
		}
	}
	return out
}

// common gives the times that lie in a span of a and in one of b.
func common(a, b []span) []span {
	var out []span
	for _, s := range a {
		out = append(out, clipped(b, s.from, s.to)...)
	}
	return out
}

// covered gives how long the spans last together, a time in several of them
// once.
func covered(spans []span) (d time.Duration) {
	slices.SortFunc(spans, func(a, b span) int { return cmp.Compare(a.from, b.from) })
	var end time.Duration
	for i, s := range spans {
		if i == 0 || s.from > end {
			end = s.from
		}
		d += max(0, s.to-end)
		end = max(end, s.to)
	}
	return d
}

// hostSeen is what the witness saw the host do to the process.
type hostSeen struct {
	pid string

	mu      sync.Mutex
	began   time.Duration // when a look last began
	last    time.Duration // when the last look that counts did
	stopped bool          // a signal held the process then
	it      *hostWaits
	cpus    map[int]*cpuSeen
	stops   []span // a signal held the process, or a thread waited for memory
	waits   []span // a thread waited for a CPU
	asked   []span // the test waited for an answer of the witness
	looks   []witnessLooked
}

// cpuSeen is what the witness saw of one CPU.
type cpuSeen struct {
	woke  time.Duration // when its heartbeat last did
	stops []span        // it stood still
	used  []span        // a thread of the process ran on it or was about to
}

// witnessLooked is one look, and how long all threads of the process together
// had run by then.
type witnessLooked struct{ at, ran time.Duration }

// took gives the time that the host took from the process between from and to.
// What happened at the same time counts once. It is never more than the process
// left of its CPUs: while it ran on all of them, a thread of it that waited for
// one, or a heartbeat that did, waited for the process. So if the host holds
// one thread while others keep the rest of the CPUs busy, most of that time
// counts for the process.
func (h *hostSeen) took(from, to time.Duration, inBubble bool) time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	lost := slices.Concat(clipped(h.stops, from, to), clipped(h.waits, from, to), clipped(h.asked, from, to))
	for _, c := range h.cpus {
		// A heartbeat knows of a stop once it is over.
		for c.woke < to {
			h.mu.Unlock()
			time.Sleep(time.Millisecond)
			h.mu.Lock()
		}
		stood := clipped(c.stops, from, to)
		if inBubble {
			stood = common(stood, c.used)
		}
		lost = append(lost, stood...)
	}
	i, _ := slices.BinarySearchFunc(h.looks, from, func(l witnessLooked, at time.Duration) int { return cmp.Compare(l.at, at) })
	j, _ := slices.BinarySearchFunc(h.looks, to, func(l witnessLooked, at time.Duration) int { return cmp.Compare(l.at, at) })
	a, b := h.looks[max(0, i-1)], h.looks[min(j, len(h.looks)-1)]
	idle := b.at - a.at - (b.ran-a.ran)/time.Duration(runtime.NumCPU())
	return max(0, min(covered(lost), idle))
}

// witnessRun watches the process pid and answers each question on in, until
// in ends, which it does with the process.
func witnessRun(pid string, in io.Reader, out io.Writer) error {
	seen := &hostSeen{pid: pid, it: waitsOf(pid), cpus: map[int]*cpuSeen{}, last: hostClock()}
	if _, err := os.ReadFile("/proc/" + pid + "/syscall"); err != nil {
		go fmt.Fprintln(os.Stderr, "the witness takes some waits for memory for the bridge's own:", err) // its reader may be slow
	}
	threads, err := seen.it.read()
	if err != nil {
		return err
	}
	seen.it.since(threads, seen.last, seen.last)
	if err := seen.startHeartbeats(); err != nil {
		return err
	}
	for r := bufio.NewReader(in); ; {
		var from, to time.Duration
		var inBubble bool
		var asked span
		if _, err := fmt.Fscanln(r, (*int64)(&from), (*int64)(&to), &inBubble, (*int64)(&asked.from), (*int64)(&asked.to)); err != nil {
			return nil
		}
		if err := seen.look(); err != nil {
			return err
		}
		seen.asked = append(seen.asked, asked)
		if _, err := fmt.Fprintln(out, int64(seen.took(from, to, inBubble))); err != nil {
			return nil // the process ended before it had its answer
		}
	}
}

// look looks at the process, and notes what the host did to it since the last
// look. Each heartbeat looks when it is time, also while another is at it: a
// CPU can stand still in the middle of a look, and then what that look saw
// counts for nothing once a later one is done. Nor does a look that could not
// read the process: the next one sees all since the last that counts, and an
// answer that must rest on this one is none.
func (h *hostSeen) look() error {
	at := hostClock()
	stopped := stoppedNow(h.pid)
	threads, err := h.it.read()
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	last := h.last
	if at <= last {
		return nil
	}
	pageIns, queued := h.it.since(threads, last, at)
	if h.stopped || stopped {
		h.stops = append(h.stops, span{last, at})
	}
	h.stops = append(h.stops, pageIns...)
	if queued > 0 {
		h.waits = append(h.waits, span{at - queued, at})
	}
	for cpu := range h.it.on {
		c := h.cpus[cpu]
		if c == nil {
			continue // not one that the process may use
		}
		if n := len(c.used); n > 0 && c.used[n-1].to == last {
			c.used[n-1].to = at
		} else {
			c.used = append(c.used, span{last, at})
		}
	}
	h.looks = append(h.looks, witnessLooked{at, h.it.ran})
	h.last, h.stopped = at, stopped
	return nil
}

// startHeartbeats starts a thread on each CPU that the process may use.
func (h *hostSeen) startHeartbeats() error {
	cpus, err := usableCPUs()
	if err != nil {
		return err
	}
	// A thread that comes back from its sleep goes on at once.
	runtime.GOMAXPROCS(len(cpus) + 2)
	started := make(chan error)
	for _, cpu := range cpus {
		h.cpus[cpu] = &cpuSeen{}
	}
	for _, cpu := range cpus {
		go func() {
			runtime.LockOSThread()
			err := stayOnCPU(cpu)
			started <- err
			if err == nil {
				h.beat(h.cpus[cpu])
			}
		}()
	}
	for range cpus {
		if e := <-started; e != nil {
			err = e
		}
	}
	return err
}

// beat is the heartbeat of one CPU, with no end: the thread wakes each
// witnessLook, and when it wakes late the CPU stood still, and the machine with
// it or not. A short wait for its turn on the CPU says nothing of
// a stop: another thread had it. But one that slept gets its turn within some
// 10 ms on a crowded CPU too, so after a longWait it waited for a CPU that
// stood still.
func (h *hostSeen) beat(c *cpuSeen) {
	at, waited := hostClock(), ownWait()
	for {
		// What it did since it woke is part of the witnessLook.
		sleepThread(max(0, at+witnessLook-hostClock()))
		now, waitedNow := hostClock(), ownWait()
		due, end := at+witnessLook, now
		if turn := waitedNow - waited; turn < longWait {
			end -= turn
		}
		h.mu.Lock()
		if end-due > leastStop {
			c.stops = append(c.stops, span{due, end})
		}
		c.woke = now
		look := now-h.began >= witnessLook
		if look {
			h.began = now
		}
		h.mu.Unlock()
		at, waited = now, waitedNow
		if look {
			_ = h.look() // the next one sees what this one could not
		}
	}
}

// ownWait gives how long the calling thread has waited for a CPU so far.
func ownWait() time.Duration {
	_, queued, _ := schedOf("/proc/thread-self")
	return queued
}

// schedOf gives how long the thread at dir of /proc ran so far, and how long it
// waited for a CPU.
func schedOf(dir string) (ran, queued time.Duration, ok bool) {
	stat, _ := os.ReadFile(filepath.Join(dir, "schedstat"))
	n, _ := fmt.Sscan(string(stat), (*int64)(&ran), (*int64)(&queued))
	return ran, queued, n == 2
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
	ran   time.Duration // of all threads together, so far
	on    map[int]bool  // the CPUs that a thread was on, or about to be, since the look before the last
}

// threadWaits is what the witness knows of one thread.
type threadWaits struct {
	state       string        // R: it runs or wants to; D or S: it waits
	ran, queued time.Duration // on a CPU, and waiting for one, so far
	pageIns     int64         // faults that read the disk, so far
	slept       string        // in state R: how often it went to sleep, so far
	ahead       time.Duration // what the kernel counted late, or 0: ran is up to a tick behind
	inFault     bool          // it waits for a page of its memory
	// disk is since when it waits for the disk in a system call, or did until
	// just now; 0 if it does not. It reads or writes a file, which is its own
	// doing, or it touched a page of its memory there: only the end of the wait
	// tells. diskRan is ran in that wait.
	disk, diskRan time.Duration
	cpu           int // where it last ran, or is about to
}

// faultEnd is more than a thread runs between the end of its wait for a page
// and the kernel's count of the page-in.
const faultEnd = time.Millisecond

func waitsOf(pid string) *hostWaits {
	return &hostWaits{tasks: "/proc/" + pid + "/task", of: map[string]threadWaits{}}
}

// read gives what /proc shows of the threads now. A process has one at least,
// so to read none is an error: the witness would take the process for one that
// never ran. Only Linux has these counts; elsewhere it has its heartbeat alone.
func (h *hostWaits) read() (map[string]threadWaits, error) {
	out := map[string]threadWaits{}
	threads, err := os.ReadDir(h.tasks)
	for _, thread := range threads {
		dir := filepath.Join(h.tasks, thread.Name())
		ran, queued, ok := schedOf(dir)
		stat := statOf(filepath.Join(dir, "stat"))
		if !ok || len(stat) < 37 {
			continue // the thread ended
		}
		now := threadWaits{state: stat[0], ran: ran, queued: queued}
		now.pageIns, _ = strconv.ParseInt(stat[9], 10, 64)
		now.cpu, _ = strconv.Atoi(stat[36])
		switch now.state {
		case "R":
			now.slept = sleepsOf(dir)
		case "D", "S":
			now.inFault = inNoCall(dir)
		}
		out[thread.Name()] = now
	}
	if len(out) == 0 && runtime.GOOS == "linux" {
		return nil, fmt.Errorf("the witness read no thread in %s: %w", h.tasks, cmp.Or(err, errors.New("none has its counts there")))
	}
	return out, nil
}

// mustRead is read for a test, whose threads are files.
func (h *hostWaits) mustRead(t *testing.T) map[string]threadWaits {
	t.Helper()
	threads, err := h.read()
	if err != nil {
		t.Fatal(err)
	}
	return threads
}

// since gives what the threads, read at at, waited for memory since the look at
// last, and the longest that one waited for a CPU, in a wait that ended since
// then or in one that goes on: several wait at the same time.
func (h *hostWaits) since(threads map[string]threadWaits, last, at time.Duration) (pageIns []span, queued time.Duration) {
	h.on = map[int]bool{}
	for thread, now := range threads {
		was := h.of[thread]
		if now.state == "R" || now.ran > was.ran {
			h.on[now.cpu] = true
			if was.ran > 0 {
				h.on[was.cpu] = true
			}
		}
		counted := now.pageIns > was.pageIns
		// The time in which it did not run comes before that in which it did,
		// or after it: the witness does not know.
		began := min(last+now.ran-was.ran, at)
		switch {
		case now.inFault || was.inFault || counted:
			if counted && was.disk != 0 {
				began = was.disk
			}
			pageIns = append(pageIns, span{began, at})
		case now.state == "D":
			now.disk, now.diskRan = began, now.ran
			if was.disk != 0 && now.ran == was.diskRan {
				now.disk = was.disk // the same wait
			}
		case now.state == "R" && was.disk != 0 && now.ran-was.diskRan <= faultEnd:
			// It is awake, and the kernel has not counted the page-in yet.
			now.disk, now.diskRan = was.disk, was.diskRan
		}
		if now.slept != "" && now.slept == was.slept {
			// It wanted a CPU all the time, and what it did not run the host
			// took. The kernel's counts lack some of that: the time that its CPU
			// stood still while it ran, or that the CPU did which was to wake it.
			lacked := at - last - (now.ran - was.ran) - was.ahead
			now.ahead = max(0, -lacked)
			queued = max(queued, lacked)
		}
		queued = max(queued, now.queued-was.queued)
		h.ran += now.ran - was.ran
		h.of[thread] = now
	}
	return pageIns, queued
}

// sleepsOf gives how often the thread at dir of /proc went to sleep so far.
func sleepsOf(dir string) string {
	status, _ := os.ReadFile(filepath.Join(dir, "status"))
	_, n, _ := strings.Cut(string(status), "\nvoluntary_ctxt_switches:")
	n, _, _ = strings.Cut(n, "\n")
	return strings.TrimSpace(n)
}

// inNoCall tells whether the thread at dir of /proc, which does not run, is in
// no system call. Then it waits for a page of its memory. The kernel's count of
// the page-ins alone does not show each of these: a signal that comes in the
// wait makes the thread touch the page once more, and that is no page-in. Go's
// runtime sends one to each thread that is at one goroutine for 10 ms.
func inNoCall(dir string) bool {
	call, _ := os.ReadFile(filepath.Join(dir, "syscall"))
	return strings.HasPrefix(string(call), "-1 ")
}

const (
	// bubbleLate is how far the goroutines of a bubble may fall behind its
	// clock, which bubble reads every bubbleSlice. What a test does itself counts
	// too, as its TLS handshakes, which with -race alone take tens of milliseconds.
	// A limit that a test holds the bridge to counts this time as well
	// (moment.after).
	bubbleLate = 180 * time.Millisecond
	// beatLate is bubbleLate for a test in which the call mix keeps its beat by
	// the bubble's clock: one that falls 109 ms behind passes, and one of 110 ms
	// does not. The bridge makes up what a beat 100 ms late owes. The rest is room
	// for the kernel, which wakes a thread late, and for what the tests compute
	// meanwhile. What a later beat loses, onAMachine counts.
	beatLate    = 110 * time.Millisecond
	bubbleSlice = 20 * time.Millisecond
	// bubbleWatched is how far the bubble's clock may go. The watch keeps the
	// clock moving, so a test whose goroutines all wait for ever is found out
	// only once the watch has ended.
	bubbleWatched = time.Hour
	// bubbleTries is how often a bubble runs while each run is unsure, and twice that
	// how often at most (keepsLimits).
	bubbleTries = 20
)

// bubbleMark is one reading of a bubble's clock, from its start, and of the
// host's.
type bubbleMark struct{ at, host time.Duration }

// fellBehind gives how far the goroutines of a bubble were behind its clock at
// most, and when: how much more time they had for themselves (own, of an
// interval of the host's clock) than the bubble's clock went on, since the
// moment at which that was the least. On the machine's own clock the bridge
// would be that late, also when each of its beats is late by a little. The
// bubble's clock goes on once they wait, so what they had for themselves between
// two marks counts in full: they were that late before it did. It gives 0 for
// less than limit, and then does not ask own.
func fellBehind(marks []bubbleMark, limit time.Duration, own func(from, to time.Duration) time.Duration) (most, at time.Duration) {
	for i := 0; i < len(marks)-1; {
		// They can be behind only while the host's clock is ahead.
		first, end, ahead, top := marks[i], i+1, time.Duration(0), time.Duration(0)
		for ; end < len(marks); end++ {
			ahead += marks[end].host - marks[end-1].host
			top = max(top, ahead)
			if ahead -= marks[end].at - marks[end-1].at; ahead <= 0 {
				break
			}
		}
		end = min(end, len(marks)-1)
		if top >= limit {
			var least time.Duration
			asked := first
			for j := i + 1; j <= end; j++ {
				m := marks[j]
				// To the witness, readings closer than a witnessLook are one.
				if m.host-asked.host < witnessLook && j < end && marks[j+1].host-m.host < witnessLook {
					continue
				}
				asked = m
				had := own(first.host, m.host)
				if behind := had - (marks[j-1].at - first.at) - least; behind > most {
					most, at = behind, m.at
				}
				least = min(least, had-(m.at-first.at))
			}
		}
		i = end
	}
	return most, at
}

// bubbleStart is later than each date that a test's own clock shows, as the
// machine's clock is. A bubble's clock begins in the year 2000: there a bridge
// that reads the machine's clock where it should read the one it was given
// takes each of its times for one still to come, and no test would see it.
var bubbleStart = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

// bubble runs f in a testing/synctest bubble. The bubble's clock stands still
// while a goroutine computes or is in a system call, so on it a bridge that is
// late that way is not late at all: bubble fails the test when that made the
// goroutines fall bubbleLate or more behind the clock (fellBehind). A test does
// its own work with files before the bubble, and what the bridge reads in it is
// in memory and has a name with no path (inMemDir): a loaded disk can hold a read
// or a write for a second, and the witness takes that for the bridge's. Its
// output waits for no disk (takeOutput).
func bubble(t *testing.T, f func(t *testing.T)) {
	t.Helper()
	bubbleWithin(t, bubbleLate, f)
}

// bubbleWithin is bubble with a limit of its own in place of bubbleLate.
func bubbleWithin(t *testing.T, limit time.Duration, f func(t *testing.T)) {
	t.Helper()
	runs, kept := keepsLimits(func() (r runSaid) {
		r = bubbleOnce(t, limit, f)
		r.unsure = r.unsure && !t.Failed()
		return r
	})
	if !kept {
		t.Errorf("in each of %d runs only the time that the host took kept the bridge within a limit, and in most of them it used more than half of what its waits left of one: it is late, or the host leaves it too little time to tell", runs)
	}
}

// runSaid is what one run of a bubble said of its limits (bubbleRun).
type runSaid struct{ unsure, near, past bool }

// keepsLimits calls run, a run of a bubble, again while it is unsure, and tells how
// often it did, and whether the bridge kept its limits. It did if a run was sure. It
// did also if no more than half of bubbleTries runs were near a limit: with a quarter
// of one CPU, the work of some tests is a second behind the bubble's clock in each
// run, and hardly any of that is their own. A late bridge passes so only if, in each
// run, the host took a CPU from the tests while the bridge was in a system call, for
// so long that it seemed to keep the limit; and in half of the runs for so long that
// it did not even seem near.
//
// A bridge that comes near a limit and keeps it, as with holds of 100 ms, is sure only
// in a run in which the host takes next to nothing. Under load that is one in seven.
// So if the bridge was in no run past a limit by its own time, it gets as many again.
func keepsLimits(run func() runSaid) (runs int, kept bool) {
	near, past := 0, false
	for runs < bubbleTries || runs < 2*bubbleTries && near > bubbleTries/2 && !past {
		said := run()
		runs++
		if !said.unsure {
			return runs, true
		}
		if said.near {
			near++
		}
		past = past || said.past
	}
	return runs, near <= bubbleTries/2
}

// lateSure is how much later than a limit the goroutines must be for one run to
// show it: under load the kernel wakes a thread late now and then, and a hold of
// 100 ms came to 119.
const lateSure = 10 * time.Millisecond

// lateSays tells whether late, how far the goroutines were behind the bubble's
// clock, breaks limit, or does so by too little for one run to show it. Goroutines
// that are that late each time fail all the same: no run of theirs is sure
// (keepsLimits).
func lateSays(late, limit time.Duration) (wrong, unsure bool) {
	wrong = late >= limit+lateSure
	return wrong, late >= limit && !wrong
}

// bubbleOnce is one run of a bubble. It tells what the run says (bubbleRun).
func bubbleOnce(t *testing.T, limit time.Duration, f func(t *testing.T)) runSaid {
	t.Helper()
	var run bubbleRun
	synctest.Test(t, func(t *testing.T) {
		bubbles.Store(t, &run)
		time.Sleep(time.Until(bubbleStart))
		quit, done := make(chan struct{}), make(chan struct{})
		began := time.Now()
		marks := []bubbleMark{{host: hostClock()}}
		look := func() { marks = append(marks, bubbleMark{at: time.Since(began), host: hostClock()}) }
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
			late, at := fellBehind(marks, limit, func(from, to time.Duration) time.Duration { return busyFor(t, from, to) })
			all, _ := fellBehind(marks, limit, func(from, to time.Duration) time.Duration { return to - from })
			judge(t, 0, late, all, limit)
			wrong, unsure := lateSays(late, limit)
			note(t, func() (bool, bool, bool) { return unsure, unsure, unsure })
			bubbles.Delete(t)
			if wrong {
				t.Errorf("%v into the test, its goroutines were %v behind the bubble's clock, as they computed or were in system calls for longer than it went on; want less than %v",
					at, late, limit)
			}
			if d := time.Since(began); d >= bubbleWatched {
				t.Errorf("the bubble's clock went %v; bubble watches %v of it", d, bubbleWatched)
			}
			if t.Failed() {
				// What the bridge still waits for comes to its end: synctest ends the
				// whole process, and every other test with it, for a goroutine that is
				// left over.
				time.Sleep(time.Minute)
			}
		})
		f(t)
	})
	return runSaid{run.unsure.Load(), run.near.Load(), run.past.Load()}
}

// runInBubble runs f as a subtest in a testing/synctest bubble. f runs no
// subtest of its own.
func runInBubble(t *testing.T, name string, f func(t *testing.T)) {
	t.Helper()
	t.Run(name, func(t *testing.T) { bubble(t, f) })
}

// TestALimitInABubbleCountsSystemCalls holds that the time after a moment, by
// which the tests in a bubble hold the bridge to its limits, has in it a system
// call, in which the bubble's clock stands still, as well as a wait. A stop of
// the host under the call takes the call's time from the test, which then tries
// again.
func TestALimitInABubbleCountsSystemCalls(t *testing.T) {
	const wait, call, limit = 50 * time.Millisecond, 60 * time.Millisecond, 90 * time.Millisecond
	bubble(t, func(t *testing.T) {
		var took []time.Duration
		for range 5 {
			from := momentNow()
			time.Sleep(wait)
			sleepThread(call)
			_, over := tookOver(t, from, limit)
			took = append(took, momentNow().after(t, from, limit))
			if over && took[len(took)-1] >= limit {
				return
			}
			time.Sleep(time.Second) // the bubble's clock makes up for the call
		}
		t.Fatalf("a wait of %v and a system call of %v took %v, each time; want more than %v", wait, call, took, limit)
	})
}

// TestARunThatOnlyTheHostsShareKeepsWithinALimitIsUnsure holds that such a run
// does not count for the bridge, and that one far from its limit does. The test's
// own wait for the witness counts for the host, so the test can make one. That
// run is not near its limit, though the wait on the bubble's clock is most of it.
func TestARunThatOnlyTheHostsShareKeepsWithinALimitIsUnsure(t *testing.T) {
	const wait, asking = time.Second, 300 * time.Millisecond
	for _, tc := range []struct {
		name   string
		limit  time.Duration
		unsure bool
	}{
		{"the time passes the limit but for the host's share", wait + asking - 50*time.Millisecond, true},
		{"the limit is far", time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			said := bubbleOnce(t, time.Hour, func(t *testing.T) {
				from := momentNow()
				time.Sleep(wait)
				for hostClock()-from.host < asking {
					hostTook(t, from.host, hostClock())
				}
				if took := momentNow().after(t, from, tc.limit); took > tc.limit {
					t.Fatalf("a wait of %v, and %v of asking the witness, took %v; want less than %v, as the asking counts for the host", wait, asking, took, tc.limit)
				}
			})
			if said.unsure != tc.unsure || said.near {
				t.Fatalf("the run is unsure %v, near the limit %v; want %v, false", said.unsure, said.near, tc.unsure)
			}
		})
	}
}

// TestATimeIsNearItsLimitPastHalfOfWhatItsWaitLeft holds when a time says nothing
// of its limit, and when it is near it: what the test waits for counts for
// neither the bridge nor the host.
func TestATimeIsNearItsLimitPastHalfOfWhatItsWaitLeft(t *testing.T) {
	for _, tc := range []struct {
		waited, own, host, limit time.Duration // ms
		unsure, near             bool
	}{
		{600, 140, 150, 750, false, false}, // the host's share does not matter
		{600, 140, 151, 750, true, true},
		{600, 76, 151, 750, true, true},
		{600, 75, 151, 750, true, false},
		{12000, 5, 201, 12200, true, false}, // nearly all of the limit is the wait
		{0, 91, 181, 180, true, true},
		{0, 90, 181, 180, true, false},
		{600, 151, 200, 750, false, false}, // over the limit: the test fails by that
	} {
		unsure, near := unsureOf(tc.waited*time.Millisecond, tc.own*time.Millisecond, tc.host*time.Millisecond, tc.limit*time.Millisecond)
		if unsure != tc.unsure || near != tc.near {
			t.Errorf("%d ms waited, %d of its own, %d of the host's clock, limit %d: unsure %v, near %v; want %v, %v",
				tc.waited, tc.own, tc.host, tc.limit, unsure, near, tc.unsure, tc.near)
		}
	}
}

// TestABubbleThatIsNeverSureFails holds how often an unsure bubble goes again, up to
// the first run that is sure, and when it fails: if more than half of bubbleTries runs
// were near a limit. It goes on after those only if in none the bridge's own time may
// have broken one.
func TestABubbleThatIsNeverSureFails(t *testing.T) {
	for _, tc := range []struct {
		unsure, near, past int // the unsure runs before a sure one, how many of them are near, and how many maybe past
		runs               int
		keeps              bool
	}{
		{0, 0, 0, 1, true},
		{1, 1, 1, 2, true},
		{19, 19, 19, 20, true},
		{20, 20, 1, 20, false},
		{20, 11, 1, 20, false},
		{20, 20, 0, 21, true},
		{39, 39, 0, 40, true},
		{40, 40, 0, 40, false},
		{40, 11, 0, 40, false},
		{20, 10, 0, 20, true},
		{20, 0, 0, 20, true},
	} {
		n := 0
		runs, keeps := keepsLimits(func() runSaid { n++; return runSaid{n <= tc.unsure, n <= tc.near, n <= tc.past} })
		if keeps != tc.keeps || runs != tc.runs || n != runs {
			t.Errorf("%d unsure runs first, %d of them near a limit and %d maybe past it: %d runs, %d told, the limits kept %v; want %d, %v", tc.unsure, tc.near, tc.past, n, runs, keeps, tc.runs, tc.keeps)
		}
	}
}

// TestTheWitnessKnowsWhatARunnableThreadLacks holds what the witness makes of a
// thread that is runnable at each look, one each 10 ms: what it did not run is
// the host's, also when the kernel counts no wait. A thread that went to sleep
// between two looks lacks nothing, and neither does one that runs all the time,
// though the kernel counts that a tick late.
func TestTheWitnessKnowsWhatARunnableThreadLacks(t *testing.T) {
	const ms = time.Millisecond
	for _, tc := range []struct {
		name   string
		ran    []time.Duration // from one look to the next
		sleeps int             // between two looks
		want   time.Duration
	}{
		{"it never gets a CPU", make([]time.Duration, 20), 0, 200 * ms},
		{"it gets a CPU half of the time", slices.Repeat([]time.Duration{5 * ms}, 20), 0, 100 * ms},
		{"it runs all the time", slices.Repeat([]time.Duration{6 * ms, 14 * ms}, 10), 0, 4 * ms},
		{"it sleeps between the looks", make([]time.Duration, 20), 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &hostWaits{tasks: memDir(t), of: map[string]threadWaits{}}
			var ran, waited time.Duration
			at := time.Second
			look := func(last time.Duration, slept int) time.Duration {
				h.showThread(t, 0, "R", "running", ran, 0, slept)
				_, lacked := h.since(h.mustRead(t), last, at)
				return lacked
			}
			look(at, 0)
			for i, d := range tc.ran {
				ran, at = ran+d, at+witnessLook
				waited += look(at-witnessLook, (i+1)*tc.sleeps)
			}
			if waited != tc.want {
				t.Fatalf("the witness took %v for the host's, want %v", waited, tc.want)
			}
		})
	}
}

// TestALookThatIsStuckHoldsUpNoOther holds that the witness goes on looking
// while one of its looks is stuck in the middle, as it is when the CPU that it
// looks from stands still, and that such a look counts for nothing once a later
// one is done.
func TestALookThatIsStuckHoldsUpNoOther(t *testing.T) {
	h := &hostSeen{pid: "none", it: &hostWaits{tasks: memDir(t), of: map[string]threadWaits{}}}
	h.it.showThread(t, 0, "S", "202", time.Second, 0, 0)
	schedstat := filepath.Join(h.it.tasks, "0", "schedstat")
	if err := os.Remove(schedstat); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(schedstat, 0o600); err != nil {
		t.Fatal(err)
	}
	stuck := make(chan struct{})
	go func() {
		defer close(stuck)
		_ = h.look() // it waits for what the pipe gives
	}()
	var pipe *os.File
	for pipe == nil { // the pipe has no reader until the look is at it
		pipe, _ = os.OpenFile(schedstat, os.O_WRONLY|unix.O_NONBLOCK, 0)
		time.Sleep(time.Millisecond)
	}
	if err := os.Remove(schedstat); err != nil {
		t.Fatal(err)
	}
	h.it.showThread(t, 0, "S", "202", 3*time.Second, 0, 0)
	if err := h.look(); err != nil {
		t.Fatal(err)
	}
	want := []witnessLooked{{h.last, 3 * time.Second}}
	if !slices.Equal(h.looks, want) {
		t.Fatalf("with one look stuck, the looks that count are %v, want the later one, %v", h.looks, want)
	}
	if _, err := fmt.Fprintln(pipe, int64(time.Second), 0, 1); err != nil {
		t.Fatal(err)
	}
	if err := pipe.Close(); err != nil {
		t.Fatal(err)
	}
	<-stuck
	if !slices.Equal(h.looks, want) || h.it.of["0"].ran != 3*time.Second {
		t.Fatalf("after the stuck look the looks that count are %v and the thread ran %v, want %v and 3s", h.looks, h.it.of["0"].ran, want)
	}
}

// showThread writes what /proc shows of a thread to h's directory.
func (h *hostWaits) showThread(t *testing.T, thread int, state, call string, ran time.Duration, pageIns, slept int) {
	t.Helper()
	dir := filepath.Join(h.tasks, strconv.Itoa(thread))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"schedstat": fmt.Sprintf("%d 0 1\n", ran),
		"stat":      fmt.Sprintf("7 (a (b) c) %s 1 1 1 0 -1 0 0 0 %d%s\n", state, pageIns, strings.Repeat(" 0", 40)),
		"syscall":   call + "\n",
		"status":    fmt.Sprintf("Name:\ta\nvoluntary_ctxt_switches:\t%d\nnonvoluntary_ctxt_switches:\t7\n", slept),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestTheWitnessTakesAPageInForTheHosts holds what the witness makes of a
// thread's wait, one look each 10 ms: a wait for a page of its memory is the
// host's from its start, also when a signal ends it, or when a look comes
// between its end and the kernel's count of it; and one that several threads
// share counts once. A wait for a file of the thread's own is the bridge's, and
// so is a sleep.
func TestTheWitnessTakesAPageInForTheHosts(t *testing.T) {
	type sight struct {
		state, call string
		ran         time.Duration // so far
		pageIns     int
	}
	const fault, read, futex = "-1 0x7ffd 0x4a1f", "0 0x9 0xc000 0x200 0x0 0x0 0x0 0x7ffd 0x4a1f", "202 0xc000 0x80 0x0 0x0 0x0 0x0 0x7ffd 0x4a1f"
	sleeps := sight{state: "S", call: futex}
	awake, counted := sight{state: "R", call: "running"}, sight{state: "R", call: "running", pageIns: 1}
	after := func(n int, s sight, then ...sight) []sight { return append(slices.Repeat([]sight{s}, n), then...) }
	var reads []sight
	for i := range 20 {
		reads = append(reads, sight{state: "D", call: read, ran: time.Duration(i) * faultEnd / 2})
	}
	for _, tc := range []struct {
		name    string
		threads [][]sight
		want    time.Duration
	}{
		{"for a page", [][]sight{after(20, sight{state: "D", call: fault}, counted)}, 210 * time.Millisecond},
		{"for a page, until a signal", [][]sight{after(20, sight{state: "D", call: fault}, sleeps, sleeps)}, 210 * time.Millisecond},
		{"for a page, on a file system that lets a signal end the wait", [][]sight{after(20, sight{state: "S", call: fault}, awake, counted)}, 220 * time.Millisecond},
		{"of two threads for a page, at the same time", [][]sight{after(20, sight{state: "D", call: fault}, awake, counted), after(20, sight{state: "D", call: fault}, counted, counted)}, 220 * time.Millisecond},
		{"for a page in a system call", [][]sight{after(20, sight{state: "D", call: read}, counted)}, 210 * time.Millisecond},
		{"for a page in a system call, counted after two looks at the thread awake", [][]sight{after(20, sight{state: "D", call: read}, awake, awake, counted)}, 230 * time.Millisecond},
		{"for a page, a short one after a long sleep", [][]sight{after(20, sleeps, counted)}, 10 * time.Millisecond},
		{"for a file", [][]sight{after(20, sight{state: "D", call: read}, awake, sight{state: "R", call: "running", ran: 5 * time.Millisecond})}, 0},
		{"for a file, and later a short one for a page", [][]sight{after(20, sight{state: "D", call: read}, sight{state: "R", call: "running", ran: 5 * time.Millisecond}, sight{state: "R", call: "running", ran: 5 * time.Millisecond, pageIns: 1})}, 10 * time.Millisecond},
		{"for a file 20 times, then a short one for a page", [][]sight{append(reads, sight{state: "R", call: "running", ran: 19 * faultEnd / 2, pageIns: 1})}, 20*time.Millisecond - faultEnd/2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &hostWaits{tasks: memDir(t), of: map[string]threadWaits{}}
			show := func(thread int, s sight) {
				t.Helper()
				h.showThread(t, thread, s.state, s.call, s.ran, s.pageIns, 0)
			}
			for i := range tc.threads {
				show(i, sleeps)
			}
			at := time.Second
			h.since(h.mustRead(t), at, at)
			var pageIns []span
			for k := range tc.threads[0] {
				for i, sights := range tc.threads {
					show(i, sights[k])
				}
				more, _ := h.since(h.mustRead(t), at, at+witnessLook)
				at += witnessLook
				pageIns = append(pageIns, more...)
			}
			if got := covered(pageIns); got != tc.want {
				t.Fatalf("the witness took %v for the host's, want %v; the spans: %v", got, tc.want, pageIns)
			}
		})
	}
}

// TestTheHostsShareCountsATimeOnce holds how the witness adds up what it saw
// in 400 ms: stops of several CPUs, a wait for one that stands still, and the
// test's own wait for the witness, count once; a thread that waits while the
// process runs on all of its CPUs waits for the process; and in a bubble a CPU's
// stop counts only while the process uses that CPU.
func TestTheHostsShareCountsATimeOnce(t *testing.T) {
	ms := func(from, to int) span {
		return span{time.Duration(from) * time.Millisecond, time.Duration(to) * time.Millisecond}
	}
	const end = 400 * time.Millisecond
	always := []span{ms(-1000, 1000)}
	for _, tc := range []struct {
		name          string
		one, other    cpuSeen
		stops, waits  []span
		asked         []span
		ran           time.Duration // of the process, on each of its CPUs
		want, bubbled time.Duration
	}{
		{name: "two CPUs stop, the one while the other does", one: cpuSeen{stops: []span{ms(200, 300)}, used: always}, other: cpuSeen{stops: []span{ms(100, 250)}, used: always}, want: 200 * time.Millisecond, bubbled: 200 * time.Millisecond},
		{name: "a CPU stops that the process does not use", one: cpuSeen{used: always}, other: cpuSeen{stops: []span{ms(100, 250)}}, want: 150 * time.Millisecond},
		{name: "a CPU stops that the process begins to use", one: cpuSeen{stops: []span{ms(100, 250)}, used: []span{ms(0, 50), ms(200, 400)}}, want: 150 * time.Millisecond, bubbled: 50 * time.Millisecond},
		{name: "a stop that began before", stops: []span{ms(-300, 50)}, want: 50 * time.Millisecond, bubbled: 50 * time.Millisecond},
		{name: "a stop that ends after", stops: []span{ms(350, 900)}, want: 50 * time.Millisecond, bubbled: 50 * time.Millisecond},
		{name: "a thread waits for a CPU that stands still", one: cpuSeen{stops: []span{ms(100, 300)}, used: always}, waits: []span{ms(150, 350)}, want: 250 * time.Millisecond, bubbled: 250 * time.Millisecond},
		{name: "a thread waits while others have the CPUs", waits: []span{ms(0, 400)}, want: end, bubbled: end},
		{name: "a thread waits while the process has the CPUs", waits: []span{ms(0, 400)}, ran: 390 * time.Millisecond, want: 10 * time.Millisecond, bubbled: 10 * time.Millisecond},
		{name: "a heartbeat is late while the process has the CPUs", one: cpuSeen{stops: []span{ms(0, 400)}, used: always}, ran: 390 * time.Millisecond, want: 10 * time.Millisecond, bubbled: 10 * time.Millisecond},
		{name: "a CPU stands still while the process has the other three of four", one: cpuSeen{stops: []span{ms(0, 400)}, used: always}, ran: 300 * time.Millisecond, want: 100 * time.Millisecond, bubbled: 100 * time.Millisecond},
		{name: "the test waits for the witness, and a thread for a CPU in a part of that", asked: []span{ms(100, 200)}, waits: []span{ms(50, 150)}, want: 150 * time.Millisecond, bubbled: 150 * time.Millisecond},
		{name: "the test waits for the witness while the process has the CPUs", asked: []span{ms(0, 400)}, ran: 390 * time.Millisecond, want: 10 * time.Millisecond, bubbled: 10 * time.Millisecond},
		{name: "a thread waits for a page while the process has the CPUs", stops: []span{ms(0, 400)}, ran: 390 * time.Millisecond, want: 10 * time.Millisecond, bubbled: 10 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.one.woke, tc.other.woke = end, end
			h := &hostSeen{
				cpus: map[int]*cpuSeen{0: &tc.one, 1: &tc.other}, stops: tc.stops, waits: tc.waits, asked: tc.asked,
				looks: []witnessLooked{{}, {end, tc.ran * time.Duration(runtime.NumCPU())}},
			}
			if got, bubbled := h.took(0, end, false), h.took(0, end, true); got != tc.want || bubbled != tc.bubbled {
				t.Fatalf("the host took %v of 400 ms, and %v of a bubble's; want %v and %v", got, bubbled, tc.want, tc.bubbled)
			}
		})
	}
}

// TestFellBehindAddsUpWhatEachBeatIsLate holds the rule by which bubble judges
// a bridge that computes or is in a system call: what each beat of 20 ms has
// for itself adds up, the clock's going on makes up for it after that beat, and
// the host's share counts for nothing.
func TestTheWatchIsSureOnlyWellPastItsLimit(t *testing.T) {
	const ms = time.Millisecond
	for _, tc := range []struct {
		late          time.Duration
		wrong, unsure bool
	}{{109 * ms, false, false}, {110 * ms, false, true}, {119 * ms, false, true}, {120 * ms, true, false}} {
		if wrong, unsure := lateSays(tc.late, 110*ms); wrong != tc.wrong || unsure != tc.unsure {
			t.Errorf("%v behind, limit 110ms: wrong %v, unsure %v; want %v, %v", tc.late, wrong, unsure, tc.wrong, tc.unsure)
		}
	}
}

func TestFellBehindAddsUpWhatEachBeatIsLate(t *testing.T) {
	type beat struct{ own, host time.Duration }
	every := func(n, beats int, own time.Duration) []beat {
		out := make([]beat, beats)
		for i := n - 1; i < beats; i += n {
			out[i].own = own
		}
		return out
	}
	const ms = time.Millisecond
	for _, tc := range []struct {
		name  string
		beats []beat
		want  time.Duration
	}{
		{"150 ms in each beat, ten times", every(1, 10, 150*ms), 1320 * ms},
		{"25 ms in each beat, for 2 s", every(1, 100, 25*ms), 520 * ms},
		{"200 ms in one beat", every(50, 50, 200*ms), 200 * ms},
		{"200 ms in the last beat, before a last look", append(every(50, 50, 200*ms), beat{}), 200 * ms},
		{"110 ms in every 50th beat, for a minute", every(50, 3000, 110*ms), 110 * ms},
		{"109 ms in every 50th beat, for a minute: less than beatLate", every(50, 3000, 109*ms), 0},
		{"a stop of the host for 45 s", []beat{{}, {host: 45 * time.Second}, {}}, 0},
		{"25 ms in each beat for 2 s, right after such a stop", append([]beat{{host: 45 * time.Second}}, every(1, 100, 25*ms)...), 520 * ms},
		{"25 ms in each beat for 2 s, a second after such a stop", append(append([]beat{{host: 45 * time.Second}}, every(51, 50, 0)...), every(1, 100, 25*ms)...), 520 * ms},
		{"15 ms in each beat, for a minute", every(1, 3000, 15*ms), 0},
	} {
		marks, stops := []bubbleMark{{}}, [][2]time.Duration(nil)
		for i, b := range tc.beats {
			from := marks[i].host
			stops = append(stops, [2]time.Duration{from, from + b.host})
			marks = append(marks, bubbleMark{at: time.Duration(i+1) * bubbleSlice, host: from + b.host + b.own})
		}
		got, _ := fellBehind(marks, beatLate, func(from, to time.Duration) time.Duration {
			own := to - from
			for _, s := range stops {
				own -= max(0, min(s[1], to)-max(s[0], from))
			}
			return own
		})
		if got != tc.want {
			t.Errorf("%s: %v behind, want %v", tc.name, got, tc.want)
		}
	}
}
