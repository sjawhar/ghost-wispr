package dgagent

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/dgagent/dgagenttest"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// Sol's fourth review of PR #270 (infra1027-reports voice-debug, round 4 at
// 68d4705d; probes in sol-pr270r4's review_r4_probe_test.go), ported as
// permanent tests. TestReviewR4PlainHoldAfterSpeakerFailure,
// TestReviewR4PlainHoldAfterExternalCancel and
// TestReviewR4FailedWordsReachNextSeed failed at 68d4705d: a plain hold that
// came after a speaker failure or an external Cancel, before that end's
// settle watch decided, made the reply held, and its words reached the next
// session through Seed.Held. The others passed there and pin the orders
// Sol's review checked.

// TestReviewR4AnswerDoneOrders fails if a call's answer completes an earlier
// reply: with the earlier reply's AgentAudioDone before or after the answer,
// both replies confirm once their samples settle; when the answer's words
// come before the earlier reply's AgentAudioDone, they may be that reply's,
// and both stay unknown at Close.
func TestReviewR4AnswerDoneOrders(t *testing.T) {
	for _, order := range []string{"done_answer", "answer_done", "answer_new_text_old_done"} {
		t.Run(order, func(t *testing.T) {
			o, d := openSampleOutput(t, false, function("dispatch_read"))
			l := newTalkLog(t, o)
			rv := &rvLog{l: l}
			const old = "Before the answer."
			const next = "After the answer."
			first := samplePattern(0x1101, OutputRate*3/100)
			second := samplePattern(0x3301, OutputRate*3/100)
			o.conn.ConversationText("assistant", old)
			o.conn.Audio(pcm16(first...))
			rv.waitKind(voice.SpeechEnded)
			if order == "done_answer" {
				o.conn.AgentAudioDone()
				l.barrier()
			}
			rv.answer("r4-answer")
			if order == "answer_new_text_old_done" {
				o.conn.ConversationText("assistant", next)
				l.barrier()
			}
			if order != "done_answer" {
				o.conn.AgentAudioDone()
				l.barrier()
			}
			if order != "answer_new_text_old_done" {
				o.conn.ConversationText("assistant", next)
			}
			o.conn.Audio(pcm16(second...))
			o.conn.AgentAudioDone()
			eventually(t, "all received samples to reach the device", func() bool {
				return countPatternSamples(d.played(), 0x3301) == len(second)
			})
			if order != "answer_new_text_old_done" {
				if got := l.decided(next); got != voice.OutcomeConfirmed {
					t.Fatalf("the settled answer is %s, want confirmed", outcomeName(got))
				}
			}
			_ = o.conv.Close()
			l.ended()
			wantOld, wantNew := voice.OutcomeConfirmed, voice.OutcomeConfirmed
			if order == "answer_new_text_old_done" {
				wantOld, wantNew = voice.OutcomeUnknown, voice.OutcomeUnknown
			}
			if got := l.outcomeOf(old); got != wantOld {
				t.Fatalf("the earlier reply is %s, want %s", outcomeName(got), outcomeName(wantOld))
			}
			if got := l.outcomeOf(next); got != wantNew {
				t.Fatalf("the answer is %s, want %s", outcomeName(got), outcomeName(wantNew))
			}
		})
	}
}

// TestReviewR4CloseWithDelayedSettler fails if Close, with a reply whose
// audio has all settled but whose settle watch is held, does not confirm it
// from the Output's account; or makes a reply the blocked device has not
// taken anything but unknown; or takes 500 ms.
func TestReviewR4CloseWithDelayedSettler(t *testing.T) {
	for _, unsettled := range []bool{false, true} {
		t.Run(fmt.Sprintf("unsettled_%v", unsettled), func(t *testing.T) {
			o, d := openSampleOutput(t, unsettled)
			l := newTalkLog(t, o)
			const words = "A reply at Close."
			var p *pauser
			if !unsettled {
				p = pauseOnce(t, o, pauseSettled)
			}
			samples := samplePattern(0x3301, OutputRate*6/100)
			o.conn.ConversationText("assistant", words)
			o.conn.Audio(pcm16(samples...))
			o.conn.AgentAudioDone()
			if unsettled {
				waitDevice(t, d)
			} else {
				p.wait(t, "the delayed settle callback")
			}
			began := time.Now()
			_ = o.conv.Close()
			elapsed := time.Since(began)
			l.ended()
			want := voice.OutcomeConfirmed
			if unsettled {
				want = voice.OutcomeUnknown
			}
			if got := l.outcomeOf(words); got != want || savedHolds(o.conv, words) != !unsettled {
				t.Fatalf("the reply is %s, saved %v; want %s", outcomeName(got), savedHolds(o.conv, words), outcomeName(want))
			}
			if p != nil {
				p.release()
			}
			d.openGate()
			if elapsed >= 500*time.Millisecond {
				t.Fatalf("Close took %s", elapsed)
			}
		})
	}
}

