package dgagent

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent/dgagenttest"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// Sol's fifth review of PR #270 (round 5 at 62633786; probes in
// sol-pr270r5's review_r5_*_test.go), ported as permanent tests. His overlay
// paused the plain hold after it judged its speeches and before its own
// cut; pauseCutting is that place. At 62633786 an outside Cancel in that
// window became the hold's loss: the reply was held, and its words reached
// the next session through Seed.Held. The hold now holds only what the
// Output reports its own cut (CancelPlaybacks) ended.

// pausePair holds the session at pauseCutting and at pauseSettled, each the
// first time it gets there.
func pausePair(t *testing.T, s *session) (cutting, settled *pauser) {
	cutting = &pauser{reached: make(chan uint64, 1), resume: make(chan struct{})}
	settled = &pauser{reached: make(chan uint64, 1), resume: make(chan struct{})}
	t.Cleanup(cutting.release)
	t.Cleanup(settled.release)
	fn := pauseFunc(func(at pausePoint, sp *speech) {
		var p *pauser
		switch at {
		case pauseCutting:
			p = cutting
		case pauseSettled:
			p = settled
		}
		if p != nil {
			p.once.Do(func() { p.reached <- sp.id; <-p.resume })
		}
	})
	s.pause.Store(&fn)
	return cutting, settled
}

// TestReviewR5CancelAttribution fails if a plain hold, held after it judged
// its speeches and before its own Cancel, is credited with a loss another
// end caused there: an outside Cancel of the voice input, the Output's
// Close or the session's Close must leave the reply unknown. The plain-only
// control and a release in that window leave it held.
func TestReviewR5CancelAttribution(t *testing.T) {
	for _, action := range []string{"plain_control", "external_cancel", "output_close", "session_close", "release"} {
		t.Run(action, func(t *testing.T) {
			o, d := openSampleOutput(t, true)
			l := newTalkLog(t, o)
			s := o.conv.(*session)
			cutting, settled := pausePair(t, s)
			const words = "Words an outside cancellation must not hold."
			samples := samplePattern(0x3301, OutputRate*6/100)
			o.conn.ConversationText("assistant", words)
			o.conn.Audio(pcm16(samples...))
			o.conn.AgentAudioDone()
			waitDevice(t, d)
			l.barrier()
			eventually(t, "all of the reply's audio written", func() bool { return rvReply(o, 0).written == int64(len(samples)) })
			held := make(chan struct{})
			go func() { s.HoldAudio(true); close(held) }()
			cutting.wait(t, "the hold between judging its speeches and its Cancel")
			want := voice.OutcomeHeld
			switch action {
			case "external_cancel":
				s.out.Cancel(audio.InputVoice)
				settled.wait(t, "the outside Cancel's settle watch")
				want = voice.OutcomeUnknown
			case "output_close":
				_ = s.out.Close()
				settled.wait(t, "the Output Close's settle watch")
				want = voice.OutcomeUnknown
			case "session_close":
				_ = o.conv.Close()
				want = voice.OutcomeUnknown
			case "release":
				s.HoldAudio(false)
			}
			cutting.release()
			select {
			case <-held:
			case <-time.After(testWait):
				t.Fatal("the plain hold did not return")
			}
			settled.release()
			if action == "session_close" {
				l.ended()
			} else {
				l.until("the reply's decision", func() bool { return l.outcomeOf(words) != 0 })
			}
			got := l.outcomeOf(words)
			d.openGate()
			if got != want || savedHolds(o.conv, words) {
				t.Fatalf("%s: the reply is %s, saved %v; want %s, not saved", action, outcomeName(got), savedHolds(o.conv, words), outcomeName(want))
			}
		})
	}
}

// TestReviewR5FailureBetweenSnapshotAndCancel fails if a speaker failure in
// the same window becomes the plain hold's loss: the reply must be unknown,
// and not in Saved.
func TestReviewR5FailureBetweenSnapshotAndCancel(t *testing.T) {
	d := &failingDevice{entered: make(chan struct{}), fail: make(chan struct{})}
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return d, OutputRate, nil }})
	t.Cleanup(func() { _ = out.Close() })
	var once sync.Once
	fail := func() { once.Do(func() { close(d.fail) }) }
	t.Cleanup(fail)
	o := openWith(t, Config{}, voice.Start{SessionID: "r5-racing-failure", Out: out})
	l := newTalkLog(t, o)
	s := o.conv.(*session)
	cutting, settled := pausePair(t, s)
	const words = "The write fails before the plain hold cancels."
	samples := samplePattern(0x3301, OutputRate*6/100)
	o.conn.ConversationText("assistant", words)
	o.conn.Audio(pcm16(samples...))
	o.conn.AgentAudioDone()
	select {
	case <-d.entered:
	case <-time.After(testWait):
		t.Fatal("the speaker write did not begin")
	}
	l.barrier()
	eventually(t, "all of the reply's audio written", func() bool { return rvReply(o, 0).written == int64(len(samples)) })
	held := make(chan struct{})
	go func() { s.HoldAudio(true); close(held) }()
	cutting.wait(t, "the hold between judging its speeches and its Cancel")
	fail()
	settled.wait(t, "the failure's settle watch")
	cutting.release()
	<-held
	settled.release()
	if got := l.decided(words); got != voice.OutcomeUnknown || savedHolds(o.conv, words) {
		t.Fatalf("a speaker failure became %s, saved %v; want unknown", outcomeName(got), savedHolds(o.conv, words))
	}
}

