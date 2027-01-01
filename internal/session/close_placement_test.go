package session

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/recording"
)

// TestAWordAcrossTheCloseIsStoredWhereItIsPlaced fails if a word of a final
// heard while a session's end saves its recording, after the recording
// closed, is stored in another session than MessagePlacedOn places it in: the
// voice keeps the word with the session the placement names, so the next
// session's conversations lack a word it stores, or hold one it does not.
// The final waits in the buffer until the end has sealed the session, whose
// end sorts the words; the control is the same final flushed before the seal.
func TestAWordAcrossTheCloseIsStoredWhereItIsPlaced(t *testing.T) {
	for _, buffered := range []bool{true, false} {
		name := "buffered through the seal"
		if !buffered {
			name = "control: flushed before the seal"
		}
		t.Run(name, func(t *testing.T) {
			c, slow := endingCapture(t)
			c.manager.SetLiveStream(clockStream{c})
			c.say(1, 2)
			c.hear(timedResult(t, true, true, 0, "Bye."))
			first, _ := c.manager.ActiveSession()
			c.say(3, 4)
			ended := make(chan error, 1)
			go func() { ended <- c.manager.endCurrentSession(context.Background()) }()
			<-slow.closed // the recording closed at 4 s
			c.say(10, 11)
			// BEFORE is before the close; ACROSS starts before it, and its
			// middle is after it; AFTER is after it.
			heard := []string{"BEFORE", "ACROSS", "AFTER"}
			kept, p, err := c.manager.MessagePlacedOn(nil, timedResult(t, true, !buffered, 2800*time.Millisecond, heard...))
			if err != nil {
				t.Fatal(err)
			}
			if kept == nil {
				t.Fatal("the manager kept nothing of a final heard after the recording closed")
			}
			close(slow.release)
			if err := <-ended; err != nil {
				t.Fatal(err)
			}
			next, _ := c.manager.ActiveSession()
			if next == "" || next == first {
				t.Fatalf("the current session is %q; want a next one, opened by the words after the close", next)
			}

			placed := map[string][]string{}
			for i, word := range heard {
				placed[placedIn(c.manager, p, i)] = append(placed[placedIn(c.manager, p, i)], word)
			}
			if len(placed[first]) == 0 || len(placed[next]) == 0 {
				t.Fatalf("control: the placement puts %v in %s and %v in %s (%+v); want some words in each", placed[first], first, placed[next], next, p)
			}
			if got := storedWords(c, next); !slices.Equal(got, placed[next]) {
				t.Errorf("%s stores %v of the final; the placement puts %v in it (%+v)", next, got, placed[next], p)
			}
			for _, word := range storedWords(c, first) {
				if word != "Bye." && !slices.Contains(placed[first], word) {
					t.Errorf("%s stores %s, which the placement puts in %q (%+v)", first, word, placedIn(c.manager, p, slices.Index(heard, word)), p)
				}
			}
		})
	}
}

// placedIn is the session p places word i in: "" for none.
func placedIn(m *Manager, p Placement, i int) string {
	switch {
	case i < p.Gone:
		return ""
	case i < p.Split && p.Session != "":
		return p.Session
	default:
		_, _, of := m.SessionMarkAndStarts(p.Starts + 1)
		return of[0]
	}
}

// storedWords is the words of session id's live transcript, in order.
func storedWords(c *capture, id string) []string {
	c.t.Helper()
	return strings.Fields(strings.Join(c.textOf(id), " "))
}

// windowRecorder is the real recorder. Its first holds EndSession calls each
// wait, once their recording is closed, until the test frees them: the time
// the encode takes, while the session is still current. With failSave its
// first save fails, as on a full disk: the recording stays closed and unsaved,
// for the next EndSession to save.
type windowRecorder struct {
	*audio.Recorder
	dir      string
	failSave bool
	closed   chan struct{}
	release  chan struct{}

	mu     sync.Mutex
	holds  int
	failed bool
}

func (r *windowRecorder) EndSession(id string) (string, error) {
	r.mu.Lock()
	fail := r.failSave && !r.failed
	r.failed = r.failed || fail
	hold := r.holds > 0
	if hold {
		r.holds--
	}
	r.mu.Unlock()
	raw := recording.RawPath(r.dir, id)
	if fail {
		if err := os.Rename(raw, raw+".away"); err != nil {
			return "", err
		}
	}
	path, err := r.Recorder.EndSession(id)
	if fail {
		if back := os.Rename(raw+".away", raw); back != nil {
			return "", errors.Join(err, back)
		}
		if err == nil {
			return "", errors.New("control: the save of a recording with no raw file succeeded")
		}
	}
	if hold {
		r.closed <- struct{}{}
		<-r.release
	}
	return path, err
}

// waitClosed waits until a held EndSession has closed its recording.
func (r *windowRecorder) waitClosed(t *testing.T) {
	t.Helper()
	select {
	case <-r.closed:
	case <-time.After(10 * time.Second):
		t.Fatal("no end closed the recording")
	}
}

// placedResult is a result the manager kept, and where it placed its words.
type placedResult struct {
	words []string
	p     Placement
}

