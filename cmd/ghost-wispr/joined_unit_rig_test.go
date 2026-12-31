package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// This file is the roster's real-unit rig: the unit's own manager, store,
// recorder, Envoy session and roster, wired by main's own functions in
// main's order, over an Envoy listener of its own (joinedHub) on HTTP.
// Nothing here is a fake of the roster's: a probe written on it reads what
// the unit would store and what Envoy would hold, so a disagreement between
// two of the unit's parts — the manager's meeting and the roster's, the
// store's row and the roster's memory — is in reach of a test. The roster's
// own rig (internal/voice) cannot reach one: it wires the whole view of the
// manager to a string the test sets.
//
// The rig injects the faults that need a real unit: a recording that cannot
// be saved or started (unitRecorder), a listener that refuses a send or
// reports a session gone, and a listener that answers a registry read or
// stores a pointer slowly (joinedHub.delays), which is how a probe asks what
// the unit's own bounds do to the 15 s the spec gives Envoy. Every call goes
// through the unit's real Envoy HTTP client (newEnvoyHTTP), so that client's
// own bound is part of what a probe measures. A probe that needs the unit's
// own recorder, whose end at silence can fail on a full or read-only disk,
// gives it audio.NewRecorder.
//
// Every step of the rig is bounded on the wall clock (rigStepBound): a step
// that hangs fails with its name and every goroutine's stack.

// hubSend is one send as it reached the listener over HTTP.
type hubSend struct {
	at       time.Time
	took     time.Duration
	to, key  string
	text     string
	accepted bool // the listener stored it and answered
	cut      bool // the caller gave up before the listener answered
	done     bool // the listener has answered, or the caller gave up
}

// field reads one labelled line of a pointer, "" when it has none.
func (s *hubSend) field(name string) string {
	for line := range strings.SplitSeq(s.text, "\n") {
		if v, ok := strings.CutPrefix(line, name+": "); ok {
			return v
		}
	}
	return ""
}

// num reads one labelled line of a pointer as a number, -1 when it has none.
func (s *hubSend) num(name string) int64 {
	n, err := strconv.ParseInt(s.field(name), 10, 64)
	if err != nil {
		return -1
	}
	return n
}

// joinedHub is Envoy's listener as the unit reaches it: it answers the
// registry for each agent, keeps every send, and can refuse a send, answer a
// registry read slowly or store a pointer slowly.
type joinedHub struct {
	mu        sync.Mutex
	registry  map[string]func(w http.ResponseWriter)
	sends     []hubSend
	reads     []time.Duration
	refuse    bool
	readWait  time.Duration
	storeWait time.Duration
	server    *httptest.Server
}

func newJoinedHub(t *testing.T) *joinedHub {
	t.Helper()
	h := &joinedHub{registry: map[string]func(http.ResponseWriter){}}
	h.server = httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(h.server.Close)
	return h
}

func (h *joinedHub) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if agent, ok := strings.CutPrefix(r.URL.Path, "/v1/registry/"); ok && r.Method == http.MethodGet {
		h.mu.Lock()
		answer, wait := h.registry[agent], h.readWait
		h.mu.Unlock()
		began := time.Now()
		hubWait(r, wait)
		h.mu.Lock()
		h.reads = append(h.reads, time.Since(began))
		h.mu.Unlock()
		if answer != nil {
			answer(w)
			return
		}
		_, _ = fmt.Fprintf(w, `{"session_id":%q,"state":"live","title":%q,"last_seen":%d}`, agent, "Title of "+agent, time.Now().UnixMilli())
		return
	}
	if r.URL.Path == "/v1/messages/send" {
		h.store(w, r)
		return
	}
	if r.Method == http.MethodDelete {
		_, _ = fmt.Fprint(w, `{}`)
		return
	}
	_, _ = fmt.Fprint(w, `{"delivery":{"stream_id":"stream-1","consumer_start":1}}`)
}

