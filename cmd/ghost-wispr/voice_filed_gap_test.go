package main

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// heldAfterKeeping is the real session manager whose MessageKeptOn, once the
// manager has taken its first result, closes kept and waits for release
// before it returns: the transcript callback then waits between the manager's
// work and its hand-off to the voice.
type heldAfterKeeping struct {
	*session.Manager
	once          sync.Once
	kept, release chan struct{}
}

func (h *heldAfterKeeping) MessageKeptOn(stream session.LiveStream, mr *api.MessageResponse) (*api.MessageResponse, string, error) {
	kept, filedIn, err := h.Manager.MessageKeptOn(stream, mr)
	h.once.Do(func() {
		close(h.kept)
		<-h.release
	})
	return kept, filedIn, err
}

// heardByLoop is the exchange loop, which also reports each transcript the
// callback hands it on heard.
type heardByLoop struct {
	*voice.Loop
	heard chan voice.Transcript
}

func (h heardByLoop) OnTranscript(t *voice.Transcript) {
	h.heard <- *t
	h.Loop.OnTranscript(t)
}

// filingRig is the transcript callback over the real session manager, store
// and exchange loop, wired as main wires them. The manager's start and end
// hooks run the loop's, then report the session; each waits until the test
// lets it run (letStarts, letEnds).
type filingRig struct {
	store    *storage.SQLiteStore
	manager  *session.Manager
	loop     *voice.Loop
	held     *heldAfterKeeping
	callback transcriptCallback
	heard    chan voice.Transcript
	opened   chan *voice.Start
	started  chan string
	ended    chan string

	letOn, letStarts, letEnds func()
}

func newFilingRig(t *testing.T) *filingRig {
	t.Helper()
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	r := &filingRig{
		store: store, manager: manager,
		heard:   make(chan voice.Transcript, 4),
		opened:  make(chan *voice.Start, 1),
		started: make(chan string, 4),
		ended:   make(chan string, 4),
	}
	r.loop = voice.NewLoop(&voice.LoopConfig{
		Voice:    func() (voice.Voice, error) { return loopVoice{opened: r.opened}, nil },
		Recorder: store, Tap: voice.NewTap(), Detector: transcript.New([]string{"Wispr"}),
		Session: manager.SettledSession, SessionMark: manager.SessionMark, SessionOfStart: manager.SessionOfStart,
	})
	t.Cleanup(r.loop.Close)
	starts, ends := make(chan struct{}), make(chan struct{})
	r.letStarts, r.letEnds = sync.OnceFunc(func() { close(starts) }), sync.OnceFunc(func() { close(ends) })
	manager.SetSessionStartedHook(func(id string, seq uint64) {
		<-starts
		r.loop.SessionStarted(id, seq)
		r.started <- id
	})
	manager.SetSessionEndedHook(func(id string) {
		<-ends
		r.loop.SessionEnded(id)
		r.ended <- id
	})
	r.held = &heldAfterKeeping{Manager: manager, kept: make(chan struct{}), release: make(chan struct{})}
	r.letOn = sync.OnceFunc(func() { close(r.held.release) })
	// Before the manager's stop, which waits for its hooks.
	t.Cleanup(func() { r.letOn(); r.letStarts(); r.letEnds() })
	r.callback = transcriptCallback{manager: r.held, voice: heardByLoop{r.loop, r.heard}, stamp: func() (int, bool) { return 0, true }}
	return r
}

// hear hands the callback a final of text that ends its speech, and returns
// once the manager has taken it; the callback's error comes on the channel.
func (r *filingRig) hear(t *testing.T, text string) <-chan error {
	t.Helper()
	final := deepgramResult(t, `{"type":"Results","is_final":true,"speech_final":true,"channel":{"alternatives":[{"transcript":"`+text+
		`","words":[{"word":"x","punctuated_word":"`+text+`","start":1.0,"end":1.5}]}]}}`)
	done := make(chan error, 1)
	go func() { done <- r.callback.Message(final) }()
	nextOn(t, r.held.kept, "word from the session manager that it took the final")
	return done
}

