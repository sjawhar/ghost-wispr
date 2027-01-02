package envoynative

import (
	"context"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/envoy/cipherclient"
	"github.com/sjawhar/envoy/listenerwire/native"
	"github.com/sjawhar/envoy/nativeclient"

	"github.com/sjawhar/ghost-wispr/internal/envoy"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// rig runs a Follower against a fake broker, a fake read service and a fake
// legacy transport, with the unit's SQLite store in a file that outlives a
// restart.
type rig struct {
	t      *testing.T
	broker *fakeBroker
	svc    *readService
	legacy *fakeLegacy
	dbPath string
	fails  int

	store  *failingStore
	client *cipherclient.Client
	stop   func(context.Context)

	mu         sync.Mutex
	delivered  []string
	transports []Transport
}

func newRig(t *testing.T) *rig {
	svc := newReadService(t)
	return &rig{t: t, broker: newFakeBroker(t), svc: svc, legacy: &fakeLegacy{svc: svc}, dbPath: filepath.Join(t.TempDir(), "ghost-wispr.db")}
}

// start opens the store and starts a follower, as the unit does at its start.
func (r *rig) start() {
	r.t.Helper()
	db, err := storage.NewSQLiteStore(r.dbPath)
	if err != nil {
		r.t.Fatal(err)
	}
	r.store = &failingStore{SQLiteStore: db, fails: r.fails}
	r.client = r.broker.client(r.t)
	f, err := New(Config{
		Session: testSession, Client: r.client, Server: "nats://native.example.test:4222", Store: r.store,
		Deliver: r.deliver, Legacy: r.legacy.start, Running: r.running,
		Presence: native.Presence{Title: "Ghost Wispr", Dir: "ghost-wispr", Host: "ghost-wispr", MachineID: "ghost-wispr", Plugin: "ghost-wispr", PluginVersion: "test", Capabilities: []string{"steer"}},
		Log:      slog.New(slog.NewTextHandler(testWriter{r.t}, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Dial:     r.svc.dial,
		Times: nativeclient.Times{
			Repeat: 100 * time.Millisecond, RepeatList: 100 * time.Millisecond, RepeatMost: 500 * time.Millisecond, PauseLeast: 20 * time.Millisecond,
			PutOff: 100 * time.Millisecond, Redial: 50 * time.Millisecond, End: 2 * time.Second, Farewell: time.Second,
		},
		AskEvery: 100 * time.Millisecond,
	})
	if err != nil {
		r.t.Fatal(err)
	}
	r.stop = f.Start(context.Background())
	r.t.Cleanup(r.close)
}

// close stops the follower as the unit does at its exit, and closes the
// store.
func (r *rig) close() {
	if r.stop == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r.stop(ctx)
	r.stop = nil
	_ = r.store.Close()
}

// restart is the unit's restart: a new store handle on the same file and a
// new follower, against the same broker and read service.
func (r *rig) restart() {
	r.t.Helper()
	r.close()
	r.start()
}

func (r *rig) deliver(_ context.Context, m *envoy.Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.delivered = append(r.delivered, m.Text)
	return nil
}

func (r *rig) running(t Transport) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.transports = append(r.transports, t)
}

func (r *rig) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.delivered)
}

func (r *rig) ran() []Transport {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(r.transports), func(t Transport) bool { return t == NoTransport })
}

func (r *rig) runs() Transport {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.transports) == 0 {
		return NoTransport
	}
	return r.transports[len(r.transports)-1]
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(string(p))
	return len(p), nil
}