// store takes one send: it keeps it as it arrives, waits storeWait, and then
// answers, unless the caller gave up first or the listener refuses sends.
func (h *joinedHub) store(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	s := hubSend{at: time.Now()}
	s.to, _ = body["target_session"].(string)
	s.key, _ = body["idempotency_key"].(string)
	s.text, _ = body["message"].(string)
	h.mu.Lock()
	refuse, wait := h.refuse, h.storeWait
	at := len(h.sends)
	h.sends = append(h.sends, s)
	h.mu.Unlock()
	hubWait(r, wait)
	took, cut := time.Since(s.at), r.Context().Err() != nil
	h.mu.Lock()
	h.sends[at].took, h.sends[at].cut, h.sends[at].accepted, h.sends[at].done = took, cut, !refuse && !cut, true
	h.mu.Unlock()
	if cut {
		return
	}
	if refuse {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = fmt.Fprint(w, `{"error":"bus unavailable"}`)
		return
	}
	_, _ = fmt.Fprint(w, `{"event_id":"e","recipient_state":"live","state":"connected"}`)
}

// hubWait holds an answer for wait, or until the caller gives up.
func hubWait(r *http.Request, wait time.Duration) {
	if wait <= 0 {
		return
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-r.Context().Done():
	}
}

// refuses makes every send fail with 503 until it is turned off.
func (h *joinedHub) refuses(on bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.refuse = on
}

// delays makes the listener answer each registry read after read and each
// send after store. The spec gives Envoy 15 s to read the registry and store
// a pointer together, so a probe sets the two apart to ask what the unit's
// own bounds leave of that.
func (h *joinedHub) delays(read, store time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.readWait, h.storeWait = read, store
}

// answers makes the listener answer the registry for agent with f; nil puts
// back the plain answer that it is live.
func (h *joinedHub) answers(agent string, f func(w http.ResponseWriter)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.registry[agent] = f
}

// gone is the listener's own refusal for a session it reports gone
// (internal/envoy, api.go: 404 with no live session).
func (h *joinedHub) gone(agent string, lastSeen time.Time) {
	h.answers(agent, func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprintf(w, `{"error":%q,"state":"gone","last_seen":%d}`, "no live session "+agent, lastSeen.UnixMilli())
	})
}

// to are the sends to agent, in the order they reached the listener.
func (h *joinedHub) to(agent string) []hubSend {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []hubSend
	for i := range h.sends {
		if h.sends[i].to == agent {
			out = append(out, h.sends[i])
		}
	}
	return out
}

// longestRead is the longest registry read the listener answered.
func (h *joinedHub) longestRead() time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	var longest time.Duration
	for _, took := range h.reads {
		longest = max(longest, took)
	}
	return longest
}

// unitRecorder is the unit's recorder as a probe drives it: its end of a
// recording can be held where it is, and its start and its save can be
// refused, as a full or read-only card refuses them.
type unitRecorder struct {
	mu          sync.Mutex
	startFails  int
	saveFails   int
	entered     chan struct{}
	release     chan struct{}
	startedOnce bool
}

func (r *unitRecorder) StartSession(string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.startedOnce = true
	if r.startFails > 0 {
		r.startFails--
		return errors.New("open raw pcm file: no space left on device")
	}
	return nil
}

func (r *unitRecorder) StartTestSession(string) error { return nil }

func (r *unitRecorder) EndSession(string) (string, error) {
	r.mu.Lock()
	entered, release := r.entered, r.release
	r.entered, r.release = nil, nil
	fail := r.saveFails > 0
	if fail {
		r.saveFails--
	}
	r.mu.Unlock()
	if entered != nil {
		close(entered)
		<-release
	}
	if fail {
		return "", errors.New("the disk refused the recording")
	}
	return "", nil
}

func (r *unitRecorder) DiscardUnsaved() string            { return "" }
func (r *unitRecorder) HoldPreroll(time.Duration)         {}
func (r *unitRecorder) ReleasePreroll()                   {}
func (r *unitRecorder) SetLookback(time.Duration)         {}
func (r *unitRecorder) Pending() time.Duration            { return 0 }
func (r *unitRecorder) SinceClose() (time.Duration, bool) { return 0, false }

// refusesSaves refuses the next n saves of a recording, and refusesStarts the
// next n starts of one.
func (r *unitRecorder) refusesSaves(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.saveFails = n
}

