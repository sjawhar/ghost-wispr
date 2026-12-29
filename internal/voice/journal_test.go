package voice

import (
	"fmt"
	"log"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"weak"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
)

// flushJournal waits until the process's journal has made every write queued
// before the call, and fails t if that takes testWait: a test reads the log
// and timing lines it captured only once the journal has written them.
func flushJournal(t testing.TB) {
	t.Helper()
	if !FlushJournal(testWait) {
		t.Fatal("the journal did not write what it held within testWait")
	}
}

// heldWrites holds each write of a line that holds match until letGo, as a
// journal that has stopped reading holds its writer (journald behind a busy
// SD card); began closes as the first such write begins.
type heldWrites struct {
	match                  string
	began, release         chan struct{}
	beganOnce, releaseOnce sync.Once
}

// newHeldWrites holds the writes of lines that hold match. Register letGo as
// a cleanup after the rig's, so that it runs first: a loop that waits on the
// held write under its lock holds up its own Close.
func newHeldWrites(match string) *heldWrites {
	return &heldWrites{match: match, began: make(chan struct{}), release: make(chan struct{})}
}

// write holds a write of a line that holds h's match; a nil h holds nothing.
func (h *heldWrites) write(line string) {
	if h != nil && strings.Contains(line, h.match) {
		h.beganOnce.Do(func() { close(h.began) })
		<-h.release
	}
}

func (h *heldWrites) letGo() { h.releaseOnce.Do(func() { close(h.release) }) }

// TestAStalledJournalWriteHoldsUpNoStop fails if a log or timing write that
// does not return, as journald's behind a busy SD card, holds up a stop (the
// Jabra button's): the stop must return, and the conversation close and the
// voice's speech on the Output be cut, while the write of the exchange's end
// ("voice: exchange ended") or of the stop's timing line hangs. The
// Supervisor wrote both under its lock: a test's log write to a busy disk
// took 1.8 to 2.3 s, and the voice's session closed only after it
// (INFRA-1027); the loop writes both under its own. The fake conversation's
// close leaves its tone playing: only the loop's cut ends it. The control is
// that the held write began.
func TestAStalledJournalWriteHoldsUpNoStop(t *testing.T) {
	// Not runParallel: its held write holds the process's one journal
	// worker, and so every other test's log and timing lines.
	for name, held := range map[string]func(*LoopConfig, *loopRig, *heldWrites){
		"the log line of the exchange's end": func(_ *LoopConfig, r *loopRig, h *heldWrites) {
			h.match = "voice: exchange ended"
			r.holdLog = h.write
		},
		"the stop's timing line": func(cfg *LoopConfig, r *loopRig, h *heldWrites) {
			h.match = "stop"
			cfg.Timing = func(event, sessionID string, at monoclock.Stamp, kv ...any) {
				h.write(event)
				r.timing(event, sessionID, at, kv...)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHeldWrites("")
			r := newLoopRig(t, false, func(cfg *LoopConfig, r *loopRig) { held(cfg, r, h) })
			t.Cleanup(h.letGo)
			c := r.wake("what is happening?")
			speech := c.startSpeaking(t)
			t.Cleanup(c.stopTone)
			eventually(t, "control: the voice's speech to play on the Output", func() bool {
				return slices.ContainsFunc(r.voiceSpeeches(), func(e audio.SpeechEvent) bool { return e.Started && e.Owner == speech })
			})
			stopped := make(chan struct{})
			go func() {
				r.l.Stop("the button")
				close(stopped)
			}()
			waitFor(t, h.began, "control: the held write to begin")
			waitFor(t, stopped, "the stop to return while the write hangs")
			eventually(t, "the conversation to close while the write hangs", c.isClosed)
			eventually(t, "the stop to cut the voice's playing audio while the write hangs", func() bool {
				return slices.ContainsFunc(r.voiceSpeeches(), func(e audio.SpeechEvent) bool { return !e.Started && e.Cancelled && e.Owner == speech })
			})
		})
	}
}

