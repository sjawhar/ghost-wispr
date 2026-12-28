package session

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestAnEndOfOneSessionEndsNoOther fails if ForceEndSessionOf ends a session
// other than the one it names, or one with no name. A capture pause ends the
// session it paused so (cmd/ghost-wispr's settleCapturePause): its gate can
// open while another end of that session waits before its clearing write, and
// the session the words after the resume open is not the pause's to end.
func TestAnEndOfOneSessionEndsNoOther(t *testing.T) {
	ctx := context.Background()
	manager := NewManager(newStoreMock(), &recorderMock{}, nil, nil, NewDetector(time.Hour), 0)
	first, err := manager.ManualStartSession(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.ForceEndSession(ctx); err != nil {
		t.Fatal(err)
	}
	second, err := manager.ManualStartSession(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.ForceEndSessionOf(ctx, first); !errors.Is(err, ErrNoActiveSession) {
		t.Errorf("the end of the ended session %s returned %v, want ErrNoActiveSession", first, err)
	}
	if err := manager.ForceEndSessionOf(ctx, ""); !errors.Is(err, ErrNoActiveSession) {
		t.Errorf("the end of no session returned %v, want ErrNoActiveSession", err)
	}
	if id, _ := manager.ActiveSession(); id != second {
		t.Fatalf("after the ends of other sessions the current session is %q, want %s", id, second)
	}
	if err := manager.ForceEndSessionOf(ctx, second); err != nil {
		t.Fatalf("control: the end of the current session %s: %v", second, err)
	}
	if id, _ := manager.ActiveSession(); id != "" {
		t.Fatalf("control: after the end of %s the current session is %q, want none", second, id)
	}
}

// prerollHolds is recorderMock that counts its preroll holds (HoldPreroll)
// and their releases (ReleasePreroll).
type prerollHolds struct {
	*recorderMock
	holds, releases atomic.Int32
}

func (r *prerollHolds) HoldPreroll(time.Duration) { r.holds.Add(1) }

func (r *prerollHolds) ReleasePreroll() { r.releases.Add(1) }

// TestWordsAfterAResumeDuringAFailedEndWaitForTheNextSession fails if a word
// spoken after capture resumed onto a paused session lands in that session
// when its end fails, or opens no session once a retry ends it. A pause's
// gate opens once the paused session's end waits before its clearing write
// (cmd/ghost-wispr's captureGate.openAfter), and stays open to a resume
// after that end failed; a failed write would otherwise unseal the session
// for the words spoken after the resume. The control is a failed end of a
// session whose capture never paused, which leaves the session open to
// words, as before.
func TestWordsAfterAResumeDuringAFailedEndWaitForTheNextSession(t *testing.T) {
	const (
		duringTheWait = "capture resumed while the end waited before its clearing write"
		afterTheEnd   = "capture resumed after the end failed"
		neverPaused   = "control: a failed end of a session whose capture never paused"
	)
	for _, when := range []string{duringTheWait, afterTheEnd, neverPaused} {
		t.Run(when, func(t *testing.T) {
			ctx := context.Background()
			store := newStoreMock()
			manager := NewManager(store, &recorderMock{}, nil, nil, NewDetector(time.Hour), 0)
			paused, err := manager.ManualStartSession(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			if when != neverPaused {
				manager.PauseCapture()
			}
			resume := func() {
				if when != neverPaused {
					manager.ResumeCapture()
				}
				if _, err := manager.MessageKept(liveResult(t, true, true, "After", "the", "resume.")); err != nil {
					t.Error(err)
				}
			}
			var once sync.Once
			manager.SetBeforeSessionEndHook(func(string) {
				if when == duringTheWait {
					once.Do(resume)
				}
			})
			store.mu.Lock()
			store.endSessionErr = errors.New("disk I/O error")
			store.mu.Unlock()
			if err := manager.ForceEndSessionOf(ctx, paused); err == nil {
				t.Fatal("control: the end whose write the store refused succeeded")
			}
			if when != duringTheWait {
				resume()
			}
			if when == neverPaused {
				if text := segmentText(t, store, paused); text != "After the resume." {
					t.Fatalf("control: the session %s whose end failed with its capture never paused got %q, want the words spoken after it", paused, text)
				}
				return
			}
			if _, err := manager.MessageKept(liveResult(t, true, true, "And", "more.")); err != nil {
				t.Fatal(err)
			}
			if err := manager.UtteranceEnd(nil); err != nil {
				t.Fatal(err)
			}
			if text := segmentText(t, store, paused); text != "" {
				t.Fatalf("the paused session %s, whose end failed, got %q, want none of the words spoken after the resume", paused, text)
			}
			store.mu.Lock()
			store.endSessionErr = nil
			store.mu.Unlock()
			if err := manager.ForceEndSessionOf(ctx, paused); err != nil {
				t.Fatalf("the retry of the end: %v", err)
			}
			next, _ := manager.ActiveSession()
			if next == "" || next == paused {
				t.Fatalf("after the retry ended %s the current session is %q, want a new one with the words spoken after the resume", paused, next)
			}
			if text := segmentText(t, store, next); text != "After the resume. And more." {
				t.Fatalf("the next session %s got %q, want %q", next, text, "After the resume. And more.")
			}
		})
	}
}

// TestAWordWhileAFailedEndKeepsTheSealHoldsThePreroll fails if, while a
// failed end keeps a paused session sealed after capture resumed onto it, a
// word heard holds no preroll for the next session's recording, or audio
// Deepgram finalized with no words leaves that hold in place. The session
// takes no words then, as while it ends, so the recorder keeps the audio as
// it does between sessions. The control is the same words after a failed end
// of a session whose capture never paused: the session takes them, and
// nothing is held.
func TestAWordWhileAFailedEndKeepsTheSealHoldsThePreroll(t *testing.T) {
	for _, resumed := range []bool{false, true} {
		name := "control: a failed end of a session whose capture never paused"
		if resumed {
			name = "capture resumed while the end waited before its clearing write"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := newStoreMock()
			recorder := &prerollHolds{recorderMock: &recorderMock{}}
			manager := NewManager(store, recorder, nil, nil, NewDetector(time.Hour), 0)
			paused, err := manager.ManualStartSession(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			if resumed {
				manager.PauseCapture()
				manager.SetBeforeSessionEndHook(func(string) { manager.ResumeCapture() })
			}
			store.mu.Lock()
			store.endSessionErr = errors.New("disk I/O error")
			store.mu.Unlock()
			if err := manager.ForceEndSessionOf(ctx, paused); err == nil {
				t.Fatal("control: the end whose write the store refused succeeded")
			}
			holds, releases := recorder.holds.Load(), recorder.releases.Load()
			if _, err := manager.MessageKept(liveResult(t, false, false, "Hello")); err != nil {
				t.Fatal(err)
			}
			held := recorder.holds.Load() - holds
			if _, err := manager.MessageKept(liveResult(t, true, true)); err != nil {
				t.Fatal(err)
			}
			released := recorder.releases.Load() - releases
			want := int32(0)
			if resumed {
				want = 1
			}
			if held != want || released != want {
				t.Fatalf("a word heard, then audio finalized with no words, held the preroll %d times and released it %d times, want %d and %d", held, released, want, want)
			}
		})
	}
}
