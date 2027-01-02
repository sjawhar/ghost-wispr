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
// outlasts that limit: the stop must end the end's context there, and return
// the limit's error, also when the cut ended the work before the stop woke.
// In the third, the work runs on no end context: the stop gives up on it at
// its deadline, as on any work that does not stop when it is cancelled. In
// the fourth, the end finishes within the grace and releases its context
// while its work goes on: the stop gives up on that work then, with the
// deadline's error.
func TestAnEndContextLastsUntilTheStopsLimit(t *testing.T) {
	const deadline, grace = 10 * time.Second, 30 * time.Second
	for _, c := range []struct {
		name                      string
		onEnd, outlasts, releases bool
		want                      time.Duration
		wantErr                   error
	}{
		{"the end finishes past the deadline, within the grace", true, false, false, deadline + grace/2, nil},
		{"the end outlasts the grace", true, true, false, deadline + grace, context.DeadlineExceeded},
		{"other work is given up at the deadline", false, false, false, deadline, context.DeadlineExceeded},
		{"the end finishes within the grace, and its work goes on", true, false, true, deadline + grace/3, context.DeadlineExceeded},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager := NewManager(newStoreMock(), nil, nil, nil, NewDetector(time.Hour), 0)
				manager.SetStoredWordsGrace(grace)
				if !c.onEnd {
					// A pause's end that returned before the stop: the stop
					// no longer counts it.
					_, release := manager.EndContext(context.Background())
					release()
				}
				end, release := context.Background(), func() {}
				if c.onEnd {
					app, stopApp := context.WithCancel(context.Background())
					end, release = manager.EndContext(app)
					defer release()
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
						switch {
						case c.outlasts:
							<-end.Done()
						case c.releases:
							select {
							case <-time.After(deadline + grace/3):
							case <-quit:
							}
							release()
							select {
							case <-time.After(grace / 3):
							case <-quit:
							}
						default:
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
				if took != c.want || !errors.Is(err, c.wantErr) {
					t.Errorf("the stop returned %v after %v, want %v after %v", err, took, c.wantErr, c.want)
				}
				// The stop gives up on work that runs on no live end context.
				givenUp := !c.onEnd || c.releases
				select {
				case endErr := <-returned:
					if givenUp {
						t.Fatalf("the work returned (%v) before the stop gave up on it, %v into the stop", endErr, took)
					}
					if !c.outlasts && endErr != nil {
						t.Errorf("the end's context ended (%v) before the end returned, %v into the stop", endErr, took)
					}
				default:
					if !givenUp {
						t.Fatalf("the end still runs once the stop returned (%v), %v into it", err, took)
					}
				}
			})
		})
	}
}

// TestTheStopEndsEveryEndContextWhenItReturns fails if a session end's
// context (EndContext) made before the shutdown's wait (StopBackground), or
// after it, is still live once the wait has returned, or if releasing the
// contexts more than once miscounts them: a pause's end on such a context
// would go on while the store closes, and the stop would wait for contexts
// nobody holds. Here the wait has nothing to wait for, and returns at once,
// long before its limit.
func TestTheStopEndsEveryEndContextWhenItReturns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := NewManager(newStoreMock(), nil, nil, nil, NewDetector(time.Hour), 0)
		end, release := manager.EndContext(context.Background())
		defer release()
		if err := manager.StopBackground(context.Background()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if end.Err() == nil {
			t.Error("the end context made before the stop is still live once the stop returned")
		}
		late, releaseLate := manager.EndContext(context.Background())
		defer releaseLate()
		synctest.Wait()
		if late.Err() == nil {
			t.Error("an end context made after the stop returned is still live")
		}
		release()
		release()
		releaseLate()
		releaseLate()
		manager.mu.Lock()
		live := manager.endsLive
		manager.mu.Unlock()
		if live != 0 {
			t.Errorf("%d end contexts count as live once each was released twice, want 0", live)
		}
	})
}