// TestAStalledJournalWriteHoldsUpNoGateClosing fails if a log or timing write
// of the loop that does not return holds up a pause: the capture gate's
// closing must return, and the conversation close, while the write of the
// exchange's end or of the stop's timing line hangs. The loop wrote both
// under its lock. The control is that the held write began.
func TestAStalledJournalWriteHoldsUpNoGateClosing(t *testing.T) {
	// Not runParallel: it holds the process's journal worker.
	for name, held := range map[string]func(*LoopConfig, *loopRig, *heldWrites){
		"the log line of the exchange's end": func(_ *LoopConfig, r *loopRig, h *heldWrites) {
			h.match = "voice: exchange ended"
			r.holdLog = h.write
		},
		"the stop's timing line": func(cfg *LoopConfig, r *loopRig, h *heldWrites) {
			h.match = "stop"
			cfg.Timing = func(event, sessionID string, at monoclock.Stamp, kv ...any) {
				h.write(event)
				r.timing(event, sessionID, at, kv...)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHeldWrites("")
			r := newLoopRig(t, false, func(cfg *LoopConfig, r *loopRig) { held(cfg, r, h) })
			t.Cleanup(h.letGo)
			c := r.wake("what is happening?")
			closed := make(chan struct{})
			go func() {
				r.closeGate()
				close(closed)
			}()
			waitFor(t, h.began, "control: the held write to begin")
			waitFor(t, closed, "the gate's closing to return while the write hangs")
			eventually(t, "the conversation to close while the write hangs", c.isClosed)
		})
	}
}

// TestTheJournalWritesInOrderAndLastWritesOnItsCaller fails if the journal
// writes its lines in another order than they were queued, or if what it
// held when closed is not written by the time close returns, or if a line
// logged after close is dropped rather than written on its caller.
func TestTheJournalWritesInOrderAndLastWritesOnItsCaller(t *testing.T) {
	runParallel(t)
	var mu sync.Mutex
	var got []string
	j := newJournal(func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, fmt.Sprintf(format, args...))
	})
	for i := range 100 {
		j.printf("line %d", i)
	}
	if !j.close(testWait) {
		t.Fatal("the journal did not write what it held within testWait of its close")
	}
	j.printf("after close")
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 101 || got[100] != "after close" {
		t.Fatalf("the journal wrote %q; want the 100 lines queued, then the one after its close", got)
	}
	for i := range 100 {
		if want := fmt.Sprintf("line %d", i); got[i] != want {
			t.Fatalf("line %d is %q, want %q", i, got[i], want)
		}
	}
}

// capturedLog is a log a journal writes to: each line it is written, after
// hold has let it through.
type capturedLog struct {
	hold  *heldWrites
	mu    sync.Mutex
	lines []string
}

func (c *capturedLog) logf(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	c.hold.write(line)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append(c.lines, line)
}

func (c *capturedLog) written() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.lines)
}

// queued is how many writes the process's journal holds unwritten.
func queued() int {
	theJournal.mu.Lock()
	defer theJournal.mu.Unlock()
	return len(theJournal.entries)
}

// TestAJournalStalledAtItsCloseDropsWhatItHolds fails if close waits past its
// bound on a write that does not return, or reports its writes made, or if
// the worker, once released, makes the writes of that journal that were
// queued behind it: a test's log after the test ended is a failure, and at
// shutdown the service exits anyway.
func TestAJournalStalledAtItsCloseDropsWhatItHolds(t *testing.T) {
	// Not runParallel: it holds the process's journal worker.
	log := &capturedLog{hold: newHeldWrites("first")}
	defer log.hold.letGo()
	j := newJournal(log.logf)
	j.printf("first")
	j.printf("second")
	waitFor(t, log.hold.began, "control: the held write to begin")
	start := time.Now()
	if j.close(100 * time.Millisecond) {
		t.Fatal("the journal's close reported its writes made while a write hung")
	}
	// close's own bound is 100 ms; 2 s leaves a loaded host room to schedule
	// it, and is no hang guard (testWait), which would hide a close that
	// waits seconds.
	if waited := time.Since(start); waited > 2*time.Second {
		t.Fatalf("close waited %v on a stalled write, past its bound of 100ms", waited)
	}
	log.hold.letGo()
	flushJournal(t) // the worker has made every write queued before
	if got := log.written(); len(got) != 1 || got[0] != "first" {
		t.Fatalf("the released worker wrote %q, want only the line it was writing", got)
	}
}