// handOn lets the callback go on past the manager, and waits until it
// returns.
func (r *filingRig) handOn(t *testing.T, done <-chan error) {
	t.Helper()
	r.letOn()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(testWait):
		t.Fatal("the transcript callback did not return")
	}
}

// nextOn is the next value on ch.
func nextOn[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(testWait):
		t.Fatalf("no %s", what)
	}
	panic("unreachable")
}

// wake opens the voice with a wake, and returns the room's words in the seed
// it opens with.
func (r *filingRig) wake(t *testing.T) (sessionID string, recent []string) {
	t.Helper()
	r.loop.OnTranscript(roomResult("Wispr, what did we decide?"))
	start := nextOn(t, r.opened, "voice opened by the wake")
	for _, turn := range start.Seed.Recent {
		recent = append(recent, turn.Text)
	}
	return start.SessionID, recent
}

// storedText is the text of each segment the store holds for sessionID.
func (r *filingRig) storedText(t *testing.T, sessionID string) []string {
	t.Helper()
	segments, err := r.store.GetSegments(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, s := range segments {
		texts = append(texts, s.Text)
	}
	return texts
}

// TestTheNextMeetingsVoiceGetsNoneOfTheWordsTheOldMeetingKeptAsItEnded fails
// if the next meeting's voice opens with the words of a final the old meeting
// keeps, when the old meeting's end and the next meeting's start run after
// the session manager took the final and before the transcript callback
// hands it on. The manager must say where the words are filed in the step
// that keeps them: read later, it names the next meeting, and the old end
// does not drop them. The loop must not keep a final filed in a meeting whose
// end it has taken already: the manager runs the end's hook as background
// work, which can run before the hand-off. The control hands the final on
// before the old end.
func TestTheNextMeetingsVoiceGetsNoneOfTheWordsTheOldMeetingKeptAsItEnded(t *testing.T) {
	const words = "Old meeting chose crimson."
	const (
		control = "control: the callback hands the final on before the old end"
		gap     = "the old end and the next start run before the callback hands the final on"
		gapHook = "the old end, its hook and the next start run before the callback hands the final on"
	)
	for _, mode := range []string{control, gap, gapHook} {
		t.Run(mode, func(t *testing.T) {
			runParallel(t)
			r := newFilingRig(t)
			r.letStarts()
			old, err := r.manager.ManualStartSession(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}
			if got := nextOn(t, r.started, "start hook of the old meeting"); got != old {
				t.Fatalf("control: the start hook ran for %s, want the old meeting %s", got, old)
			}
			done := r.hear(t, words)
			if mode == control {
				r.handOn(t, done)
			}
			endHookRan := func() {
				t.Helper()
				r.letEnds()
				if got := nextOn(t, r.ended, "end hook of the old meeting"); got != old {
					t.Fatalf("control: the end hook ran for %s, want the old meeting %s", got, old)
				}
			}
			if err := r.manager.ForceEndSessionOf(t.Context(), old); err != nil {
				t.Fatal(err)
			}
			if mode == gapHook {
				endHookRan()
			}
			nextID, err := r.manager.ManualStartSession(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}
			if got := nextOn(t, r.started, "start hook of the next meeting"); got != nextID {
				t.Fatalf("control: the start hook ran for %s, want the next meeting %s", got, nextID)
			}
			if mode != control {
				r.handOn(t, done)
			}
			if mode != gapHook {
				endHookRan()
			}
			heard := nextOn(t, r.heard, "final handed to the voice")
			opened, recent := r.wake(t)

			if got := r.storedText(t, old); !slices.Equal(got, []string{words}) {
				t.Fatalf("control: the old meeting stored %q, want %q", got, words)
			}
			if got := r.storedText(t, nextID); len(got) != 0 {
				t.Fatalf("control: the next meeting stored %q, want nothing", got)
			}
			if opened != nextID {
				t.Fatalf("control: the wake opened the voice in %q, want the next meeting %s", opened, nextID)
			}
			if !heard.Filed || heard.FiledIn != old {
				t.Errorf("the final the old meeting stored reached the voice filed %v in %q, want filed in the old meeting %s", heard.Filed, heard.FiledIn, old)
			}
			if slices.Contains(recent, words) {
				t.Errorf("the next meeting's voice opened with the old meeting's words in its seed: %q", recent)
			}
		})
	}
}

// TestTheNextMeetingsVoiceGetsNoneOfTheWordsThatOpenedTheOldMeeting fails if
// the final whose words open a meeting reaches the voice filed in no meeting
// after the loop has heard that meeting's start (Loop.SessionStarted, which
// the session manager runs in its own goroutine as the words' store opens the
// meeting): no start is left to file the words in it, so its end leaves them,
// and the next meeting's start takes them into the next voice's seed. The
// control lets the start hook run after the callback hands the final on.
func TestTheNextMeetingsVoiceGetsNoneOfTheWordsThatOpenedTheOldMeeting(t *testing.T) {
	const words = "Old meeting opens on crimson."
	for _, hookFirst := range []bool{false, true} {
		name := "control: the loop hears the start after the callback hands the final on"
		if hookFirst {
			name = "the loop hears the start before the callback hands the final on"
		}
		t.Run(name, func(t *testing.T) {
			runParallel(t)
			r := newFilingRig(t)
			r.letEnds()
			done := r.hear(t, words)
			var old string
			if hookFirst {
				r.letStarts()
				old = nextOn(t, r.started, "start hook of the meeting the words opened")
				r.handOn(t, done)
			} else {
				r.handOn(t, done)
				r.letStarts()
				old = nextOn(t, r.started, "start hook of the meeting the words opened")
			}
			heard := nextOn(t, r.heard, "final handed to the voice")
			if err := r.manager.ForceEndSessionOf(t.Context(), old); err != nil {
				t.Fatal(err)
			}
			if got := nextOn(t, r.ended, "end hook of the old meeting"); got != old {
				t.Fatalf("control: the end hook ran for %s, want the old meeting %s", got, old)
			}
			nextID, err := r.manager.ManualStartSession(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}
			if got := nextOn(t, r.started, "start hook of the next meeting"); got != nextID {
				t.Fatalf("control: the start hook ran for %s, want the next meeting %s", got, nextID)
			}
			opened, recent := r.wake(t)

			if got := r.storedText(t, old); !slices.Equal(got, []string{words}) {
				t.Fatalf("control: the meeting the words opened stored %q, want %q", got, words)
			}
			if opened != nextID {
				t.Fatalf("control: the wake opened the voice in %q, want the next meeting %s", opened, nextID)
			}
			if hookFirst && (!heard.Filed || heard.FiledIn != old) {
				t.Errorf("the final that opened the meeting reached the voice filed %v in %q after the loop heard its start, want filed in that meeting %s", heard.Filed, heard.FiledIn, old)
			}
			if slices.Contains(recent, words) {
				t.Errorf("the next meeting's voice opened with the words that opened the old meeting in its seed: %q", recent)
			}
		})
	}
}

// TestTheVoiceOfAMeetingGetsTheWordsThatMeetingKept fails if a wake in a
// meeting opens the voice without the words of a final that meeting keeps.
// The loop does not keep a final filed in a meeting that is no longer the
// settled one, since that meeting's end may have dropped its words already;
// it must keep each final filed in the meeting that is, whether the loop
// hears the meeting's start before or after the final: one spoken in the
// meeting, and the one that opened it.
func TestTheVoiceOfAMeetingGetsTheWordsThatMeetingKept(t *testing.T) {
	const words = "This meeting chose crimson."
	type mode struct {
		name             string
		opens, hookFirst bool
	}
	for _, m := range []mode{
		{"a final spoken in the meeting after the loop heard its start", false, true},
		{"a final spoken in the meeting before the loop heard its start", false, false},
		{"the final that opened the meeting, handed on after the loop heard its start", true, true},
		{"the final that opened the meeting, handed on before the loop heard its start", true, false},
	} {
		t.Run(m.name, func(t *testing.T) {
			runParallel(t)
			r := newFilingRig(t)
			r.letEnds()
			var started string
			if !m.opens {
				id, err := r.manager.ManualStartSession(t.Context(), "")
				if err != nil {
					t.Fatal(err)
				}
				started = id
			}
			heardStart := func() string {
				t.Helper()
				r.letStarts()
				return nextOn(t, r.started, "start hook of the meeting")
			}
			var meeting string
			if m.hookFirst && !m.opens {
				meeting = heardStart()
			}
			done := r.hear(t, words)
			if m.hookFirst && m.opens {
				meeting = heardStart()
			}
			r.handOn(t, done)
			if !m.hookFirst {
				meeting = heardStart()
			}
			heard := nextOn(t, r.heard, "final handed to the voice")
			opened, recent := r.wake(t)

			if !m.opens && meeting != started {
				t.Fatalf("control: the start hook ran for %s, want the meeting %s", meeting, started)
			}
			if got := r.storedText(t, meeting); !slices.Equal(got, []string{words}) {
				t.Fatalf("control: the meeting stored %q, want %q", got, words)
			}
			if opened != meeting {
				t.Fatalf("control: the wake opened the voice in %q, want the meeting %s", opened, meeting)
			}
			if !heard.Filed || heard.FiledIn != meeting {
				t.Errorf("the final the meeting stored reached the voice filed %v in %q, want filed in the meeting %s", heard.Filed, heard.FiledIn, meeting)
			}
			if !slices.Contains(recent, words) {
				t.Errorf("the meeting's voice opened without the words of the final the meeting kept in its seed: %q", recent)
			}
		})
	}
}

// TestAVoiceOpenedAfterTheOldMeetingEndedGetsNoneOfItsWords fails if a wake
// after the old meeting's end, and before the loop hears that end
// (Loop.SessionEnded, which the session manager runs once it moved off the
// meeting), opens the voice with the old meeting's words in its seed: with no
// meeting current, or in the next meeting. The control wakes before the old
// end: its seed holds them.
func TestAVoiceOpenedAfterTheOldMeetingEndedGetsNoneOfItsWords(t *testing.T) {
	const words = "Old meeting chose crimson."
	const (
		control   = "control: the wake comes before the old meeting's end"
		noMeeting = "the wake comes after the old end, with no meeting current"
		next      = "the wake comes in the next meeting"
	)
	for _, mode := range []string{control, noMeeting, next} {
		t.Run(mode, func(t *testing.T) {
			runParallel(t)
			r := newFilingRig(t)
			r.letStarts()
			old, err := r.manager.ManualStartSession(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}
			if got := nextOn(t, r.started, "start hook of the old meeting"); got != old {
				t.Fatalf("control: the start hook ran for %s, want the old meeting %s", got, old)
			}
			r.handOn(t, r.hear(t, words))
			if heard := nextOn(t, r.heard, "final handed to the voice"); !heard.Filed || heard.FiledIn != old {
				t.Fatalf("control: the final reached the voice filed %v in %q, want filed in the old meeting %s", heard.Filed, heard.FiledIn, old)
			}
			want := old
			if mode != control {
				if err := r.manager.ForceEndSessionOf(t.Context(), old); err != nil {
					t.Fatal(err)
				}
				want = ""
			}
			if mode == next {
				nextID, err := r.manager.ManualStartSession(t.Context(), "")
				if err != nil {
					t.Fatal(err)
				}
				if got := nextOn(t, r.started, "start hook of the next meeting"); got != nextID {
					t.Fatalf("control: the start hook ran for %s, want the next meeting %s", got, nextID)
				}
				want = nextID
			}
			opened, recent := r.wake(t)

			if got := r.storedText(t, old); !slices.Equal(got, []string{words}) {
				t.Fatalf("control: the old meeting stored %q, want %q", got, words)
			}
			if opened != want {
				t.Fatalf("control: the wake opened the voice in %q, want %q", opened, want)
			}
			if mode == control {
				if !slices.Contains(recent, words) {
					t.Errorf("control: the old meeting's voice opened without its words in its seed: %q", recent)
				}
				return
			}
			if slices.Contains(recent, words) {
				t.Errorf("a voice opened after the old meeting ended has the old meeting's words in its seed: %q", recent)
			}
		})
	}
}
