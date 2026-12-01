package gptlive

import (
	"sync"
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
