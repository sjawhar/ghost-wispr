package voice

import (
	"errors"
	"runtime"
	"testing"
	"time"
	"weak"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

// This uses real Output, not a Speaker that invents or drops callbacks.
// The device fails to open after a Write has queued its frame. Such a
// playback never starts a speech, so neither a start nor an end is emitted.
// From review 6007067736 of #143, which found eight such exchanges kept in
// the Supervisor's floor history. Attribution is by the playback's owner now
// (audio.SpeechEvent.Owner), and the Supervisor keeps no history: the
// failed exchanges must report no speech, none is spoken, and every one of
// them must be collectable once it ended (review 6007806985 asked that the
// retention check stay a retention check).
func TestReviewDeviceUnavailableHistory(t *testing.T) {
	runParallel(t)
	for _, queued := range []bool{false, true} {
		name := "control_no_audio_queued"
		if queued {
			name = "device_open_fails_after_audio_queued"
		}
		t.Run(name, func(t *testing.T) {
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
				return nil, 0, errors.New("review: speaker device unavailable")
			}})
			t.Cleanup(func() { _ = out.Close() })
			var q *reviewOutputReports
			r := newRigWith(t, newFakeConcierge(), func(cfg *SupervisorConfig, r *rig) {
				q = &reviewOutputReports{Speaker: SpeakerOf(out), fake: r.speaker, holding: true, seen: make(chan audio.SpeechEvent, 16)}
				cfg.Speaker = q
				cfg.Voice = func() (SupervisedVoice, error) { return drivingVoice{r.voice}, nil }
				cfg.IdleWait, cfg.FollowUpWait = time.Minute, time.Minute
			})
			t.Cleanup(q.release)
			const exchanges = 8
			var ended []weak.Pointer[exchange]
			for range exchanges {
				r.heard("Wispr, what is happening?", true, true)
				sess := r.waitSession()
				r.waitEvent("voice_exchange_started:sess-1")
				r.s.mu.Lock()
				ended = append(ended, weak.Make(r.s.ex))
				r.s.mu.Unlock()
				if queued {
					// Once an earlier open failed, the Output may refuse the
					// write itself: nothing is queued then either.
					pb := sess.x.Out.Begin()
					if err := pb.Write(t.Context(), make([]byte, 960), audio.AudioFormat{SampleRate: 24000, Channels: 1, Encoding: audio.EncodingPCM16}); err == nil {
						if err := pb.Drain(t.Context()); err == nil {
							t.Fatal("control: missing device did not fail Drain")
						}
					}
				}
				r.s.Stop("review: exchange ended after unavailable speaker")
				eventually(t, "the exchange closed", func() bool { _, _, closed := sess.state(); return closed })
			}
			r.heard("Wispr, what happens next?", true, true)
			silent := r.waitSession()
			r.waitEvent("voice_exchange_started:sess-1")
			r.s.Stop("review: silent successor ends")
			eventually(t, "silent successor closed", func() bool { _, _, closed := silent.state(); return closed })
			q.mu.Lock()
			reports := len(q.queue)
			q.mu.Unlock()
			t.Logf("ended=%d actual_Output_reports=%d", exchanges, reports)
			if reports != 0 {
				t.Fatal("control: an unavailable device unexpectedly reported speech")
			}
			q.release()
			if n := spokenCount(r); n != 0 {
				t.Errorf("voice_spoken %d times for exchanges whose speech never played", n)
			}
			// The test's fakes keep every exchange they saw: the fake
			// concierge each Exchange it heard or answered, whose Out holds
			// its exchange, and the fake voice each session. While they do,
			// every exchange must be alive: the positive control that the
			// weak pointers see a live exchange. Once they let go, what
			// remains is only what the Supervisor and the Output keep, and
			// that must be nothing: every exchange is collected within two
			// seconds, the time a goroutine still finishing an exchange's
			// close, on a loaded machine, can hold it.
			alive := func() int {
				runtime.GC()
				n := 0
				for _, w := range ended {
					if w.Value() != nil {
						n++
					}
				}
				return n
			}
			if n := alive(); n != exchanges {
				t.Fatalf("control: %d of %d exchanges alive while the test's fakes still hold them, want all", n, exchanges)
			}
			r.voice.mu.Lock()
			r.voice.sessions = nil
			r.voice.mu.Unlock()
			r.concierge.mu.Lock()
			r.concierge.heard, r.concierge.exchanges = nil, nil
			r.concierge.mu.Unlock()
			n := alive()
			for deadline := time.Now().Add(2 * time.Second); n != 0 && time.Now().Before(deadline); n = alive() {
				time.Sleep(10 * time.Millisecond)
			}
			runtime.KeepAlive(out)
			runtime.KeepAlive(r)
			if n != 0 {
				t.Errorf("%d of %d ended exchanges still reachable through the Supervisor or the Output two seconds after the unavailable speaker refused their audio", n, exchanges)
			}
		})
	}
}

