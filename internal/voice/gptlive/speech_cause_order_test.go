package gptlive

import (
	"encoding/base64"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// TestASpeechReachesTheOutputOnlyOnceItsCauseIsReported fails if GPT-Live's
// speech can reach the speaker output before the client has reported that
// the speech answered the room by itself (Exchange.Answered). The Supervisor
// judges a speech, at the end the speaker reports, against the question it
// answered, which that report records; a speech that plays first can be
// judged without it. On a loaded machine the reply to GPT-Live's own "What is
// its key?" was then no reply, and side talk was answered as a question
// (dispatch://INFRA-6969). The control is the same speech, which plays once
// the report has returned.
func TestASpeechReachesTheOutputOnlyOnceItsCauseIsReported(t *testing.T) {
	out := newFakeOutput()
	x := testExchange(out, newFakeTools(voice.AnswerResult{}))
	entered, release := make(chan struct{}), make(chan struct{})
	x.Answered = func(time.Time) {
		close(entered)
		<-release // the Supervisor's lock is busy, or the client's reader waits for a CPU
	}
	_, c, _ := openSession(t, newLiveServer(t), x)
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) }) // before the session's Close, which waits for its reader
	c.audioDelta(ramp(3000, 2400))
	select {
	case <-entered:
	case <-time.After(testWait):
		t.Fatal("control: the speech was not reported as answering the room by itself")
	}
	select {
	case <-out.begun:
		t.Fatal("the speech reached the output before the client reported what it answered")
	case <-time.After(200 * time.Millisecond):
	}
	once.Do(func() { close(release) })
	p := out.nextSpeech(t)
	select {
	case <-p.wrote:
	case <-time.After(testWait):
		t.Fatal("control: the speech did not play once its cause was reported")
	}
}

// tone is n samples of audible PCM16.
func tone(n int) []int16 {
	s := make([]int16, n)
	for i := range s {
		s[i] = 3000
	}
	return s
}

