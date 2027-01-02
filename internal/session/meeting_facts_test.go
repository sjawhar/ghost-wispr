package session

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/meeting"
)

// factLog records the facts a pump hands on, in order, and lets a test wait
// for a count of them.
type factLog struct {
	mu    sync.Mutex
	facts []Fact
	more  chan struct{}
}

func newFactLog() *factLog { return &factLog{more: make(chan struct{}, 1024)} }

func (l *factLog) deliver(f Fact) {
	l.mu.Lock()
	l.facts = append(l.facts, f)
	l.mu.Unlock()
	l.more <- struct{}{}
}

func (l *factLog) got() []Fact {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.facts)
}

// waitFor waits until the log holds n facts, and fails t if it does not in
// time.
func (l *factLog) waitFor(t *testing.T, n int) []Fact {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		if got := l.got(); len(got) >= n {
			return got
		}
		select {
		case <-l.more:
		case <-deadline:
			t.Fatalf("the pump handed on %v; want %d facts", describeFacts(l.got()), n)
		}
	}
}

// describeFacts names each fact, for a failure message.
func describeFacts(facts []Fact) []string {
	names := make([]string, len(facts))
	for i, f := range facts {
		switch f := f.(type) {
		case *ResultFact:
			kept, _, _, ready := f.Result()
			text := "<nil>"
			if kept != nil {
				text = kept.Channel.Alternatives[0].Transcript
			}
			names[i] = fmt.Sprintf("result(%s, ready %v)", text, ready)
		default:
			names[i] = fmt.Sprintf("%T%+v", f, f)
		}
	}
	return names
}

// runPump runs p until ctx ends and its queue is handed on, and returns a
// channel closed when Run returns.
func runPump(p *FactPump, ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Run(ctx)
	}()
	return done
}

// sameFacts reports whether got and want hold the same facts in order: a
// result slot by identity, every other fact by value.
func sameFacts(got, want []Fact) bool {
	return slices.EqualFunc(got, want, func(a, b Fact) bool {
		if _, ok := a.(*ResultFact); ok {
			return a == b
		}
		return reflect.DeepEqual(a, b)
	})
}

// isStartOf reports whether f is the Started fact of session id.
func isStartOf(f Fact, id string) bool {
	s, ok := f.(meeting.Started)
	return ok && s.Session == id
}

func spoken(text string) *api.MessageResponse {
	return &api.MessageResponse{Channel: api.Channel{Alternatives: []api.Alternative{{Transcript: text}}}}
}

// TestTheFactPumpHandsOnFactsInTheOrderAppended fails if the pump hands the
// facts on in another order than the manager appended them: the voice
// resolves an owner from the facts it got before it, so a start handed on
// after a result that follows it in the stream gives the result's words to no
// meeting, or to the wrong one.
func TestTheFactPumpHandsOnFactsInTheOrderAppended(t *testing.T) {
	log := newFactLog()
	p := NewFactPump(log.deliver)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	want := []Fact{
		meeting.Started{Session: "A", Seq: 1},
		meeting.Ended{Session: "A"},
		meeting.Closed{Session: "A"},
		meeting.Settled{Session: "", Epoch: 3, Why: meeting.SettleDropped},
		meeting.Started{Session: "B", Seq: 2},
		meeting.Deleted{Session: "A"},
	}
	// Some facts are appended before Run starts and some while it runs.
	for _, f := range want[:3] {
		p.Append(f)
	}
	done := runPump(p, ctx)
	for _, f := range want[3:] {
		p.Append(f)
	}
	got := log.waitFor(t, len(want))
	if !sameFacts(got, want) {
		t.Errorf("the pump handed on %v; want %v, in that order", describeFacts(got), describeFacts(want))
	}
	cancel()
	<-done
}

