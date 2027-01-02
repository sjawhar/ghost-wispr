package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"
	interfaces "github.com/deepgram/deepgram-go-sdk/v3/pkg/client/interfaces"
	"github.com/dvonthenen/websocket"

	"github.com/sjawhar/ghost-wispr/internal/server"
	"github.com/sjawhar/ghost-wispr/internal/sqlitetest"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// flakyDeepgram is the #65 round 3 review's peer: it answers the first
// websocket handshake with HTTP 503 and accepts the next, counting the audio
// frames it reads.
func flakyDeepgram(t *testing.T) (host string, handshakes, frames *atomic.Int64) {
	t.Helper()
	handshakes, frames = &atomic.Int64{}, &atomic.Int64{}
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handshakes.Add(1) == 1 {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		for {
			kind, _, err := c.ReadMessage()
			if err != nil {
				return
			}
			if kind == websocket.BinaryMessage {
				frames.Add(1)
			}
		}
	}))
	t.Cleanup(srv.Close)
	return "ws://" + srv.Listener.Addr().String(), handshakes, frames
}

// TestLiveTranscriptionConnectsAfATransientFirstDialFailure fails if one
// failed first dial to Deepgram turns live transcription off, as it did when
// the app dialled once: sessions start only from live transcripts, so the unit
// then saved nothing until a restart. Audio written meanwhile must reach the
// socket, and the status warning must go once it connects.
func TestLiveTranscriptionConnectsAfterATransientFirstDialFailure(t *testing.T) {
	runParallel(t)
	host, handshakes, frames := flakyDeepgram(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	warnings := newWarningsRegistry()
	rc := newLiveTranscription(ctx, fixedKey("test-key"),
		&interfaces.ClientOptions{Host: host, EnableKeepAlive: true},
		constOpts(&interfaces.LiveTranscriptionOptions{Model: "nova-3", Language: "en-US", Encoding: "linear16", SampleRate: 16000, Channels: 1}),
		transcribe.ResilientConfig{BufferSize: 1 << 16, InitialReconnectDelay: 200 * time.Millisecond, MaxReconnectBackoff: 200 * time.Millisecond},
		transcriptCallback{}, warnings, nil, log.Printf)
	t.Cleanup(func() { _ = rc.Close() })
	if rc.IsConnected() {
		t.Fatal("live transcription says connected after its first dial got HTTP 503")
	}
	if got := warnings.List(); !slices.ContainsFunc(got, func(w string) bool { return strings.Contains(w, "Deepgram is not connected") }) {
		t.Fatalf("warnings after a failed first dial = %q, want one saying Deepgram is not connected", got)
	}
	if _, err := rc.Write(make([]byte, 8000)); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && (!rc.IsConnected() || frames.Load() == 0) {
		time.Sleep(10 * time.Millisecond)
	}
	if !rc.IsConnected() || frames.Load() == 0 {
		t.Fatalf("after one HTTP 503: connected=%t, handshakes=%d, audio frames at the peer=%d; want it connected and the audio sent", rc.IsConnected(), handshakes.Load(), frames.Load())
	}
	waitForHardware(t, "the Deepgram warning to clear", func() bool { return len(warnings.List()) == 0 })
}

// switchableDeepgram is a Deepgram live endpoint whose answer the test sets:
// accept and read, accept and close at once, or refuse with HTTP 503. It
// keeps the query of every handshake it is asked.
type switchableDeepgram struct {
	mode    atomic.Int32
	gate    atomic.Pointer[chan struct{}] // when set, each handshake waits for it to close
	mu      sync.Mutex
	conns   []*websocket.Conn
	queries []url.Values
}

const (
	peerAccepts int32 = iota
	peerDropsAtOnce
)

func startSwitchableDeepgram(t *testing.T) (*switchableDeepgram, string) {
	t.Helper()
	peer := &switchableDeepgram{}
	upgrader := websocket.Upgrader{}
	closing := make(chan struct{}) // closes before the server does: a held handshake ends at once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer.mu.Lock()
		peer.queries = append(peer.queries, r.URL.Query())
		peer.mu.Unlock()
		if gate := peer.gate.Load(); gate != nil {
			select {
			case <-*gate:
			case <-r.Context().Done():
				return
			case <-closing:
				return
			}
		}
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		if peer.mode.Load() == peerDropsAtOnce {
			_ = c.Close()
			return
		}
		peer.mu.Lock()
		peer.conns = append(peer.conns, c)
		peer.mu.Unlock()
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(closing) })
	return peer, "ws://" + srv.Listener.Addr().String()
}

// holdHandshakesUntil has every handshake wait until gate closes.
func (p *switchableDeepgram) holdHandshakesUntil(gate chan struct{}) {
	p.gate.Store(&gate)
}

// dropAll closes every connection the peer holds.
func (p *switchableDeepgram) dropAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		_ = c.Close()
	}
	p.conns = nil
}

// held is how many connections the peer holds.
func (p *switchableDeepgram) held() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.conns)
}

// handshakes is the query of every handshake the peer was asked, in order.
func (p *switchableDeepgram) handshakes() []url.Values {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.queries)
}

func notConnectedWarning(warnings *warningsRegistry) bool {
	return slices.ContainsFunc(warnings.List(), func(w string) bool { return strings.Contains(w, "Deepgram is not connected") })
}

