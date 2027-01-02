package session

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestSessionMarkSplitsWordsAtTheCloseAsTheTranscriptDoes fails if SessionMark, while a
// session ends, names for a word another session than the one whose transcript keeps
// it. The ending session's recording closed 3 s into the capture, and 2 s more were
// captured since: a word 2.9 s into the live stream was captured just before the close,
// and stays in the ending session; one 3.1 s in, just after, waits for the next session,
// so the mark names none for it, and a word the voice cannot time counts as captured
// now. With no live stream every word counts as captured now, as the transcript takes
// it. While capture is paused no word leaves the ending session. It fails too if
// Starting does not say, while the end runs, that a start may follow it, or says so
// once it is done.
func TestSessionMarkSplitsWordsAtTheCloseAsTheTranscriptDoes(t *testing.T) {
	for _, tc := range []struct {
		name          string
		stream, pause bool
		before, after bool // the word just before the close, or just after it, stays in the ending session
	}{
		{"with a live stream", true, false, true, false},
		{"without a live stream", false, false, false, false},
		{"while capture is paused", true, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, slow := endingCapture(t)
			if tc.stream {
				c.manager.SetLiveStream(clockStream{c})
			}
			c.say(1, 2)
			c.hear(timedResult(t, true, true, 0, "Bye."))
			first, _ := c.manager.ActiveSession()
			if first == "" {
				t.Fatal("control: no session started")
			}
			c.say(3)
			ended := make(chan error, 1)
			go func() { ended <- c.manager.endCurrentSession(context.Background()) }()
			<-slow.closed // the recording closed; its end runs on
			c.say(10, 11)
			if tc.pause {
				c.manager.PauseCapture()
			}
			if !c.manager.Starting() {
				t.Error("Starting() = false while the session ends, want true")
			}
			mark := func(spoken time.Time, word string, stays bool) {
				t.Helper()
				id, starts := c.manager.SessionMark(spoken)
				want := ""
				if stays {
					want = first
				}
				if id != want || starts != 1 {
					t.Errorf("SessionMark for %s = (%q, %d), want (%q, 1)", word, id, starts, want)
				}
			}
			// A word at into the stream was captured c.said-at ago (clockStream).
			ago := func(at time.Duration) time.Time { return time.Now().Add(at - c.said) }
			mark(ago(2900*time.Millisecond), "the word just before the close", tc.before)
			mark(ago(3100*time.Millisecond), "the word just after the close", tc.after)
			mark(time.Time{}, "an untimed word", tc.pause)

			c.hear(timedResult(t, true, true, 2900*time.Millisecond, "Last."))
			c.hear(timedResult(t, true, true, 3100*time.Millisecond, "Hello."))
			close(slow.release)
			if err := <-ended; err != nil {
				t.Fatal(err)
			}
			if c.manager.Starting() {
				t.Error("Starting() = true once the end is done, want false")
			}
			next, _ := c.manager.ActiveSession()
			for _, w := range []struct {
				word  string
				stays bool
			}{{"Last.", tc.before}, {"Hello.", tc.after}} {
				if w.stays {
					if !strings.Contains(strings.Join(c.textOf(first), " "), w.word) {
						t.Errorf("the ending session's transcript is %q, want %q in it, as SessionMark said", c.textOf(first), w.word)
					}
					continue
				}
				if next == "" || next == first || !strings.Contains(strings.Join(c.textOf(next), " "), w.word) {
					t.Errorf("%q is not in the transcript of a next session (%q), as SessionMark said", w.word, next)
				}
			}
			if next != "" && next != first {
				if id, starts := c.manager.SessionMark(time.Time{}); id != next || starts != 2 {
					t.Errorf("once the next session started, SessionMark = (%q, %d), want (%q, 2)", id, starts, next)
				}
			}
		})
	}
}

// TestWordsWithNoEndOfASentencePromiseNoStart fails if Starting says that a start will
// follow once an end is done, because words that came after it wait for the end of their
// sentence. That can stay away, and a question of the voice would then wait for a start
// that does not come. Control: once the sentence ends, the words start the next session.
func TestWordsWithNoEndOfASentencePromiseNoStart(t *testing.T) {
	c, slow := endingCapture(t)
	c.manager.SetLiveStream(clockStream{c})
	c.say(1, 2)
	c.hear(timedResult(t, true, true, 0, "Bye."))
	c.say(3)
	ended := make(chan error, 1)
	go func() { ended <- c.manager.endCurrentSession(context.Background()) }()
	<-slow.closed
	close(slow.release)
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
	c.say(10, 11)
	c.hear(timedResult(t, true, false, 10*time.Second, "Hello"))
	if c.manager.Starting() {
		t.Error("Starting() = true as words wait for the end of their sentence, want false")
	}
	if err := c.manager.UtteranceEnd(nil); err != nil {
		t.Fatal(err)
	}
	if next, _ := c.manager.ActiveSession(); next == "" || !strings.Contains(strings.Join(c.textOf(next), " "), "Hello") {
		t.Errorf("control: once the sentence ended, the session is %q with the words %q, want a new one with %q", next, c.textOf(next), "Hello")
	}
}

// failingEndStore is a store whose next EndSession fails.
type failingEndStore struct{ *storeMock }

func (s failingEndStore) EndSession(string, time.Time, string, string) error {
	return context.DeadlineExceeded
}

// TestAFailedEndKeepsTheWordsOfItsSession fails if SessionMark names no session, or
// Starting says a start may follow, once an end failed after its recording closed:
// the session is current again, the words said since go to it, and no next session
// starts for them.
func TestAFailedEndKeepsTheWordsOfItsSession(t *testing.T) {
	c, slow := endingCapture(t)
	c.manager.store = failingEndStore{c.store}
	c.manager.SetLiveStream(clockStream{c})
	c.say(1, 2)
	c.hear(timedResult(t, true, true, 0, "Bye."))
	first, _ := c.manager.ActiveSession()
	c.say(3)
	ended := make(chan error, 1)
	go func() { ended <- c.manager.endCurrentSession(context.Background()) }()
	<-slow.closed
	c.say(10, 11)
	if id, _ := c.manager.SessionMark(time.Time{}); id != "" {
		t.Errorf("control: while the end runs SessionMark = %q for a word after the close, want none", id)
	}
	close(slow.release)
	if err := <-ended; err == nil {
		t.Fatal("control: the end did not fail")
	}
	if c.manager.Starting() {
		t.Error("Starting() = true after the end failed, want false: no start follows it")
	}
	if id, starts := c.manager.SessionMark(time.Time{}); id != first || starts != 1 {
		t.Errorf("after the end failed SessionMark = (%q, %d), want (%q, 1)", id, starts, first)
	}
	c.hear(timedResult(t, true, true, 3100*time.Millisecond, "Hello."))
	if got, _ := c.manager.ActiveSession(); got != first || !strings.Contains(strings.Join(c.textOf(first), " "), "Hello.") {
		t.Errorf("after the end failed the current session is %q and %s holds %q, want %q to hold %q", got, first, c.textOf(first), first, "Hello.")
	}
}