func (r *unitRecorder) refusesStarts(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.startFails = n
}

// block holds the next end of a recording: entered is closed where it is
// held, and release lets it go.
func (r *unitRecorder) block() (entered, release chan struct{}) {
	entered, release = make(chan struct{}), make(chan struct{})
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entered, r.release = entered, release
	return entered, release
}

// savingRecorder is a unitRecorder that saves each recording as a file, so a
// meeting's end starts its refinement, which replaces the meeting's lines and
// their times.
type savingRecorder struct {
	*unitRecorder
	dir string
}

func (r *savingRecorder) EndSession(id string) (string, error) {
	if _, err := r.unitRecorder.EndSession(id); err != nil {
		return "", err
	}
	path := filepath.Join(r.dir, id+".mp3")
	return path, os.WriteFile(path, []byte("a fixture; no room audio"), 0o600)
}

// joinedUnit is the part of main a joined agent meets, wired by main's own
// functions in main's order.
type joinedUnit struct {
	store     *storage.SQLiteStore
	hub       *joinedHub
	recovered []string
	recovery  *stopRecovery
	manager   *session.Manager
	envoy     *envoyLifetime
	link      *voiceLink
	stopApp   func()
	seq       uint64
}

// rigStepBound is how long one step of the rig may take on the wall clock.
// A step takes milliseconds to a few seconds; the bound decides only how a
// hang is reported.
const rigStepBound = 60 * time.Second

// boundRigStep runs step under bound on the wall clock. A step that does not
// return cannot fail its test from the goroutine that hangs, and no other
// goroutine may call t.FailNow, so the watchdog panics with every
// goroutine's stack: that names the step and where the unit stopped, which
// go test's own timeout dump does not.
func boundRigStep(name string, bound time.Duration, step func()) {
	stop := time.AfterFunc(bound, func() {
		panic(fmt.Sprintf("the rig step %s did not return within %s on the wall clock; every goroutine:\n%s", name, bound, everyGoroutine()))
	})
	defer stop.Stop()
	step()
}

// everyGoroutine is the stack of every goroutine.
func everyGoroutine() []byte {
	for size := 1 << 16; ; size *= 2 {
		buf := make([]byte, size)
		if n := runtime.Stack(buf, true); n < size {
			return buf[:n]
		}
	}
}

// joinedUnitConfig is a unit a probe starts.
type joinedUnitConfig struct {
	// path is where its store keeps its file; "" is a new one. A second
	// unit over one path is the same unit started again.
	path string
	hub  *joinedHub
	// interval is the pointer round's; "" is the one the unit ships.
	interval string
	// minSegments is the count under which a meeting is discarded.
	minSegments int
	recorder    session.Recorder
	// silence is the quiet that ends a meeting; 0 is an hour, so no meeting
	// ends by itself unless the probe asks for it. It is a field of the unit
	// and not a variable of the package: probes run beside each other.
	silence time.Duration
}

// joinedUnitPath is where a unit of a probe keeps its store.
func joinedUnitPath(t *testing.T) string { return filepath.Join(t.TempDir(), "ghost-wispr.db") }