// TestTheFactPumpWaitsAtAResultNotYetKept fails if the pump hands on a fact
// appended after a result's slot before the result is kept: the result's
// place in the stream is its take, so the start or end after it must reach
// the voice after the result's words, not before them.
func TestTheFactPumpWaitsAtAResultNotYetKept(t *testing.T) {
	log := newFactLog()
	p := NewFactPump(log.deliver)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	slot := newResultFact(meeting.Placement{Meeting: meeting.Owner{Kind: meeting.Decided, Session: "A"}}, "carry")
	p.Append(meeting.Started{Session: "A", Seq: 1})
	p.Append(slot)
	p.Append(meeting.Ended{Session: "A"})
	done := runPump(p, ctx)

	got := log.waitFor(t, 1)
	// Give the pump time to hand on what it would wrongly hand on.
	time.Sleep(50 * time.Millisecond)
	if got = log.got(); len(got) != 1 {
		t.Fatalf("before the result was kept the pump handed on %v; want only the start", describeFacts(got))
	}
	kept := spoken("hello")
	slot.settle(kept)
	got = log.waitFor(t, 3)
	if !sameFacts(got, []Fact{meeting.Started{Session: "A", Seq: 1}, slot, meeting.Ended{Session: "A"}}) {
		t.Fatalf("the pump handed on %v; want the start, the result, then the end", describeFacts(got))
	}
	if k, p, carry, ready := slot.Result(); k != kept || p.Meeting.Session != "A" || carry != "carry" || !ready {
		t.Errorf("the result handed on reads (%v, %+v, %v, %v); want the kept result, its placement, its carry, ready", k, p, carry, ready)
	}
	cancel()
	<-done
}

// TestTheFactPumpSkipsAWithdrawnResult fails if the pump hands on a result
// the manager withdrew (capture paused or resumed while it took it, main's
// rule), or stops at it: the words are from before a pause, and the facts
// after the slot must still reach the voice.
func TestTheFactPumpSkipsAWithdrawnResult(t *testing.T) {
	log := newFactLog()
	p := NewFactPump(log.deliver)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	slot := newResultFact(meeting.Placement{}, nil)
	p.Append(slot)
	p.Append(meeting.Ended{Session: "A"})
	done := runPump(p, ctx)
	slot.settle(nil)
	got := log.waitFor(t, 1)
	time.Sleep(50 * time.Millisecond)
	if got = log.got(); len(got) != 1 || got[0] != (meeting.Ended{Session: "A"}) {
		t.Fatalf("the pump handed on %v; want only the end: the withdrawn result reaches no one", describeFacts(got))
	}
	if kept, _, _, ready := slot.Result(); kept != nil || !ready {
		t.Errorf("a withdrawn result reads (%v, ready %v); want (nil, ready true)", kept, ready)
	}
	cancel()
	<-done
}

// TestAResultReadsNotReadyUntilItIsKeptAndKeepsItsFirstOutcome fails if a
// slot reads ready before the manager kept or withdrew its result, or if a
// later settle (the deferred withdraw on MessageKeptOn's exit) changes the
// outcome its last hold gave it.
func TestAResultReadsNotReadyUntilItIsKeptAndKeepsItsFirstOutcome(t *testing.T) {
	placement := meeting.Placement{Meeting: meeting.Owner{Kind: meeting.Undecided, Session: "A", Epoch: 4}, Split: 1}
	slot := newResultFact(placement, "carry")
	if kept, p, carry, ready := slot.Result(); kept != nil || ready || p != placement || carry != "carry" {
		t.Fatalf("an unkept slot reads (%v, %+v, %v, ready %v); want (nil, its placement, its carry, not ready)", kept, p, carry, ready)
	}
	kept := spoken("hello")
	slot.settle(kept)
	slot.settle(nil)
	if got, _, _, ready := slot.Result(); got != kept || !ready {
		t.Errorf("a slot kept then withdrawn reads (%v, ready %v); want the kept result: the first outcome stands", got, ready)
	}
}