// TestAHeldSpeechHoldsOnlyItsOwnAudio fails if the speech the client holds
// until its cause is reported also holds the audio of the speech before it,
// still queued for a device that plays it in real time: that speech stalls,
// and the client ends it with its audio unplayed once the model's audio has
// paused (Sol's review of #219). The earlier speech plays on while the new
// one waits, and every sample of both plays once the report returns.
func TestAHeldSpeechHoldsOnlyItsOwnAudio(t *testing.T) {
	out := newFakeOutput()
	out.pace = true // each Write takes as long as its audio plays
	x := testExchange(out, newFakeTools(voice.AnswerResult{}))
	entered, release := make(chan struct{}), make(chan struct{})
	var reports atomic.Int64
	x.Answered = func(time.Time) {
		if reports.Add(1) == 2 {
			close(entered)
			<-release
		}
	}
	raw, c, _ := openSession(t, newLiveServer(t), x)
	s := raw.(*session)
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) }) // before the session's Close, which waits for its reader
	c.audioDelta(tone(2 * SampleRate))                       // two seconds of speech, sent faster than it plays
	first := out.nextSpeech(t)
	// The model's audio pauses longer than speechGap, on the wall clock, the
	// client's rule for the end of a speech: its next audio begins a new one.
	time.Sleep(2 * speechGap)
	c.audioDelta(tone(SampleRate / 50))
	select {
	case <-entered:
	case <-time.After(testWait):
		t.Fatal("control: the second speech was not reported as answering the room by itself")
	}
	// More than the one frame a Write already under way adds: ten frames,
	// 200 ms of the earlier speech, played while the new one waits.
	held, more := len(first.samples()), 10*writeFrame
	deadline := time.Now().Add(testWait)
	for len(first.samples()) < held+more {
		if time.Now().After(deadline) {
			t.Fatalf("the earlier speech played %d samples while the new one waited for its report, want %d more", len(first.samples())-held, more)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, ended, _ := s.player.state(); ended != 0 {
		t.Fatalf("the earlier speech ended with its audio still queued")
	}
	once.Do(func() { close(release) })
	want := 2*SampleRate + SampleRate/50
	deadline = time.Now().Add(2 * testWait)
	for len(out.samples()) < want {
		if time.Now().After(deadline) {
			t.Fatalf("played %d samples, want all %d of both speeches", len(out.samples()), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestADelegationEndsWithTheAcknowledgementOfItsAnswer fails if a speech
// that starts after the server acknowledged a delegation's answer, or
// rejected a frame of it, still finds that delegation open. The speech is
// then taken as the delegation's, not as GPT-Live answering the room by
// itself, so a question it answered is asked again with the next one (Sol's
// reviews of #219; dispatch://INFRA-6969). The delegation ends where the
// client reads the server's answer, not whenever the goroutine that delivered
// it next runs. It runs on one CPU, where that goroutine waits while the
// reader reads on. Each control waits for that goroutine before the speech.
func TestADelegationEndsWithTheAcknowledgementOfItsAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result voice.AnswerResult
		reject bool // the server rejects the result's first frame, a thinking append, while the commentary still waits
	}{
		{"acknowledged", voice.AnswerResult{Say: "ABC-12 ships tomorrow."}, false},
		{"rejected", voice.AnswerResult{Context: "ABC-12 is in review.", Say: "ABC-12 ships tomorrow."}, true},
	} {
		for _, waitForWorker := range []bool{false, true} {
			name := tc.name + "/the speech right after the server's answer"
			if waitForWorker {
				name = tc.name + "/control: the speech after the answer's goroutine ran"
			}
			t.Run(name, func(t *testing.T) {
				defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
				tools := newFakeTools(tc.result)
				x := testExchange(newFakeOutput(), tools)
				var reports atomic.Int64
				x.Answered = func(time.Time) { reports.Add(1) }
				srv := newLiveServer(t)
				srv.autoAck = false
				raw, c, _ := openSession(t, srv, x)
				s := raw.(*session)
				c.delegate("d1")
				tools.call(t)
				var first clientEvent
				for tc.reject && first.Content != tc.result.Context {
					first = c.expect(evThinkingAppend) // past the empty one that cancels GPT-Live's own acknowledgement
				}
				answer := c.expect(evCommentaryAppend) // the answer's last frame, not yet acknowledged
				c.audioDelta(tone(SampleRate / 50))    // GPT-Live speaks it: the frames explain this speech
				time.Sleep(2 * speechGap)              // the model's audio pauses: its next audio is a new speech
				reply := map[string]any{"type": "session.commentary.appended", "event_id": "ack_" + answer.EventID, "client_event_id": answer.EventID, "start_ms": 0, "end_ms": 0}
				if tc.reject {
					reply = map[string]any{"type": evError, "event_id": "event_err", "error": map[string]any{"type": "invalid_request_error", "code": "fixture_active", "message": "Context is rejected while a fixture plays.", "client_event_id": first.EventID}}
				}
				if waitForWorker {
					c.send(reply)
					deadline := time.Now().Add(testWait)
					for openDelegations(s) != 0 {
						if time.Now().After(deadline) {
							t.Fatal("control: the delegation never ended")
						}
						time.Sleep(5 * time.Millisecond)
					}
					c.audioDelta(tone(SampleRate / 50))
				} else {
					// The server's answer and GPT-Live's next speech, back to back.
					c.writeMu.Lock()
					_ = c.ws.WriteJSON(reply)
					_ = c.ws.WriteJSON(map[string]any{"type": evOutputAudioDelta, "delta": base64.StdEncoding.EncodeToString(pcmBytes(tone(SampleRate / 50)))})
					c.writeMu.Unlock()
				}
				c.said("ordered reader barrier")
				waitEvent(t, s, voice.EventAgentText)
				if got := reports.Load(); got != 1 {
					t.Errorf("the speech after the server's answer was reported as answering the room %d times, want once", got)
				}
			})
		}
	}
}

// openDelegations is how many delegations s holds open.
func openDelegations(s *session) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.openDelegations)
}