// TestReviewR4EscalationBeforePlainCancellationReturns fails if a plain hold
// whose write cut is still under way does not make the reply held, or an
// act's hold that comes before that cut returns does not make it unknown at
// once; neither may enter Saved.
func TestReviewR4EscalationBeforePlainCancellationReturns(t *testing.T) {
	for _, escalate := range []bool{false, true} {
		t.Run(fmt.Sprintf("act_%v", escalate), func(t *testing.T) {
			o, _ := openSampleOutput(t, false)
			l := newTalkLog(t, o)
			p := pauseOnce(t, o, pauseWrote)
			const words = "The hold interrupts this reply."
			samples := samplePattern(0x3301, OutputRate*6/100)
			o.conn.ConversationText("assistant", words)
			o.conn.Audio(pcm16(samples...))
			o.conn.AgentAudioDone()
			id := p.wait(t, "the first write")
			l.barrier()
			plainDone := make(chan struct{})
			go func() { o.conv.HoldAudio(true); close(plainDone) }()
			s := o.conv.(*session)
			eventually(t, "the plain hold before its cut returns", func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				return s.hold && s.speeches[0].dropped
			})
			if escalate {
				s.HoldAudioMode(true, true)
				if got := replyOutcome(o, id); got != voice.OutcomeUnknown {
					t.Fatalf("an act's hold before the stopped write returned left the reply %s", outcomeName(got))
				}
			}
			p.release()
			<-plainDone
			s.HoldAudioMode(false, false)
			want := voice.OutcomeHeld
			if escalate {
				want = voice.OutcomeUnknown
			}
			if got := l.decided(words); got != want {
				t.Fatalf("the reply is %s, want %s", outcomeName(got), outcomeName(want))
			}
			if savedHolds(o.conv, words) {
				t.Fatal("an unheard reply entered Saved")
			}
		})
	}
}

// TestReviewR4PlainHoldAfterExternalCancel fails if a reply whose Playback a
// Cancel of the voice input ended, not a hold's, is anything but unknown, with
// or without a plain hold that comes before that end's settle watch decides.
func TestReviewR4PlainHoldAfterExternalCancel(t *testing.T) {
	for _, hold := range []bool{false, true} {
		t.Run(fmt.Sprintf("hold_%v", hold), func(t *testing.T) {
			o, d := openSampleOutput(t, true)
			l := newTalkLog(t, o)
			p := pauseOnce(t, o, pauseSettled)
			const words = "The externally cancelled reply."
			samples := samplePattern(0x3301, OutputRate*6/100)
			o.conn.ConversationText("assistant", words)
			o.conn.Audio(pcm16(samples...))
			o.conn.AgentAudioDone()
			waitDevice(t, d)
			l.barrier()
			eventually(t, "all audio written before the external cancel", func() bool {
				return rvReply(o, 0).written == int64(len(samples))
			})
			o.conv.(*session).out.Cancel(audio.InputVoice)
			p.wait(t, "the cancelled generation's settle callback")
			if hold {
				o.conv.HoldAudio(true)
			}
			p.release()
			d.openGate()
			if got := l.decided(words); got != voice.OutcomeUnknown {
				t.Fatalf("an external Cancel became %s with a plain hold %v; want unknown", outcomeName(got), hold)
			}
		})
	}
}

// failingDevice fails its first voiced write, once fail closes, having taken
// no audio.
type failingDevice struct {
	entered, fail chan struct{}
	once          sync.Once
}

func (d *failingDevice) Write(frame []int16) error {
	if slices.ContainsFunc(frame, func(v int16) bool { return v != 0 }) {
		d.once.Do(func() { close(d.entered) })
		<-d.fail
		return errors.New("review: speaker write failed without taking audio")
	}
	time.Sleep(time.Duration(len(frame)) * time.Second / OutputRate)
	return nil
}
func (*failingDevice) Drop() (int, error) { return 0, nil }
func (*failingDevice) Close() error       { return nil }

// Delay is the device's account: it holds nothing it took (#274's
// settlePlayed).
func (*failingDevice) Delay() (time.Duration, error) { return 0, nil }

