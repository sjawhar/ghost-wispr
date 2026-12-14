package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
)

// A repeated Live call must not replace the first lookup's cancellation handle.
func TestDuplicateAskCallCannotWriteAfterCancellation(t *testing.T) {
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	posts := make(chan string, 2)
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/people":
			reads.Add(1)
			entered <- struct{}{}
			select {
			case <-release:
				_, _ = w.Write([]byte(`[{"name":null,"email":"sam@example.test"}]`))
			case <-r.Context().Done():
			}
		case "POST /api/v1/issues/TEST-1/asks":
			var body struct {
				AskedOf string `json:"asked_of"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			posts <- body.AskedOf
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"ask-1","waiting_on_person":"sam@example.test"}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	client, err := dispatch.NewClient(server.URL, "token", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	client.SetActorSource(func() string { return "pi" })
	rig := newRunnerRig(t)
	rig.set.actConfig.Records = client
	rig.set.actConfig.Writer = client
	call := Call{ID: "same-call", Name: "ask_person", SessionID: "meeting", Exchange: 1,
		Args: json.RawMessage(`{"issue":"TEST-1","person":"Sam","question":"Ready?"}`)}
	first, second := make(chan Result, 1), make(chan Result, 1)
	go func() { first <- rig.set.Run(context.Background(), call) }()
	receive(t, entered)
	go func() { second <- rig.set.Run(context.Background(), call) }()

	var secondResult Result
	secondReady := false
	select {
	case secondResult = <-second:
		secondReady = true
	case <-entered: // The old code installed a second lookup before returning.
	case <-time.After(3 * time.Second):
		unblock()
		t.Fatal("neither duplicate refusal nor a second lookup arrived")
	}
	rig.set.Cancel(call.ID)
	if !secondReady {
		secondResult = receive(t, second)
	}
	unblock()
	firstResult := receive(t, first)
	if firstResult.Status == StatusHeld {
		// Exercise the actual failure, not just the state of the fake directory.
		end, window := rig.readback(t)
		window <- end.Add(10 * time.Second)
		select {
		case recipient := <-posts:
			t.Fatalf("cancelled call posted an ask for %q", recipient)
		case <-time.After(3 * time.Second):
			t.Fatal("cancelled call reached read-back")
		}
	}
	if firstResult.Status != StatusCancelled || secondResult.Status != StatusRefused {
		t.Fatalf("first=%+v duplicate=%+v; want cancelled and refused", firstResult, secondResult)
	}
	if reads.Load() != 1 || rig.set.Busy() {
		t.Fatalf("duplicate started %d lookups or left an act", reads.Load())
	}
	select {
	case sentence := <-rig.speaker.sentences:
		t.Fatalf("cancelled call produced a read-back: %q", sentence)
	default:
	}
	select {
	case recipient := <-posts:
		t.Fatalf("cancelled call posted an ask for %q", recipient)
	default:
	}
}

type delayedPeople struct {
	fakeRecords
	entered chan struct{}
	release <-chan struct{}
}

func (d delayedPeople) People(context.Context, string) ([]dispatch.Person, error) {
	d.entered <- struct{}{}
	<-d.release // A late directory response may ignore cancellation.
	return []dispatch.Person{{Email: "sam@example.test"}}, nil
}

func TestTwoOutstandingAskLookupsBothCancel(t *testing.T) {
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	rig := newRunnerRig(t)
	rig.set.actConfig.Records = delayedPeople{entered: entered, release: release}
	results := make(chan Result, 2)
	for _, id := range []string{"first", "second"} {
		go func(id string) {
			results <- rig.set.Run(context.Background(), Call{ID: id, Name: "ask_person", SessionID: "meeting",
				Args: json.RawMessage(`{"issue":"TEST-1","person":"Sam","question":"Ready?"}`)})
		}(id)
	}
	receive(t, entered)
	receive(t, entered)
	rig.set.Cancel("first")
	rig.set.Cancel("second")
	unblock()
	for range 2 {
		if result := receive(t, results); result.Status != StatusCancelled {
			t.Fatalf("cancelled lookup admitted: %+v", result)
		}
	}
	if rig.set.Busy() || len(rig.writer.asks) != 0 {
		t.Fatal("cancelled lookups queued or wrote an ask")
	}
	select {
	case sentence := <-rig.speaker.sentences:
		t.Fatalf("cancelled lookups produced a read-back: %q", sentence)
	default:
	}
}

func TestSupersededAskLookupCannotBeAdmitted(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	rig := newRunnerRig(t)
	rig.set.actConfig.Records = delayedPeople{entered: entered, release: release}
	result := make(chan Result, 1)
	go func() {
		result <- rig.set.Run(context.Background(), Call{ID: "same", Name: "ask_person", SessionID: "meeting",
			Args: json.RawMessage(`{"issue":"TEST-1","person":"Sam","question":"Ready?"}`)})
	}()
	receive(t, entered)
	rig.set.mu.Lock()
	rig.set.calls["same"] = &runningCall{cancel: func() {}}
	rig.set.mu.Unlock()
	unblock()
	if got := receive(t, result); got.Status != StatusCancelled {
		t.Fatalf("superseded lookup admitted: %+v", got)
	}
	if rig.set.Busy() || len(rig.writer.asks) != 0 {
		t.Fatal("superseded lookup queued or wrote an ask")
	}
}

func TestOtherFunctionCannotReplacePendingAskLookup(t *testing.T) {
	for _, tc := range []struct {
		name string
		args json.RawMessage
	}{
		{"comment", json.RawMessage(`{"issue":"TEST-1","body":"note"}`)},
		{"dispatch_read", json.RawMessage(`{"ref":"dispatch://TEST-1"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entered := make(chan struct{}, 1)
			release := make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			defer unblock()
			rig := newRunnerRig(t)
			rig.set.actConfig.Records = delayedPeople{entered: entered, release: release}
			registerReadHandlers(rig.set, rig.set.actConfig)
			result := make(chan Result, 1)
			go func() {
				result <- rig.set.Run(context.Background(), Call{ID: "same", Name: "ask_person", SessionID: "meeting",
					Args: json.RawMessage(`{"issue":"TEST-1","person":"Sam","question":"Ready?"}`)})
			}()
			receive(t, entered)
			duplicate := rig.set.Run(context.Background(), Call{ID: "same", Name: tc.name, SessionID: "meeting", Args: tc.args})
			rig.set.Cancel("same")
			unblock()
			first := receive(t, result)
			if duplicate.Status != StatusRefused || first.Status != StatusCancelled {
				t.Fatalf("duplicate %s=%+v first=%+v; want refused and cancelled", tc.name, duplicate, first)
			}
			if rig.set.Busy() || len(rig.writer.asks) != 0 {
				t.Fatalf("duplicate %s queued or wrote an ask", tc.name)
			}
			select {
			case sentence := <-rig.speaker.sentences:
				t.Fatalf("duplicate %s produced a read-back: %q", tc.name, sentence)
			default:
			}
		})
	}
}

func TestDuplicateAskWhileReadBackPendingIsRefused(t *testing.T) {
	rig := newRunnerRig(t)
	rig.set.actConfig.Records = actRecords{}
	call := Call{ID: "same", Name: "ask_person", SessionID: "meeting",
		Args: json.RawMessage(`{"issue":"TEST-1","person":"sam@example.test","question":"Ready?"}`)}
	if got := rig.set.Run(context.Background(), call); got.Status != StatusHeld {
		t.Fatalf("first ask: %+v", got)
	}
	receive(t, rig.speaker.sentences) // The first read-back is still blocked.
	duplicate := rig.set.Run(context.Background(), call)
	rig.set.Cancel(call.ID)
	rig.cancel()
	if duplicate.Status != StatusRefused {
		t.Fatalf("duplicate during read-back was not refused: %+v", duplicate)
	}
	if len(rig.writer.asks) != 0 {
		t.Fatalf("duplicate wrote an ask: %+v", rig.writer.asks)
	}
}
