package main

import (
	"context"
	"path/filepath"
	"slices"
	"strconv"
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

func (h *heldAfterKeeping) MessageKeptOn(stream session.LiveStream, mr *api.MessageResponse) (*api.MessageResponse, session.Filing, error) {
	kept, filed, err := h.Manager.MessageKeptOn(stream, mr)
	h.once.Do(func() {
		close(h.kept)
		<-h.release
	})
	return kept, filed, err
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

// filingStore is the rig's store: its session ends can be refused
// (refusingStore), and its session creations held (holdCreates).
type filingStore struct {
	*refusingStore
	mu      sync.Mutex
	creates chan struct{}
}

// holdCreates holds each session creation from now until the test calls the
// function it returns.
func (s *filingStore) holdCreates() (letGo func()) {
	creates := make(chan struct{})
	s.mu.Lock()
	s.creates = creates
	s.mu.Unlock()
	return sync.OnceFunc(func() { close(creates) })
}

func (s *filingStore) CreateSession(id string, startedAt time.Time) error {
	s.mu.Lock()
	creates := s.creates
	s.mu.Unlock()
	if creates != nil {
		<-creates
	}
	return s.refusingStore.CreateSession(id, startedAt)
}

// filingRig is the transcript callback over the real session manager, store
// and exchange loop, wired as main wires them. The manager's start and end
// hooks run the loop's, then report the session; each waits until the test
// lets it run (letStarts, letEnds). The manager writes through ends, and its
// silence timer is det's.
type filingRig struct {
	store    *storage.SQLiteStore
	ends     *filingStore
	det      *session.Detector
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
	refusing := &filingStore{refusingStore: &refusingStore{SQLiteStore: store}}
	det := session.NewDetector(time.Hour)
	manager := session.NewManager(refusing, nil, nil, nil, det, 0)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	r := &filingRig{
		store: store, ends: refusing, det: det, manager: manager,
		heard:   make(chan voice.Transcript, 4),
		opened:  make(chan *voice.Start, 1),
		started: make(chan string, 4),
		ended:   make(chan string, 4),
	}
	r.loop = voice.NewLoop(&voice.LoopConfig{
		Voice:    func() (voice.Voice, error) { return loopVoice{opened: r.opened}, nil },
		Recorder: store, Tap: voice.NewTap(), Detector: transcript.New([]string{"Wispr"}),
		Session: manager.SettledSession, SessionMark: manager.SessionMark, SessionOfStart: manager.SessionOfStart,
		SessionOfFiling: manager.SessionOfFiling,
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
	return r.hearFinal(t, text, true)
}

// hearFinal is hear for a final that ends its speech (speechFinal), which
// stores the words the manager buffered, or one that does not, whose words
// wait in the buffer for the next store.
func (r *filingRig) hearFinal(t *testing.T, text string, speechFinal bool) <-chan error {
	t.Helper()
	final := deepgramResult(t, `{"type":"Results","is_final":true,"speech_final":`+strconv.FormatBool(speechFinal)+
		`,"channel":{"alternatives":[{"transcript":"`+text+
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

// TestTheWordsFiledForTheNextMeetingFollowItWhenItsStartHookRunsFirst fails
// if a final the session manager filed for the next session, heard with no
// meeting current, reaches the voice after the next start settled and the
// loop heard it (Loop.SessionStarted, in the manager's own goroutine), and
// the voice of the meeting after that opens with its words in its seed. The
// words go to the meeting that start opened, so its end must drop them: the
// loop must learn their meeting from the manager's record of filing events,
// not from the start hook, which ran before it kept them. The control hands
// the final on before the start.
func TestTheWordsFiledForTheNextMeetingFollowItWhenItsStartHookRunsFirst(t *testing.T) {
	const words = "Before the meeting we chose crimson."
	for _, hookFirst := range []bool{false, true} {
		name := "control: the callback hands the final on before the start"
		if hookFirst {
			name = "the start settles and its hook runs before the callback hands the final on"
		}
		t.Run(name, func(t *testing.T) {
			runParallel(t)
			r := newFilingRig(t)
			r.letStarts()
			r.letEnds()
			// A final that does not end its speech: its words wait in the
			// buffer, and the start below, not this final, opens the meeting.
			done := r.hearFinal(t, words, false)
			if !hookFirst {
				r.handOn(t, done)
			}
			meeting, err := r.manager.ManualStartSession(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}
			if got := nextOn(t, r.started, "start hook of the meeting"); got != meeting {
				t.Fatalf("control: the start hook ran for %s, want the meeting %s", got, meeting)
			}
			if hookFirst {
				r.handOn(t, done)
			}
			heard := nextOn(t, r.heard, "final handed to the voice")
			// The end stores the words waiting in the buffer first (forceEnd).
			if err := r.manager.ForceEndSessionOf(t.Context(), meeting); err != nil {
				t.Fatal(err)
			}
			if got := nextOn(t, r.ended, "end hook of the meeting"); got != meeting {
				t.Fatalf("control: the end hook ran for %s, want the meeting %s", got, meeting)
			}
			nextID, err := r.manager.ManualStartSession(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}
			if got := nextOn(t, r.started, "start hook of the next meeting"); got != nextID {
				t.Fatalf("control: the start hook ran for %s, want the next meeting %s", got, nextID)
			}
			opened, recent := r.wake(t)

			if !heard.Filed || heard.FiledIn != "" {
				t.Fatalf("control: the final reached the voice filed %v in %q, want filed for the next session", heard.Filed, heard.FiledIn)
			}
			if got := r.storedText(t, meeting); !slices.Equal(got, []string{words}) {
				t.Fatalf("control: the meeting stored %q, want %q", got, words)
			}
			if got := r.storedText(t, nextID); len(got) != 0 {
				t.Fatalf("control: the next meeting stored %q, want nothing", got)
			}
			if opened != nextID {
				t.Fatalf("control: the wake opened the voice in %q, want the next meeting %s", opened, nextID)
			}
			if slices.Contains(recent, words) {
				t.Errorf("the next meeting's voice opened with words the meeting before it stored in its seed: %q", recent)
			}
		})
	}
}

// TestTheWordsAFailedEndGivesBackToTheOldMeetingStayOutOfTheNextMeetingsVoice
// fails if words heard while the old meeting's end seals it, which the
// session manager files for the next session, reach the next meeting's voice
// seed once that end failed and its retry stored them in the old meeting: the
// end that fails gives them back to the old meeting, and the old meeting's end
// must drop them. The control's end succeeds, and the words open the next
// meeting, whose voice seed has them.
func TestTheWordsAFailedEndGivesBackToTheOldMeetingStayOutOfTheNextMeetingsVoice(t *testing.T) {
	const words = "Old meeting chose crimson."
	for _, fails := range []bool{false, true} {
		name := "control: the end succeeds, and the words open the next meeting"
		if fails {
			name = "the end fails, and its retry stores the words in the old meeting"
		}
		t.Run(name, func(t *testing.T) {
			runParallel(t)
			r := newFilingRig(t)
			r.letStarts()
			r.letEnds()
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			r.manager.SetBeforeSessionEndHook(func(id string) {
				r.loop.BeforeSessionEnd(id)
				once.Do(func() { close(entered); <-release })
			})
			old, err := r.manager.ManualStartSession(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}
			if got := nextOn(t, r.started, "start hook of the old meeting"); got != old {
				t.Fatalf("control: the start hook ran for %s, want the old meeting %s", got, old)
			}
			r.ends.refuse.Store(fails)
			ended := make(chan error, 1)
			go func() { ended <- r.manager.ForceEndSessionOf(t.Context(), old) }()
			// The end has sealed the old meeting, and waits before its write.
			nextOn(t, entered, "wait of the old end before its write")
			r.handOn(t, r.hear(t, words))
			heard := nextOn(t, r.heard, "final handed to the voice")
			close(release)
			err = nextOn(t, ended, "return of the old end")
			if fails {
				if err == nil {
					t.Fatal("control: the end whose write was refused succeeded")
				}
				r.ends.refuse.Store(false)
				// The retry stores the words waiting in the buffer first
				// (forceEnd).
				if err := r.manager.ForceEndSessionOf(t.Context(), old); err != nil {
					t.Fatalf("the retry: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if got := nextOn(t, r.ended, "end hook of the old meeting"); got != old {
				t.Fatalf("control: the end hook ran for %s, want the old meeting %s", got, old)
			}
			if fails {
				if _, err := r.manager.ManualStartSession(t.Context(), ""); err != nil {
					t.Fatal(err)
				}
			}
			// The control's next meeting is the one the words open as the old
			// end finishes (openWaitingSession).
			nextID := nextOn(t, r.started, "start hook of the next meeting")
			opened, recent := r.wake(t)

			if !heard.Filed || heard.FiledIn != "" {
				t.Fatalf("control: the final reached the voice filed %v in %q, want filed for the next session", heard.Filed, heard.FiledIn)
			}
			inOld, inNext := r.storedText(t, old), r.storedText(t, nextID)
			if fails && (!slices.Equal(inOld, []string{words}) || len(inNext) != 0) {
				t.Fatalf("control: the old meeting stored %q and the next %q, want the words in the old only", inOld, inNext)
			}
			if !fails && (len(inOld) != 0 || !slices.Equal(inNext, []string{words})) {
				t.Fatalf("control: the old meeting stored %q and the next %q, want the words in the next only", inOld, inNext)
			}
			if opened != nextID {
				t.Fatalf("control: the wake opened the voice in %q, want the next meeting %s", opened, nextID)
			}
			if fails && slices.Contains(recent, words) {
				t.Errorf("the next meeting's voice opened with words the old meeting stored in its seed: %q", recent)
			}
			if !fails && !slices.Contains(recent, words) {
				t.Errorf("control: the next meeting's voice opened without the words that opened the meeting in its seed: %q", recent)
			}
		})
	}
}

// TestTheWordsThatOpenTheNextMeetingStayInItsVoiceWhenTheOldStartHookRunsLate
// fails if the old meeting's start hook (Loop.SessionStarted), which the
// session manager runs in its own goroutine, takes words the manager filed
// for the next session when it runs after the loop kept them: the old
// meeting's end hook, which runs before the next meeting's start settles,
// then drops them, and the next meeting, which they open and which stores
// them, gets none of them in its voice seed. The control runs the hook before
// the old end.
func TestTheWordsThatOpenTheNextMeetingStayInItsVoiceWhenTheOldStartHookRunsLate(t *testing.T) {
	const words = "Next meeting opens here."
	for _, late := range []bool{false, true} {
		name := "control: the old start hook runs before the old end"
		if late {
			name = "the old start hook runs after the loop kept the words"
		}
		t.Run(name, func(t *testing.T) {
			runParallel(t)
			r := newFilingRig(t)
			r.letEnds()
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			r.manager.SetBeforeSessionEndHook(func(id string) {
				r.loop.BeforeSessionEnd(id)
				once.Do(func() { close(entered); <-release })
			})
			old, err := r.manager.ManualStartSession(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}
			startHook := func() {
				t.Helper()
				r.letStarts()
				if got := nextOn(t, r.started, "start hook of the old meeting"); got != old {
					t.Fatalf("control: the start hook ran for %s, want the old meeting %s", got, old)
				}
			}
			if !late {
				startHook()
			}
			ended := make(chan error, 1)
			go func() { ended <- r.manager.ForceEndSessionOf(t.Context(), old) }()
			// The end has sealed the old meeting, and waits before its write.
			nextOn(t, entered, "wait of the old end before its write")
			r.handOn(t, r.hear(t, words))
			heard := nextOn(t, r.heard, "final handed to the voice")
			if late {
				startHook()
			}
			// The next meeting's start waits until the old end hook has run.
			letCreate := r.ends.holdCreates()
			t.Cleanup(letCreate)
			close(release)
			if got := nextOn(t, r.ended, "end hook of the old meeting"); got != old {
				t.Fatalf("control: the end hook ran for %s, want the old meeting %s", got, old)
			}
			letCreate()
			if err := nextOn(t, ended, "return of the old end"); err != nil {
				t.Fatal(err)
			}
			// The next meeting is the one the words open as the old end
			// finishes (openWaitingSession).
			nextID := nextOn(t, r.started, "start hook of the next meeting")
			opened, recent := r.wake(t)

			if !heard.Filed || heard.FiledIn != "" {
				t.Fatalf("control: the final reached the voice filed %v in %q, want filed for the next session", heard.Filed, heard.FiledIn)
			}
			if got := r.storedText(t, nextID); !slices.Equal(got, []string{words}) {
				t.Fatalf("control: the next meeting stored %q, want %q", got, words)
			}
			if opened != nextID {
				t.Fatalf("control: the wake opened the voice in %q, want the next meeting %s", opened, nextID)
			}
			if !slices.Contains(recent, words) {
				t.Errorf("the next meeting's voice opened without the words that opened the meeting in its seed: %q", recent)
			}
		})
	}
}

// silenceRetry has the silence timer end the current meeting old, as the
// detector's callback ends it (session.NewManager), and waits for that end's
// hook.
func (r *filingRig) silenceRetry(t *testing.T, old string) {
	t.Helper()
	r.det.SetTimeout(time.Millisecond)
	r.det.OnUtteranceEnd()
	r.det.SetTimeout(time.Hour)
	if got := nextOn(t, r.ended, "end hook of the silence timer's end"); got != old {
		t.Fatalf("control: the silence timer ended %s, want the old meeting %s", got, old)
	}
}

// TestTheWordsHeardAfterAFailedEndOpenTheNextMeetingsVoiceWhenTheSilenceTimerEndsIt
// fails if a final heard after the old meeting's end failed, whose speech
// has not ended, is missing from the voice seed of the next meeting once the
// silence timer's retry ended the old meeting: that retry stores nothing
// first (session.NewManager), so the words wait in the buffer through its
// seal and open the next meeting, which stores them. The callback hands the
// final on before the retry, or after the retry and both of its hooks.
// (Ported from a tester's probe of round 12.)
func TestTheWordsHeardAfterAFailedEndOpenTheNextMeetingsVoiceWhenTheSilenceTimerEndsIt(t *testing.T) {
	const words = "Words after the failed end."
	for _, late := range []bool{false, true} {
		name := "the hand-off comes before the retry"
		if late {
			name = "the hand-off comes after the retry and both of its hooks"
		}
		t.Run(name, func(t *testing.T) {
			runParallel(t)
			r := newFilingRig(t)
			r.letStarts()
			r.letEnds()
			old, err := r.manager.ManualStartSession(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}
			if got := nextOn(t, r.started, "start hook of the old meeting"); got != old {
				t.Fatalf("control: the start hook ran for %s, want the old meeting %s", got, old)
			}
			r.ends.refuse.Store(true)
			if err := r.manager.ForceEndSessionOf(t.Context(), old); err == nil {
				t.Fatal("control: the end whose write was refused succeeded")
			}
			r.ends.refuse.Store(false)
			done := r.hearFinal(t, words, false)
			var heard voice.Transcript
			handOn := func() {
				t.Helper()
				r.handOn(t, done)
				heard = nextOn(t, r.heard, "final handed to the voice")
			}
			if !late {
				handOn()
			}
			r.silenceRetry(t, old)
			nextID := nextOn(t, r.started, "start hook of the next meeting")
			if late {
				handOn()
			}
			opened, recent := r.wake(t)

			if got := r.storedText(t, nextID); !slices.Equal(got, []string{words}) {
				t.Fatalf("control: the next meeting stored %q, want %q", got, words)
			}
			if got := r.storedText(t, old); slices.Contains(got, words) {
				t.Fatalf("control: the old meeting stored %q, want none of the words", got)
			}
			if opened != nextID {
				t.Fatalf("control: the wake opened the voice in %q, want the next meeting %s", opened, nextID)
			}
			if !slices.Contains(recent, words) {
				t.Errorf("the next meeting's voice opened without the words that meeting stores in its seed: %q (filed %v in %q)", recent, heard.Filed, heard.FiledIn)
			}
		})
	}
}