// TestEveryWordIsStoredWhereItIsPlacedHoweverTheEndTurnsOut fails if a word
// is stored in another session than the one MessagePlacedOn placed it in,
// read once every word is stored, whether the end of the session it was heard
// in succeeds or fails, and whether a flush or a retried end comes next: the
// voice keeps a word with the session its placement names, so a failed end
// that stores in A the words it placed in the start after A would hand A's
// words to the next meeting's seed and calls. A retried end, when it comes
// before any flush (the silence timer, or an end queued behind the failed
// one), leaves those words to the next session, as placed; so does a flush
// while the retry runs. Words placed in a session run are stored in it, or in
// none when its end sealed it before a flush took them (Placement).
func TestEveryWordIsStoredWhereItIsPlacedHoweverTheEndTurnsOut(t *testing.T) {
	const (
		flush      = "a flush"
		retry      = "a retry"
		flushInEnd = "a flush while the retry runs"
	)
	for _, end := range []struct {
		name                             string
		refuseClose, failSave, refuseEnd bool
	}{
		{name: "the end succeeds"},
		{name: "the close-time write is refused", refuseClose: true},
		{name: "the save fails", failSave: true},
		{name: "the end write is refused", refuseEnd: true},
	} {
		for _, next := range []string{flush, retry, flushInEnd} {
			if end.refuseEnd && next == flushInEnd {
				continue // the retry of a saved recording has no wait before its seal
			}
			t.Run(end.name+", then "+next, func(t *testing.T) {
				dir := t.TempDir()
				rec := &windowRecorder{Recorder: audio.NewRecorder(dir), dir: dir, failSave: end.failSave, closed: make(chan struct{}), release: make(chan struct{})}
				if !end.refuseClose {
					rec.holds++ // the first end's encode
				}
				if next == flushInEnd {
					rec.holds++ // the retry's
				}
				mock := newStoreMock()
				var store Store = mock
				if end.refuseClose {
					store = &closeRefusingStore{storeMock: mock}
				}
				c := &capture{t: t, dir: dir, store: mock, recorder: rec.Recorder, manager: NewManager(store, rec, nil, nil, NewDetector(time.Hour), 0), mic: rec.Writer(io.Discard)}
				c.manager.SetLiveStream(clockStream{c})
				var heard []placedResult
				hear := func(speechFinal bool, at time.Duration, words ...string) {
					t.Helper()
					kept, p, err := c.manager.MessagePlacedOn(nil, timedResult(t, true, speechFinal, at, words...))
					if err != nil {
						t.Fatal(err)
					}
					if kept == nil {
						t.Fatalf("the manager kept nothing of %v", words)
					}
					heard = append(heard, placedResult{words, p})
				}
				endNow := func() <-chan error {
					ended := make(chan error, 1)
					go func() { ended <- c.manager.endCurrentSession(context.Background()) }() // the silence timer: no flush first
					return ended
				}

				c.say(1, 2)
				hear(true, 0, "Bye.")
				first, _ := c.manager.ActiveSession()
				c.say(3, 4)
				if end.refuseEnd {
					mock.mu.Lock()
					mock.endSessionErr = errors.New("planted: the store refused the end")
					mock.mu.Unlock()
				}
				ended := endNow()
				if end.refuseClose {
					if err := <-ended; err == nil {
						t.Fatal("control: the end whose close-time write was refused succeeded")
					}
				} else {
					rec.waitClosed(t) // the recording closed at 4 s
				}
				c.say(10, 11)
				// BEFORE is before the close; ACROSS starts before it, and its
				// middle is after it; AFTER is after it. They wait in the buffer.
				hear(false, 2800*time.Millisecond, "BEFORE", "ACROSS", "AFTER")
				if p := heard[1].p; !end.refuseClose && (p.Session != first || p.Split != 1) {
					t.Fatalf("control: the words heard after the close are placed %+v; want BEFORE in %s and the rest in the next start", p, first)
				}
				if !end.refuseClose {
					rec.release <- struct{}{}
					err := <-ended
					if failed := end.failSave || end.refuseEnd; (err != nil) != failed {
						t.Fatalf("control: the end returned %v; want it to fail %v", err, failed)
					}
				}
				mock.mu.Lock()
				mock.endSessionErr = nil
				mock.mu.Unlock()

				// LATER is said after every recording closed so far, so that no
				// end's floor drops it.
				later := func() {
					c.say(12)
					hear(true, 6200*time.Millisecond, "LATER")
				}
				switch next {
				case flush:
					later()
					if err := <-endNow(); err != nil {
						t.Fatal(err)
					}
				case retry:
					if err := <-endNow(); err != nil {
						t.Fatal(err)
					}
					later()
				case flushInEnd:
					ended := endNow()
					rec.waitClosed(t)
					later()
					rec.release <- struct{}{}
					if err := <-ended; err != nil {
						t.Fatal(err)
					}
				}
				c.say(13)
				hear(true, 7200*time.Millisecond, "NEXT")
				wantStoredAsPlaced(t, c, heard)
			})
		}
	}
}

// wantStoredAsPlaced fails t if a word of heard is stored in another session
// than its placement names (placedIn, read now), or in none while its
// placement names one: only a word of a session run may be stored in none,
// when the end sealed its session before a flush took it.
func wantStoredAsPlaced(t *testing.T, c *capture, heard []placedResult) {
	t.Helper()
	stored := map[string]string{}
	c.store.mu.Lock()
	for id, segments := range c.store.segments {
		for _, segment := range segments {
			for _, word := range strings.Fields(segment.Text) {
				stored[word] = id
			}
		}
	}
	c.store.mu.Unlock()
	for _, r := range heard {
		for i, word := range r.words {
			want := placedIn(c.manager, r.p, i)
			got, ok := stored[word]
			inSessionRun := r.p.Session != "" && i >= r.p.Gone && i < r.p.Split
			switch {
			case ok && got != want:
				t.Errorf("%s is stored in %s; its placement %+v puts it in %q", word, got, r.p, want)
			case !ok && want != "" && !inSessionRun:
				t.Errorf("%s is stored in no session; its placement %+v puts it in %s", word, r.p, want)
			}
		}
	}
}