// stallJournal holds the process's journal worker in a write until t ends,
// and is the config of loops whose stop's timing line hangs the same way. t
// must not be runParallel.
func stallJournal(t *testing.T) *LoopConfig {
	t.Helper()
	hold := newHeldWrites("stop")
	t.Cleanup(hold.letGo)
	cfg := &LoopConfig{Timing: func(event, _ string, _ monoclock.Stamp, _ ...any) { hold.write(event) }}
	first := NewLoop(cfg)
	go first.Close() // its stop's timing line is the write that hangs
	waitFor(t, hold.began, "control: the held write to begin")
	return cfg
}

// TestALoopsCloseKeepsItsBoundUnderAStalledJournal fails if a loop's Close
// waits longer than loopCloseWait in all while the journal's write hangs, as
// one that gives its goroutines and then its journal that long each. 20 loops
// close beside each other in a testing/synctest bubble. Its clock moves only
// when each of its goroutines waits, so there every Close takes exactly
// loopCloseWait, on a busy machine too.
func TestALoopsCloseKeepsItsBoundUnderAStalledJournal(t *testing.T) {
	cfg := stallJournal(t) // outside the bubble, with the journal's worker
	// The bubble's clock does not move while a goroutine waits for a mutex, so
	// closes that take turns behind one would hang the test for good.
	hung := time.AfterFunc(testWait, func() { panic("20 loops did not close beside each other within testWait: they may take turns") })
	defer hung.Stop()
	synctest.Test(t, func(t *testing.T) {
		took := make([]time.Duration, 20)
		var wg sync.WaitGroup
		for i := range took {
			wg.Go(func() {
				l := NewLoop(cfg)
				start := time.Now()
				l.Close()
				took[i] = time.Since(start)
			})
		}
		wg.Wait()
		for i, d := range took {
			if d != loopCloseWait {
				t.Errorf("the Close of loop %d waited %v with the journal's write held, want loopCloseWait, %v", i, d, loopCloseWait)
			}
		}
	})
}

// TestLoopsClosedUnderAStalledJournalLeaveNoGoroutine fails if loops made and
// closed while the journal's write hangs leave goroutines behind, or close one
// after another. A journal worker of each loop's own stayed blocked on the
// write for good after its Close (Sol's review of #290), one more for every
// loop made.
func TestLoopsClosedUnderAStalledJournalLeaveNoGoroutine(t *testing.T) {
	// Not runParallel: it looks at the process's goroutines, too.
	cfg := stallJournal(t)
	before := goroutineStacks()
	start := time.Now()
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { NewLoop(cfg).Close() })
	}
	wg.Wait()
	// Closes that take turns need 20 times loopCloseWait. This is no bound of
	// one Close, which a busy machine can hold up for seconds: the test above
	// has that.
	if took := time.Since(start); took > 10*loopCloseWait {
		t.Fatalf("20 loops took %v to close beside each other: they take turns, each up to loopCloseWait, %v", took, loopCloseWait)
	}
	// A goroutine made since before that leftBehind reports is one the loops
	// left: it fails at once. Any other is on its way out, or computes in
	// spawn's own function or in the standard library, which looks the same.
	// Close returns once each goroutine of its loop has counted itself out
	// (loopGoroutines.exit), and wg.Wait once each of wg's has called Done, a
	// few instructions before it returns. A busy machine can stop it there: 6 ms
	// was the longest stay in 1600 runs, 8 at a time on one CPU. So one still
	// there after wayOut was left too; one that computes and returns in that
	// time passes. The test looks once more after it, since a stop of the whole
	// process can use it up before the goroutine runs. One that the held write
	// holds returns only at letGo, which runs after this.
	const wayOut = 500 * time.Millisecond
	deadline := time.Now().Add(wayOut)
	for late := false; ; time.Sleep(time.Millisecond) {
		var left, leaving []string
		for id, stack := range goroutineStacks() {
			if _, old := before[id]; old {
				continue
			}
			if leftBehind(stack) {
				left = append(left, stack)
			} else {
				leaving = append(leaving, stack)
			}
		}
		if len(left) > 0 {
			t.Fatalf("20 loops closed under a stalled journal left goroutines behind (%d):\n\n%s", len(left), strings.Join(left, "\n\n"))
		}
		if len(leaving) == 0 {
			return
		}
		if late {
			t.Fatalf("20 loops closed under a stalled journal left goroutines behind, still running after %v (%d):\n\n%s", wayOut, len(leaving), strings.Join(leaving, "\n\n"))
		}
		late = time.Now().After(deadline)
	}
}

