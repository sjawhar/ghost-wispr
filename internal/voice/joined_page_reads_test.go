package voice

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// readsOf is how many times Envoy's registry was asked about agent, by any
// read: a JOIN's, a round's or a page's.
func (e *joinEnvoy) readsOf(agent string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, read := range e.reads {
		if read == agent {
			n++
		}
	}
	return n
}

// pageAgents are the three agents the page read tests join to sess-1.
var pageAgents = []string{"agent-1", "agent-2", "agent-3"}

// newPageRig is a rig recording sess-1, with each of pageAgents live and
// joined to it. No line is stored, so no agent is owed a pointer and no
// round of an agent reads Envoy: each read the tests count after this is a
// page read's.
func newPageRig(t *testing.T) *joinRig {
	t.Helper()
	rig := newJoinRig(t, "")
	rig.record("sess-1")
	for _, agent := range pageAgents {
		rig.join(agent)
	}
	return rig
}

// pageReads is how many registry reads each of pageAgents has had since
// before, a count taken by pageReadCounts.
func pageReads(rig *joinRig, before map[string]int) map[string]int {
	reads := map[string]int{}
	for _, agent := range pageAgents {
		reads[agent] = rig.envoy.readsOf(agent) - before[agent]
	}
	return reads
}

// pageReadCounts is each of pageAgents' registry reads so far.
func pageReadCounts(rig *joinRig) map[string]int {
	return pageReads(rig, map[string]int{})
}

// TestPageReadsAskEnvoyAboutEachAgentAtMostOnceAMinute fails if the page
// reads of a meeting ask Envoy about one agent more than once in
// listedReadEvery, however many readers load the page, or if a page read
// made a minute or more after the last one does not ask again. At #348's
// head each page read asked about each agent still listening, so twenty
// loads in a minute made twenty reads of each, all at once, each up to 15 s.
// The limit holds also while the registry fails: a failed read is a read
// made, and a registry that fails is the one the reads would load most.
//
// The count is of every registry read, a round's too. Each page read wakes
// every joined agent (wakeJoined), and the third case has each agent owed a
// pointer to a line stored inside its interval: the wakes must start no
// round that reads Envoy before the interval ends, and at its end the
// agent's own round reads Envoy once, as R3 needs.
func TestPageReadsAskEnvoyAboutEachAgentAtMostOnceAMinute(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name  string
		fails bool
		owed  bool
		// again is each agent's registry reads once the page read a
		// minute after the first has run.
		again int
	}{
		{name: "the registry answers", again: 2},
		{name: "the registry fails every read", fails: true, again: 2},
		{name: "each agent is owed a pointer inside its interval", owed: true, again: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newPageRig(t)
			if tc.fails {
				rig.useEnvoy(&failingRegistry{joinEnvoy: rig.envoy})
			}
			if tc.owed {
				rig.say("sess-1", "the first line")
				rig.round() // each agent's pointer: its interval starts
				rig.say("sess-1", "a line inside the interval")
			}
			before := pageReadCounts(rig)
			// Twenty loads of the page spread over 57 s, as twenty readers
			// who open it in the same minute would make.
			const loads = 20
			for i := range loads {
				readThePage(t, rig, "sess-1")
				if i < loads-1 {
					rig.clock.Advance(3 * time.Second)
				}
			}
			for agent, n := range pageReads(rig, before) {
				if n != 1 {
					t.Errorf("%d page reads in %s asked Envoy about %s %d times, want 1", loads, 3*time.Second*(loads-1), agent, n)
				}
			}
			// One minute after the first read, the next page read asks
			// again.
			rig.clock.Advance(listedReadEvery - 3*time.Second*(loads-1))
			readThePage(t, rig, "sess-1")
			for agent, n := range pageReads(rig, before) {
				if n != tc.again {
					t.Errorf("the page read one minute after the first left %s with %d registry reads, want %d: it must ask again", agent, n, tc.again)
				}
			}
		})
	}
}

// failingRegistry is Envoy whose registry fails every read, and counts each.
type failingRegistry struct {
	*joinEnvoy
}

func (e *failingRegistry) Lookup(ctx context.Context, id string) (envoy.SessionInfo, error) {
	_, _ = e.joinEnvoy.Lookup(ctx, id)
	return envoy.SessionInfo{}, errors.New("the registry did not answer")
}

