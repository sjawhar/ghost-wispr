package session

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// TestTwoFlushesAtOnceStoreTheWordsInTheOrderSpoken fails if a flush that
// took later words can store them before a flush that took earlier ones has
// stored its own. Two flushes run at once when the end of a session opens the
// next with the words spoken during the end (openWaitingSession) as Deepgram
// ends another utterance: a resume during a pause's end sends every word
// after the press that way. The control is the same two flushes one after
// the other.
func TestTwoFlushesAtOnceStoreTheWordsInTheOrderSpoken(t *testing.T) {
	for _, atOnce := range []bool{false, true} {
		name := "control: the second flush after the first has stored its words"
		if atOnce {
			name = "the second flush while the first stores its words"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := newStoreMock()
			manager := NewManager(store, &recorderMock{}, nil, nil, NewDetector(time.Hour), 0)
			id, err := manager.ManualStartSession(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := manager.MessageKept(liveResult(t, true, false, "Alpha", "Bravo")); err != nil {
				t.Fatal(err)
			}
			// Hold the first append only: the second flush's append must not
			// wait behind this hook, only behind the first flush.
			entered, release := make(chan struct{}), make(chan struct{})
			var appends atomic.Int32
			store.appendHook = func() {
				if appends.Add(1) == 1 {
					close(entered)
					<-release
				}
			}
			first := make(chan error, 1)
			go func() { first <- manager.UtteranceEnd(nil) }()
			<-entered
			second := make(chan error, 1)
			charlie := timedResult(t, true, true, 2*time.Second, "Charlie")
			speak := func() {
				_, err := manager.MessageKept(charlie)
				second <- err
			}
			if atOnce {
				go speak()
				// The second flush either stores its word now, while the first
				// is held, or waits for the first: give it the time to store.
				select {
				case err := <-second:
					second <- err
				case <-time.After(200 * time.Millisecond):
				}
				close(release)
			} else {
				close(release)
				if err := <-first; err != nil {
					t.Fatal(err)
				}
				first <- nil
				speak()
			}
			for _, done := range []chan error{first, second} {
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("a flush did not return")
				}
			}
			if text := segmentText(t, store, id); text != "Alpha Bravo Charlie" {
				t.Fatalf("the session %s holds %q, want %q, the order the words were spoken", id, text, "Alpha Bravo Charlie")
			}
		})
	}
}
