package voice

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// errOneStoreFault is the one store fault a test injects.
var errOneStoreFault = errors.New("the store failed this one call")

// oneFaultStore fails exactly one call of the roster's store once armed: the
// nth call, or, with only set, the nth call of that method alone. It names
// the call it failed, and counts every call it saw.
type oneFaultStore struct {
	JoinedStore
	mu     sync.Mutex
	armed  bool
	only   string
	n      int
	calls  int
	failed string
	// always fails every call of that method, armed or not, until it is
	// set to "" (storeRetryWait's load).
	always string
	seen   map[string]int
}

// arm fails the nth call from now on, of only when only is not "".
func (s *oneFaultStore) arm(only string, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.armed, s.only, s.n, s.calls, s.failed = true, only, n, 0, ""
}

// keepFailing fails every call of method from now on, and counts each call
// afresh; "" fails none.
func (s *oneFaultStore) keepFailing(method string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.always, s.seen = method, map[string]int{}
}

func (s *oneFaultStore) failedCall() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failed
}

func (s *oneFaultStore) counts() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int{}
	for k, v := range s.seen {
		out[k] = v
	}
	return out
}

func (s *oneFaultStore) hit(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen != nil {
		s.seen[name]++
	}
	if s.always != "" && name == s.always {
		return errOneStoreFault
	}
	if !s.armed || (s.only != "" && name != s.only) {
		return nil
	}
	s.calls++
	if s.calls == s.n {
		s.failed = name
		return errOneStoreFault
	}
	return nil
}

func (s *oneFaultStore) OpenJoinedAgents() ([]storage.JoinedAgent, error) {
	if err := s.hit("OpenJoinedAgents"); err != nil {
		return nil, err
	}
	return s.JoinedStore.OpenJoinedAgents()
}

func (s *oneFaultStore) JoinedAgentsOwedAPointer() ([]storage.JoinedAgent, error) {
	if err := s.hit("JoinedAgentsOwedAPointer"); err != nil {
		return nil, err
	}
	return s.JoinedStore.JoinedAgentsOwedAPointer()
}

func (s *oneFaultStore) GetSession(id string) (storage.Session, error) {
	if err := s.hit("GetSession"); err != nil {
		return storage.Session{}, err
	}
	return s.JoinedStore.GetSession(id)
}

func (s *oneFaultStore) SegmentsInRange(id string, sinceMs, untilMs int64) ([]transcribe.Segment, error) {
	if err := s.hit("SegmentsInRange"); err != nil {
		return nil, err
	}
	return s.JoinedStore.SegmentsInRange(id, sinceMs, untilMs)
}

func (s *oneFaultStore) UncheckedJoinedAgents() ([]storage.JoinedAgent, error) {
	if err := s.hit("UncheckedJoinedAgents"); err != nil {
		return nil, err
	}
	return s.JoinedStore.UncheckedJoinedAgents()
}

func (s *oneFaultStore) CheckJoinedAgent(id int64, sessionID string) error {
	if err := s.hit("CheckJoinedAgent"); err != nil {
		return err
	}
	return s.JoinedStore.CheckJoinedAgent(id, sessionID)
}

func (s *oneFaultStore) StoreJoinedAgentFlight(id int64, sessionID string, flight storage.PointerFlight) (bool, error) {
	if err := s.hit("StoreJoinedAgentFlight"); err != nil {
		return false, err
	}
	return s.JoinedStore.StoreJoinedAgentFlight(id, sessionID, flight)
}

func (s *oneFaultStore) LandJoinedAgentPointer(id int64, sessionID string, sinceMs, toMs int64) (bool, error) {
	if err := s.hit("LandJoinedAgentPointer"); err != nil {
		return false, err
	}
	return s.JoinedStore.LandJoinedAgentPointer(id, sessionID, sinceMs, toMs)
}

func (s *oneFaultStore) EndJoinedAgent(id int64, at time.Time, reason string, owed *storage.OwedPointer) error {
	if err := s.hit("EndJoinedAgent"); err != nil {
		return err
	}
	return s.JoinedStore.EndJoinedAgent(id, at, reason, owed)
}

func (s *oneFaultStore) BindJoinedAgent(id int64, sessionID string) (bool, error) {
	if err := s.hit("BindJoinedAgent"); err != nil {
		return false, err
	}
	return s.JoinedStore.BindJoinedAgent(id, sessionID)
}

func (s *oneFaultStore) ForgetOwedPointer(id int64) error {
	if err := s.hit("ForgetOwedPointer"); err != nil {
		return err
	}
	return s.JoinedStore.ForgetOwedPointer(id)
}

