package session

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// shownHub records what the page is shown: each interim and each stored
// segment, as "session: text".
type shownHub struct {
	hubMock
	seen     sync.Mutex
	interims []string
	segments []string
}

func (h *shownHub) BroadcastLiveTranscriptInterim(sessionID string, speaker int, text string, startTime float64) {
	h.hubMock.BroadcastLiveTranscriptInterim(sessionID, speaker, text, startTime)
	h.seen.Lock()
	defer h.seen.Unlock()
	h.interims = append(h.interims, sessionID+": "+text)
}

//nolint:gocritic // Test double matches the Hub contract.
func (h *shownHub) BroadcastLiveTranscript(sessionID string, seg transcribe.Segment) {
	h.hubMock.BroadcastLiveTranscript(sessionID, seg)
	h.seen.Lock()
	defer h.seen.Unlock()
	h.segments = append(h.segments, sessionID+": "+seg.Text)
}

func (h *shownHub) shown() (interims, segments []string) {
	h.seen.Lock()
	defer h.seen.Unlock()
	return slices.Clone(h.interims), slices.Clone(h.segments)
}

// TestThePageShowsNoInterimUnderASessionWhoseEndWaits fails if the page is
// shown the words spoken after a resume under the paused session while its
// end waits before its clearing write (the voice's wait), or if it is not
// shown them under the next session once that end is done. Those words go to
// the next session: a page that showed them under the paused one would show
// a person words in the wrong meeting. The control is the same words while
// the session takes them: the page shows them under it.
func TestThePageShowsNoInterimUnderASessionWhoseEndWaits(t *testing.T) {
	for _, during := range []bool{false, true} {
		name := "control: the words while the session takes them"
		if during {
			name = "the words after a resume while the paused session's end waits"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := newStoreMock()
			hub := &shownHub{}
			manager := NewManager(store, &recorderMock{}, nil, hub, NewDetector(time.Hour), 0)
			paused, err := manager.ManualStartSession(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			interim := liveResult(t, false, false, "After", "the")
			final := liveResult(t, true, false, "After", "the", "resume.")
			speak := func() {
				for _, mr := range []*api.MessageResponse{interim, final} {
					if _, err := manager.MessageKept(mr); err != nil {
						t.Error(err)
					}
				}
			}
			if !during {
				speak()
				interims, _ := hub.shown()
				for _, want := range []string{paused + ": After the", paused + ": After the resume."} {
					if !slices.Contains(interims, want) {
						t.Fatalf("control: the page was shown the interims %q, want %q among them", interims, want)
					}
				}
				return
			}
			manager.PauseCapture()
			var once sync.Once
			manager.SetBeforeSessionEndHook(func(string) {
				once.Do(func() {
					manager.ResumeCapture()
					speak()
				})
			})
			if err := manager.ForceEndSessionOf(ctx, paused); err != nil {
				t.Fatal(err)
			}
			next, _ := manager.ActiveSession()
			if next == "" || next == paused {
				t.Fatalf("after the end of %s the current session is %q, want a new one with the words spoken after the resume", paused, next)
			}
			if _, err := manager.MessageKept(liveResult(t, false, false, "And")); err != nil {
				t.Fatal(err)
			}
			interims, segments := hub.shown()
			for _, shown := range interims {
				if strings.HasPrefix(shown, paused+": ") {
					t.Fatalf("the page was shown %q under the paused session %s while its end waited, want the words after the resume under the next session only (all interims: %q)", shown, paused, interims)
				}
			}
			if want := next + ": After the resume."; !slices.Contains(segments, want) {
				t.Fatalf("the page was shown the segments %q, want %q", segments, want)
			}
			if want := next + ": And"; !slices.Contains(interims, want) {
				t.Fatalf("the page was shown the interims %q, want %q", interims, want)
			}
		})
	}
}
