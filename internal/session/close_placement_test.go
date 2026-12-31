package session

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestAWordAcrossTheCloseIsStoredWherePlaceKeptPlacesIt fails if a word of a
// final heard while a session's end saves its recording, after the recording
// closed, is stored in another session than PlaceKept places it in: the voice
// keeps the word with the session PlaceKept names, so the next session's
// conversations lack a word it stores, or hold one it does not. The final
// waits in the buffer until the end has sealed the session, whose end sorts
// the words; the control is the same final flushed before the seal.
func TestAWordAcrossTheCloseIsStoredWherePlaceKeptPlacesIt(t *testing.T) {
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
			kept, err := c.manager.MessageKeptOn(nil, timedResult(t, true, !buffered, 2800*time.Millisecond, heard...))
			if err != nil {
				t.Fatal(err)
			}
			if kept == nil {
				t.Fatal("the manager kept nothing of a final heard after the recording closed")
			}
			p := c.manager.PlaceKept(nil, kept)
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
				t.Fatalf("control: PlaceKept placed %v in %s and %v in %s (%+v); want some words in each", placed[first], first, placed[next], next, p)
			}
			if got := storedWords(c, next); !slices.Equal(got, placed[next]) {
				t.Errorf("%s stores %v of the final; PlaceKept placed %v in it (%+v)", next, got, placed[next], p)
			}
			for _, word := range storedWords(c, first) {
				if word != "Bye." && !slices.Contains(placed[first], word) {
					t.Errorf("%s stores %s, which PlaceKept placed in %q (%+v)", first, word, placedIn(c.manager, p, slices.Index(heard, word)), p)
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
		return m.SessionOfStart(p.Starts + 1)
	}
}

// storedWords is the words of session id's live transcript, in order.
func storedWords(c *capture, id string) []string {
	c.t.Helper()
	return strings.Fields(strings.Join(c.textOf(id), " "))
}