// TestEndedExchangesAreNotKeptByTheirStoppedTimers fails if a timer an
// exchange stopped, its idle wait of a minute here, keeps the exchange
// reachable after it ended. The runtime keeps a stopped timer in its P's
// heap, its function with it, until the timer reaches the heap's head, a
// quarter of the heap's timers are stopped ones, or a timer's change makes
// it scan the heap: with the package's parallel tests' timers beside them,
// TestReviewDeviceUnavailableHistory found 1 of 8 ended exchanges kept (CI
// run 49788352667, and at d0598b21 before #290). The test holds each
// exchange's timers itself once the exchange ended, as the runtime may, so
// that the check does not hang on when the runtime clears them.
func TestEndedExchangesAreNotKeptByTheirStoppedTimers(t *testing.T) {
	runParallel(t)
	r := newRigWith(t, newFakeConcierge(), func(cfg *SupervisorConfig, r *rig) {
		cfg.Voice = func() (SupervisedVoice, error) { return drivingVoice{r.voice}, nil }
		cfg.IdleWait, cfg.FollowUpWait = time.Minute, time.Minute
	})
	const exchanges = 8
	var ended []weak.Pointer[exchange]
	var stopped []*time.Timer // what the runtime may still hold of each ended exchange
	for range exchanges {
		r.heard("Wispr, what is happening?", true, true)
		sess := r.waitSession()
		r.waitEvent("voice_exchange_started:sess-1")
		r.s.mu.Lock()
		ex := r.s.ex
		ended = append(ended, weak.Make(ex))
		r.s.mu.Unlock()
		r.s.Stop("review: exchange ended")
		eventually(t, "the exchange closed", func() bool { _, _, closed := sess.state(); return closed })
		r.s.mu.Lock()
		idle, turn := ex.idle, ex.timer
		r.s.mu.Unlock()
		if idle == nil {
			t.Fatal("control: the exchange has no idle wait")
		}
		if idle.Stop() {
			t.Fatal("control: the exchange's end left its idle wait running")
		}
		stopped = append(stopped, idle)
		if turn != nil {
			stopped = append(stopped, turn)
		}
	}
	r.heard("Wispr, what happens next?", true, true)
	silent := r.waitSession()
	r.waitEvent("voice_exchange_started:sess-1")
	r.s.Stop("review: silent successor ends")
	eventually(t, "silent successor closed", func() bool { _, _, closed := silent.state(); return closed })
	alive := func() int {
		runtime.GC()
		n := 0
		for _, w := range ended {
			if w.Value() != nil {
				n++
			}
		}
		return n
	}
	if n := alive(); n != exchanges {
		t.Fatalf("control: %d of %d exchanges alive while the test's fakes still hold them, want all", n, exchanges)
	}
	r.voice.mu.Lock()
	r.voice.sessions = nil
	r.voice.mu.Unlock()
	r.concierge.mu.Lock()
	r.concierge.heard, r.concierge.exchanges = nil, nil
	r.concierge.mu.Unlock()
	n := alive()
	for deadline := time.Now().Add(2 * time.Second); n != 0 && time.Now().Before(deadline); n = alive() {
		time.Sleep(10 * time.Millisecond)
	}
	runtime.KeepAlive(r)
	runtime.KeepAlive(stopped)
	if n != 0 {
		t.Errorf("%d of %d ended exchanges still reachable through their stopped timers two seconds after they ended", n, exchanges)
	}
}

// TestEndedLoopExchangesAreNotKeptByTheirStoppedTimers is
// TestEndedExchangesAreNotKeptByTheirStoppedTimers for the loop: it fails if
// a timer the loop stopped, the quiet of an exchange or the check or cap of
// a talk, keeps an exchange that ended, or its talk once gone, reachable. The
// test clock keeps every timer stopped before it ran, as Go's runtime may;
// the talk's cap, due two minutes after its exchange ended, is one of them.
// The fake voice keeps each conversation, and the fake function set each
// talk's act hooks: the test drops them, so that what remains is the loop's.
func TestEndedLoopExchangesAreNotKeptByTheirStoppedTimers(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, false, nil)
	r.clock.mu.Lock()
	r.clock.keeps = true
	r.clock.mu.Unlock()
	const exchanges = 4
	var exs []weak.Pointer[loopExchange]
	var talks []weak.Pointer[talk]
	for range exchanges {
		c := r.wake("what is happening?")
		r.l.mu.Lock()
		ex := r.l.ex
		tk := ex.talk
		r.l.mu.Unlock()
		exs, talks = append(exs, weak.Make(ex)), append(talks, weak.Make(tk))
		r.quiet()
		eventually(t, "the exchange's session to close", c.isClosed)
		eventually(t, "the exchange's talk to be gone", func() bool {
			r.l.mu.Lock()
			defer r.l.mu.Unlock()
			return tk.isGone && r.l.ex == nil
		})
	}
	r.clock.mu.Lock()
	stopped := len(r.clock.stopped)
	r.clock.mu.Unlock()
	if stopped < exchanges {
		t.Fatalf("control: the test clock kept %d stopped timers for %d exchanges", stopped, exchanges)
	}
	r.voice.mu.Lock()
	r.voice.talks = nil
	r.voice.mu.Unlock()
	r.tools.mu.Lock()
	r.tools.hooks = nil
	r.tools.mu.Unlock()
	alive := func() (n int) {
		runtime.GC()
		for i := range exs {
			if exs[i].Value() != nil {
				n++
			}
			if talks[i].Value() != nil {
				n++
			}
		}
		return n
	}
	n := alive()
	for deadline := time.Now().Add(2 * time.Second); n != 0 && time.Now().Before(deadline); n = alive() {
		time.Sleep(10 * time.Millisecond)
	}
	runtime.KeepAlive(r)
	if n != 0 {
		t.Errorf("%d of %d ended exchanges and gone talks still reachable two seconds after, through %d stopped timers", n, 2*exchanges, stopped)
	}
}
