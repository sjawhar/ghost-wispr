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
		case "GET /api/v2/users":
			reads.Add(1)
			entered <- struct{}{}
			select {
			case <-release:
				_, _ = w.Write([]byte(`{"items":[{"login":"sam@example.test","name":null}],"total":1,"limit":200,"offset":0}`))
			case <-r.Context().Done():
			}
		case "POST /api/v2/issues/TEST-1/asks":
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
	if firstResult.Status != StatusCancelled || secondResult.Status != StatusRefused {
		t.Fatalf("first=%+v duplicate=%+v; want cancelled and refused", firstResult, secondResult)
	}
	if reads.Load() != 1 {
		t.Fatalf("duplicate started %d lookups", reads.Load())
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
	if len(rig.writer.asks) != 0 {
		t.Fatal("cancelled lookups wrote an ask")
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
	if len(rig.writer.asks) != 0 {
		t.Fatal("superseded lookup wrote an ask")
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
			if len(rig.writer.asks) != 0 {
				t.Fatalf("duplicate %s wrote an ask", tc.name)
			}
		})
	}
}