// TestEveryTradeOfTheFollowerNamesBothPaths is case (b): each token the
// follower asks for names envoy_paths "legacy native" and envoy_member=true, the
// first and each later one, and declines a launcher credential, for the
// session the unit stores. Control: a follower whose client names no paths
// fails it (see the report's mutant run).
func TestEveryTradeOfTheFollowerNamesBothPaths(t *testing.T) {
	r := newRig(t)
	r.broker.names(PathLegacy, "")
	r.start()
	waitFor(t, 5*time.Second, "the legacy session's start", func() bool { _, _, running := r.legacy.state(); return running })
	r.legacy.disconnects()
	waitFor(t, 5*time.Second, "a second trade after the legacy connection ended", func() bool { return len(r.broker.trades()) >= 2 })
	for i, form := range r.broker.trades() {
		if got := form.Get("envoy_paths"); got != "legacy native" {
			t.Errorf("trade %d names envoy_paths %q, want %q", i+1, got, "legacy native")
		}
		if got := form.Get("envoy_member"); got != "true" {
			t.Errorf("trade %d names envoy_member %q, want true", i+1, got)
		}
		if got := form.Get("session"); got != testSession {
			t.Errorf("trade %d is for the session %q, want %q", i+1, got, testSession)
		}
	}
}

// TestALegacyPathRunsTheLegacySession is case (c): a token that names the
// legacy path, or neither a path nor a problem (an older broker), runs the
// legacy session and dials no native server. Control: a follower that takes
// legacy for native fails it (mutant run).
func TestALegacyPathRunsTheLegacySession(t *testing.T) {
	for _, path := range []string{PathLegacy, ""} {
		t.Run("path="+path, func(t *testing.T) {
			r := newRig(t)
			r.broker.names(path, "")
			r.start()
			waitFor(t, 5*time.Second, "the legacy session's start", func() bool { _, _, running := r.legacy.state(); return running })
			time.Sleep(500 * time.Millisecond)
			if n := r.svc.dials(); n != 0 {
				t.Errorf("%d native dials with the path %q, want none", n, path)
			}
			if got := r.ran(); !slices.Equal(got, []Transport{LegacyTransport}) {
				t.Errorf("the transports that ran are %q, want the legacy one alone", got)
			}
		})
	}
}

// TestANativeMessageIsDeliveredAndHandledOnlyOnceRecorded is case (d): on the
// native path no legacy session starts (no registration at the listener), a
// message the read service gives reaches Deliver, and its receipt, which
// follows the answer Handled, comes only once the unit's record holds the
// message. Control: TestAMessageWhoseRecordFailsComesAgain, and a host that
// answers before it records fails this one (mutant run).
func TestANativeMessageIsDeliveredAndHandledOnlyOnceRecorded(t *testing.T) {
	r := newRig(t)
	r.broker.names(PathNative, "")
	c := r.svc.stores("hello")
	var early []string
	var mu sync.Mutex
	r.svc.onReceipt = func(q native.SessionReceiptRequest) {
		if at := q.Places[testSession]; at.Seq >= c.Seq {
			if answer, ok, err := r.store.EnvoyNativeAnswer(kindMessage, c.MessageID, 0); err != nil || !ok || answer != answerHandled {
				mu.Lock()
				early = append(early, answer)
				mu.Unlock()
			}
		}
	}
	r.start()
	waitFor(t, 10*time.Second, "the message's delivery", func() bool { return len(r.got()) == 1 })
	waitFor(t, 10*time.Second, "the message's receipt", func() bool { return r.svc.receiptsFor(c.Seq) > 0 })
	if got := r.got(); !slices.Equal(got, []string{"hello"}) {
		t.Errorf("Deliver got %q, want [hello]", got)
	}
	mu.Lock()
	if len(early) > 0 {
		t.Errorf("a receipt for the message came while the record held %q, not handled", early)
	}
	mu.Unlock()
	if starts, _, _ := r.legacy.state(); starts != 0 {
		t.Errorf("the legacy session started %d times on the native path, want never", starts)
	}
	live := r.svc.stores("again live")
	waitFor(t, 10*time.Second, "the live message's delivery", func() bool { return len(r.got()) == 2 })
	waitFor(t, 10*time.Second, "the live message's receipt", func() bool { return r.svc.receiptsFor(live.Seq) > 0 })
}