// TestAppendNeverBlocksAndNeverCallsOut fails if Append hands a fact on
// itself, or waits for the pump: the manager appends under its lock, and a
// deliver that calls the voice, which takes the manager's lock from its
// start-limit timer, would deadlock, as would an Append that waits for a
// deliver stuck behind that lock.
func TestAppendNeverBlocksAndNeverCallsOut(t *testing.T) {
	var mu sync.Mutex
	var calls []Fact
	entered, release := make(chan struct{}), make(chan struct{})
	p := NewFactPump(func(f Fact) {
		mu.Lock()
		calls = append(calls, f)
		mu.Unlock()
		if isStartOf(f, "A") {
			close(entered)
			<-release
		}
	})
	// No Run: Append alone hands nothing on. An Append that hands the fact on
	// itself would wait in the deliver below, so it runs on its own.
	first := make(chan struct{})
	go func() {
		defer close(first)
		p.Append(meeting.Started{Session: "A", Seq: 1})
	}()
	select {
	case <-first:
	case <-entered:
		close(release)
		t.Fatal("Append handed the start on itself; only Run hands facts on")
	case <-time.After(5 * time.Second):
		t.Fatal("Append of a fact with no Run never returned")
	}
	mu.Lock()
	if len(calls) != 0 {
		t.Errorf("Append handed on %v itself; only Run hands facts on", describeFacts(calls))
	}
	mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := runPump(p, ctx)
	<-entered // the deliver is stuck
	slot := newResultFact(meeting.Placement{}, nil)
	appended := make(chan struct{})
	go func() {
		defer close(appended)
		for i := range 1000 {
			p.Append(meeting.Settled{Epoch: uint64(i), Why: meeting.SettleDropped})
		}
		p.Append(slot) // an unkept slot the pump will wait at
		p.Append(meeting.Ended{Session: "A"})
	}()
	select {
	case <-appended:
	case <-time.After(5 * time.Second):
		t.Fatal("Append waited for a deliver under way")
	}
	close(release)
	slot.settle(nil)
	cancel()
	<-done
}