// goroutineStacks is each goroutine's stack, as runtime.Stack writes it, by
// the goroutine's id.
func goroutineStacks() map[string]string {
	buf := make([]byte, 64<<10)
	n := runtime.Stack(buf, true)
	for n == len(buf) {
		buf = make([]byte, 2*len(buf))
		n = runtime.Stack(buf, true)
	}
	stacks := make(map[string]string)
	for _, s := range strings.Split(string(buf[:n]), "\n\n") {
		id, _, _ := strings.Cut(strings.TrimPrefix(s, "goroutine "), " ")
		stacks[id] = s
	}
	return stacks
}

// leftBehind reports whether stack, one goroutine's as runtime.Stack writes
// it, waits for something, as in a sleep or on a channel or a lock; holds a
// frame of this module other than a loop goroutine's way out (loopGoroutines'
// exit and idleIfDoneLocked, and the function that spawn starts, with the call
// it defers); or was created by a function of this module other than spawn. A
// goroutine on its way out waits for nothing: it is running or runnable. The
// package's only other go statement starts the process's journal worker, which
// runs before the loops. The frames go by the functions' names, and err
// towards a failure: a renamed way out or spawn is any other function of the
// module, so a rename makes a right unit fail the test, not a broken one pass.
func leftBehind(stack string) bool {
	const module = "github.com/sjawhar/ghost-wispr/"
	const way = module + "internal/voice.(*loopGoroutines)."
	wayOut := func(fn string) bool {
		return fn == way+"exit" || fn == way+"idleIfDoneLocked" ||
			fn == way+"spawn.func1" || strings.HasPrefix(fn, way+"spawn.func1.")
	}
	head, frames, _ := strings.Cut(stack, "\n") // "goroutine 7 [chan receive, 2 minutes]:"
	_, state, _ := strings.Cut(head, "[")
	if state = state[:max(0, strings.IndexAny(state, ",]"))]; state != "running" && state != "runnable" {
		return true
	}
	for _, line := range strings.Split(frames, "\n") {
		if line == "" || strings.HasPrefix(line, "\t") {
			continue
		}
		if by, ok := strings.CutPrefix(line, "created by "); ok {
			by, _, _ = strings.Cut(by, " in goroutine ")
			if strings.HasPrefix(by, module) && by != way+"spawn" {
				return true
			}
			continue
		}
		fn := line
		if args := strings.LastIndexByte(line, '('); args >= 0 {
			fn = line[:args]
		}
		if strings.HasPrefix(fn, module) && !wayOut(fn) {
			return true
		}
	}
	return false
}

// stallFull holds the process's journal worker in a write of a, until
// letGo, and fills the journal with a's writes, so that the next write of
// any journal is refused.
func stallFull(t *testing.T) (a *journal, letGo func()) {
	t.Helper()
	settledJournal(t)
	h := newHeldWrites("held")
	a = newJournal(func(format string, args ...any) { h.write(fmt.Sprintf(format, args...)) })
	a.printf("held")
	waitFor(t, h.began, "control: the held write to begin")
	for range journalCap {
		a.printf("queued")
	}
	t.Cleanup(h.letGo)
	return a, h.letGo
}

