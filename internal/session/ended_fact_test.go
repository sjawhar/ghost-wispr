package session

import (
	"context"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/meeting"
)

// TestEveryEndIsToldInTheStreamAfterItsWords fails if a session that ends,
// kept or discarded as too short, is not told to the meeting voice once
// (meeting.Ended) with its id, after the result whose words it stored; or if
// a discarded one is not then told as deleted (meeting.Deleted), after its
// end and its close, or a kept one is: the voice drops an ended meeting's
// held results, and refuses a call still waiting in a deleted one.
func TestEveryEndIsToldInTheStreamAfterItsWords(t *testing.T) {
	for name, minSegments := range map[string]int{"kept": 0, "discarded as too short": 2} {
		t.Run(name, func(t *testing.T) {
			store := newStoreMock()
			manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), minSegments)
			var mu sync.Mutex
			var facts []Fact
			manager.SetMeetingSink(func(f Fact) {
				mu.Lock()
				facts = append(facts, f)
				mu.Unlock()
			})

			if err := manager.ensureSessionStarted(time.Now().UTC()); err != nil {
				t.Fatalf("start session: %v", err)
			}
			sessionID := manager.currentSession()
			final := spoken("one segment")
			final.IsFinal = true
			if _, err := manager.MessageKept(final); err != nil {
				t.Fatalf("MessageKept: %v", err)
			}
			if err := manager.endCurrentSession(context.Background()); err != nil {
				t.Fatalf("end session: %v", err)
			}

			store.mu.Lock()
			status := store.status[sessionID]
			store.mu.Unlock()
			discarded := minSegments > 0
			if want := map[bool]string{false: "ended", true: "discarded"}[discarded]; status != want {
				t.Fatalf("control: the session is %q once its end returned, want %q", status, want)
			}
			if !discarded {
				if text := wordsOfSegments(t, store, sessionID); !slices.Equal(text, []string{"one segment"}) {
					t.Fatalf("control: the session stored %q, want the one result's words", text)
				}
			}

			mu.Lock()
			got := slices.Clone(facts)
			mu.Unlock()
			at := func(want Fact) []int {
				var where []int
				for i, f := range got {
					if reflect.DeepEqual(f, want) {
						where = append(where, i)
					}
				}
				return where
			}
			words := slices.IndexFunc(got, func(f Fact) bool {
				slot, ok := f.(*ResultFact)
				if !ok {
					return false
				}
				kept, _, _, ready := slot.Result()
				return ready && kept != nil
			})
			ended, closed, deleted := at(meeting.Ended{Session: sessionID}), at(meeting.Closed{Session: sessionID}), at(meeting.Deleted{Session: sessionID})
			if words < 0 {
				t.Fatalf("control: the stream %v holds no kept result of the end's words", describeFacts(got))
			}
			if len(ended) != 1 || ended[0] < words {
				t.Errorf("the stream is %v: want one end of %s, after the result whose words it stored", describeFacts(got), sessionID)
			}
			if !discarded {
				if len(deleted) != 0 {
					t.Errorf("the stream is %v: a kept session was told as deleted", describeFacts(got))
				}
				return
			}
			if len(ended) != 1 || len(closed) != 1 || len(deleted) != 1 || deleted[0] < ended[0] || deleted[0] < closed[0] {
				t.Errorf("the stream is %v: want %s told as deleted once, after its end and its close", describeFacts(got), sessionID)
			}
		})
	}
}

// wordsOfSegments is the text of session id's segments in store, in order.
func wordsOfSegments(t *testing.T, store *storeMock, id string) []string {
	t.Helper()
	segments, err := store.GetSegments(id)
	if err != nil {
		t.Fatal(err)
	}
	text := make([]string, len(segments))
	for i, s := range segments {
		text[i] = s.Text
	}
	return text
}
