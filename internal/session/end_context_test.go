package session

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// TestAnEndContextLastsUntilTheStopsLimit fails if a session end's context
// (EndContext) ends with the context it came from, the app's at shutdown, or
// at the stop's deadline, or if the stop (StopBackground) returns while such
// an end, run as its work, still runs within the stored-words grace past its
// deadline: the store would close under the end. In the second case the end
// outlasts that limit: the stop must end the end's context there, and return.
// In the third, the work runs on no end context: the stop gives up on it at
// its deadline, as on any work that does not stop when it is cancelled.
func TestAnEndContextLastsUntilTheStopsLimit(t *testing.T) {
	const deadline, grace = 10 * time.Second, 30 * time.Second
	for _, name := range []string{"the end finishes past the deadline, within the grace", "the end outlasts the grace", "other work is given up at the deadline"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager := NewManager(newStoreMock(), nil, nil, nil, NewDetector(time.Hour), 0)
				manager.SetStoredWordsGrace(grace)
				outlasts := name == "the end outlasts the grace"
				onEnd := name != "other work is given up at the deadline"
				if !onEnd {
					// A pause's end that returned before the stop: the stop
					// no longer counts it.
					_, release := manager.EndContext(context.Background())
					release()
				}
				end := context.Background()
				if onEnd {
					app, stopApp := context.WithCancel(context.Background())
					var cancel context.CancelFunc
					end, cancel = manager.EndContext(app)
					defer cancel()
					stopApp()
					if err := end.Err(); err != nil {
						t.Fatalf("the end's context ended with the app's: %v", err)
					}
				}
				began := time.Now()
				running := make(chan struct{})
				returned := make(chan error, 1) // the end's context's error once the work returned
				// A test that fails while the work runs ends it, so the bubble
				// ends with no goroutine left blocked.
				quit := make(chan struct{})
				defer close(quit)
				go func() {
					_ = manager.Run(context.Background(), func(context.Context) error {
						close(running)
						if outlasts {
							<-end.Done()
						} else {
							select {
							case <-time.After(deadline + grace/2):
							case <-quit:
							}
						}
						returned <- end.Err()
						return nil
					})
				}()
				<-running
				shutdown, cancelShutdown := context.WithTimeout(context.Background(), deadline)
				defer cancelShutdown()
				err := manager.StopBackground(shutdown)
				took := time.Since(began)
				synctest.Wait()
				select {
				case endErr := <-returned:
					if !onEnd {
						t.Fatalf("control: the work returned (%v) before the stop gave up on it, %v into the stop", endErr, took)
					}
					if !outlasts && endErr != nil {
						t.Errorf("the end's context ended (%v) before the end returned, %v into the stop", endErr, took)
					}
				default:
					if onEnd {
						t.Fatalf("the end still runs once the stop returned (%v), %v into it", err, took)
					}
				}
				want, wantErr := deadline+grace/2, error(nil)
				switch {
				case outlasts:
					want, wantErr = deadline+grace, context.DeadlineExceeded
				case !onEnd:
					want, wantErr = deadline, context.DeadlineExceeded
				}
				if took != want || !errors.Is(err, wantErr) {
					t.Errorf("the stop returned %v after %v, want %v after %v", err, took, wantErr, want)
				}
			})
		})
	}
}