// TestPageReadsWhileAReadIsOutShareItsAnswer fails if a page read made while
// another page read's registry read of an agent is still out asks Envoy
// again, or lists the agent before that read's answer is applied: a limit
// that only skips the read would show those readers an agent as listening
// that the answer on its way says has gone. The first reader starts the read
// of agent-1, which Envoy holds; four more readers come only then, and the
// read is let go only once all five wait for it (listedWaiting), so a reader
// that skips the read instead of waiting fails the test in every run. Envoy
// reports agent-1 gone with no last registration, so the answer ends its
// join now (goneAt). Each reader must list agent-1's join ended for
// "session gone", and Envoy must see one read.
func TestPageReadsWhileAReadIsOutShareItsAnswer(t *testing.T) {
	runParallel(t)
	rig := newPageRig(t)
	rig.envoy.gone("agent-1", time.Time{})
	before := pageReadCounts(rig)
	started, release := rig.envoy.holdNextLookupOf("agent-1")

	const readers = 5
	lists := make([][]storage.JoinedAgent, readers)
	errs := make([]error, readers)
	var pages sync.WaitGroup
	read := func(i int) {
		pages.Go(func() { lists[i], errs[i] = rig.roster.Listed(t.Context(), "sess-1") })
	}
	read(0)
	<-started
	for i := 1; i < readers; i++ {
		read(i)
	}
	// most is the most page reads seen waiting at once. A held read ends by
	// itself after registryReadWait, so fewer may wait at the deadline than
	// waited before it.
	most := 0
	for deadline := time.Now().Add(testWait); ; time.Sleep(time.Millisecond) {
		waiting := rig.roster.listedWaiters()
		most = max(most, waiting)
		if waiting >= readers {
			break
		}
		if time.Now().After(deadline) {
			close(release)
			pages.Wait()
			t.Fatalf("while the read of agent-1 was out, the most page reads seen waiting for it at once was %d of %d; the others did not wait for its answer", most, readers)
		}
	}
	close(release)
	pages.Wait()
	rig.settled()

	if n := pageReads(rig, before)["agent-1"]; n != 1 {
		t.Errorf("%d page reads made while one read of agent-1 was out asked Envoy about it %d times, want 1", readers, n)
	}
	for i := range readers {
		if errs[i] != nil {
			t.Fatalf("page read %d: %v", i, errs[i])
		}
		found := false
		for _, a := range lists[i] {
			if a.Agent != "agent-1" {
				continue
			}
			found = true
			if a.LeaveReason != storage.LeaveSessionGone {
				t.Errorf("page read %d lists agent-1 as %+v, want its join ended for %q by the answer of the read it waited for", i, a, storage.LeaveSessionGone)
			}
		}
		if !found {
			t.Errorf("page read %d does not list agent-1", i)
		}
	}
}

// TestAReaderWhoLeavesStopsWaitingAndTheReadGoesOn fails if a page read
// whose reader left (its context ended) keeps waiting for the registry, or
// if the read it started ends with it: the read is every reader's in that
// minute, so it must apply its answer for the next reader, who must not ask
// Envoy again.
func TestAReaderWhoLeavesStopsWaitingAndTheReadGoesOn(t *testing.T) {
	runParallel(t)
	rig := newPageRig(t)
	rig.envoy.gone("agent-1", time.Time{})
	before := pageReadCounts(rig)
	started, release := rig.envoy.holdNextLookupOf("agent-1")

	ctx, leave := context.WithCancel(t.Context())
	listed := make(chan error, 1)
	go func() {
		_, err := rig.roster.Listed(ctx, "sess-1")
		listed <- err
	}()
	<-started
	leave()
	select {
	case err := <-listed:
		if err != nil {
			t.Errorf("the page read whose reader left: %v, want the list the table holds", err)
		}
	case <-time.After(testWait):
		t.Fatal("the page read whose reader left still waits for the held registry read")
	}
	close(release)
	rig.settled()

	readThePage(t, rig, "sess-1")
	if n := pageReads(rig, before)["agent-1"]; n != 1 {
		t.Errorf("the reader who came after the one who left had Envoy asked about agent-1 again: %d reads, want 1", n)
	}
	found := false
	for _, a := range rig.listed("sess-1") {
		if a.Agent != "agent-1" {
			continue
		}
		found = true
		if a.LeaveReason != storage.LeaveSessionGone {
			t.Errorf("sess-1 lists agent-1 as %+v, want its join ended for %q by the read the first reader started", a, storage.LeaveSessionGone)
		}
	}
	if !found {
		t.Error("sess-1 does not list agent-1")
	}
}

