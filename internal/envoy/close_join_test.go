package envoy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// closeRecorder records each resume point saved after Close returned: the
// unit closes its store then, and a save is a write to it.
type closeRecorder struct {
	closed atomic.Bool
	mu     sync.Mutex
	late   []ResumePoint
}

func (c *closeRecorder) save(point ResumePoint) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed.Load() {
		c.late = append(c.late, point)
	}
	return nil
}

// closeWhileHeld closes session while held work runs, and fails if the work
// saved a resume point after Close returned. ended is closed once the held
// work has ended; when Close waits for it, ended is closed before Close
// returns, and the test fails if it is not.
func closeWhileHeld(t *testing.T, session *Session, saves *closeRecorder, ended <-chan struct{}, closeWaits bool) {
	t.Helper()
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_ = session.Close(context.Background())
		saves.closed.Store(true)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not end: it does not cut off the work it waits for")
	}
	if closeWaits {
		select {
		case <-ended:
		default:
			t.Error("Close returned while the held work still ran")
		}
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the held work did not end")
	}
	time.Sleep(100 * time.Millisecond) // a save the work left would land now
	saves.mu.Lock()
	defer saves.mu.Unlock()
	if len(saves.late) != 0 {
		t.Errorf("resume points saved after Close returned: %+v", saves.late)
	}
}

// TestCloseWaitsForTheRelayFrameBeingDelivered fails if Close returns while a
// relay frame's delivery still runs (NATS's Close does not wait for a running
// callback), so its resume point is saved after the unit closed its store; or
// if a frame that comes after Close is delivered.
func TestCloseWaitsForTheRelayFrameBeingDelivered(t *testing.T) {
	_, server := newFakeListener(t)
	saves := &closeRecorder{}
	delivering, ended := make(chan struct{}), make(chan struct{})
	var delivered atomic.Int32
	session := testSession(t, server, func(ctx context.Context, _ *Message) error {
		delivered.Add(1)
		close(delivering)
		// Closed as the delivery returns, inside relay: relay's own return
		// lets Close return (stopped), so a close after it could come after
		// Close's.
		defer close(ended)
		select { // a delivery that takes its time
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
			return nil
		}
	}, nil)
	session.cfg.SaveResume = saves.save
	frame := nats.Header{}
	frame.Set("Envoy-Stream-Id", "stream-A")
	frame.Set("Envoy-Stream-Seq", "7")
	frame.Set("Envoy-Subject", DeliverSubjectPrefix+"pi-session-1")
	var answers []string
	go session.relay(frame, []byte(`{"event_id":"evt-7","source_session":"agent-7","payload_summary":"merged"}`), func(body string) { answers = append(answers, body) })
	select {
	case <-delivering:
	case <-time.After(5 * time.Second):
		t.Fatal("control: the frame was not delivered")
	}
	closeWhileHeld(t, session, saves, ended, true)
	if last := answers[len(answers)-1]; last != "nak" {
		t.Errorf("the frame Close cut off was answered %q, want nak, so it comes again", answers)
	}

	session.relay(frame, []byte(`{"event_id":"evt-8"}`), func(string) { t.Error("a frame after Close was answered") })
	if n := delivered.Load(); n != 1 {
		t.Errorf("%d deliveries, want only the frame before Close", n)
	}
}