// TestReviewR4PlainHoldAfterSpeakerFailure fails if a reply whose speaker
// write failed with none of its audio taken is anything but unknown, with or
// without a plain hold that comes before the failure's settle watch decides;
// or if the control, a plain hold on a blocked speaker that does not fail,
// does not make the reply held.
func TestReviewR4PlainHoldAfterSpeakerFailure(t *testing.T) {
	const words = "The speaker never accepted this reply."
	samples := samplePattern(0x3301, OutputRate*6/100)
	for _, hold := range []bool{false, true} {
		t.Run(fmt.Sprintf("failure, hold_%v", hold), func(t *testing.T) {
			d := &failingDevice{entered: make(chan struct{}), fail: make(chan struct{})}
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return d, OutputRate, nil }})
			t.Cleanup(func() { _ = out.Close() })
			var release sync.Once
			letFail := func() { release.Do(func() { close(d.fail) }) }
			t.Cleanup(letFail)
			o := openWith(t, Config{}, voice.Start{SessionID: "failed-speaker", Out: out})
			l := newTalkLog(t, o)
			p := pauseOnce(t, o, pauseSettled)
			o.conn.ConversationText("assistant", words)
			o.conn.Audio(pcm16(samples...))
			o.conn.AgentAudioDone()
			select {
			case <-d.entered:
			case <-time.After(testWait):
				t.Fatal("the speaker write never started")
			}
			l.barrier()
			eventually(t, "all received audio written before the speaker fails", func() bool {
				return rvReply(o, 0).written == int64(len(samples))
			})
			letFail()
			p.wait(t, "the failed speaker's delayed settle callback")
			if hold {
				o.conv.HoldAudio(true)
			}
			p.release()
			if got := l.decided(words); got != voice.OutcomeUnknown {
				t.Fatalf("a speaker failure became %s with a plain hold %v; want unknown", outcomeName(got), hold)
			}
		})
	}
	t.Run("control: plain hold, no failure", func(t *testing.T) {
		o, d := openSampleOutput(t, true)
		l := newTalkLog(t, o)
		o.conn.ConversationText("assistant", words)
		o.conn.Audio(pcm16(samples...))
		o.conn.AgentAudioDone()
		waitDevice(t, d)
		l.barrier()
		eventually(t, "all received audio written before the hold", func() bool {
			return rvReply(o, 0).written == int64(len(samples))
		})
		o.conv.HoldAudio(true)
		d.openGate()
		if got := l.decided(words); got != voice.OutcomeHeld || savedHolds(o.conv, words) {
			t.Fatalf("a plain hold alone made the reply %s, saved %v; want held, not saved", outcomeName(got), savedHolds(o.conv, words))
		}
	})
}

// seedVoice opens the Deepgram voice and reports each session's seed and
// session.
type seedVoice struct {
	*Agent
	opened chan *session
	seeds  chan voice.Seed
}

//nolint:gocritic // voice.Voice fixes Start as the caller's pointer.
func (v *seedVoice) Open(ctx context.Context, st *voice.Start) (voice.Conversation, error) {
	v.seeds <- st.Seed
	c, err := v.Agent.Open(ctx, st)
	if err == nil {
		v.opened <- c.(*session)
	}
	return c, err
}

// armedDevice fails its first voiced write once armed (failingDevice), and
// plays every other frame in real time.
type armedDevice struct {
	armed atomic.Bool
	*failingDevice
}

func (d *armedDevice) Write(frame []int16) error {
	if d.armed.Load() && slices.ContainsFunc(frame, func(v int16) bool { return v != 0 }) {
		d.armed.Store(false)
		return d.failingDevice.Write(frame)
	}
	time.Sleep(time.Duration(len(frame)) * time.Second / OutputRate)
	return nil
}

