package session

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

// TestWordsSpokenBeforeThePauseReachThePausedSessionAfterItsEndFails fails if
// a final result that comes after a failed end of a paused session, for words
// spoken before the pause, is lost instead of stored in that session by the
// end's retry. While capture stays paused, every word that waits in the
// buffer was spoken before the pause, so it belongs to the paused session.
// The end's write is refused once, after the recording closed and the
// session was sealed; the late final comes; then the end is retried, as the
// capture pause retries it (cmd/ghost-wispr's settleCapturePause). The
// control has the late final come before the end, which nothing refuses.
func TestWordsSpokenBeforeThePauseReachThePausedSessionAfterItsEndFails(t *testing.T) {
	cases := []struct {
		name string
		// fail refuses the end's clearing write once, before the late final.
		fail bool
		// speechFinal makes the late final end the speech, so it is flushed at
		// once instead of waiting for an utterance end.
		speechFinal bool
		// utteranceEnd sends an utterance end after the late final.
		utteranceEnd bool
	}{
		{name: "control: the late final comes before the end"},
		{name: "a late final, then the retry", fail: true},
		{name: "a late final that ends the speech, then the retry", fail: true, speechFinal: true},
		{name: "a late final and an utterance end, then the retry", fail: true, utteranceEnd: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			c := newCapture(t)
			c.manager.SetLiveStream(clockStream{c})
			c.say(1, 2, 3, 4, 5, 6)
			c.hear(timedResult(t, true, true, 0, "Good", "morning."))
			paused, _ := c.manager.ActiveSession()
			if paused == "" {
				t.Fatal("control: no session started")
			}
			c.manager.PauseCapture()
			late := timedResult(t, true, tc.speechFinal, 2, "Late", "words.")
			if !tc.fail {
				c.hear(late)
			} else {
				c.store.mu.Lock()
				c.store.endSessionErr = errors.New("disk I/O error")
				c.store.mu.Unlock()
				if err := c.manager.ForceEndSessionOf(ctx, paused); err == nil {
					t.Fatal("control: the end whose write the store refused succeeded")
				}
				c.store.mu.Lock()
				c.store.endSessionErr = nil
				c.store.mu.Unlock()
				c.hear(late)
				if tc.utteranceEnd {
					if err := c.manager.UtteranceEnd(nil); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := c.manager.ForceEndSessionOf(ctx, paused); err != nil {
				t.Fatalf("the end's retry: %v", err)
			}
			want := []string{"Good morning.", "Late words."}
			if got := c.textOf(paused); !slices.Equal(got, want) {
				t.Fatalf("the paused session %s holds %q after its end, want %q", paused, got, want)
			}
			if active, _ := c.manager.ActiveSession(); active != "" {
				t.Fatalf("the words spoken before the pause opened session %s, want none while capture is paused", active)
			}
		})
	}
}