// startJoinedUnit starts a unit over cfg.hub, wired by main's own functions
// in main's order.
func startJoinedUnit(t *testing.T, cfg joinedUnitConfig) *joinedUnit {
	t.Helper()
	hub, recorder, path := cfg.hub, cfg.recorder, cfg.path
	if path == "" {
		path = joinedUnitPath(t)
	}
	interval, minSegments := cfg.interval, cfg.minSegments
	silence := cfg.silence
	if silence == 0 {
		silence = time.Hour
	}
	store, err := storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	natsURL, _ := localNATS(t)
	unit := config.Config{AudioDir: t.TempDir(), PublicURL: "https://unit.example.test"}
	unit.Voice.Enabled = true
	unit.Voice.EnvoyURL = hub.server.URL
	unit.Voice.JoinPointerInterval = interval
	u := &joinedUnit{store: store, hub: hub, link: &voiceLink{}}
	u.recovered = recoverStaleSessions(store, &unit)
	u.recovery = recoverAtStart(store)
	u.manager = session.NewManager(store, recorder, nil, nil, session.NewDetector(silence), minSegments)
	wireVoiceSessionHooks(u.manager, u.link)
	ctx, stopApp := newAppContext()
	u.stopApp = stopApp
	t.Cleanup(stopApp)
	out := audio.NewOutput(audio.OutputConfig{Open: noSpeaker})
	t.Cleanup(func() { _ = out.Close() })
	u.envoy = &envoyLifetime{ctx: ctx, url: unit.Voice.EnvoyURL, store: store, logger: discardLogger, deliver: u.link.Deliver,
		opener: envoyOpener{open: func(ctx context.Context, l *envoy.Listener, c *envoy.SessionConfig) (envoySession, error) {
			local := *c
			local.NATSURL = natsURL
			return envoy.OpenSession(ctx, l, &local)
		}}}
	t.Cleanup(func() { u.envoy.Stop(context.Background()) })
	agents := newUnitAgents(&unit, u.envoy, discardLogger)
	// main builds the roster before the lifetime first follows
	// voice.enabled, which is when the lifetime's open hooks must all be
	// added, and makes the voice's link carry each session end and delete
	// to it.
	joined := startJoinedAgents(u.manager, store, agents, &unit, u.envoy, nil, nil)
	u.link.setRoster(joined)
	followVoiceEnabled(u.link, u.envoy)(&unit)
	t.Cleanup(func() {
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = u.manager.StopBackground(stop)
	})
	if err := startVoice(&voiceDeps{
		output: out, link: u.link, recorder: store, notice: agents.notice, joined: joined,
		enabled: func() bool { return true }, session: u.manager.SettledSession,
		mark: u.manager.SessionMark, ofStart: u.manager.SessionOfStart,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(u.link.Close)
	waitForRig(t, "the unit's own Envoy session open", func() bool { return u.envoy.current() != nil })
	return u
}

// tell delivers text from agent to the unit, as its Envoy session does.
func (u *joinedUnit) tell(t *testing.T, agent, text string) {
	t.Helper()
	u.seq++
	var err error
	boundRigStep(text+" from "+agent, rigStepBound, func() {
		err = u.link.Deliver(context.Background(), &envoy.Message{
			EventID: fmt.Sprintf("evt-%s-%d", agent, u.seq), SourceSession: agent, Text: text, IssuedAt: time.Now(), StreamID: "stream-1", Seq: u.seq,
		})
	})
	if err != nil {
		t.Fatalf("%s from %s: %v", text, agent, err)
	}
}

// record starts a meeting and returns its id.
func (u *joinedUnit) record(t *testing.T) string {
	t.Helper()
	var id string
	var err error
	boundRigStep("the start of a meeting", rigStepBound, func() { id, err = u.manager.ManualStartSession(context.Background(), "") })
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// recordTest starts a test recorder session, whose words never leave the
// unit, as an armed capture does.
func (u *joinedUnit) recordTest(t *testing.T) string {
	t.Helper()
	u.manager.PauseCapture()
	if err := u.manager.ArmTestSessions(); err != nil {
		t.Fatal(err)
	}
	u.manager.ResumeCapture()
	id := u.record(t)
	u.manager.EndTestSessions()
	if is, err := u.store.TestSession(id); err != nil || !is {
		t.Fatalf("control: %s is a test session: %v, %v", id, is, err)
	}
	return id
}

// say stores one line in the meeting, as a final result from Deepgram does.
func (u *joinedUnit) say(t *testing.T, text string) {
	t.Helper()
	var err error
	boundRigStep("one line stored", rigStepBound, func() { err = u.manager.Message(speechFinal(t, text)) })
	if err != nil {
		t.Fatal(err)
	}
}

// end ends the meeting that records.
func (u *joinedUnit) end(t *testing.T) {
	t.Helper()
	var err error
	boundRigStep("the end of the meeting", rigStepBound, func() { err = u.manager.ForceEndSession(context.Background()) })
	if err != nil {
		t.Fatal(err)
	}
}

// endFails ends the meeting and fails the test unless the end fails, as it
// must while the recorder refuses to save a recording.
func (u *joinedUnit) endFails(t *testing.T) error {
	t.Helper()
	var err error
	boundRigStep("the end of the meeting that must fail", rigStepBound, func() { err = u.manager.ForceEndSession(context.Background()) })
	if err == nil {
		t.Fatal("the end of the meeting did not fail, so the switch injects nothing")
	}
	return err
}

// row is agent's open join; the zero row when it has none.
func (u *joinedUnit) row(t *testing.T, agent string) storage.JoinedAgent {
	t.Helper()
	open, err := u.store.OpenJoinedAgents()
	if err != nil {
		t.Fatal(err)
	}
	for i := range open {
		if open[i].Agent == agent {
			return open[i]
		}
	}
	return storage.JoinedAgent{}
}

// listed is agent's row in the page of meeting id; the zero row when the page
// does not list it.
func (u *joinedUnit) listed(t *testing.T, id, agent string) storage.JoinedAgent {
	t.Helper()
	rows, err := u.store.JoinedAgentsOf(id)
	if err != nil {
		t.Fatal(err)
	}
	for i := range rows {
		if rows[i].Agent == agent {
			return rows[i]
		}
	}
	return storage.JoinedAgent{}
}

// waitSends waits until the listener has finished n sends to agent, and
// gives back every send to it.
func (u *joinedUnit) waitSends(t *testing.T, agent string, n int) []hubSend {
	t.Helper()
	waitForRig(t, fmt.Sprintf("%d sends to %s answered", n, agent), func() bool {
		finished := 0
		for _, s := range u.hub.to(agent) {
			if s.done {
				finished++
			}
		}
		return finished >= n
	})
	return u.hub.to(agent)
}

// waitForRig waits for done up to the rig's bound, and fails with what and
// every goroutine's stack when it does not happen: the unit runs its rounds,
// its end hooks, its refinements and its Envoy session on goroutines of its
// own, and which of them stopped is the question a probe that waits for
// nothing asks. The package's waitUntil fails by name alone.
func waitForRig(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(rigStepBound)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen within %s; every goroutine:\n%s", what, rigStepBound, everyGoroutine())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// stop is main's stop, in main's order, over the steps a joined agent meets,
// under the rig's own bound.
func (u *joinedUnit) stop() {
	steps := shutdownSteps{
		closeVoice: u.link.Close, stopCapture: func() {}, stopApp: u.stopApp,
		stopStartPublishes: u.manager.StopSessionStartPublishes,
		joinMicLoops:       func() bool { return true }, lightOff: func() {},
		stopServing:   func(context.Context) {},
		stopStoreWork: func(ctx context.Context) { u.recovery.stop(ctx, u.manager, lifecyclePublishWait) },
		stopDevices:   func(ctx context.Context, _ bool) { u.envoy.Stop(ctx) },
		closeStore:    func(ctx context.Context) { closeStore(ctx, u.store) },
	}
	boundRigStep("main's stop", rigStepBound, func() { steps.run(shutdownWait) })
}

// TestTheUnitRigInjectsEveryFaultItOffers fails if a fault the rig offers
// does not reach the unit: a probe's all-clear is worth no more than the
// switch that was supposed to break it. Each case turns one switch on and
// reads what the unit did, so a switch that stopped working is seen here
// rather than in a probe that passes for the wrong reason.
func TestTheUnitRigInjectsEveryFaultItOffers(t *testing.T) {
	runParallel(t)
	t.Run("the recorder refuses to save a recording", func(t *testing.T) {
		recorder := &unitRecorder{}
		u := startJoinedUnit(t, joinedUnitConfig{hub: newJoinedHub(t), interval: "1s", recorder: recorder})
		id := u.record(t)
		u.say(t, "the bridge holds")
		recorder.refusesSaves(1)
		t.Logf("the end that could not save the recording: %v", u.endFails(t))
		if active, _ := u.manager.ActiveSession(); active != id {
			t.Errorf("after the end that failed the current meeting is %q, want %s still", active, id)
		}
	})

	t.Run("the recorder refuses to start a recording", func(t *testing.T) {
		recorder := &unitRecorder{}
		recorder.refusesStarts(1)
		u := startJoinedUnit(t, joinedUnitConfig{hub: newJoinedHub(t), interval: "1s", recorder: recorder})
		if _, err := u.manager.ManualStartSession(context.Background(), ""); err == nil {
			t.Fatal("the start of the meeting did not fail, so the switch injects nothing")
		}
		if id := u.record(t); id == "" {
			t.Error("the start after it refused one did not start a meeting")
		}
	})

	t.Run("the recorder holds an end where it is", func(t *testing.T) {
		recorder := &unitRecorder{}
		u := startJoinedUnit(t, joinedUnitConfig{hub: newJoinedHub(t), interval: "1s", recorder: recorder})
		id := u.record(t)
		u.say(t, "the hinge is cut")
		entered, release := recorder.block()
		ended := make(chan error, 1)
		go func() { ended <- u.manager.ForceEndSession(context.Background()) }()
		boundRigStep("the end held in the recorder", rigStepBound, func() {
			select {
			case <-entered:
			case err := <-ended:
				t.Errorf("the end ran through without being held: %v", err)
			case <-time.After(testWait):
				t.Error("the end never reached the recorder")
			}
		})
		if s, err := u.store.GetSession(id); err != nil || s.EndedAt != nil {
			t.Errorf("while the end is held the meeting is already ended (%v, %v)", s.EndedAt, err)
		}
		close(release)
		boundRigStep("the end that was let go", rigStepBound, func() {
			if err := <-ended; err != nil {
				t.Errorf("the end that was let go: %v", err)
			}
		})
	})

	t.Run("the listener refuses a send", func(t *testing.T) {
		hub := newJoinedHub(t)
		u := startJoinedUnit(t, joinedUnitConfig{hub: hub, interval: "1s", recorder: &unitRecorder{}})
		u.record(t)
		hub.refuses(true)
		u.tell(t, "agent-1", "JOIN")
		u.say(t, "the door is open")
		sends := u.waitSends(t, "agent-1", 1)
		if sends[0].accepted {
			t.Error("the listener stored a send it was told to refuse")
		}
		hub.refuses(false)
		waitForRig(t, "a send the listener stores", func() bool {
			stored := u.hub.to("agent-1")
			return stored[len(stored)-1].accepted
		})
	})

	t.Run("the listener reports a session gone", func(t *testing.T) {
		hub := newJoinedHub(t)
		u := startJoinedUnit(t, joinedUnitConfig{hub: hub, interval: "1s", recorder: &unitRecorder{}})
		id := u.record(t)
		u.tell(t, "agent-1", "JOIN")
		u.say(t, "the keep is quiet")
		u.waitSends(t, "agent-1", 1)
		hub.gone("agent-1", time.Now().Add(-3*time.Hour))
		// No timer runs rounds: the next line's store is the event of the
		// round whose registry read finds the agent gone.
		u.say(t, "the keep is still quiet")
		waitForRig(t, "the join of the agent that is gone ended", func() bool { return u.row(t, "agent-1").Agent == "" })
		if r := u.listed(t, id, "agent-1"); r.LeaveReason != storage.LeaveSessionGone {
			t.Errorf("the join ended with %q, want %q", r.LeaveReason, storage.LeaveSessionGone)
		}
		hub.answers("agent-1", nil)
		u.tell(t, "agent-1", "JOIN")
		if r := u.row(t, "agent-1"); r.Agent == "" {
			t.Error("the agent the listener reports live again has no open join")
		}
	})

	t.Run("the listener answers a registry read and stores a pointer slowly", func(t *testing.T) {
		const read, store = 300 * time.Millisecond, 400 * time.Millisecond
		hub := newJoinedHub(t)
		u := startJoinedUnit(t, joinedUnitConfig{hub: hub, interval: "1s", recorder: &unitRecorder{}})
		u.record(t)
		u.tell(t, "agent-1", "JOIN")
		hub.delays(read, store)
		u.say(t, "the moat is dry")
		sends := u.waitSends(t, "agent-1", 1)
		if sends[0].took < store {
			t.Errorf("the listener answered the send in %s, want it held for %s", sends[0].took.Round(time.Millisecond), store)
		}
		if !sends[0].accepted {
			t.Errorf("the unit gave up on a send the listener held for %s, within the %s the spec gives Envoy", store, 15*time.Second)
		}
		waitForRig(t, "a registry read the listener held", func() bool { return hub.longestRead() >= read })
	})

	t.Run("the unit's own recorder keeps a recording, and the silence ends the meeting", func(t *testing.T) {
		rec := audio.NewRecorder(filepath.Join(t.TempDir(), "audio"))
		u := startJoinedUnit(t, joinedUnitConfig{hub: newJoinedHub(t), interval: "1s", recorder: rec, silence: 2 * time.Second})
		u.say(t, "the gate is shut")
		id, _ := u.manager.ActiveSession()
		if _, err := rec.Writer(io.Discard).Write(make([]byte, 32000)); err != nil {
			t.Fatal(err)
		}
		u.tell(t, "agent-1", "JOIN")
		u.say(t, "the lamp is lit")
		if err := u.manager.UtteranceEnd(nil); err != nil {
			t.Fatal(err)
		}
		waitForRig(t, "the silence ended the meeting", func() bool { active, _ := u.manager.ActiveSession(); return active == "" })
		waitForRig(t, "the last pointer of the meeting", func() bool {
			sends := u.hub.to("agent-1")
			return len(sends) > 0 && sends[len(sends)-1].done && sends[len(sends)-1].field("ended") == "true"
		})
		s, err := u.store.GetSession(id)
		if err != nil || s.EndedAt == nil {
			t.Fatalf("the meeting the silence ended: %+v, %v", s, err)
		}
		if s.AudioPath == "" {
			t.Errorf("the meeting %s ended with no recording kept", id)
		}
	})

	t.Run("the recorder saves a recording, so the end refines the meeting", func(t *testing.T) {
		hub := newJoinedHub(t)
		u := startJoinedUnit(t, joinedUnitConfig{hub: hub, interval: "1s", recorder: &savingRecorder{&unitRecorder{}, t.TempDir()}})
		u.manager.SetBatchTranscriber(&transcriptions{})
		u.tell(t, "agent-1", "JOIN")
		test := u.recordTest(t)
		u.say(t, "a word for the test")
		u.end(t)
		id := u.record(t)
		u.say(t, "the tower stands")
		u.end(t)
		waitForRig(t, "the refinement of the meeting ran", func() bool {
			s, err := u.store.GetSession(id)
			return err == nil && s.RefinementStatus == storage.RefinementCompleted
		})
		// The line's store is an event of its own, so a live pointer may go
		// before the end, and the last pointer then names what is left: the
		// meeting's pointers name its 1 line once between them, the last
		// one ending it, whatever the refinement did to the line after.
		waitForRig(t, "the last pointer of the meeting", func() bool {
			sends := u.hub.to("agent-1")
			return len(sends) > 0 && sends[len(sends)-1].done && sends[len(sends)-1].field("ended") == "true"
		})
		named := 0
		var ofMeeting []string
		for _, s := range u.hub.to("agent-1") {
			if s.field("session") == id {
				named += int(s.num("lines"))
				ofMeeting = append(ofMeeting, s.text)
			}
		}
		if last := u.hub.to("agent-1"); last[len(last)-1].field("session") != id || named != 1 {
			t.Errorf("the pointers of %s name %d lines between them, and the last ends %s; want 1 line, and the last to end %s:\n%s", id, named, last[len(last)-1].field("session"), id, strings.Join(ofMeeting, "\n---\n"))
		}
		for _, s := range u.hub.to("agent-1") {
			if s.field("session") == test {
				t.Errorf("a pointer of the test session %s went to the agent:\n%s", test, s.text)
			}
		}
		if r := u.listed(t, id, "agent-1"); r.LeaveReason != storage.LeaveMeetingEnded {
			t.Errorf("the join of the ended meeting is %+v", r)
		}
		u.stop()
	})
}