// TestCloseStopsWaitingAtItsDeadline fails if Close waits past its context's
// end for a relay frame's delivery that does not see the cancel, as a store
// write waiting for the store's connection does not: the unit's shutdown
// would hang there and never close its store. The control is
// TestCloseWaitsForTheRelayFrameBeingDelivered, where the delivery ends and
// Close waits for it.
func TestCloseStopsWaitingAtItsDeadline(t *testing.T) {
	_, server := newFakeListener(t)
	delivering, release, ended := make(chan struct{}), make(chan struct{}), make(chan struct{})
	session := testSession(t, server, func(context.Context, *Message) error {
		close(delivering)
		<-release // it does not see the cancel
		return nil
	}, nil)
	defer close(release)
	frame := nats.Header{}
	frame.Set("Envoy-Stream-Id", "stream-A")
	frame.Set("Envoy-Stream-Seq", "7")
	frame.Set("Envoy-Subject", DeliverSubjectPrefix+"pi-session-1")
	go func() {
		defer close(ended)
		session.relay(frame, []byte(`{"event_id":"evt-7"}`), func(string) {})
	}()
	select {
	case <-delivering:
	case <-time.After(5 * time.Second):
		t.Fatal("control: the frame was not delivered")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	closed := make(chan error, 1)
	go func() { closed <- session.Close(ctx) }()
	select {
	case err := <-closed:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Close at its deadline = %v, want its context's cause", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close waited past its deadline for a delivery that does not see the cancel")
	}
	select {
	case <-ended:
		t.Error("control: the held delivery ended before its release")
	default:
	}
}

// TestCloseWaitsForAReconnectsRegistration fails if Close returns while the
// registration a NATS reconnect started still runs, so the resume point its
// answer names is saved after the unit closed its store, or if a reconnect
// after Close registers.
func TestCloseWaitsForAReconnectsRegistration(t *testing.T) {
	fake, server := newFakeListener(t)
	registering, ended := make(chan struct{}), make(chan struct{})
	var registrations atomic.Int32
	fake.mu.Lock()
	fake.answers["/v1/interests/subscribe"] = func(w http.ResponseWriter, r *http.Request) {
		if registrations.Add(1) == 1 {
			close(registering)
			defer close(ended)
		}
		select { // a listener slow to answer
		case <-r.Context().Done():
			return
		case <-time.After(300 * time.Millisecond):
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"session_id":"pi-session-1","delivery":{"mode":"consumer","stream_id":"stream-B","consumer_start":9}}`))
	}
	fake.mu.Unlock()
	saves := &closeRecorder{}
	session := testSession(t, server, nil, nil)
	session.cfg.SaveResume = saves.save
	session.reconnected()
	select {
	case <-registering:
	case <-time.After(5 * time.Second):
		t.Fatal("control: the reconnect did not register")
	}
	// The listener's handler may see the cancelled request only after
	// Close returned, so only the late save is checked.
	closeWhileHeld(t, session, saves, ended, false)

	session.reconnected()
	time.Sleep(50 * time.Millisecond)
	if n := registrations.Load(); n != 1 {
		t.Errorf("%d registrations, want only the reconnect's before Close", n)
	}
}

// TestCloseStopsWaitingAtItsDeadlineWhileAResumeWriteWaits fails if Close
// waits past its context's end while a reconnect's registration writes the
// resume point to the real store, whose only connection another holds: the
// write waits for the connection and sees no cancel, and a session lock held
// across it would keep Close from reaching its deadline check. The control
// frees the connection first. From review 6006047326 of #132.
func TestCloseStopsWaitingAtItsDeadlineWhileAResumeWriteWaits(t *testing.T) {
	for _, held := range []bool{false, true} {
		name := "control: the store's connection is free"
		if held {
			name = "the resume write waits for the store's connection"
		}
		t.Run(name, func(t *testing.T) {
			db, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			fake, server := newFakeListener(t)
			fake.answer("/v1/interests/subscribe", http.StatusOK, `{"delivery":{"stream_id":"stream-B","consumer_start":9}}`)
			session := testSession(t, server, nil, nil)
			saved := make(chan error, 1)
			session.cfg.SaveResume = func(point ResumePoint) error {
				err := db.SetAppState("envoy-resume", point.StreamID)
				saved <- err
				return err
			}
			conn, err := db.DB().Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			waitsBefore := db.DB().Stats().WaitCount
			session.reconnected()
			deadline := time.Now().Add(5 * time.Second)
			for db.DB().Stats().WaitCount == waitsBefore {
				if time.Now().After(deadline) {
					t.Fatal("control: the resume write did not wait for the store's connection")
				}
				time.Sleep(time.Millisecond)
			}
			if !held {
				_ = conn.Close()
				select {
				case err := <-saved:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("control: the resume write did not end")
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			<-ctx.Done() // the shutdown's earlier steps took the whole deadline
			closed := make(chan error, 1)
			go func() { closed <- session.Close(ctx) }()
			select {
			case err := <-closed:
				if held && !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("Close at its deadline with the resume write waiting = %v, want its context's cause", err)
				}
			case <-time.After(time.Second):
				t.Fatal("Close waited past its deadline behind the resume write")
			}
			if held {
				_ = conn.Close() // the resume write gets the connection now
				select {
				case err := <-saved:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("the resume write did not end")
				}
			}
		})
	}
}

// The listener retains a different client instance when a delayed close
// arrives, just as its conditional DELETE does.
func TestCloseDeregistersWhileWorkIsBlocked(t *testing.T) {
	for _, work := range []string{"frame", "resume", "registration"} {
		t.Run(work, func(t *testing.T) {
			var mu sync.Mutex
			var current string
			var registrations int
			deleted := make(chan string, 4)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch r.Method {
				case http.MethodPost:
					if r.URL.Path != "/v1/interests/subscribe" {
						t.Errorf("registration path = %q", r.URL.Path)
					}
					var body struct {
						Instance string `json:"client_instance_id"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("decode registration: %v", err)
					}
					current = body.Instance
					registrations++
					_, _ = fmt.Fprintf(w, `{"delivery":{"stream_id":"stream-A","consumer_start":%d}}`, registrations)
				case http.MethodDelete:
					if r.URL.Path != "/v1/sessions/close-test" {
						t.Errorf("DELETE path = %q", r.URL.Path)
					}
					instance := r.URL.Query().Get("client_instance_id")
					if current == instance {
						current = ""
					}
					deleted <- instance
					_, _ = w.Write([]byte(`{}`))
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				}
			}))
			defer server.Close()
			listener, err := NewListener(server.URL, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			natsServer := newFakeNATS(t)
			entered, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			defer releaseOnce.Do(func() { close(release) })
			cfg := &SessionConfig{SessionID: "close-test", NATSURL: natsServer.url()}
			if work == "frame" {
				cfg.Deliver = func(context.Context, *Message) error {
					close(entered)
					<-release
					return nil
				}
			}
			session, err := OpenSession(context.Background(), listener, cfg)
			if err != nil {
				t.Fatal(err)
			}
			if work == "frame" {
				frame := nats.Header{}
				frame.Set("Envoy-Stream-Id", "stream-A")
				frame.Set("Envoy-Stream-Seq", "1")
				frame.Set("Envoy-Subject", DeliverSubjectPrefix+"close-test")
				go session.relay(frame, []byte(`{"event_id":"event-1"}`), func(string) {})
			} else {
				session.cfg.SaveResume = func(ResumePoint) error {
					close(entered)
					<-release
					return nil
				}
				if work == "registration" {
					session.reconnected()
				} else {
					go session.relay(nats.Header{
						"Envoy-Stream-Id": {"stream-A"}, "Envoy-Stream-Seq": {"1"},
						"Envoy-Subject": {DeliverSubjectPrefix + "close-test"},
					}, []byte(`{"event_id":"event-1"}`), func(string) {})
				}
			}
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("control: work did not block")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			if err := session.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Close with blocked %s = %v, want deadline", work, err)
			}
			select {
			case instance := <-deleted:
				if instance != session.clientInstanceID {
					t.Fatalf("DELETE instance = %q, want old instance", instance)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("blocked work prevented deregistration")
			}
			mu.Lock()
			got := current
			mu.Unlock()
			if got != "" {
				t.Fatalf("old registration remains after DELETE: %q", got)
			}
			replacement, err := OpenSession(context.Background(), listener, &SessionConfig{SessionID: "close-test", NATSURL: natsServer.url()})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = replacement.Close(context.Background()) }()
			releaseOnce.Do(func() { close(release) })
			select {
			case instance := <-deleted:
				if instance != session.clientInstanceID {
					t.Fatalf("final DELETE instance = %q, want old instance", instance)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("cleanup did not finish after blocked work ended")
			}
			mu.Lock()
			got = current
			mu.Unlock()
			if got != replacement.clientInstanceID {
				t.Fatalf("replacement registration = %q, want %q", got, replacement.clientInstanceID)
			}
		})
	}
}