// TestDeepgramWarningFollowsLaterDisconnects fails if the "Deepgram is not
// connected" warning is shown only before the first dial: a socket that
// Deepgram drops later, or that dies right after a reconnect opens it, must
// show it until a socket is connected again, and then clear it.
func TestDeepgramWarningFollowsLaterDisconnects(t *testing.T) {
	runParallel(t)
	peer, host := startSwitchableDeepgram(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	warnings := newWarningsRegistry()
	rc := newLiveTranscription(ctx, fixedKey("test-key"),
		&interfaces.ClientOptions{Host: host, EnableKeepAlive: true},
		constOpts(&interfaces.LiveTranscriptionOptions{Model: "nova-3", Language: "en-US", Encoding: "linear16", SampleRate: 16000, Channels: 1}),
		transcribe.ResilientConfig{BufferSize: 1 << 16, InitialReconnectDelay: 20 * time.Millisecond, MaxReconnectBackoff: 50 * time.Millisecond},
		transcriptCallback{}, warnings, nil, log.Printf)
	t.Cleanup(func() { _ = rc.Close() })
	// The first dial runs in the background.
	waitForHardwareWithin(t, 3*time.Second, "the first dial to connect and clear the warning", func() bool {
		return rc.IsConnected() && !notConnectedWarning(warnings)
	})

	// The microphone's audio, as the send queue writes it.
	stop := make(chan struct{})
	writing := make(chan struct{})
	go func() {
		defer close(writing)
		for {
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
				_, _ = rc.Write(make([]byte, 3200))
			}
		}
	}()
	defer func() { close(stop); <-writing }()

	// Deepgram drops the socket, and every reconnect's socket at once.
	peer.mode.Store(peerDropsAtOnce)
	peer.dropAll()
	waitForHardwareWithin(t, 3*time.Second, "the Deepgram warning after the socket is dropped", func() bool {
		return notConnectedWarning(warnings)
	})

	// Deepgram takes sockets again.
	peer.mode.Store(peerAccepts)
	waitForHardwareWithin(t, 5*time.Second, "Deepgram connected again with no warning", func() bool {
		return rc.IsConnected() && !notConnectedWarning(warnings)
	})
	time.Sleep(300 * time.Millisecond)
	if !rc.IsConnected() || notConnectedWarning(warnings) {
		t.Fatalf("300 ms after reconnecting: connected=%t, warnings %q; want connected and no warning", rc.IsConnected(), warnings.List())
	}
}

// hubDeepgramStatus is the "deepgram" status the hub hands a web client that
// connects now: the last one it broadcast.
func hubDeepgramStatus(hub *server.Hub) string {
	for _, event := range hub.SnapshotComponentStatuses() {
		if event.Component == "deepgram" {
			return event.Status
		}
	}
	return ""
}

// hubDeepgramSeq is the number of the "deepgram" status the hub holds.
func hubDeepgramSeq(hub *server.Hub) uint64 {
	for _, event := range hub.SnapshotComponentStatuses() {
		if event.Component == "deepgram" {
			return event.Seq
		}
	}
	return 0
}