// TestReviewR4FailedWordsReachNextSeed fails if the words of a reply whose
// speaker write failed, and which a plain hold then met before the failure's
// settle watch decided, reach the next session through the real loop and
// SQLite record: as Seed.Held, or in the next session's Settings.
func TestReviewR4FailedWordsReachNextSeed(t *testing.T) {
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
	if err = store.CreateSession("r4-record", time.Now()); err != nil {
		t.Fatal(err)
	}
	vendor := dgagenttest.NewServer(t)
	agent, err := New(&Config{APIKey: "fake", URL: vendor.URL()})
	if err != nil {
		t.Fatal(err)
	}
	v := &seedVoice{Agent: agent, opened: make(chan *session, 4), seeds: make(chan voice.Seed, 4)}
	loop := voice.NewLoop(&voice.LoopConfig{
		Voice:    func() (voice.Voice, error) { return v, nil },
		Recorder: store, Output: out, Tap: voice.NewTap(), Detector: transcript.New([]string{"Wispr"}),
		Session:        func() string { return "r4-record" },
		SessionMark:    func() (string, uint64) { return "r4-record", 1 },
		SessionOfStart: func(uint64) string { return "r4-record" },
		Red:            func() bool { return true },
	})
	t.Cleanup(loop.Close)
	wake := func(words string) {
		loop.OnTranscript(&voice.Transcript{Text: words, IsFinal: true, SpeechFinal: true, GateOpen: true, At: time.Now()})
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
	p := pauseOnce(t, o, pauseSettled)
	d.armed.Store(true)
	const words = "The failed speaker's reply must not seed the next session."
	conn.ConversationText("assistant", words)
	conn.Audio(pcm16(samplePattern(0x3301, OutputRate*6/100)...))
	conn.AgentAudioDone()
	select {
	case <-d.entered:
	case <-time.After(testWait):
		t.Fatal("the voice write never reached the failure gate")
	}
	wireBarrier(t, o)
	eventually(t, "the reply to be sealed and fully written", func() bool {
		st := rvReply(o, 0)
		return st.sealed && st.written == OutputRate*6/100
	})
	letFail()
	p.wait(t, "the failed generation's settle callback")
	sess.HoldAudio(true)
	p.release()
	loop.Stop("review: open the next exchange") // flushes the exchange's rows
	eventually(t, "the delivery decision in the SQLite record", func() bool {
		rows, e := store.VoiceItems("r4-record")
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
	rows, err := store.VoiceItems("r4-record")
	if err != nil {
		t.Fatal(err)
	}
	for i := range rows {
		if strings.Contains(rows[i].Text, words) && rows[i].Status != storage.VoiceDeliveryUnknown {
			t.Errorf("the failed reply's row is %q, want %q", rows[i].Status, storage.VoiceDeliveryUnknown)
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
			t.Errorf("the next Seed.Held holds the failed reply: status %q, held %v", seed.Held[i].Status, seed.Held[i].Held)
		}
	}
	if strings.Contains(string(settings.Raw), words) {
		t.Error("the next session's Settings hold the failed reply")
	}
}

// TestReviewR4ReleaseBeforeCancellationReturns fails if a release that comes
// while a hold's cut is still under way, and a reply that begins before that
// cut returns, change what the hold decided of the earlier reply (held for a
// plain hold, unknown for an act's), or let the new reply be held, or
// confirmed without all of its samples at the device; Saved must agree. The
// control, with no hold, confirms the new reply.
func TestReviewR4ReleaseBeforeCancellationReturns(t *testing.T) {
	for _, kind := range []string{"control", "plain", "act"} {
		t.Run(kind, func(t *testing.T) {
			o, d := openSampleOutput(t, false)
			l := newTalkLog(t, o)
			p := pauseOnce(t, o, pauseWrote)
			const old = "The reply before release."
			const next = "The new reply after release."
			first := samplePattern(0x1101, OutputRate*6/100)
			second := samplePattern(0x3301, OutputRate*6/100)
			o.conn.ConversationText("assistant", old)
			o.conn.Audio(pcm16(first...))
			o.conn.AgentAudioDone()
			p.wait(t, "a write before the racing hold")
			l.barrier()
			s := o.conv.(*session)
			held := make(chan struct{})
			if kind == "control" {
				close(held)
			} else {
				go func() { s.HoldAudioMode(true, kind == "act"); close(held) }()
				eventually(t, "the hold before its cut returns", func() bool {
					s.mu.Lock()
					defer s.mu.Unlock()
					return s.hold && s.speeches[0].dropped
				})
				s.HoldAudioMode(false, false) // the earlier Cancel is still blocked
			}
			l.through("The next room question.")
			o.conn.ConversationText("assistant", next)
			o.conn.Audio(pcm16(second...))
			o.conn.AgentAudioDone()
			l.barrier()
			p.release()
			<-held
			wantOld := voice.OutcomeConfirmed
			switch kind {
			case "plain":
				wantOld = voice.OutcomeHeld
			case "act":
				wantOld = voice.OutcomeUnknown
			}
			if got := l.decided(old); got != wantOld {
				t.Fatalf("the earlier reply is %s, want %s", outcomeName(got), outcomeName(wantOld))
			}
			got := l.decided(next)
			n := countPatternSamples(d.played(), 0x3301)
			if got == voice.OutcomeHeld || got == voice.OutcomeConfirmed && n != len(second) {
				t.Fatalf("the new reply is %s with %d of %d samples at the device", outcomeName(got), n, len(second))
			}
			if savedHolds(o.conv, next) != (got == voice.OutcomeConfirmed) {
				t.Fatal("Saved disagrees with the new reply's delivery")
			}
			if kind == "control" && got != voice.OutcomeConfirmed {
				t.Fatal("the no-hold control did not confirm")
			}
		})
	}
}