func (s *oneFaultStore) FirstSessionNotEndedBy(at time.Time, live string) (storage.Session, bool, error) {
	if err := s.hit("FirstSessionNotEndedBy"); err != nil {
		return storage.Session{}, false, err
	}
	return s.JoinedStore.FirstSessionNotEndedBy(at, live)
}

// namedAt is when Envoy stored the first pointer to sent's agent that names
// the line of session stored at ms, and false when none does.
func namedAt(t *testing.T, sent []sentPointer, session string, ms int64) (time.Time, bool) {
	t.Helper()
	for _, p := range sent {
		if p.field("session") == session && p.number(t, "since") < ms && ms <= p.number(t, "to_ms") {
			return p.at, true
		}
	}
	return time.Time{}, false
}

// stepSettled moves the clock d, a second at a time, and waits for the
// rounds each step's timers start.
func stepSettled(rig *joinRig, d time.Duration) {
	for ; d > 0; d -= time.Second {
		rig.clock.Advance(min(d, time.Second))
		rig.settled()
	}
}

// The places a store fault can fall while a line waits to be named.
const (
	atTheLinesOwnEvent    = "at the line's own event"
	atALaterLinesEvent    = "at a later line's event, while the line waits"
	atTheIntervalsEnd     = "at the interval's end"
	atAWaitingJoinsEvent  = "waiting join at the line's own event"
	storeFaultSearchLimit = 300 * time.Second
)

// lineAfterOneStoreFault builds scene, arms st to fail the nth store call
// from the scene's fault point on (of only, when only is not ""), and moves
// the clock until the line is named or 300 s have passed. It returns how long
// after its store the line was named, false when it never was, and the call
// that failed, "" when the scene made no nth call.
func lineAfterOneStoreFault(t *testing.T, scene, only string, n int) (wait time.Duration, named bool, failed string) {
	t.Helper()
	rig := newJoinRig(t, "")
	defer rig.roster.shutdown()
	rig.roster.cfg.Logf = func(string, ...any) {}
	st := &oneFaultStore{JoinedStore: rig.rounds}
	rig.useStore(st)
	var line int64
	var at time.Time
	switch scene {
	case atTheLinesOwnEvent, atAWaitingJoinsEvent:
		if scene == atTheLinesOwnEvent {
			rig.record("sess-1")
			rig.join("agent-1")
		} else {
			rig.join("agent-1")
			rig.record("sess-1")
		}
		stepSettled(rig, 5*time.Second)
		at = rig.clock.Now()
		line = rig.say("sess-1", "one")
		st.arm(only, n)
		rig.stored("sess-1")
	case atALaterLinesEvent, atTheIntervalsEnd:
		// A pointer starts the agent's interval, and the line stored a
		// second later waits for its end.
		rig.record("sess-1")
		rig.join("agent-1")
		rig.say("sess-1", "zero")
		rig.stored("sess-1")
		stepSettled(rig, time.Second)
		at = rig.clock.Now()
		line = rig.say("sess-1", "one")
		rig.stored("sess-1")
		if scene == atTheIntervalsEnd {
			stepSettled(rig, 55*time.Second)
			st.arm(only, n)
		} else {
			stepSettled(rig, 50*time.Second)
			rig.say("sess-1", "two")
			st.arm(only, n)
			rig.stored("sess-1")
		}
	default:
		t.Fatalf("no scene %q", scene)
	}
	for waited := time.Duration(0); waited < storeFaultSearchLimit; waited += time.Second {
		if _, ok := namedAt(t, rig.envoy.to("agent-1"), "sess-1", line); ok {
			break
		}
		stepSettled(rig, time.Second)
	}
	when, ok := namedAt(t, rig.envoy.to("agent-1"), "sess-1", line)
	return when.Sub(at), ok, st.failedCall()
}