// settledJournal waits until the process's journal holds no write and owes
// no notice of dropped ones.
func settledJournal(t *testing.T) {
	t.Helper()
	eventually(t, "control: the process's journal to hold nothing and owe no notice", func() bool {
		return queued() == 0 && theJournal.refused.Load() == 0
	})
}

// processLog is what the process's logger (log.Printf) writes while a test
// captures it (captureProcessLog): each line, after hold has let it
// through, and, at each, what seen read then.
type processLog struct {
	hold  *heldWrites
	seen  func() int
	mu    sync.Mutex
	lines []string
	at    []int
}

// captureProcessLog makes the process's logger write to a processLog until
// t ends. Call it before any cleanup that releases hold, so that the release
// runs first.
func captureProcessLog(t *testing.T, hold *heldWrites) *processLog {
	t.Helper()
	p := &processLog{hold: hold}
	w, flags := log.Writer(), log.Flags()
	log.SetOutput(p)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(w)
		log.SetFlags(flags)
	})
	return p
}

func (p *processLog) Write(b []byte) (int, error) {
	line := strings.TrimSuffix(string(b), "\n")
	p.hold.write(line)
	seen := -1
	if p.seen != nil {
		seen = p.seen()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lines = append(p.lines, line)
	p.at = append(p.at, seen)
	return len(b), nil
}

func (p *processLog) written() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.lines)
}

// TestAStalledJournalHoldsAtMostItsBoundAndSaysWhatItDropped fails if, while
// a write hangs, the journal holds more than journalCap writes, or refuses
// one while it has room; or if, once the write returns, the writes it
// accepted are not made in order, or the process's logger does not say,
// before the next of them, "voice: journal dropped N lines", N being the
// writes it refused. Queued without a bound, the writes behind a stalled
// journal grew from 10,000 to 100,000 in Sol's probe of #290.
func TestAStalledJournalHoldsAtMostItsBoundAndSaysWhatItDropped(t *testing.T) {
	// Not runParallel: it holds the process's journal worker, counts what
	// the process's journal holds, and captures the process's logger.
	settledJournal(t)
	plog := captureProcessLog(t, nil)
	log := &capturedLog{hold: newHeldWrites("held")}
	plog.seen = func() int { return len(log.written()) }
	j := newJournal(log.logf)
	defer j.close(testWait)
	defer log.hold.letGo() // before the close
	j.printf("held")
	waitFor(t, log.hold.began, "control: the held write to begin")
	const refused = 50
	for i := range journalCap {
		j.printf("line %d", i)
	}
	if n := queued(); n != journalCap {
		t.Fatalf("control: the journal holds %d writes after %d, want all %d", n, journalCap, journalCap)
	}
	for i := range refused {
		j.printf("refused %d", i)
	}
	if n := queued(); n != journalCap {
		t.Fatalf("the stalled journal holds %d writes, past its bound of %d", n, journalCap)
	}
	log.hold.letGo()
	eventually(t, "the journal to make the writes it held", func() bool { return queued() == 0 })
	j.printf("after")
	flushJournal(t)
	want := []string{"held"}
	for i := range journalCap {
		want = append(want, fmt.Sprintf("line %d", i))
	}
	if got := log.written(); !slices.Equal(got, append(want, "after")) {
		t.Fatalf("the journal wrote %d lines, ending %q; want %d, ending in %q", len(got), got[max(0, len(got)-2):], len(want)+1, "after")
	}
	plog.mu.Lock()
	defer plog.mu.Unlock()
	if !slices.Equal(plog.lines, []string{fmt.Sprintf("voice: journal dropped %d lines", refused)}) || plog.at[0] != 1 {
		t.Fatalf("the process's logger wrote %q, at %v lines of the journal's; want the notice of %d dropped lines, after its held line alone", plog.lines, plog.at, refused)
	}
}

// closedRefusedOwner makes a journal whose log keeps an object alive, has its
// one write refused, and closes it; it returns a weak pointer to the object.
func closedRefusedOwner() weak.Pointer[[64]byte] {
	kept := new([64]byte)
	j := newJournal(func(string, ...any) { _ = kept[0] })
	j.printf("refused")
	j.close(0)
	return weak.Make(kept)
}

