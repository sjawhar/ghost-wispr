package phone

import (
	"context"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/config"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// The tests of the fourth review lane (receipts, echo, barge-in, claims).
// Their helpers start with rcpt.

// rcptCall is a call on a fake voice whose events the test sends: the
// Call, its conversation and its functions, which wait wait.
func rcptCall(t *testing.T, wait time.Duration) (*Call, *fakeConv, *Functions) {
	t.Helper()
	f := testFunctionsWait(t, newStandIn(), wait)
	conv := newFakeConv()
	audit, err := OpenAudit("", t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	c, err := StartCall(context.Background(), &CallConfig{Voice: &fakeVoice{conv: conv}, Functions: f, Audit: audit,
		Send: func(bool, []byte) error { return nil }, SessionID: "test", Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c, conv, f
}

func rcptSaid(conv *fakeConv, speech uint64, frag, text string) {
	conv.events <- voice.TalkEvent{Kind: voice.Said, Speech: speech, Fragment: frag, Text: text}
}

func rcptDelivered(conv *fakeConv, speech uint64, outcome voice.Outcome, frags ...string) {
	conv.events <- voice.TalkEvent{Kind: voice.Delivered, Speech: speech, Fragments: frags, Outcome: outcome}
}

// rcptSync returns once the call has taken every event sent before it: it
// sends words no voice says and waits for them in the audit.
func rcptSync(t *testing.T, c *Call, conv *fakeConv) {
	t.Helper()
	marker := fmt.Sprintf("zebra quartz marker %d", time.Now().UnixNano())
	conv.hear(marker)
	waitFor(t, "the call to take the events before "+marker, func() bool {
		for _, e := range c.cfg.Audit.Events() {
			if e.Event == "heard" && e.Fields["text"] == marker {
				return true
			}
		}
		return false
	})
}

// rcptEchoed reports whether the call took heard words as the voice's echo.
func rcptEchoed(t *testing.T, c *Call, conv *fakeConv, text string) bool {
	t.Helper()
	conv.hear(text)
	rcptSync(t, c, conv)
	for _, e := range c.cfg.Audit.Events() {
		if e.Event == "echo_suspect" && e.Fields["text"] == text {
			return true
		}
	}
	return false
}

// TestAnEngineCutReachesAPausedPage fails if a cut the engine makes itself
// (Deepgram's UserStartedSpeaking, GPT-Live's), with no words the call took
// as Sami's, waits on the page that paused for him while it reports that
// it plays nothing (finding 13 at 08400d3: the mixer stayed in the Write,
// and the cut reached the page only when it resumed). It fails too if the
// Write that frees the mixer drops audio. The controls: with no cut, no
// flush comes; with the call's own barge-in (Cut), the flush comes at once.
func TestAnEngineCutReachesAPausedPage(t *testing.T) {
	for _, bargeIn := range []bool{false, true} {
		t.Run(fmt.Sprint("barge-in ", bargeIn), func(t *testing.T) {
			t.Parallel()
			page := &pageSink{}
			s := NewSpeaker(page.send)
			page.onFlush = func(gen int64) { s.Flushed(gen-1, 0) }
			out := audio.NewOutput(audio.OutputConfig{Device: "phone", Open: func(string) (audio.PlaybackStream, int, error) {
				s.reopen()
				return s, SpeakerRate, nil
			}})
			t.Cleanup(func() { _ = out.Close() })
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			s.Pause(true) // Sami talks: the page plays nothing more
			stop := make(chan struct{})
			t.Cleanup(func() { close(stop) })
			go func() {
				for {
					select {
					case <-stop:
						return
					case <-time.After(50 * time.Millisecond):
						s.Played(s.Gen(), 0) // the paused page still reports: nothing played
					}
				}
			}()
			pcm := make([]byte, 2*6*SpeakerRate) // 6 s of speech
			for i := 0; i < len(pcm); i += 2 {
				binary.LittleEndian.PutUint16(pcm[i:], 1000)
			}
			go func() {
				_ = out.Begin(audio.InputVoice, nil).WriteAll(ctx, pcm, audio.AudioFormat{SampleRate: SpeakerRate, Channels: 1, Encoding: audio.EncodingPCM16})
			}()
			limit := s.hold
			waitFor(t, "the mixer to fill the paused page", func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				return s.written-s.played >= limit-frame20ms
			})
			flushes := func() int {
				page.mu.Lock()
				defer page.mu.Unlock()
				n := 0
				for _, c := range page.texts {
					if c.Type == "flush" {
						n++
					}
				}
				return n
			}
			if bargeIn {
				out.Cancel(audio.InputVoice)
				s.Cut()
				deadline := time.Now().Add(500 * time.Millisecond)
				for flushes() == 0 && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
				if flushes() == 0 {
					t.Fatal("control: the call's barge-in did not flush the paused page within 500 ms")
				}
				return
			}
			// The control: no cut, no flush, and nothing dropped.
			time.Sleep(1500 * time.Millisecond)
			if n := flushes(); n != 0 {
				t.Fatalf("control: %d flushes with no cut", n)
			}
			s.mu.Lock()
			discarded := s.discarded
			s.mu.Unlock()
			if discarded != 0 {
				t.Fatalf("%d frames dropped with no cut: the page would never play them", discarded)
			}
			// The engine cuts: the Output is cancelled, and the call took no
			// words of Sami's (absent, or judged echo), so no Cut.
			out.Cancel(audio.InputVoice)
			deadline := time.Now().Add(3 * time.Second)
			for flushes() == 0 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if flushes() == 0 {
				t.Fatal("the engine's cut did not reach the paused page within 3 s: the mixer waits in a Write")
			}
		})
	}
}

// TestEchoIsOnlyOfWhatTheVoicePlayedAsItSaidIt fails if heard words that
// put a negation before another word than the voice did count as its echo
// (finding 15 at 08400d3: "Don't approve the rollout option now" after
// "Don't close the tab. Approve the rollout option now." was dropped), or
// if words the voice never played (text of a speech whose audio never
// began) are compared at all. The controls: the voice's own words, played,
// are still its echo, the negation included, with the page playing its
// audio (playAudio): words its played audio cannot hold are not compared.
func TestEchoIsOnlyOfWhatTheVoicePlayedAsItSaidIt(t *testing.T) {
	said := "Don't close the tab. Approve the rollout option now."
	if echo, share := echoOf("Don't approve the rollout option now.", said); echo {
		t.Errorf("echoOf(a negation of another word) = echo at %.2f, want Sami's words", share)
	}
	if echo, share := echoOf("don't close the tab, approve the rollout option now", said); !echo {
		t.Errorf("control: echoOf(the voice's own words) = not echo at %.2f", share)
	}
	c, conv, _ := rcptCall(t, 5*time.Second)
	playStart(t, c, conv, 1)
	rcptSaid(conv, 1, "e1", said)
	playAudio(t, c, 3*time.Second, true)
	if !rcptEchoed(t, c, conv, "Don't close the tab, approve the rollout option now.") {
		t.Error("control: the voice's own words, as it plays them, were taken as Sami's")
	}
	if rcptEchoed(t, c, conv, "Don't approve the rollout option now.") {
		t.Error("\"Don't approve the rollout option now.\" was taken for the voice's echo of \"" + said + "\"")
	}
	conv.events <- voice.TalkEvent{Kind: voice.SpeechEnded, Speech: 1}
	// A speech whose text came but whose audio never began: nothing of it
	// played, so Sami saying the same words is no echo.
	rcptSaid(conv, 2, "e2", "Ship the release today.")
	if rcptEchoed(t, c, conv, "Ship the release today.") {
		t.Error("Sami's words were taken for the echo of text the voice never played")
	}
	// The control: a speech that played and ended just now.
	playStart(t, c, conv, 3)
	rcptSaid(conv, 3, "e3", "Keep it one more quarter.")
	playAudio(t, c, 1500*time.Millisecond, true)
	conv.events <- voice.TalkEvent{Kind: voice.SpeechEnded, Speech: 3}
	if !rcptEchoed(t, c, conv, "keep it one more quarter") {
		t.Error("control: the echo of a speech that played just now was taken as Sami's")
	}
}

// TestAClaimOfRequestedChangesIsCheckedAndUnknownStaysUnknown fails if a
// claim that changes were requested is no claim at all (finding 16 at
// 08400d3: "I requested changes" passed while the review was queued; here
// the review is only proposed), or
// if, for a write whose outcome Dispatch never made clear, the correction
// tells the voice to say it was not done. The controls: a request for
// changes that settled sent passes, facts about a review are no claim, and
// a failed write is still corrected as not done.
func TestAClaimOfRequestedChangesIsCheckedAndUnknownStaysUnknown(t *testing.T) {
	t.Run("request-changes claims", func(t *testing.T) {
		f := testFunctionsWait(t, newStandIn(), 5*time.Second)
		run(t, f, "c1", "inbox", `{}`)
		if r := run(t, f, "c2", "read_ask", `{"ask":"a3"}`); r.Status != tools.StatusOK {
			t.Fatalf("read_ask = %+v", r)
		}
		r := run(t, f, "c3", "review", `{"ask":"a3","decision":"request_changes","reason":"Split the spec in two."}`)
		id := actOf(r)
		if id == "" || propSentence(r) == "" {
			t.Fatalf("review = %+v, want a proposal", r)
		}
		c := &Call{cfg: CallConfig{Functions: f}}
		acts := []turnAct{{act: id, kind: "review", ask: "ask-3"}}
		for _, claim := range []string{"I requested changes on the spec.", "Changes requested.", "I've asked for changes.", "Changes have been requested.", "I've sent it back for changes."} {
			if why, q := c.falseClaim(claim, acts); why == "" || !q {
				t.Errorf("falseClaim(%q) with the review only proposed = %q, queued %t; want the correction that it is not sent yet", claim, why, q)
			}
		}
		if why, _ := c.falseClaim("I requested changes.", []turnAct{{kind: "review", verdict: verdictChanges, state: StateFailed}}); why == "" {
			t.Error("\"I requested changes.\" passed for a review that failed")
		}
		if why, _ := c.falseClaim("I requested changes.", []turnAct{{kind: "review", verdict: verdictChanges, state: StateSent}}); why != "" {
			t.Errorf("control: a request for changes that was sent = %q, want no correction", why)
		}
		for _, fact := range []string{"The reviewer requested changes on the pull request last week.", "Changes were requested by the reviewer."} {
			if why, _ := c.falseClaim(fact, nil); why != "" {
				t.Errorf("control: the fact %q = %q, want no claim", fact, why)
			}
		}
	})
	t.Run("an unknown outcome", func(t *testing.T) {
		c, conv, _ := rcptCall(t, 5*time.Second)
		c.mu.Lock()
		c.turnActs = []turnAct{{kind: "comment", state: StateUnknown}}
		c.mu.Unlock()
		rcptSaid(conv, 1, "k1", "I've posted the comment.")
		waitFor(t, "the correction", func() bool { return conv.told("Correction from the program") > 0 })
		if conv.told("may or may not have reached Dispatch") != 1 || conv.told("was not done") != 0 || conv.told("it was not done") != 0 {
			conv.mu.Lock()
			t.Errorf("the correction for an unknown outcome = %q; want it to pass on that it may or may not have reached Dispatch, and never that it was not done", conv.contexts)
			conv.mu.Unlock()
		}
		// The control: a write that failed is still not done.
		c.mu.Lock()
		c.turnActs = []turnAct{{kind: "comment", state: StateFailed}}
		c.mu.Unlock()
		rcptSaid(conv, 2, "k2", "I've posted the comment.")
		waitFor(t, "the failed write's correction", func() bool { return conv.told("it was not done") > 0 })
	})
}

// rcptEngine is a fake voice of a named engine that gives the test the
// Output the call opened for it, as an engine that cuts its own speech
// uses it.
type rcptEngine struct {
	conv   *fakeConv
	engine string
	out    chan *audio.Output
}

func (v *rcptEngine) Engine() string     { return v.engine }
func (v *rcptEngine) KeepsSession() bool { return false }
func (v *rcptEngine) Open(_ context.Context, s *voice.Start) (voice.Conversation, error) {
	v.out <- s.Out
	return v.conv, nil
}

// TestAnEngineCutOfThePlayingSpeechFlushesAPausedPage fails if Deepgram's
// own barge-in reaches a page paused for Sami only at the Speaker's stall
// bound, when the call took no words of his (the end-to-end run int-3 on
// 033fb1b: the engine cut at 410 ms, the flush came at 1024 ms, and old
// audio played until then). Deepgram's UserStartedSpeaking cancels the
// speech's playback on the Output (CancelPlaybacks) and reports the speech
// playing unknown; the flush must follow within 200 ms. The controls: a
// confirmed delivery on a paused page cuts and drops nothing, and neither
// does GPT-Live's unknown, which can be a word it could not time while
// nothing cut it: a Cut no Drop follows would lose audio that the Output
// then counts as played.
func TestAnEngineCutOfThePlayingSpeechFlushesAPausedPage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		engine  string
		outcome voice.Outcome
		cut     bool
	}{
		{"deepgram cut", config.VoiceEngineDGAgent, voice.OutcomeUnknown, true},
		{"control deepgram confirmed", config.VoiceEngineDGAgent, voice.OutcomeConfirmed, false},
		{"control gptlive unknown", "gptlive", voice.OutcomeUnknown, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			page := &pageSink{}
			conv := newFakeConv()
			v := &rcptEngine{conv: conv, engine: tc.engine, out: make(chan *audio.Output, 1)}
			audit, err := OpenAudit("", t.Logf)
			if err != nil {
				t.Fatal(err)
			}
			c, err := StartCall(context.Background(), &CallConfig{Voice: v, Functions: testFunctionsWait(t, newStandIn(), 5*time.Second),
				Audit: audit, Send: page.send, SessionID: "test", Logf: t.Logf})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(c.Close)
			out := <-v.out
			s := c.Speaker()
			page.mu.Lock()
			page.onFlush = func(gen int64) { s.Flushed(gen-1, 0) }
			page.mu.Unlock()
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			s.Pause(true) // Sami talks: the page plays nothing more
			stop := make(chan struct{})
			t.Cleanup(func() { close(stop) })
			go func() {
				for {
					select {
					case <-stop:
						return
					case <-time.After(50 * time.Millisecond):
						s.Played(s.Gen(), 0) // the paused page still reports: nothing played
					}
				}
			}()
			conv.events <- voice.TalkEvent{Kind: voice.SpeechStarted, Speech: 1}
			rcptSaid(conv, 1, "1.0", "Here is the hosted query ask and what it proposes.")
			pcm := make([]byte, 2*6*SpeakerRate) // 6 s of speech
			for i := 0; i < len(pcm); i += 2 {
				binary.LittleEndian.PutUint16(pcm[i:], 1000)
			}
			pb := out.Begin(audio.InputVoice, nil)
			go func() {
				_ = pb.WriteAll(ctx, pcm, audio.AudioFormat{SampleRate: SpeakerRate, Channels: 1, Encoding: audio.EncodingPCM16})
			}()
			limit := s.hold
			waitFor(t, "the mixer to fill the paused page", func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				return s.written-s.played >= limit-frame20ms
			})
			time.Sleep(100 * time.Millisecond) // the mixer's next Write waits on the page
			flushes := func() int {
				page.mu.Lock()
				defer page.mu.Unlock()
				n := 0
				for _, m := range page.texts {
					if m.Type == "flush" {
						n++
					}
				}
				return n
			}
			delivered := func() bool {
				for _, e := range c.cfg.Audit.Events() {
					if strings.HasPrefix(e.Event, "said_") {
						return true
					}
				}
				return false
			}
			if tc.cut {
				// Deepgram's UserStartedSpeaking: the engine cancels the
				// speech's playback, then reports the speech unknown.
				out.CancelPlaybacks(pb)
			}
			at := time.Now()
			rcptDelivered(conv, 1, tc.outcome, "1.0")
			if tc.cut {
				for flushes() == 0 && time.Since(at) < 200*time.Millisecond {
					time.Sleep(5 * time.Millisecond)
				}
				if flushes() == 0 {
					waitFor(t, "the flush", func() bool { return flushes() > 0 })
					t.Fatalf("the engine's cut flushed the paused page %v after its unknown delivery, want within 200 ms", time.Since(at).Round(10*time.Millisecond))
				}
				return
			}
			waitFor(t, "the call to take the delivery", delivered)
			time.Sleep(300 * time.Millisecond)
			s.mu.Lock()
			discarded := s.discarded
			s.mu.Unlock()
			if n := flushes(); n != 0 || discarded != 0 {
				t.Fatalf("delivery %d from %s with no cut: %d flushes of the paused page and %d frames dropped, want none", tc.outcome, tc.engine, n, discarded)
			}
		})
	}
}