// TestAMessageWhoseRecordFailsComesAgain is case (d)'s control: a record that
// does not write answers NotNow, so no receipt names the message, and it comes
// again and is delivered again, and then recorded and answered.
func TestAMessageWhoseRecordFailsComesAgain(t *testing.T) {
	r := newRig(t)
	r.broker.names(PathNative, "")
	r.fails = 1
	c := r.svc.stores("hello")
	r.start()
	waitFor(t, 10*time.Second, "the message's second delivery", func() bool { return len(r.got()) >= 2 })
	waitFor(t, 10*time.Second, "the message's receipt", func() bool { return r.svc.receiptsFor(c.Seq) > 0 })
	if got := r.got(); !slices.Equal(got, []string{"hello", "hello"}) {
		t.Errorf("Deliver got %q, want the message twice: once before the failed record, once after", got)
	}
	if answer, ok, err := r.store.EnvoyNativeAnswer(kindMessage, c.MessageID, 0); err != nil || !ok || answer != answerHandled {
		t.Errorf("the record holds %q (%v, %v), want handled", answer, ok, err)
	}
}

// TestAMessageGivenAgainAfterARestartIsNotDeliveredTwice is case (e): the read
// service forgets the receipt, so the message comes again to the session of
// the unit's next start; the record answers it, and Deliver gets it once.
// Control: a host that does not read its record fails it (mutant run).
func TestAMessageGivenAgainAfterARestartIsNotDeliveredTwice(t *testing.T) {
	r := newRig(t)
	r.broker.names(PathNative, "")
	r.svc.forgets = true
	c := r.svc.stores("hello")
	r.start()
	waitFor(t, 10*time.Second, "the message's delivery", func() bool { return len(r.got()) == 1 })
	waitFor(t, 10*time.Second, "the first receipt", func() bool { return r.svc.receiptsFor(c.Seq) >= 1 })
	r.close()
	before := r.svc.receiptsFor(c.Seq)
	r.start()
	waitFor(t, 10*time.Second, "the second session's receipt of the message", func() bool { return r.svc.receiptsFor(c.Seq) > before })
	if got := r.got(); !slices.Equal(got, []string{"hello"}) {
		t.Errorf("Deliver got %q across the restart, want the message once", got)
	}
}

// TestAMoveToNativeStopsTheLegacySessionFirst is case (f): the legacy session
// runs; the hub ends its connection, the next token names the native path, the
// legacy session stops, and only then the native one dials; the legacy one
// does not start again. Control: a follower that starts native without
// stopping legacy fails it (mutant run).
func TestAMoveToNativeStopsTheLegacySessionFirst(t *testing.T) {
	r := newRig(t)
	r.broker.names(PathLegacy, "")
	r.start()
	waitFor(t, 5*time.Second, "the legacy session's start", func() bool { _, _, running := r.legacy.state(); return running })
	r.broker.names(PathNative, "")
	r.legacy.disconnects()
	waitFor(t, 10*time.Second, "the native session's dial", func() bool { return r.svc.dials() > 0 })
	waitFor(t, 5*time.Second, "the native transport", func() bool { return r.runs() == NativeTransport })
	time.Sleep(300 * time.Millisecond)
	starts, stops, running := r.legacy.state()
	if starts != 1 || stops != 1 || running {
		t.Errorf("the legacy session started %d times, stopped %d times, runs %v; want one start, one stop, not running", starts, stops, running)
	}
	if seen := r.svc.seen(); len(seen) < 3 || !slices.Equal(seen[:3], []string{"legacy start", "legacy stop", "native dial"}) {
		t.Errorf("the events are %q, want the legacy start, its stop, then the native dial", seen)
	}
	if got := r.ran(); !slices.Equal(got, []Transport{LegacyTransport, NativeTransport}) {
		t.Errorf("the transports that ran are %q, want legacy then native", got)
	}
}

