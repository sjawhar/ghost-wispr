package voice

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
)

// queuedEffects is how many writes wait on the loop's queue.
func queuedEffects(l *Loop) int {
	l.effects.mu.Lock()
	defer l.effects.mu.Unlock()
	return len(l.effects.fs)
}

// holdTheQueue holds the loop's queue until release closes: it returns once
// the queue runs its blocker, so what is pushed after it waits.
func holdTheQueue(t *testing.T, l *Loop, release <-chan struct{}) {
	t.Helper()
	running := make(chan struct{})
	l.effects.push(func() {
		close(running)
		<-release
	})
	select {
	case <-running:
	case <-time.After(testWait):
		t.Fatal("the loop's queue did not run the blocker")
	}
}

// endBehindTheQueue ends recorder session sessionID as the session manager
// does: its wait for the loop (BeforeSessionEnd), then the end's clearing
// write. With the loop's queue held (holdTheQueue), it returns once the end
// has run or the wait has queued its marker behind what the queue holds.
// ended closes when the end has run, with its error in *err.
func endBehindTheQueue(t *testing.T, r *loopRig, end func() error, err *error) (ended chan struct{}) {
	t.Helper()
	before := queuedEffects(r.l)
	ended = make(chan struct{})
	go func() {
		defer close(ended)
		r.l.BeforeSessionEnd("sess-1")
		*err = end()
	}()
	deadline := time.Now().Add(testWait)
	for queuedEffects(r.l) == before {
		select {
		case <-ended:
			return ended
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the end neither ran nor queued its wait for the loop")
		}
		time.Sleep(time.Millisecond)
	}
	return ended
}

// TestAMessageTheVoiceSaidBeforeTheEndGetsNoNotice fails if a held message
// the voice said, whose clear still waits on the loop's queue when the
// meeting ends, gets "nobody heard it": the end waits for the loop's queued
// writes before its clearing write (BeforeSessionEnd), so the clear runs
// first. The control has the clear run before the end.
func TestAMessageTheVoiceSaidBeforeTheEndGetsNoNotice(t *testing.T) {
	runParallel(t)
	for _, blocked := range []bool{false, true} {
		name := "control: the clear ran before the end"
		if blocked {
			name = "the clear waits on the loop's queue when the meeting ends"
		}
		t.Run(name, func(t *testing.T) {
			store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
			recordMeeting(t, store, "sess-1")
			envoyFake := &noticeEnvoy{}
			r := newLoopRig(t, true, func(c *LoopConfig, _ *loopRig) {
				c.Recorder = store
				c.Red = func() bool { return true }
				c.Unheard = openNotices(t, store, envoyFake)
			})
			c := r.wake("check the bridge")
			m := message()
			m.IssuedAt = r.clock.Now()
			if err := r.l.Deliver(context.Background(), m); err != nil {
				t.Fatal(err)
			}
			drainRecord(t, r)
			r.clock.Advance(time.Second)
			release := make(chan struct{})
			free := sync.OnceFunc(func() { close(release) })
			t.Cleanup(free)
			if blocked {
				holdTheQueue(t, r.l, release)
			}
			c.send(TalkEvent{Kind: SpeechStarted, Speech: 901})
			c.send(TalkEvent{Kind: Said, Speech: 901, Fragment: "a", Text: "The bridge is ready."})
			c.send(TalkEvent{Kind: Delivered, Speech: 901, Fragments: []string{"a"}, Outcome: OutcomeConfirmed})
			c.send(TalkEvent{Kind: SpeechEnded, Speech: 901})
			c.barrier(t)
			if !blocked {
				drainRecord(t, r)
			}
			var endErr error
			ended := endBehindTheQueue(t, r, func() error {
				return store.EndSession("sess-1", loopBase.Add(time.Minute), "", "")
			}, &endErr)
			free()
			select {
			case <-ended:
			case <-time.After(testWait):
				t.Fatal("the end did not run once the loop's queue was free")
			}
			if endErr != nil {
				t.Fatal(endErr)
			}
			r.endSession()
			if len(envoyFake.stored) != 0 {
				t.Fatalf("the agent whose message the voice said got %v, want no notice", envoyFake.stored)
			}
		})
	}
}

// TestTheEndWaitsForTheLoopFiveSecondsAtMost fails if the end's wait for a
// loop whose queue is held does not end after 5 s on the loop's clock, or
// ends sooner, or ends without a warning that names the session, or with
// the message's words in it: a stuck write would hold the meeting's end, and
// the next meeting, for good.
func TestTheEndWaitsForTheLoopFiveSecondsAtMost(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	holdTheQueue(t, r.l, release)
	var ended error
	waited := endBehindTheQueue(t, r, func() error { return nil }, &ended)
	// 5 s is the bound the end's wait was given (round 10 item 4), written
	// here as a literal so a change of sessionEndFlushWait fails this test.
	r.clock.Advance(5*time.Second - time.Millisecond)
	select {
	case <-waited:
		t.Fatal("the end went on before 5 s had passed on the loop's clock")
	case <-time.After(50 * time.Millisecond):
	}
	r.clock.Advance(time.Millisecond)
	select {
	case <-waited:
	case <-time.After(testWait):
		t.Fatal("the end still waits for the loop after 5 s on its clock")
	}
	logs := r.logsNow()
	warned := slices.IndexFunc(logs, func(line string) bool {
		return strings.HasPrefix(line, "voice: warning: the end of session sess-1 went on after 5s")
	})
	if warned < 0 {
		t.Fatalf("the loop logged %q, want a warning that names the session", logs)
	}
	if strings.Contains(logs[warned], message().Text) {
		t.Errorf("the warning %q holds the message's words", logs[warned])
	}
}

// TestALoopEffectThatCallsTheManagerRunsWhileTheEndWaits fails if the
// session manager waits for the loop with its own lock held: a queued loop
// write that calls the manager would then wait for the end, and the end for
// it, until the 5 s bound. With the lock free, the write runs during the
// end's wait, and the end goes on at once, with no warning.
func TestALoopEffectThatCallsTheManagerRunsWhileTheEndWaits(t *testing.T) {
	runParallel(t)
	store := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
	manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	var logMu sync.Mutex
	var logs []string
	loop := newLoop(&LoopConfig{Recorder: store}, loopOptions{syncJournal: true, logf: func(format string, args ...any) {
		logMu.Lock()
		defer logMu.Unlock()
		logs = append(logs, format)
	}})
	t.Cleanup(loop.Close)
	waiting := make(chan struct{})
	manager.SetBeforeSessionEndHook(func(id string) {
		close(waiting)
		loop.BeforeSessionEnd(id)
	})
	if _, err := manager.ManualStartSession(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	called := make(chan struct{})
	loop.effects.push(func() {
		<-waiting
		manager.ActiveSession()
		close(called)
	})
	// Under the 5 s bound (round 10 item 4), as a literal: an end that waits
	// for the write, and the write for the end, would reach it.
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	ended := make(chan error, 1)
	go func() { ended <- manager.ForceEndSession(ctx) }()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("the end and a loop write that calls the manager wait for each other")
	}
	select {
	case <-called:
	default:
		t.Fatal("the end went on before the loop's queued write ran")
	}
	loop.Close()
	logMu.Lock()
	defer logMu.Unlock()
	if warned := slices.IndexFunc(logs, func(line string) bool { return strings.Contains(line, "went on") }); warned >= 0 {
		t.Errorf("the loop logged %q, want no warning", logs[warned])
	}
}