// TestTheHubsDeepgramStatusEndsAtTheClientsState fails if the "deepgram"
// status the web clients hold is not the client's own state once it settles,
// after the first dial and after each reconnect. On the office Pi on
// 2026-11-20 the hub sent connected and then draining, so the page and the
// acceptance driver read "draining" for as long as Deepgram stayed connected.
func TestTheHubsDeepgramStatusEndsAtTheClientsState(t *testing.T) {
	runParallel(t)
	peer, host := startSwitchableDeepgram(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hub := server.NewHub()
	rc := newLiveTranscription(ctx, fixedKey("test-key"),
		&interfaces.ClientOptions{Host: host, EnableKeepAlive: true},
		constOpts(&interfaces.LiveTranscriptionOptions{Model: "nova-3", Language: "en-US", Encoding: "linear16", SampleRate: 16000, Channels: 1}),
		transcribe.ResilientConfig{BufferSize: 1 << 16, InitialReconnectDelay: 20 * time.Millisecond, MaxReconnectBackoff: 50 * time.Millisecond},
		transcriptCallback{}, newWarningsRegistry(), hub, log.Printf)
	t.Cleanup(func() { _ = rc.Close() })

	settled := func(what string) {
		t.Helper()
		waitForHardwareWithin(t, 5*time.Second, what, func() bool {
			return rc.IsConnected() && hubDeepgramStatus(hub) == "connected"
		})
		time.Sleep(100 * time.Millisecond)
		if got := hubDeepgramStatus(hub); !rc.IsConnected() || got != "connected" {
			t.Fatalf("%s: 100 ms later the client is connected=%t and the hub's deepgram status is %q, want connected", what, rc.IsConnected(), got)
		}
	}
	settled("the first dial: client connected and the hub's status connected")
	for round := 1; round <= 5; round++ {
		peer.dropAll()
		waitForHardwareWithin(t, 3*time.Second, "the client to notice the drop", func() bool {
			_, _ = rc.Write(make([]byte, 3200))
			return !rc.IsConnected()
		})
		settled("a reconnect: client connected and the hub's status connected")
	}
}

// blockingStatusStore is an event store that holds two Deepgram statuses
// while it stores them: the first "reconnecting", until release closes, so
// the hub's status callback runs behind the client's changes, as a slow disk
// makes it; and the first "connected", until the test ends, so a connected
// announced late stays visible to the test instead of passing in microseconds.
type blockingStatusStore struct {
	reconnecting, connected chan struct{}
	release, end            chan struct{}
	onceReconnecting        *sync.Once
	onceConnected           *sync.Once
}

func (blockingStatusStore) HasSession(string) (bool, error) { return true, nil }

func (s blockingStatusStore) StoreEvent(_ context.Context, _, payload string) error {
	var event struct{ Component, Status string }
	_ = json.Unmarshal([]byte(payload), &event)
	switch {
	case event.Component != "deepgram":
	case event.Status == "reconnecting":
		s.onceReconnecting.Do(func() { close(s.reconnecting); <-s.release })
	case event.Status == "connected":
		s.onceConnected.Do(func() { close(s.connected); <-s.end })
	}
	return nil
}

// stuckStatusStore holds every Deepgram status it is asked to store: until
// ctx ends if honours, else until end closes. entered closes at the first.
type stuckStatusStore struct {
	entered, end, cancelled chan struct{}
	honours                 bool
	once                    *sync.Once
}

func (stuckStatusStore) HasSession(string) (bool, error) { return true, nil }

func (s stuckStatusStore) StoreEvent(ctx context.Context, _, payload string) error {
	var event struct{ Component string }
	_ = json.Unmarshal([]byte(payload), &event)
	if event.Component != "deepgram" {
		return nil
	}
	s.once.Do(func() { close(s.entered) })
	if s.honours {
		select {
		case <-ctx.Done():
			close(s.cancelled)
			return ctx.Err()
		case <-s.end:
			return nil
		}
	}
	<-s.end
	return nil
}

// TestTheWarningChangesWithTheClientsStateAtOnce fails if the "Deepgram is
// not connected" warning waits for the status callback, which can run behind
// the client: a change heard of late left the warning wrong for as long as
// the callback was behind. The callback here is stuck in the hub's store for
// the whole test; the warning must still clear the moment the client reads
// connected, and come back the moment it reads not connected.
func TestTheWarningChangesWithTheClientsStateAtOnce(t *testing.T) {
	peer, host := startSwitchableDeepgram(t)
	store := stuckStatusStore{entered: make(chan struct{}), end: make(chan struct{}), cancelled: make(chan struct{}), once: &sync.Once{}}
	hub := server.NewHub()
	hub.SetEventStore(store)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	warnings := newWarningsRegistry()
	rc := newLiveTranscription(ctx, fixedKey("test-key"),
		&interfaces.ClientOptions{Host: host, EnableKeepAlive: true},
		constOpts(&interfaces.LiveTranscriptionOptions{Model: "nova-3", Language: "en-US", Encoding: "linear16", SampleRate: 16000, Channels: 1}),
		transcribe.ResilientConfig{BufferSize: 1 << 16, InitialReconnectDelay: time.Hour, MaxReconnectBackoff: time.Hour},
		transcriptCallback{}, warnings, hub, log.Printf)
	t.Cleanup(func() { close(store.end); _ = rc.Close() })

	select {
	case <-store.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the status callback never reached the store")
	}
	// The peer keeps a connection only after it answered the handshake, so
	// a client that reads connected may be ahead of it: dropAll would close
	// nothing.
	waitForHardwareWithin(t, 3*time.Second, "the client to connect", func() bool { return rc.IsConnected() && peer.held() == 1 })
	if notConnectedWarning(warnings) {
		t.Fatal("the client reads connected, and the warning still says it is not: it waited for the stuck status callback")
	}
	peer.dropAll()
	for deadline := time.Now().Add(3 * time.Second); rc.IsConnected(); {
		if time.Now().After(deadline) {
			t.Fatal("the client did not notice the drop")
		}
		_, _ = rc.Write(make([]byte, 3200))
	}
	if !notConnectedWarning(warnings) {
		t.Fatal("the client reads not connected, and the warning is not shown: it waited for the stuck status callback")
	}
}

// TestCloseCancelsAStatusStoreItWaitsOn fails if Close leaves the status
// callback in the hub's store: the callback must pass its context down to the
// store, so a close ends a store that waits, at once, rather than leave it
// running after Close's bounded wait.
func TestCloseCancelsAStatusStoreItWaitsOn(t *testing.T) {
	_, host := startSwitchableDeepgram(t)
	store := stuckStatusStore{entered: make(chan struct{}), end: make(chan struct{}), cancelled: make(chan struct{}), honours: true, once: &sync.Once{}}
	defer close(store.end)
	hub := server.NewHub()
	hub.SetEventStore(store)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rc := newLiveTranscription(ctx, fixedKey("test-key"),
		&interfaces.ClientOptions{Host: host, EnableKeepAlive: true},
		constOpts(&interfaces.LiveTranscriptionOptions{Model: "nova-3", Language: "en-US", Encoding: "linear16", SampleRate: 16000, Channels: 1}),
		transcribe.ResilientConfig{BufferSize: 1 << 16, InitialReconnectDelay: time.Hour, MaxReconnectBackoff: time.Hour},
		transcriptCallback{}, newWarningsRegistry(), hub, log.Printf)
	select {
	case <-store.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the status callback never reached the store")
	}
	start := time.Now()
	_ = rc.Close()
	took := time.Since(start)
	select {
	case <-store.cancelled:
	default:
		t.Fatalf("Close returned after %v and the store it waited on was never cancelled", took)
	}
	if took >= 500*time.Millisecond {
		t.Fatalf("Close took %v: it waited on the store instead of cancelling it", took)
	}
}

// firstStoreSignals is the real store, telling the test when its first store
// starts and on which goroutine, and when it returns, with what, after how
// long.
type firstStoreSignals struct {
	*storage.SQLiteStore
	first *firstStore
	once  *sync.Once
}

type firstStore struct {
	entered, returned chan struct{}
	goroutine         string        // set before entered closes
	err               error         // set before returned closes
	took              time.Duration // set before returned closes
	end               time.Time     // when StoreEvent returned; set before returned closes
}

func (s firstStoreSignals) StoreEvent(ctx context.Context, eventType, payload string) error {
	first := false
	s.once.Do(func() {
		first = true
		s.first.goroutine = sqlitetest.GoroutineID()
		close(s.first.entered)
	})
	start := time.Now()
	err := s.SQLiteStore.StoreEvent(ctx, eventType, payload)
	if first {
		s.first.end = time.Now()
		s.first.err, s.first.took = err, s.first.end.Sub(start)
		close(s.first.returned)
	}
	return err
}

// TestCloseIsBoundedWhileAStoreWaitsOnAnotherConnectionsWriteLock fails if
// Close, or the status store it leaves running, outlasts its bound while
// another connection (the sqlite3 command, a backup) holds the real
// database's write lock. SQLite's busy handler does not heed the driver's
// interrupt, so the cancel does not end that store: Close returns within 1 s
// (stateCallbackStopWait), and the store fails once it has slept busy_timeout
// (5 s), with the lock held throughout. busy_timeout is a sum of the sleeps
// the busy handler asks for, not a time on the clock: on a busy machine each
// sleep ends late, and a sleep can also end early
// (TestAStoreWaitingOnAWriteLockEndsWithinBusyTimeout in internal/storage).
// So the test calls Close once the store is in the busy handler, and checks
// that the store ends by itself and fails; that it waited in the busy handler
// for at least four fifths of busy_timeout, from when the test saw it there
// to its end, which only the busy handler giving up does (the driver reports
// a store that ended after its cancel as cancelled, whatever ended it); and
// that in all it took less than sqlitetest.MaxRatio (1.15) times the wait of
// a raw INSERT on a connection of its own (sqlitetest.Reference) that waits
// on the same lock at the same time, so a retry fails (MaxRatio says which
// extra time that rejects). It reads busy_timeout from both connections.
// storeWaitLimit ends a wait that never would.
func TestCloseIsBoundedWhileAStoreWaitsOnAnotherConnectionsWriteLock(t *testing.T) {
	runParallel(t)
	const busyTimeout = 5 * time.Second
	_, host := startSwitchableDeepgram(t)
	path := filepath.Join(t.TempDir(), "busy.db")
	locker, err := storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = locker.Close() }()
	writer, err := storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	// The reference's connection is opened before the lock is taken: opening
	// a store migrates its database, which needs the write lock.
	other, err := storage.NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	tx, err := locker.DB().Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`INSERT INTO mcp_events(event_type, payload) VALUES('lock', '{}')`); err != nil {
		t.Fatal(err)
	}
	first := &firstStore{entered: make(chan struct{}), returned: make(chan struct{})}
	hub := server.NewHub()
	hub.SetEventStore(firstStoreSignals{SQLiteStore: writer, first: first, once: &sync.Once{}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rc := newLiveTranscription(ctx, fixedKey("test-key"),
		&interfaces.ClientOptions{Host: host, EnableKeepAlive: true},
		constOpts(&interfaces.LiveTranscriptionOptions{Model: "nova-3", Language: "en-US", Encoding: "linear16", SampleRate: 16000, Channels: 1}),
		transcribe.ResilientConfig{BufferSize: 1 << 16, InitialReconnectDelay: time.Hour, MaxReconnectBackoff: time.Hour},
		transcriptCallback{}, newWarningsRegistry(), hub, log.Printf)
	select {
	case <-first.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the status callback never reached the store")
	}
	ref := sqlitetest.StartReference(other.DB(), `INSERT INTO mcp_events(event_type, payload) VALUES('reference', '{}')`)
	sqlitetest.WaitInBusyHandler(t, ref.Goroutine, ref.Returned, storeWaitLimit)
	seen := sqlitetest.WaitInBusyHandler(t, first.goroutine, first.returned, storeWaitLimit)
	start := time.Now()
	_ = rc.Close()
	if took := time.Since(start); took > 1500*time.Millisecond {
		t.Fatalf("Close took %v while a store waited on the write lock; its bound is 1 s", took)
	}
	select {
	case <-first.returned:
	case <-time.After(storeWaitLimit):
		t.Fatalf("the store still waited %v after Close: it waits for the lock, not for busy_timeout (%v)", storeWaitLimit, busyTimeout)
	}
	one := ref.RequireOneWait(t, busyTimeout, storeWaitLimit)
	if first.err == nil {
		t.Fatal("the store stored while the other connection held the write lock")
	}
	// The store can have been in the busy handler for
	// sqlitetest.PollInterval before the test saw it there.
	waited := first.end.Sub(seen)
	if waited+sqlitetest.PollInterval < busyTimeout*4/5 {
		t.Fatalf("the store ended %v after the test saw it in SQLite's busy handler (%v after it started), with %v: it waited there less than four fifths of busy_timeout (%v), so something other than the busy handler ended its wait", waited, first.took, first.err, busyTimeout)
	}
	ratio := first.took.Seconds() / one.Seconds()
	if ratio >= sqlitetest.MaxRatio {
		t.Fatalf("the store ended %v after it started, with %v: longer than one wait of busy_timeout (%v), as it took %.2f times or more (ratio %.3f) the %v of the reference's one wait beside it", first.took, first.err, busyTimeout, sqlitetest.MaxRatio, ratio, one)
	}
	t.Logf("the store ended %v after it started and %v after the test saw it in SQLite's busy handler, with %v; the reference's one wait beside it took %v (ratio %.3f)", first.took, waited, first.err, one, ratio)
	for name, db := range map[string]*storage.SQLiteStore{"the store's": writer, "the reference's": other} {
		var timeout int
		if err := db.DB().QueryRow("PRAGMA busy_timeout").Scan(&timeout); err != nil {
			t.Fatal(err)
		}
		if got := time.Duration(timeout) * time.Millisecond; got != busyTimeout {
			t.Fatalf("%s connection waits busy_timeout %v, want %v", name, got, busyTimeout)
		}
	}
}

// storeWaitLimit is how long a test waits for a store that waits on another
// connection's write lock to end: a limit for a wait that would never end.
// The busy handler ends it after busy_timeout (5 s) of sleep, which a busy
// machine stretches on the clock by what each sleep loses.
const storeWaitLimit = 60 * time.Second

// TestALateConnectedNeverHidesACurrentOutage fails if a change heard of late
// clears the "Deepgram is not connected" warning, or tells the pages
// connected, while Deepgram is down now. The status callback is held on the
// first dial's "reconnecting" while the socket connects and is dropped; once
// it runs again, it hears of "draining" and "connected" after the outage
// began. In #109's first version they cleared the warning and told the pages
// connected; on main the warning stayed but the pages were told connected.
func TestALateConnectedNeverHidesACurrentOutage(t *testing.T) {
	peer, host := startSwitchableDeepgram(t)
	store := blockingStatusStore{
		reconnecting: make(chan struct{}), connected: make(chan struct{}),
		release: make(chan struct{}), end: make(chan struct{}),
		onceReconnecting: &sync.Once{}, onceConnected: &sync.Once{},
	}
	// The first dial's handshake waits until "reconnecting" is stored. The
	// status callback reports the client's state when it runs, not the change
	// it was called for, so a callback that waited for a CPU past the dial
	// reported "connected" and never stored "reconnecting"; main's CI failed
	// that way on 2026-12-01, run 46573254410.
	peer.holdHandshakesUntil(store.reconnecting)
	var released sync.Once
	free := func() { released.Do(func() { close(store.release) }) }
	hub := server.NewHub()
	hub.SetEventStore(store)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	warnings := newWarningsRegistry()
	rc := newLiveTranscription(ctx, fixedKey("test-key"),
		&interfaces.ClientOptions{Host: host, EnableKeepAlive: true},
		constOpts(&interfaces.LiveTranscriptionOptions{Model: "nova-3", Language: "en-US", Encoding: "linear16", SampleRate: 16000, Channels: 1}),
		// No reconnect during the test: the outage lasts.
		transcribe.ResilientConfig{BufferSize: 1 << 16, InitialReconnectDelay: time.Hour, MaxReconnectBackoff: time.Hour},
		transcriptCallback{}, warnings, hub, log.Printf)
	t.Cleanup(func() { free(); close(store.end); _ = rc.Close() })

	select {
	case <-store.reconnecting:
	case <-time.After(3 * time.Second):
		t.Fatal("the first dial's reconnecting status was not stored")
	}
	waitForHardwareWithin(t, 3*time.Second, "the socket to connect while the status callback is held", func() bool {
		return rc.IsConnected() && peer.held() == 1
	})
	peer.dropAll()
	waitForHardwareWithin(t, 3*time.Second, "the outage", func() bool {
		_, _ = rc.Write(make([]byte, 3200))
		return !rc.IsConnected()
	})
	free()

	// The held callback and every change behind it run now. A "connected"
	// announced from here on is one heard of late: the client stays down.
	// The hub has caught up once it holds the client's state now, the
	// outage's, by its number; a fixed wait ended before a callback that
	// waited for a CPU had run, and passed a callback that announces the
	// stale change (Sol's review of #222). Ten seconds is a hang guard: the
	// hub catches up in milliseconds.
	outage := rc.CurrentState().Seq
	for caughtUp := time.After(10 * time.Second); hubDeepgramSeq(hub) < outage; {
		select {
		case <-store.connected:
			t.Fatalf("during the outage (connected=%t) the pages were told Deepgram is connected; the warning is shown: %t",
				rc.IsConnected(), notConnectedWarning(warnings))
		case <-caughtUp:
			t.Fatalf("the hub never held the outage's status (seq %d); it holds %q, seq %d", outage, hubDeepgramStatus(hub), hubDeepgramSeq(hub))
		case <-time.After(5 * time.Millisecond):
		}
	}
	select {
	case <-store.connected:
		t.Fatalf("during the outage (connected=%t) the pages were told Deepgram is connected; the warning is shown: %t",
			rc.IsConnected(), notConnectedWarning(warnings))
	default:
	}
	if rc.IsConnected() {
		t.Fatal("the client reconnected, though its reconnect delay is an hour")
	}
	if !notConnectedWarning(warnings) {
		t.Fatalf("during the outage the warning is gone (hub status %q): a change heard of late cleared it", hubDeepgramStatus(hub))
	}
	if status := hubDeepgramStatus(hub); status == "connected" || status == "" {
		t.Fatalf("during the outage the hub's deepgram status is %q", status)
	}
}

// TestEveryLiveSocketOptsOutOfDeepgramModelImprovement fails if a live
// socket, the first or one a reconnect dials, asks Deepgram without
// mip_opt_out=true. Without it, Deepgram's Model Improvement Program may keep
// the office audio and its transcripts after processing, for training, and a
// deleted segment would live on at Deepgram. It dials through
// newLiveTranscription, as main does.
func TestEveryLiveSocketOptsOutOfDeepgramModelImprovement(t *testing.T) {
	peer, host := startSwitchableDeepgram(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rc := newLiveTranscription(ctx, fixedKey("test-key"),
		&interfaces.ClientOptions{Host: host, EnableKeepAlive: true},
		constOpts(&interfaces.LiveTranscriptionOptions{Model: "nova-3", Language: "en-US", Encoding: "linear16", SampleRate: 16000, Channels: 1}),
		transcribe.ResilientConfig{BufferSize: 1 << 16, InitialReconnectDelay: 20 * time.Millisecond, MaxReconnectBackoff: 50 * time.Millisecond},
		transcriptCallback{}, newWarningsRegistry(), nil, log.Printf)
	t.Cleanup(func() { _ = rc.Close() })
	// The peer keeps a connection only after its handshake reply, which can
	// reach the client first: wait for both, so the drop closes it.
	waitForHardwareWithin(t, 3*time.Second, "the first socket to connect", func() bool {
		return rc.IsConnected() && peer.held() == 1
	})

	// Deepgram drops the socket: the next write fails, and the client dials again.
	peer.dropAll()
	waitForHardwareWithin(t, 5*time.Second, "a reconnect's socket", func() bool {
		_, _ = rc.Write(make([]byte, 3200))
		return len(peer.handshakes()) >= 2 && rc.IsConnected()
	})
	for i, query := range peer.handshakes() {
		if got := query["mip_opt_out"]; !slices.Equal(got, []string{"true"}) {
			t.Fatalf("socket %d asked Deepgram with mip_opt_out %q (query %v), want [\"true\"]", i+1, got, query)
		}
	}
}

// TestTheLiveSocketAsksForResultsWithNoEntityDelay fails if the live socket
// main builds for a unit with the meeting voice enabled asks Deepgram for
// smart formatting without no_delay=true, or if one with the voice off asks
// with it, speaker or no speaker. With smart formatting, Deepgram holds a
// final whose last words look like an unfinished number until 3 s of silence
// (developers.deepgram.com/docs/smart-format, "Streaming finalization
// behavior"), and a question ends in an issue key: "what is happening with
// INFRA ten twenty-seven?" got its final 5.7 s after its last word, 0.7 s with
// no_delay=true. With the voice off nothing waits for the turn's end, so the
// transcript keeps Deepgram's full formatting even on a unit with a speaker.
func TestTheLiveSocketAsksForResultsWithNoEntityDelay(t *testing.T) {
	for _, tc := range []struct {
		name           string
		speaker, voice bool
		noDelay        []string
	}{
		{name: "voice on", speaker: true, voice: true, noDelay: []string{"true"}},
		{name: "voice off, speaker on", speaker: true, voice: false, noDelay: nil},
		{name: "voice off, no speaker", speaker: false, voice: false, noDelay: nil},
	} {
		peer, host := startSwitchableDeepgram(t)
		ctx, cancel := context.WithCancel(context.Background())
		cfg := deepgramKeyConfig("")
		cfg.SpeakerEnabled, cfg.Voice.Enabled = tc.speaker, tc.voice
		cfg.Transcription.Endpointing, cfg.Transcription.UtteranceEndMs = "400", "1000"
		rc := newLiveTranscription(ctx, fixedKey("test-key"),
			&interfaces.ClientOptions{Host: host, EnableKeepAlive: true},
			constOpts(liveTranscriptionOptions(&cfg, 16000, []string{"INFRA"})),
			transcribe.ResilientConfig{BufferSize: 1 << 16, InitialReconnectDelay: 20 * time.Millisecond, MaxReconnectBackoff: 50 * time.Millisecond},
			transcriptCallback{}, newWarningsRegistry(), nil, log.Printf)
		waitForHardwareWithin(t, 3*time.Second, "the socket to connect", func() bool { return len(peer.handshakes()) >= 1 })
		query := peer.handshakes()[0]
		_ = rc.Close()
		cancel()
		if !slices.Equal(query["smart_format"], []string{"true"}) || !slices.Equal(query["no_delay"], tc.noDelay) {
			t.Errorf("%s: the live socket asked with smart_format %q and no_delay %q (query %v), want [\"true\"] and %q", tc.name, query["smart_format"], query["no_delay"], query, tc.noDelay)
		}
	}
}

// deadSocket is a Deepgram socket the peer has closed.
type deadSocket struct{}

func (deadSocket) Write([]byte) (int, error) { return 0, errDeepgramSocketClosed }
func (deadSocket) Close() error              { return nil }

// liveSocket is a Deepgram socket that takes every write.
type liveSocket struct{}

func (liveSocket) Write(p []byte) (int, error) { return len(p), nil }
func (liveSocket) Close() error                { return nil }

// TestDeepgramOpenDuringAReconnectStartsNoSecondReconnect fails if a socket's
// Open, which the app-owned socket reports while it dials, marks the
// resilient client connected: during a reconnect that is before the new
// socket replaces the dead one, so the microphone's next write goes to the
// dead socket and starts a second reconnect beside the first, one of whose
// sockets is then never closed. It drives the Open callback newLiveTranscription
// gives its sockets, with the microphone's write in that window.
func TestDeepgramOpenDuringAReconnectStartsNoSecondReconnect(t *testing.T) {
	runParallel(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var dials atomic.Int32
	var rc *transcribe.ResilientClient
	callback := transcriptCallback{}
	factory := func(context.Context) (io.WriteCloser, error) {
		if dials.Add(1) == 1 {
			// As dialDeepgramLive reports the open socket before it returns,
			// with the microphone's next buffer in that window.
			_ = callback.Open(&api.OpenResponse{})
			_, _ = rc.Write([]byte("mic audio"))
		}
		return liveSocket{}, nil
	}
	rc = transcribe.NewResilientClient(ctx, factory, transcribe.ResilientConfig{BufferSize: 1 << 12, InitialReconnectDelay: 10 * time.Millisecond, MaxReconnectBackoff: 10 * time.Millisecond}, nil, nil)
	t.Cleanup(func() { _ = rc.Close() })
	rc.Client = deadSocket{}
	_, _ = rc.Write([]byte("audio the dead socket refuses")) // starts the reconnect

	waitForHardware(t, "the reconnect", rc.IsConnected)
	time.Sleep(200 * time.Millisecond)
	if got := dials.Load(); got != 1 {
		t.Fatalf("Deepgram dials = %d, want 1: the Open during the reconnect started a second reconnect", got)
	}
}

// constOpts wraps a fixed set of live options as the builder newLiveTranscription
// now takes; production builds them fresh per dial (makeDeepgramClientFactory).
func constOpts(o *interfaces.LiveTranscriptionOptions) func() *interfaces.LiveTranscriptionOptions {
	return func() *interfaces.LiveTranscriptionOptions { return o }
}

// TestAnOptionsChangeRedialsWithTheCurrentOptions fails if a change of the
// options, as a change of voice.enabled marks (OptionsChanged), does not make
// the stream redial with the options as they stand: the handshake after the
// voice turns on carries no_delay, the one before does not.
func TestAnOptionsChangeRedialsWithTheCurrentOptions(t *testing.T) {
	peer, host := startSwitchableDeepgram(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var enabled atomic.Bool // the meeting voice
	optsFor := func() *interfaces.LiveTranscriptionOptions {
		cfg := deepgramKeyConfig("")
		cfg.Voice.Enabled = enabled.Load()
		return liveTranscriptionOptions(&cfg, 16000, nil)
	}
	rc := newLiveTranscription(ctx, fixedKey("test-key"),
		&interfaces.ClientOptions{Host: host, EnableKeepAlive: true},
		optsFor,
		transcribe.ResilientConfig{BufferSize: 1 << 16, InitialReconnectDelay: 20 * time.Millisecond, MaxReconnectBackoff: 50 * time.Millisecond},
		transcriptCallback{}, newWarningsRegistry(), nil, log.Printf)
	t.Cleanup(func() { _ = rc.Close() })
	waitForHardwareWithin(t, 3*time.Second, "the first socket", func() bool { return rc.IsConnected() && len(peer.handshakes()) >= 1 })
	if q := peer.handshakes()[0]; len(q["no_delay"]) != 0 {
		t.Fatalf("with the voice off the first handshake carried no_delay %q, want none", q["no_delay"])
	}
	enabled.Store(true)
	rc.OptionsChanged()
	waitForHardwareWithin(t, 3*time.Second, "the redial", func() bool { return len(peer.handshakes()) >= 2 })
	if q := peer.handshakes()[1]; !slices.Equal(q["no_delay"], []string{"true"}) {
		t.Errorf("after the voice turned on the redial carried no_delay %q, want [\"true\"]", q["no_delay"])
	}
}

// closeStreamPeer is a Deepgram peer that answers CloseStream as Deepgram
// documents (Close Stream): after delay it returns a final result for the
// audio it has, then closes the connection. It counts its handshakes, and
// closes gotCloseStream when the first CloseStream arrives.
type closeStreamPeer struct {
	host           string
	handshakes     atomic.Int32
	gotCloseStream chan struct{}
	once           sync.Once
}

func startCloseStreamPeer(t *testing.T, final string, delay time.Duration) *closeStreamPeer {
	t.Helper()
	peer := &closeStreamPeer{gotCloseStream: make(chan struct{})}
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer.handshakes.Add(1)
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		for {
			kind, msg, err := c.ReadMessage()
			if err != nil {
				return
			}
			if kind == websocket.TextMessage && strings.Contains(string(msg), `"CloseStream"`) {
				peer.once.Do(func() { close(peer.gotCloseStream) })
				time.Sleep(delay)
				result := `{"type":"Results","is_final":true,"speech_final":true,"channel":{"alternatives":[{"transcript":"` + final +
					`","words":[{"word":"final","punctuated_word":"` + final + `","start":0.0,"end":0.4}]}]}}`
				_ = c.WriteMessage(websocket.TextMessage, []byte(result))
				_ = c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	peer.host = "ws://" + srv.Listener.Addr().String()
	return peer
}

// TestAGracefullyEndedSocketRefusesLaterAudio fails if a socket whose stream a
// graceful close ended still takes audio while Deepgram returns its last
// results: that stream is finished, so the audio would be lost. The write
// must fail, for the transcription client to send it on the next socket.
func TestAGracefullyEndedSocketRefusesLaterAudio(t *testing.T) {
	runParallel(t)
	peer := startCloseStreamPeer(t, "Finally.", 300*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, err := dialDeepgramLive(ctx, "test-key", &interfaces.ClientOptions{Host: peer.host},
		&interfaces.LiveTranscriptionOptions{Model: "nova-3", Language: "en-US", Encoding: "linear16", SampleRate: 16000, Channels: 1},
		transcriptCallback{}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	go func() { _ = s.CloseGracefully(2 * time.Second); close(closed) }()
	select {
	case <-peer.gotCloseStream:
	case <-time.After(3 * time.Second):
		t.Fatal("the peer never got CloseStream")
	}
	if _, err := s.Write(make([]byte, 320)); err == nil {
		t.Error("the socket took audio after CloseStream, while Deepgram returned its last results: that audio is lost")
	}
	<-closed
}

// TestAGracefulCloseThatHitsItsDeadlineReportsIt fails if CloseGracefully
// returns nil when Deepgram never closes the stream within the wait: the
// socket then forced the close, so the final results may be missing, and a
// caller that needs them (the wake measurement) must see that.
func TestAGracefulCloseThatHitsItsDeadlineReportsIt(t *testing.T) {
	runParallel(t)
	peer := startCloseStreamPeer(t, "Late.", 2*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, err := dialDeepgramLive(ctx, "test-key", &interfaces.ClientOptions{Host: peer.host},
		&interfaces.LiveTranscriptionOptions{Model: "nova-3", Language: "en-US", Encoding: "linear16", SampleRate: 16000, Channels: 1},
		transcriptCallback{}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CloseGracefully(200 * time.Millisecond); !errors.Is(err, errDeepgramCloseDeadline) {
		t.Fatalf("CloseGracefully past its deadline = %v, want errDeepgramCloseDeadline", err)
	}
}

// TestAGracefulCloseThatDeepgramEndsReturnsNil is the deadline test's control:
// a stream Deepgram closes within the wait is a completed close.
func TestAGracefulCloseThatDeepgramEndsReturnsNil(t *testing.T) {
	runParallel(t)
	peer := startCloseStreamPeer(t, "Finally.", 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, err := dialDeepgramLive(ctx, "test-key", &interfaces.ClientOptions{Host: peer.host},
		&interfaces.LiveTranscriptionOptions{Model: "nova-3", Language: "en-US", Encoding: "linear16", SampleRate: 16000, Channels: 1},
		transcriptCallback{}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CloseGracefully(2 * time.Second); err != nil {
		t.Fatalf("CloseGracefully of a stream Deepgram ended = %v, want nil", err)
	}
}

// TestAGracefulCloseWhoseCloseStreamFailsReportsIt fails if CloseGracefully
// returns nil when its CloseStream write fails: Deepgram then never got the
// request to return its final results, so the stream is not complete, even
// though the socket closed it before its wait. Only the CloseStream write's
// deadline is cut, after the dial, so nothing else fails.
// TestAGracefulCloseThatDeepgramEndsReturnsNil is its control.
func TestAGracefulCloseWhoseCloseStreamFailsReportsIt(t *testing.T) {
	runParallel(t)
	peer := startCloseStreamPeer(t, "Finally.", 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, err := dialDeepgramLive(ctx, "test-key", &interfaces.ClientOptions{Host: peer.host},
		&interfaces.LiveTranscriptionOptions{Model: "nova-3", Language: "en-US", Encoding: "linear16", SampleRate: 16000, Channels: 1},
		transcriptCallback{}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	s.writeMu.Lock()
	s.timeout = time.Nanosecond
	s.writeMu.Unlock()

	if err := s.CloseGracefully(2 * time.Second); !errors.Is(err, errDeepgramCloseStreamFailed) {
		t.Fatalf("CloseGracefully whose CloseStream write failed = %v, want errDeepgramCloseStreamFailed", err)
	}
	select {
	case <-peer.gotCloseStream:
		t.Fatal("the peer got CloseStream, so the write did not fail and the test proves nothing")
	default:
	}
}

// TestAGracefulCloseAfterALocalWriteFailureReportsIt fails if CloseGracefully
// returns nil for a socket a failed write aborted before the close: a
// KeepAlive whose write fails (the call keepAlive's tick makes, here with its
// write deadline cut) closes the connection, so Deepgram never got CloseStream
// nor closed the stream, and its final results may be missing. A graceful
// close is complete only when Deepgram closes the stream normally.
// TestAGracefulCloseThatDeepgramEndsReturnsNil is its control.
func TestAGracefulCloseAfterALocalWriteFailureReportsIt(t *testing.T) {
	runParallel(t)
	peer := startCloseStreamPeer(t, "Finally.", 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, err := dialDeepgramLive(ctx, "test-key", &interfaces.ClientOptions{Host: peer.host},
		&interfaces.LiveTranscriptionOptions{Model: "nova-3", Language: "en-US", Encoding: "linear16", SampleRate: 16000, Channels: 1},
		transcriptCallback{}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	s.writeMu.Lock()
	s.timeout = time.Nanosecond
	s.writeMu.Unlock()
	if err := s.write(websocket.TextMessage, []byte(`{"type":"KeepAlive"}`)); err == nil {
		t.Fatal("the KeepAlive write did not fail, so the test proves nothing")
	}

	if err := s.CloseGracefully(2 * time.Second); !errors.Is(err, errDeepgramStreamIncomplete) {
		t.Fatalf("CloseGracefully after a failed write aborted the socket = %v, want errDeepgramStreamIncomplete", err)
	}
	select {
	case <-peer.gotCloseStream:
		t.Fatal("the peer got CloseStream after the socket was aborted")
	default:
	}
}

// TestAnOptionsChangeKeepsTheOldSocketsFinalResult fails if replacing a
// healthy socket after an options change cuts it off before Deepgram returns
// the final result for the audio it accepted: the rotation ends the old
// stream with CloseStream and keeps that result, which comes while the next
// socket is dialled. Closing it at once, as for a failed socket, loses the
// utterance in progress.
func TestAnOptionsChangeKeepsTheOldSocketsFinalResult(t *testing.T) {
	const final = "Finally."
	peer := startCloseStreamPeer(t, final, 50*time.Millisecond)
	host := peer.host
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	heard := &heardTranscripts{}
	rc := newLiveTranscription(ctx, fixedKey("test-key"),
		&interfaces.ClientOptions{Host: host, EnableKeepAlive: true},
		constOpts(&interfaces.LiveTranscriptionOptions{Model: "nova-3", Language: "en-US", Encoding: "linear16", SampleRate: 16000, Channels: 1}),
		transcribe.ResilientConfig{BufferSize: 1 << 16, InitialReconnectDelay: 20 * time.Millisecond, MaxReconnectBackoff: 50 * time.Millisecond},
		transcriptCallback{manager: voiceThroughAManager(t, heard), voice: heard}, newWarningsRegistry(), nil, log.Printf)
	t.Cleanup(func() { _ = rc.Close() })
	waitForHardwareWithin(t, 3*time.Second, "the first socket", rc.IsConnected)
	_, _ = rc.Write(make([]byte, 3200)) // audio the old socket accepts
	rc.OptionsChanged()
	waitForHardwareWithin(t, 3*time.Second, "the redial", func() bool { return peer.handshakes.Load() >= 2 && rc.IsConnected() })
	heardFinal := func() bool {
		heard.mu.Lock()
		defer heard.mu.Unlock()
		return slices.ContainsFunc(heard.got, func(tr voice.Transcript) bool { return tr.Text == final })
	}
	deadline := time.Now().Add(3 * time.Second)
	for !heardFinal() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !heardFinal() {
		heard.mu.Lock()
		defer heard.mu.Unlock()
		t.Errorf("the voice heard %d results and not the old socket's final %q: the rotation cut it off before Deepgram returned it", len(heard.got), final)
	}
}

// heldSocket is the app's Deepgram socket with its first write held until
// release, after it says, by entered, that the write is under way.
type heldSocket struct {
	*deepgramSocket
	entered, release chan struct{}
	once             sync.Once
}

func (s *heldSocket) Write(p []byte) (int, error) {
	s.once.Do(func() { close(s.entered); <-s.release })
	return s.deepgramSocket.Write(p)
}

// TestADeepgramErrorDuringADrainLosesNoAudio fails if audio the client
// buffered is lost when Deepgram ends the stream while the client drains that
// audio into a new socket: the app's socket refuses the chunk it was writing
// (it returns no bytes taken), and the drain had already taken that chunk out
// of the buffer. The next socket gets every buffered byte, once and in order,
// the refused chunk first; here with an options change pending too.
func TestADeepgramErrorDuringADrainLosesNoAudio(t *testing.T) {
	sendError := make(chan struct{})
	var handshakes atomic.Int32
	var mu sync.Mutex
	var got []byte
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first := handshakes.Add(1) == 1
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		if first { // Deepgram ends the stream with an error
			<-sendError
			_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"Error","err_code":"NET0000","err_msg":"the stream failed"}`))
			_ = c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseInternalServerErr, ""))
			return
		}
		for {
			kind, p, err := c.ReadMessage()
			if err != nil {
				return
			}
			if kind == websocket.BinaryMessage {
				mu.Lock()
				got = append(got, p...)
				mu.Unlock()
			}
		}
	}))
	t.Cleanup(srv.Close)
	opts := &interfaces.LiveTranscriptionOptions{Model: "nova-3", Language: "en-US", Encoding: "linear16", SampleRate: 16000, Channels: 1}
	held := make(chan *heldSocket, 1) // the first socket, once dialled
	var dials atomic.Int32
	factory := func(ctx context.Context) (io.WriteCloser, error) {
		s, err := dialDeepgramLive(ctx, "test-key", &interfaces.ClientOptions{Host: "ws://" + srv.Listener.Addr().String()}, opts, transcriptCallback{}, time.Second)
		if err != nil || dials.Add(1) != 1 {
			return s, err
		}
		h := &heldSocket{deepgramSocket: s, entered: make(chan struct{}), release: make(chan struct{})}
		held <- h
		return h, nil
	}
	rc := transcribe.NewResilientClient(context.Background(), factory, transcribe.ResilientConfig{BufferSize: 1 << 16, InitialReconnectDelay: time.Millisecond, MaxReconnectBackoff: time.Millisecond}, nil, nil)
	t.Cleanup(func() { _ = rc.Close() })

	audio := make([]byte, 6144)
	for i := range audio {
		audio[i] = byte(i*7 + i/251)
	}
	_, _ = rc.Write(audio) // buffered: no socket yet
	rc.ConnectInBackground()
	var first *heldSocket
	select {
	case first = <-held:
	case <-time.After(3 * time.Second):
		t.Fatal("the first socket was never dialled")
	}
	select {
	case <-first.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the drain never wrote to the first socket")
	}
	rc.OptionsChanged()
	close(sendError)
	select {
	case <-first.done: // the socket's reader saw Deepgram end the stream
	case <-time.After(3 * time.Second):
		t.Fatal("the first socket never ended")
	}
	close(first.release) // the held write now meets the ended socket
	waitForHardwareWithin(t, 3*time.Second, "the next socket", rc.IsConnected)
	// A marker frame after the drain says the peer has read all of it.
	marker := []byte("END-OF-DRAIN")
	_, _ = rc.Write(marker)
	waitForHardwareWithin(t, 3*time.Second, "the marker at the peer", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return bytes.HasSuffix(got, marker)
	})
	mu.Lock()
	defer mu.Unlock()
	if drained := got[:len(got)-len(marker)]; !bytes.Equal(drained, audio) {
		t.Errorf("the next socket got %d of the %d buffered bytes (%d handshakes), want every one once and in order: the chunk Deepgram's error refused was lost", len(drained), len(audio), handshakes.Load())
	}
}