// TestOneStoreFaultLeavesNoLineUnnamedPast90Seconds fails if one failed call
// of the unit's own store, with Envoy taking every send, leaves a stored line
// in no pointer 90 s after its store (R3). It fails each store call in turn,
// one per run, from each event that carries a line: the line's own, a later
// line's while the line waits for the interval's end, that end itself, and
// the line's own for a join that waited for the meeting. n = 0 is the
// control, with no fault: it names the line after 1 ms, or after 59 s when
// the line waits for the interval. It breaks if a failed meeting read reads
// as "no meeting" and arms nothing (the line waited 300 s and more), or if
// the retry of a store fault waits a whole new interval (1m50s and 1m59s).
func TestOneStoreFaultLeavesNoLineUnnamedPast90Seconds(t *testing.T) {
	runParallel(t)
	for _, scene := range []string{atTheLinesOwnEvent, atALaterLinesEvent, atTheIntervalsEnd, atAWaitingJoinsEvent} {
		t.Run(scene, func(t *testing.T) {
			faults := 0
			for n := 0; ; n++ {
				wait, named, failed := lineAfterOneStoreFault(t, scene, "", n)
				if n > 0 && failed == "" {
					t.Logf("n=%d: the scene made %d store calls in all", n, n-1)
					break
				}
				if n > 0 {
					faults++
				}
				if !named {
					t.Errorf("n=%d, %q failed: the line is in no pointer %s after its store", n, failed, storeFaultSearchLimit)
					continue
				}
				t.Logf("n=%d, %q failed: the line was named after %s", n, failed, wait)
				if wait > 90*time.Second {
					t.Errorf("n=%d, %q failed: the line was named after %s, past R3's 90 s", n, failed, wait)
				}
			}
			if faults == 0 {
				t.Fatal("control: no store call failed, so the test proves nothing")
			}
		})
	}
}

// lineNamedWithin90sAfterOneFailed fails one call of method at a time, at a
// later line's event while the line waits for the interval's end, and at that
// end itself: the places where one fault can hold a line longest. Each call
// of method there fails in its own run, and the line must be named within
// R3's 90 s of its store. A method the scenes do not call at a place is
// logged; one they call at neither fails the test, which would prove nothing.
func lineNamedWithin90sAfterOneFailed(t *testing.T, method string) {
	t.Helper()
	runParallel(t)
	faults := 0
	for _, scene := range []string{atALaterLinesEvent, atTheIntervalsEnd} {
		for n := 1; ; n++ {
			wait, named, failed := lineAfterOneStoreFault(t, scene, method, n)
			if failed == "" {
				t.Logf("%s: %d calls of %s", scene, n-1, method)
				break
			}
			faults++
			switch {
			case !named:
				t.Errorf("%s, call %d of %s failed: the line is in no pointer %s after its store", scene, n, method, storeFaultSearchLimit)
			case wait > 90*time.Second:
				t.Errorf("%s, call %d of %s failed: the line was named after %s, past R3's 90 s", scene, n, method, wait)
			default:
				t.Logf("%s, call %d of %s failed: the line was named after %s", scene, n, method, wait)
			}
		}
	}
	if faults == 0 {
		t.Fatalf("control: no call of %s failed in either scene, so the test proves nothing", method)
	}
}

func TestALineIsNamedWithin90sAfterOneFailedOpenJoinedAgents(t *testing.T) {
	lineNamedWithin90sAfterOneFailed(t, "OpenJoinedAgents")
}

func TestALineIsNamedWithin90sAfterOneFailedJoinedAgentsOwedAPointer(t *testing.T) {
	lineNamedWithin90sAfterOneFailed(t, "JoinedAgentsOwedAPointer")
}

func TestALineIsNamedWithin90sAfterOneFailedSegmentsInRange(t *testing.T) {
	lineNamedWithin90sAfterOneFailed(t, "SegmentsInRange")
}

func TestALineIsNamedWithin90sAfterOneFailedStoreJoinedAgentFlight(t *testing.T) {
	lineNamedWithin90sAfterOneFailed(t, "StoreJoinedAgentFlight")
}

func TestALineIsNamedWithin90sAfterOneFailedGetSession(t *testing.T) {
	lineNamedWithin90sAfterOneFailed(t, "GetSession")
}

// TestAStoreFaultIsCheckedAgainAfterTheRetryWait fails if the check a store
// fault cut short runs again any time but storeRetryWait after it began. The
// fault is the write of the flight at the interval's end, where the line has
// waited longest: the line is named storeRetryWait after that end, not one
// interval after it. Control: with no fault it is named at that end.
func TestAStoreFaultIsCheckedAgainAfterTheRetryWait(t *testing.T) {
	runParallel(t)
	const stamp = "15:04:05.000"
	for _, fault := range []bool{false, true} {
		rig := newJoinRig(t, "")
		rig.roster.cfg.Logf = func(string, ...any) {}
		st := &oneFaultStore{JoinedStore: rig.rounds}
		rig.useStore(st)
		rig.record("sess-1")
		rig.join("agent-1")
		rig.say("sess-1", "zero")
		rig.stored("sess-1")
		first := rig.envoy.to("agent-1")
		if len(first) != 1 {
			t.Fatalf("the first line gave %d pointers, want 1", len(first))
		}
		end := first[0].at.Add(time.Minute)
		rig.clock.Advance(time.Second)
		line := rig.say("sess-1", "one")
		rig.stored("sess-1")
		if fault {
			st.arm("StoreJoinedAgentFlight", 1)
		}
		// The clock stops at the interval's end and at the retry, so a round
		// reads the time its timer fell due.
		rig.clock.Advance(end.Sub(rig.clock.Now()))
		rig.settled()
		_, atEnd := namedAt(t, rig.envoy.to("agent-1"), "sess-1", line)
		rig.clock.Advance(storeRetryWait)
		rig.settled()
		named, ok := namedAt(t, rig.envoy.to("agent-1"), "sess-1", line)
		want := end
		if fault {
			want = end.Add(storeRetryWait)
			if st.failedCall() == "" || atEnd {
				t.Fatalf("control: the flight's write failed %v, named at the interval's end %v: the fault did not hold the line, so the test proves nothing", st.failedCall() != "", atEnd)
			}
		}
		if !ok || !named.Equal(want) {
			t.Errorf("fault %v: the line was named at %s (named %v), want %s, the interval's end plus %s", fault, named.Format(stamp), ok, want.Format(stamp), map[bool]time.Duration{false: 0, true: storeRetryWait}[fault])
		}
		rig.roster.shutdown()
	}
}