// TestClosedOwnersUnderAStalledJournalLeaveNothingRetained fails if owners
// whose writes were refused and who closed, while the journal's write hangs,
// are kept by the journal: in what it queued, or by their logs, which keep
// what they capture alive. One list kept every such owner and its log until
// its notice was written, without a bound: 10,000 owners stayed retained
// (Sol's third review of #290).
func TestClosedOwnersUnderAStalledJournalLeaveNothingRetained(t *testing.T) {
	// Not runParallel: it holds the process's journal worker.
	a, letGo := stallFull(t)
	const owners = 10000
	refs := make([]weak.Pointer[[64]byte], 0, owners)
	for range owners {
		refs = append(refs, closedRefusedOwner())
	}
	theJournal.mu.Lock()
	held := len(theJournal.entries)
	strangers := 0
	for _, e := range theJournal.entries {
		if e.j != a {
			strangers++
		}
	}
	theJournal.mu.Unlock()
	if held != journalCap || strangers != 0 {
		t.Fatalf("the journal holds %d writes, %d of them not the stalled owner's; want %d, all its", held, strangers, journalCap)
	}
	if n := theJournal.refused.Load(); n != owners {
		t.Fatalf("control: the journal counted %d refused writes, want %d", n, owners)
	}
	runtime.GC()
	alive := 0
	for _, r := range refs {
		if r.Value() != nil {
			alive++
		}
	}
	if alive != 0 {
		t.Fatalf("%d of %d closed owners' logs are still kept alive by the stalled journal", alive, owners)
	}
	letGo()
	if !a.close(testWait) {
		t.Fatal("control: the stalled owner's writes were not made once released")
	}
	settledJournal(t)
}

// TestCloseWithAHeldLogAndAStuckGoroutineReturnsWithinItsLimit fails if a
// Close whose goroutine does not return, while the process's logger is held,
// waits past its limit, or never gets its note of that goroutine to the log.
// Close wrote the note itself, on its caller, after the limit: with the log
// held, Loop.Close was still blocked after 2.153 s (Sol's third review of
// #290).
func TestCloseWithAHeldLogAndAStuckGoroutineReturnsWithinItsLimit(t *testing.T) {
	// Not runParallel: it holds the process's logger, and, through it, the
	// journal's worker.
	for _, tc := range []struct {
		name  string
		limit time.Duration
		open  func(t *testing.T, stuck func()) (closeIt func())
	}{
		{"Loop", loopCloseWait, func(t *testing.T, stuck func()) func() {
			l := newLoop(&LoopConfig{}, loopOptions{})
			l.gs.spawn(stuck)
			return l.Close
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settledJournal(t)
			hold := newHeldWrites("did not return within")
			plog := captureProcessLog(t, hold)
			defer hold.letGo()
			leak := make(chan struct{})
			defer close(leak)
			closeIt := tc.open(t, func() { <-leak })
			start := time.Now()
			closed := make(chan struct{})
			go func() {
				closeIt()
				close(closed)
			}()
			select {
			case <-closed:
			case <-time.After(tc.limit + time.Second):
				t.Fatalf("Close waited %v with its log held, past its limit of %v", time.Since(start).Round(time.Millisecond), tc.limit)
			}
			waitFor(t, hold.began, "control: the note of the stuck goroutine to reach the log")
			hold.letGo()
			eventually(t, "the note to be written", func() bool { return len(plog.written()) == 1 })
		})
	}
}