// TestTryAgainWithNoPathKeepsWhatRuns is case (g): a token with the problem
// try_again and no path changes no transport, whichever runs; before any
// transport runs it starts the legacy one, so the unit is never deaf.
// Control: a follower that runs legacy on such a token fails the native
// subtest (mutant run).
func TestTryAgainWithNoPathKeepsWhatRuns(t *testing.T) {
	t.Run("native", func(t *testing.T) {
		r := newRig(t)
		r.broker.names(PathNative, "")
		r.start()
		waitFor(t, 10*time.Second, "the native transport", func() bool { return r.runs() == NativeTransport })
		before := len(r.broker.trades())
		r.broker.names("", "try_again")
		r.client.Wake()
		waitFor(t, 5*time.Second, "a trade that answers try_again", func() bool { return len(r.broker.trades()) > before })
		time.Sleep(500 * time.Millisecond)
		if starts, _, _ := r.legacy.state(); starts != 0 {
			t.Errorf("the legacy session started %d times after try_again, want never", starts)
		}
		if got := r.ran(); !slices.Equal(got, []Transport{NativeTransport}) {
			t.Errorf("the transports that ran are %q, want the native one alone", got)
		}
	})
	t.Run("legacy", func(t *testing.T) {
		r := newRig(t)
		r.broker.names(PathLegacy, "")
		r.start()
		waitFor(t, 5*time.Second, "the legacy session's start", func() bool { _, _, running := r.legacy.state(); return running })
		before := len(r.broker.trades())
		r.broker.names("", "try_again")
		r.client.Wake()
		waitFor(t, 5*time.Second, "a trade that answers try_again", func() bool { return len(r.broker.trades()) > before })
		time.Sleep(500 * time.Millisecond)
		if starts, stops, _ := r.legacy.state(); starts != 1 || stops != 0 || r.svc.dials() != 0 {
			t.Errorf("after try_again the legacy session started %d times and stopped %d times, with %d native dials; want it kept", starts, stops, r.svc.dials())
		}
	})
	t.Run("nothing runs yet", func(t *testing.T) {
		r := newRig(t)
		r.broker.names("", "try_again")
		r.start()
		waitFor(t, 5*time.Second, "the legacy session's start", func() bool { _, _, running := r.legacy.state(); return running })
		if n := r.svc.dials(); n != 0 {
			t.Errorf("%d native dials with no path, want none", n)
		}
	})
}

// TestASavesNewsSurvivesARestart is case (h): the list the session's Save
// stores is in the store after a restart, on a new handle of the same file,
// and comes back in Config.Mail: the next session's first list call names it
// as its base. Control: a host whose Save writes nothing fails it (mutant
// run).
func TestASavesNewsSurvivesARestart(t *testing.T) {
	r := newRig(t)
	r.broker.names(PathNative, "")
	r.start()
	var stored *nativeclient.SavedList
	waitFor(t, 10*time.Second, "a stored list", func() bool {
		text, _, ok, err := r.store.EnvoyNativeMail(testSession)
		if err != nil || !ok {
			return false
		}
		record, err := decode(text)
		if err != nil || record.mail.List == nil {
			return false
		}
		stored = record.mail.List
		return true
	})
	calls := len(r.svc.listCalls())
	r.restart()
	text, confirmed, ok, err := r.store.EnvoyNativeMail(testSession)
	if err != nil || !ok {
		t.Fatalf("after the restart the store holds no mail record (%v, %v)", ok, err)
	}
	record, err := decode(text)
	if err != nil {
		t.Fatal(err)
	}
	if record.mail.List == nil || record.mail.List.At != stored.At {
		t.Fatalf("after the restart the record's list is %+v, want %+v", record.mail.List, stored)
	}
	if confirmed.IsZero() {
		t.Error("the record's confirmed list time is zero")
	}
	waitFor(t, 10*time.Second, "the next session's list call", func() bool { return len(r.svc.listCalls()) > calls })
	first := r.svc.listCalls()[calls]
	want := native.SessionListBase{LogID: stored.At.LogID, ListSeq: stored.At.ListSeq, Write: stored.At.Write}
	if first.Base == nil || *first.Base != want {
		t.Errorf("the next session's first list call names the base %+v, want the stored list %+v", first.Base, want)
	}
}