// TestAStoreThatKeepsFailingIsCheckedOnceEachRetryWait fails if a store that
// keeps failing costs more than one check of an agent in each
// storeRetryWait, or more store calls in a check than storeRetryWait's
// comment states, or if the check stops being made. With the flight's write
// failing, each check is a round, which reads the registry and sends nothing;
// with a read failing, a check reads the store alone. It counts the minute
// after the check at the line's own event, and logs its calls. Once the store
// answers again the line goes within storeRetryWait.
func TestAStoreThatKeepsFailingIsCheckedOnceEachRetryWait(t *testing.T) {
	runParallel(t)
	perMinute := int(time.Minute / storeRetryWait)
	for _, method := range []string{"StoreJoinedAgentFlight", "JoinedAgentsOwedAPointer", "OpenJoinedAgents", "GetSession", "SegmentsInRange"} {
		t.Run(method, func(t *testing.T) {
			rig := newJoinRig(t, "")
			rig.roster.cfg.Logf = func(string, ...any) {}
			st := &oneFaultStore{JoinedStore: rig.rounds}
			rig.useStore(st)
			rig.record("sess-1")
			rig.join("agent-1")
			stepSettled(rig, 5*time.Second)
			line := rig.say("sess-1", "one")
			st.keepFailing(method)
			rig.stored("sess-1")
			if st.counts()[method] == 0 {
				t.Fatalf("control: the check at the line's event never called %s, so the test proves nothing", method)
			}
			base, reads := st.counts(), rig.envoy.readCount()
			stepSettled(rig, time.Minute)
			lookups := rig.envoy.readCount() - reads
			calls := st.counts()
			total := 0
			for k, n := range calls {
				calls[k] = n - base[k]
				total += calls[k]
			}
			t.Logf("%s failing, the minute after the line's event: %d registry reads, %d sends, %d store calls %v", method, lookups, rig.envoy.tries("agent-1"), total, calls)
			if rig.envoy.tries("agent-1") != 0 {
				t.Errorf("%d sends while the store failed, want none", rig.envoy.tries("agent-1"))
			}
			if lookups > perMinute {
				t.Errorf("%d registry reads in a minute, want at most %d: one round each %s", lookups, perMinute, storeRetryWait)
			}
			if method == "StoreJoinedAgentFlight" && lookups != perMinute {
				t.Errorf("%d registry reads in a minute, want %d: one round each %s", lookups, perMinute, storeRetryWait)
			}
			if calls[method] < perMinute {
				t.Errorf("%s was called %d times in a minute, want at least %d: the check must go on each %s", method, calls[method], perMinute, storeRetryWait)
			}
			if total > storeCallsPerCheck*perMinute {
				t.Errorf("%d store calls in a minute, want at most %d: %d checks of at most %d", total, storeCallsPerCheck*perMinute, perMinute, storeCallsPerCheck)
			}
			st.keepFailing("")
			healed := rig.clock.Now()
			stepSettled(rig, storeRetryWait)
			named, ok := namedAt(t, rig.envoy.to("agent-1"), "sess-1", line)
			if !ok || named.Sub(healed) > storeRetryWait {
				t.Errorf("once the store answered, the line was named at %s (named %v), want within %s of %s", named.Format(time.TimeOnly), ok, storeRetryWait, healed.Format(time.TimeOnly))
			}
		})
	}
}

// storeCallsPerCheck is the most store calls storeRetryWait's comment states
// for one check of an agent with one join while one store call keeps
// failing: the flight's write failing costs most, as the check plans and
// reads the rows again before that write.
const storeCallsPerCheck = 28