// TestReviewR5ExternalCancelReachesNextSeed fails if the words of a reply an
// outside Cancel ended, in the window between the plain hold judging its
// speeches and its own Cancel, reach the next session through the real loop
// and SQLite record: the row must be unknown, and neither Seed.Held nor the
// next session's Settings may hold them. The loop runs on a clock the test
// never moves: on the wall clock, a handshake that a loaded host carried past
// the exchange's 10 s quiet ended the exchange before its session opened.
func TestReviewR5ExternalCancelReachesNextSeed(t *testing.T) {
	d := &armedDevice{failingDevice: &failingDevice{entered: make(chan struct{}), fail: make(chan struct{})}}
	var once sync.Once
	letFail := func() { once.Do(func() { close(d.fail) }) }
	out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return d, OutputRate, nil }})
	t.Cleanup(func() { _ = out.Close() })
	t.Cleanup(letFail)
	chimeEnded := make(chan struct{}, 8)
	t.Cleanup(out.OnSpeech(func(e audio.SpeechEvent) { //nolint:gocritic // audio.Output's callback contract passes SpeechEvent by value.
		if e.Input == audio.InputChime && !e.Started {
			chimeEnded <- struct{}{}
		}
	}))
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "record.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err = store.CreateSession("r5-record", time.Now()); err != nil {
		t.Fatal(err)
	}
	vendor := dgagenttest.NewServer(t)
	agent, err := New(&Config{APIKey: "fake", URL: vendor.URL(), OpenBound: dgagenttest.NoOpenBound})
	if err != nil {
		t.Fatal(err)
	}
	v := &seedVoice{Agent: agent, opened: make(chan *session, 4), seeds: make(chan voice.Seed, 4)}
	clock := fakeclock.New(t, time.Now())
	loop := voice.NewLoop(&voice.LoopConfig{
		Voice:    func() (voice.Voice, error) { return v, nil },
		Recorder: store, Output: out, Tap: voice.NewTap(), Detector: transcript.New([]string{"Wispr"}), Clock: clock,
		Session:        func() string { return "r5-record" },
		SessionMark:    func() (string, uint64) { return "r5-record", 1 },
		SessionOfStart: func(uint64) (string, bool) { return "r5-record", false },
		Red:            func() bool { return true },
	})
	t.Cleanup(loop.Close)
	wake := func(words string) {
		loop.OnTranscript(&voice.Transcript{Text: words, IsFinal: true, SpeechFinal: true, GateOpen: true, At: clock.Now()})
	}
	wake("Wispr, check the first reply")
	conn := vendor.Connection(t)
	conn.Start(t)
	var sess *session
	select {
	case sess = <-v.opened:
	case <-time.After(testWait):
		t.Fatal("the first session never opened")
	}
	<-v.seeds
	select {
	case <-chimeEnded:
	case <-time.After(testWait):
		t.Fatal("the first wake chime never ended")
	}
	o := &opened{conv: sess, conn: conn}
	cutting, settled := pausePair(t, sess)
	d.armed.Store(true)
	const words = "An outside Cancel's reply must not seed the next session."
	conn.ConversationText("assistant", words)
	conn.Audio(pcm16(samplePattern(0x3301, OutputRate*6/100)...))
	conn.AgentAudioDone()
	select {
	case <-d.entered:
	case <-time.After(testWait):
		t.Fatal("the voice write never reached the device's gate")
	}
	wireBarrier(t, o)
	eventually(t, "the reply sealed and fully written", func() bool {
		st := rvReply(o, 0)
		return st.sealed && st.written == OutputRate*6/100
	})
	held := make(chan struct{})
	go func() { sess.HoldAudio(true); close(held) }()
	cutting.wait(t, "the hold between judging its speeches and its Cancel")
	sess.out.Cancel(audio.InputVoice)
	settled.wait(t, "the outside Cancel's settle watch")
	cutting.release()
	<-held
	settled.release()
	letFail()
	loop.Stop("review: open the next exchange") // flushes the exchange's rows
	eventually(t, "the delivery decision in the SQLite record", func() bool {
		rows, e := store.VoiceItems("r5-record")
		if e != nil {
			t.Fatal(e)
		}
		for i := range rows {
			if strings.Contains(rows[i].Text, words) && rows[i].Status != storage.VoiceDeliveryPending {
				return true
			}
		}
		return false
	})
	rows, err := store.VoiceItems("r5-record")
	if err != nil {
		t.Fatal(err)
	}
	for i := range rows {
		if strings.Contains(rows[i].Text, words) && rows[i].Status != storage.VoiceDeliveryUnknown {
			t.Errorf("the reply's row is %q, want %q", rows[i].Status, storage.VoiceDeliveryUnknown)
		}
	}
	wake("Wispr, what is next")
	next := vendor.Connection(t)
	settings := next.Start(t)
	var seed voice.Seed
	select {
	case seed = <-v.seeds:
	case <-time.After(testWait):
		t.Fatal("the next seed never came")
	}
	for i := range seed.Held {
		if strings.Contains(seed.Held[i].Text, words) {
			t.Errorf("the next Seed.Held holds the reply: %q", seed.Held[i].Text)
		}
	}
	if strings.Contains(string(settings.Raw), words) {
		t.Error("the next session's Settings hold the reply")
	}
}
