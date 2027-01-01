package session

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// createPanicStore is storeMock whose first CreateSession panics when panics
// is set, as a session start's write can on a bug.
type createPanicStore struct {
	*storeMock
	panics  bool
	creates atomic.Int32
}

func (s *createPanicStore) CreateSession(id string, startedAt time.Time, opts ...storage.CreateOption) error {
	if s.creates.Add(1) == 1 && s.panics {
		panic("the session start's write panicked")
	}
	return s.storeMock.CreateSession(id, startedAt, opts...)
}

// TestAPanicInAFlushsClaimHoldsBackNoLaterFlush fails if a flush whose
// session start panics, inside a forced end whose caller recovers (net/http
// recovers a handler's panic), leaves the next flush unable to store its
// words: its words took their place in the order of words to store before
// the start, and must give it up. The start panics in the store's write, or
// in the recorder's start after it. The words of the flush that panicked may
// be lost. The control is a start that does not panic.
func TestAPanicInAFlushsClaimHoldsBackNoLaterFlush(t *testing.T) {
	for _, where := range []string{"", "the store's write", "the recorder's start"} {
		name := "control: the start does not panic"
		if where != "" {
			name = "the start panics in " + where
		}
		t.Run(name, func(t *testing.T) {
			store := &createPanicStore{storeMock: newStoreMock(), panics: where == "the store's write"}
			recorder := &recorderMock{}
			var starts atomic.Int32
			recorder.startHook = func() {
				if starts.Add(1) == 1 && where == "the recorder's start" {
					panic("the recorder's start panicked")
				}
			}
			manager := NewManager(store, recorder, nil, nil, NewDetector(time.Hour), 0)
			defer manager.detector.OnSpeech()
			if _, err := manager.MessageKept(liveResult(t, true, false, "First")); err != nil {
				t.Fatal(err)
			}
			ended := make(chan any, 1)
			go func() {
				defer func() { ended <- recover() }()
				_ = manager.ForceEndSession(context.Background())
			}()
			var recovered any
			select {
			case recovered = <-ended:
			case <-time.After(5 * time.Second):
				t.Fatal("the forced end did not return")
			}
			if (recovered != nil) != (where != "") {
				t.Fatalf("the forced end's caller recovered %v, want a panic only when the start panics", recovered)
			}
			next := make(chan error, 1)
			go func() {
				_, err := manager.MessageKept(timedResult(t, true, true, time.Second, "Next"))
				next <- err
			}()
			select {
			case err := <-next:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the next flush did not return within 5 s: it waits behind the words of the flush whose session start panicked, which nothing stores")
			}
			current, _ := manager.ActiveSession()
			if text := segmentText(t, store.storeMock, current); !strings.Contains(text, "Next") {
				t.Fatalf("the session %s holds %q, want the next flush's word", current, text)
			}
		})
	}
}