// TestTheFactPumpHandsOnEveryFactBeforeItsStopAndNoneAfter fails if a pump
// whose Run's context ended drops a fact appended before, also one that
// waits behind a result not kept yet, or hands on one appended after: the
// manager stops its background work as the app shuts down, and main ran
// every session-ended hook that started before the stop and none after.
func TestTheFactPumpHandsOnEveryFactBeforeItsStopAndNoneAfter(t *testing.T) {
	log := newFactLog()
	entered, release := make(chan struct{}), make(chan struct{})
	p := NewFactPump(func(f Fact) {
		if isStartOf(f, "A") {
			close(entered)
			<-release
		}
		log.deliver(f)
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := runPump(p, ctx)
	p.Append(meeting.Started{Session: "A", Seq: 1})
	<-entered
	slot := newResultFact(meeting.Placement{}, nil)
	p.Append(slot)
	p.Append(meeting.Ended{Session: "A"})
	cancel() // the stop
	p.Append(meeting.Closed{Session: "A"})
	close(release)
	select {
	case <-done:
		t.Fatal("Run returned before it handed on the facts appended before its stop")
	case <-time.After(50 * time.Millisecond):
	}
	kept := spoken("hello")
	slot.settle(kept)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("Run did not return once it handed on the facts before the stop; it handed on %v", describeFacts(log.got()))
	}
	got := log.got()
	want := []Fact{meeting.Started{Session: "A", Seq: 1}, slot, meeting.Ended{Session: "A"}}
	if !sameFacts(got, want) {
		t.Errorf("the pump handed on %v; want %v: every fact appended before the stop, none after", describeFacts(got), describeFacts(want))
	}
}

// TestBarrierRunsInItsPlaceInTheStream fails if Barrier does not append its
// run to the meeting sink, in the order the manager appends facts, or calls
// run itself: the voice's start limit asks whether a start settled before it
// in the stream, and may not read the manager.
func TestBarrierRunsInItsPlaceInTheStream(t *testing.T) {
	manager := NewManager(newStoreMock(), nil, nil, nil, NewDetector(time.Hour), 0)
	var facts []Fact
	manager.SetMeetingSink(func(f Fact) {
		if manager.mu.TryLock() {
			manager.mu.Unlock()
			t.Error("the sink ran without the manager's lock: a fact must be appended in the hold where the manager does what it reports")
		}
		facts = append(facts, f)
	})
	var ran []string
	manager.Barrier(func() { ran = append(ran, "first") })
	manager.Barrier(func() { ran = append(ran, "second") })
	if len(ran) != 0 {
		t.Fatalf("Barrier ran %v itself; the stream runs it", ran)
	}
	if len(facts) != 2 {
		t.Fatalf("the sink got %v; want two barriers", describeFacts(facts))
	}
	for _, f := range facts {
		b, ok := f.(meeting.Barrier)
		if !ok {
			t.Fatalf("the sink got %T; want a meeting.Barrier", f)
		}
		b.Run()
	}
	if !slices.Equal(ran, []string{"first", "second"}) {
		t.Errorf("the barriers ran %v; want first, then second", ran)
	}
}

// TestStopBackgroundHandsOnEveryFactBeforeTheStop fails if StopBackground
// returns before the pump, run as background work, has handed on every fact
// the manager appended before the stop, or if a fact appended after the
// stop reaches the voice: main waited for every session-ended hook begun
// before the stop and ran none after it.
func TestStopBackgroundHandsOnEveryFactBeforeTheStop(t *testing.T) {
	manager := NewManager(newStoreMock(), nil, nil, nil, NewDetector(time.Hour), 0)
	var mu sync.Mutex
	var ran []string
	entered, release := make(chan struct{}), make(chan struct{})
	p := NewFactPump(func(f Fact) {
		b := f.(meeting.Barrier)
		b.Run()
	})
	manager.SetMeetingSink(p.Append)
	manager.Go(p.Run)
	record := func(name string) func() {
		return func() {
			if name == "first" {
				close(entered)
				<-release
			}
			mu.Lock()
			ran = append(ran, name)
			mu.Unlock()
		}
	}
	manager.Barrier(record("first"))
	<-entered
	manager.Barrier(record("second"))

	stopped := make(chan error, 1)
	go func() { stopped <- manager.StopBackground(context.Background()) }()
	if !waitForManager(manager, func() bool { return manager.backgroundStopped }) {
		t.Fatal("control: the stop never began")
	}
	manager.Barrier(record("after the stop"))
	select {
	case err := <-stopped:
		t.Fatalf("StopBackground returned %v while the pump still held facts from before the stop", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("StopBackground: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("StopBackground never returned")
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(ran, []string{"first", "second"}) {
		t.Errorf("the voice got %v; want first and second, appended before the stop, and nothing appended after it", ran)
	}
}

// TestNoFactIsAppendedOnceTheStopHasBegun fails if the manager appends a
// fact to its sink once StopBackground has begun: main ran no session-ended
// hook after the stop, and a pump whose context the stop has not yet ended
// would hand such a fact on. The control is the same fact appended before
// the stop.
func TestNoFactIsAppendedOnceTheStopHasBegun(t *testing.T) {
	manager := NewManager(newStoreMock(), nil, nil, nil, NewDetector(time.Hour), 0)
	var mu sync.Mutex
	var facts []Fact
	manager.SetMeetingSink(func(f Fact) {
		mu.Lock()
		facts = append(facts, f)
		mu.Unlock()
	})
	manager.Barrier(func() {})
	mu.Lock()
	before := len(facts)
	mu.Unlock()
	if before != 1 {
		t.Fatalf("control: a barrier before the stop appended %d facts; want 1", before)
	}
	if err := manager.StopBackground(context.Background()); err != nil {
		t.Fatal(err)
	}
	manager.Barrier(func() {})
	mu.Lock()
	defer mu.Unlock()
	if len(facts) != before {
		t.Errorf("a barrier after the stop was appended: the sink got %v", describeFacts(facts))
	}
}

// TestAStartSettlesOnTheManagersClock fails if the time a start settled is
// read from another clock than the one SetClock sets: the voice stamps its
// start limit on its own clock and compares the two, so a test that runs the
// voice on a fake clock would compare a fake time with a real one.
func TestAStartSettlesOnTheManagersClock(t *testing.T) {
	manager := NewManager(newStoreMock(), nil, nil, nil, NewDetector(time.Hour), 0)
	settled := time.Date(2031, 3, 4, 5, 6, 7, 0, time.UTC)
	manager.SetClock(func() time.Time { return settled })
	var started []meeting.Started
	manager.SetMeetingSink(func(f Fact) {
		if s, ok := f.(meeting.Started); ok {
			started = append(started, s)
		}
	})
	if err := manager.ensureSessionStarted(time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if len(started) != 1 || !started[0].SettledAt.Equal(settled) {
		t.Errorf("the voice was told of the starts %+v; want one, settled at %v, the manager's clock", started, settled)
	}
}