// TestThePageReadsForgetAnAgentAfterAMinute fails if the roster keeps the
// time of a page read's registry read after listedReadEvery: each agent a
// page ever listed would then hold its entry for the life of the process.
// The control reads the count before the minute ends.
func TestThePageReadsForgetAnAgentAfterAMinute(t *testing.T) {
	runParallel(t)
	rig := newPageRig(t)
	readThePage(t, rig, "sess-1")
	if n := rig.roster.listedReadsKept(); n != len(pageAgents) {
		t.Fatalf("control: after one page read the roster keeps %d reads, want %d", n, len(pageAgents))
	}
	rig.clock.Advance(listedReadEvery)
	rig.record("sess-2")
	readThePage(t, rig, "sess-2")
	if n := rig.roster.listedReadsKept(); n != 0 {
		t.Errorf("a minute after the page read of sess-1, a page read of sess-2, which no agent listens to, leaves %d reads kept, want 0", n)
	}
}

// listedReadsKept is how many agents' page reads the roster keeps.
func (r *JoinedAgents) listedReadsKept() int {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	return len(r.listed)
}

// listedWaiters is how many page reads wait for a registry read now.
func (r *JoinedAgents) listedWaiters() int {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	return r.listedWaiting
}

// TestAStopWhileAPageReadIsOutEndsTheReadAndTheWait fails if the roster's
// stop (shutdown) does not end a page read's registry read that Envoy holds,
// if the page read still waits for that read after the stop, or if a page
// read after the stop asks Envoy again: the read runs under the roster's
// lifetime, which the stop ends, and a roster that stopped starts no read.
// The read must end cancelled by the stop: a read under any other context
// ends only when its own registryReadWait runs out, which the test's wait of
// testWait would let pass, so the test reads how the read ended.
func TestAStopWhileAPageReadIsOutEndsTheReadAndTheWait(t *testing.T) {
	runParallel(t)
	rig := newPageRig(t)
	registry := &endedRegistry{joinEnvoy: rig.envoy}
	rig.useEnvoy(registry)
	before := pageReadCounts(rig)
	started, release := rig.envoy.holdNextLookupOf("agent-1")
	defer close(release)

	listed := make(chan error, 1)
	go func() {
		_, err := rig.roster.Listed(t.Context(), "sess-1")
		listed <- err
	}()
	<-started
	stopped := make(chan struct{})
	go func() {
		rig.roster.shutdown()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(testWait):
		t.Fatal("the roster's stop still waits for the page read's held registry read")
	}
	select {
	case err := <-listed:
		if err != nil {
			t.Errorf("the page read whose registry read the stop ended: %v, want the list the table holds", err)
		}
	case <-time.After(testWait):
		t.Fatal("the page read still waits for the registry read the stop ended")
	}
	if ends := registry.endsOf("agent-1"); len(ends) != 1 || !errors.Is(ends[0], context.Canceled) {
		t.Errorf("the held registry read of agent-1 ended with %v, want one read ended by the stop (context.Canceled)", ends)
	}
	if n := pageReads(rig, before)["agent-1"]; n != 1 {
		t.Fatalf("control: the page read before the stop asked Envoy about agent-1 %d times, want 1", n)
	}
	// Past the limit a roster that did not stop would read agent-1 again, so
	// the page read below tests the stop, not the limit.
	rig.clock.Advance(listedReadEvery)
	if _, err := rig.roster.Listed(t.Context(), "sess-1"); err != nil {
		t.Fatalf("a page read after the stop: %v", err)
	}
	if n := pageReads(rig, before)["agent-1"]; n != 1 {
		t.Errorf("a page read after the stop asked Envoy about agent-1 again: %d reads, want 1", n)
	}
}

// endedRegistry is Envoy's registry that keeps how each read of an agent
// ended: nil for an answer, else the error.
type endedRegistry struct {
	*joinEnvoy
	mu   sync.Mutex
	ends map[string][]error
}

func (e *endedRegistry) Lookup(ctx context.Context, id string) (envoy.SessionInfo, error) {
	info, err := e.joinEnvoy.Lookup(ctx, id)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ends == nil {
		e.ends = map[string][]error{}
	}
	e.ends[id] = append(e.ends[id], err)
	return info, err
}

func (e *endedRegistry) endsOf(id string) []error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.ends[id])
}