// TestTheDropNoticeIsWrittenOnceTheWriteReturns fails if, once a stalled
// write returns, the process's logger is not told how many writes the journal
// refused, also when the owner of the refused writes closed first and its
// queued writes were dropped; or if the count goes down before the notice's
// write has returned, so that writes refused meanwhile, or the notice's own
// count, could be lost.
func TestTheDropNoticeIsWrittenOnceTheWriteReturns(t *testing.T) {
	// Not runParallel: it holds the process's journal worker, and captures
	// the process's logger.
	t.Run("after recovery", func(t *testing.T) {
		a, letGo := stallFull(t)
		plog := captureProcessLog(t, nil)
		b := newJournal(func(string, ...any) {})
		for range 50 {
			b.printf("refused")
		}
		letGo()
		eventually(t, "the notice once the write returned", func() bool {
			return slices.Equal(plog.written(), []string{"voice: journal dropped 50 lines"})
		})
		a.close(testWait)
		b.close(testWait)
	})
	t.Run("after a timed close", func(t *testing.T) {
		settledJournal(t)
		plog := captureProcessLog(t, nil)
		log := &capturedLog{hold: newHeldWrites("held")}
		defer log.hold.letGo()
		j := newJournal(log.logf)
		j.printf("held")
		waitFor(t, log.hold.began, "control: the held write to begin")
		for range journalCap {
			j.printf("queued")
		}
		for range 50 {
			j.printf("refused")
		}
		if j.close(20 * time.Millisecond) {
			t.Fatal("control: the stalled journal's close reported its writes made")
		}
		log.hold.letGo()
		eventually(t, "the notice once the write returned", func() bool {
			return slices.Equal(plog.written(), []string{"voice: journal dropped 50 lines"})
		})
		if got := log.written(); !slices.Equal(got, []string{"held"}) {
			t.Fatalf("the closed journal wrote %q, want only the line it was writing", got)
		}
	})
	t.Run("its count stays until its write returns", func(t *testing.T) {
		a, letGo := stallFull(t)
		hold := newHeldWrites("journal dropped 7 lines")
		plog := captureProcessLog(t, hold)
		defer hold.letGo()
		b := newJournal(func(string, ...any) {})
		for range 7 {
			b.printf("refused")
		}
		letGo()
		waitFor(t, hold.began, "control: the notice of 7 to begin")
		for range 3 { // the journal is still full: the notice comes before a's queued writes
			b.printf("refused meanwhile")
		}
		if n := theJournal.refused.Load(); n != 10 {
			t.Fatalf("while the notice of 7 was being written the journal counted %d refused writes, want 10", n)
		}
		hold.letGo()
		eventually(t, "both notices", func() bool {
			return slices.Equal(plog.written(), []string{"voice: journal dropped 7 lines", "voice: journal dropped 3 lines"})
		})
		a.close(testWait)
		b.close(testWait)
	})
}

// TestFlushJournalWaitsForTheWritesQueuedBeforeIt fails if FlushJournal
// returns before the journal has made every write queued before it, or
// reports them made while a write hangs, or counts its own mark as a dropped
// line when the journal is full. A test reads the lines a loop logged only
// after it: read before, a count of a timing line came up 0 in
// cmd/ghost-wispr's TestCommittedRecorderErrorRedeliveryAnnouncesOneReply
// (INFRA-1027, CI run 49788352667).
func TestFlushJournalWaitsForTheWritesQueuedBeforeIt(t *testing.T) {
	// Not runParallel: it holds the process's journal worker.
	settledJournal(t)
	log := &capturedLog{hold: newHeldWrites("held")}
	j := newJournal(log.logf)
	defer j.close(testWait)
	defer log.hold.letGo() // before the close
	j.printf("held")
	waitFor(t, log.hold.began, "control: the held write to begin")
	for range journalCap {
		j.printf("queued")
	}
	if FlushJournal(50 * time.Millisecond) {
		t.Fatal("FlushJournal reported the journal's writes made while a write hung")
	}
	if n := theJournal.refused.Load(); n != 0 {
		t.Fatalf("FlushJournal's mark on a full journal counted %d dropped lines, want 0", n)
	}
	log.hold.letGo()
	if !FlushJournal(testWait) {
		t.Fatal("FlushJournal did not return within testWait once the held write returned")
	}
	if got := len(log.written()); got != journalCap+1 {
		t.Fatalf("FlushJournal returned with %d of the %d writes queued before it made", got, journalCap+1)
	}
}
