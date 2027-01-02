package session

import (
	"context"
	"errors"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/meeting"
	"github.com/sjawhar/ghost-wispr/internal/recording"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// ownerRig is a capture whose manager appends the facts it tells the meeting
// voice to a log, with the results a test handed it, so the test can resolve
// each word's owner over the facts, as the voice does, and compare it with
// the session that stores the word.
type ownerRig struct {
	*capture
	mu    sync.Mutex
	facts []Fact
	heard []*heardResult
}

// heardResult is a result a test handed the manager, and the slot its take
// appended to the stream: nil when the take kept nothing.
type heardResult struct {
	words []string
	final bool
	slot  *ResultFact
}

// newOwnerRig is a capture on the real recorder, with a clock stream, whose
// manager's store is store(mock) and whose recorder is recorder(dir, the
// real one), each when set.
func newOwnerRig(t *testing.T, store func(*storeMock) Store, recorder func(dir string, r *audio.Recorder) Recorder) *ownerRig {
	t.Helper()
	dir := t.TempDir()
	real := audio.NewRecorder(dir)
	mock := newStoreMock()
	var s Store = mock
	if store != nil {
		s = store(mock)
	}
	var rec Recorder = real
	if recorder != nil {
		rec = recorder(dir, real)
	}
	c := &capture{t: t, dir: dir, store: mock, recorder: real, manager: NewManager(s, rec, nil, nil, NewDetector(time.Hour), 0), mic: real.Writer(io.Discard)}
	c.manager.SetLiveStream(clockStream{c})
	r := &ownerRig{capture: c}
	c.manager.SetMeetingSink(func(f Fact) {
		r.mu.Lock()
		r.facts = append(r.facts, f)
		r.mu.Unlock()
	})
	return r
}

// got returns the facts appended so far.
func (r *ownerRig) got() []Fact {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.facts)
}

// take hands the manager mr, whose words are words, and records the slot its
// take appends, also when the manager panics. Only one goroutine of a test
// takes at a time.
func (r *ownerRig) take(mr *api.MessageResponse, words ...string) (*api.MessageResponse, error) {
	h := &heardResult{words: words, final: mr.IsFinal}
	n := len(r.got())
	defer func() {
		for _, f := range r.got()[n:] {
			if slot, ok := f.(*ResultFact); ok {
				r.mu.Lock()
				h.slot = slot
				r.mu.Unlock()
				break
			}
		}
	}()
	r.mu.Lock()
	r.heard = append(r.heard, h)
	r.mu.Unlock()
	return r.manager.MessageKept(mr)
}

// mustHear takes a result of words a second apart from at into the stream,
// final or an interim, ending the speech when speechFinal, and fails t on an
// error.
func (r *ownerRig) mustHear(final, speechFinal bool, at time.Duration, words ...string) {
	r.t.Helper()
	if _, err := r.take(timedResult(r.t, final, speechFinal, at, words...), words...); err != nil {
		r.t.Fatalf("the manager failed on %v: %v", words, err)
	}
}

// endInBackground ends the current session as the silence timer does, with
// no flush first.
func (r *ownerRig) endInBackground() <-chan error {
	ended := make(chan error, 1)
	go func() { ended <- r.manager.endCurrentSession(context.Background()) }()
	return ended
}

// active is the current session.
func (r *ownerRig) active() string {
	id, _ := r.manager.ActiveSession()
	return id
}

// ownerOfWord is the owner the manager placed word in, at its take.
func (r *ownerRig) ownerOfWord(word string) meeting.Owner {
	r.t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, h := range r.heard {
		i := slices.Index(h.words, word)
		if i < 0 {
			continue
		}
		if h.slot == nil {
			r.t.Fatalf("control: the take of %v appended no result to the stream", h.words)
		}
		_, p, _, _ := h.slot.Result()
		if i < p.Split {
			return p.Before
		}
		return p.After
	}
	r.t.Fatalf("control: no result of the test holds %s", word)
	return meeting.Owner{}
}

// ownerOf resolves o over facts, as the meeting voice does: the session a
// Decided owner names, or the one the fact that decides its epoch names (a
// Settled of the epoch, or the Started that lists it). It fails t when two
// facts decide the epoch, and reports false when none does.
func ownerOf(t *testing.T, facts []Fact, o meeting.Owner) (string, bool) {
	t.Helper()
	switch o.Kind {
	case meeting.Decided:
		return o.Session, true
	case meeting.Undecided:
		var deciders []Fact
		session := ""
		for _, f := range facts {
			switch f := f.(type) {
			case meeting.Settled:
				if f.Epoch == o.Epoch {
					deciders, session = append(deciders, f), f.Session
				}
			case meeting.Started:
				if slices.Contains(f.Epochs, o.Epoch) {
					deciders, session = append(deciders, f), f.Session
				}
			}
		}
		if len(deciders) > 1 {
			t.Errorf("epoch %d is decided by %d facts, %v: a word of it has two owners", o.Epoch, len(deciders), describeFacts(deciders))
		}
		return session, len(deciders) > 0
	}
	t.Fatalf("an owner of no kind: %+v", o)
	return "", false
}

// storedIn is each word the store holds, and the session whose segment
// holds it.
func (r *ownerRig) storedIn() map[string]string {
	stored := map[string]string{}
	r.store.mu.Lock()
	defer r.store.mu.Unlock()
	for id, segments := range r.store.segments {
		for _, segment := range segments {
			for _, word := range strings.Fields(segment.Text) {
				stored[word] = id
			}
		}
	}
	return stored
}

// wantStoredWhereOwned fails t if a word of a final the manager took is
// stored in another session than its owner resolves to over the facts, is
// stored while its owner resolves to no meeting, or has an owner no fact
// decides: the voice keeps each word with that meeting, in its seeds, calls
// and rows.
func (r *ownerRig) wantStoredWhereOwned() {
	r.t.Helper()
	facts := r.got()
	stored := r.storedIn()
	r.mu.Lock()
	heard := slices.Clone(r.heard)
	r.mu.Unlock()
	for _, h := range heard {
		if !h.final {
			continue
		}
		for _, word := range h.words {
			o := r.ownerOfWord(word)
			want, ok := ownerOf(r.t, facts, o)
			if !ok {
				r.t.Errorf("%s has the owner %+v, which no fact decides (facts %v)", word, o, describeFacts(facts))
				continue
			}
			if got := stored[word]; got != want {
				r.t.Errorf("%s is stored in %q; its owner %+v resolves to %q over the facts %v", word, got, o, want, describeFacts(facts))
			}
		}
	}
}

// wantFact fails t unless the facts hold want.
func (r *ownerRig) wantFact(want Fact) {
	r.t.Helper()
	facts := r.got()
	if !slices.ContainsFunc(facts, func(f Fact) bool { return reflect.DeepEqual(f, want) }) {
		r.t.Errorf("the manager told the voice %v; want %+v among them", describeFacts(facts), want)
	}
}

// lostFacts is the LostFact values among the facts, in order.
func (r *ownerRig) lostFacts() []LostFact {
	var lost []LostFact
	for _, f := range r.got() {
		if l, ok := f.(LostFact); ok {
			lost = append(lost, l)
		}
	}
	return lost
}

// wordsOf is the words of session id's segments, in order.
func wordsOf(c *capture, id string) []string {
	c.t.Helper()
	return strings.Fields(strings.Join(c.textOf(id), " "))
}

// lostWord is the LostWord of word i of mr, with no carry.
func lostWord(mr *api.MessageResponse, i int) LostWord {
	w := mr.Channel.Alternatives[0].Words[i]
	return LostWord{Start: w.Start, End: w.End}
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

func newWindowRecorder(dir string, r *audio.Recorder, failSave bool, holds int) *windowRecorder {
	return &windowRecorder{Recorder: r, dir: dir, failSave: failSave, holds: holds, closed: make(chan struct{}), release: make(chan struct{})}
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

// gateStore is storeMock with the gates a test sets before the manager runs:
// CreateSession number gateCreate (from 1) waits for createRelease, then
// returns createErr; the first CountSegments waits for countRelease; the
// first EndSession waits for endRelease; the first AppendSegment of a segment
// whose text is holdText waits for appendRelease; and an AppendSegment of a
// segment whose text is failText runs duringFail (once), then panics with
// failPanics, or is refused.
type gateStore struct {
	*storeMock

	creates                      atomic.Int32
	gateCreate                   int32
	createEntered, createRelease chan struct{}
	createErr                    error

	countEntered, countRelease chan struct{}
	countOnce                  sync.Once

	endEntered, endRelease chan struct{}
	endOnce                sync.Once

	holdText                     string
	appendEntered, appendRelease chan struct{}
	appendOnce                   sync.Once

	failText   string
	failPanics bool
	duringFail func()
	failOnce   sync.Once
}

// on returns s on mock, for newOwnerRig.
func (s *gateStore) on(mock *storeMock) Store {
	s.storeMock = mock
	return s
}

func (s *gateStore) CreateSession(id string, startedAt time.Time, opts ...storage.CreateOption) error {
	if s.creates.Add(1) == s.gateCreate {
		if s.createEntered != nil {
			close(s.createEntered)
			<-s.createRelease
		}
		if s.createErr != nil {
			return s.createErr
		}
	}
	return s.storeMock.CreateSession(id, startedAt, opts...)
}

func (s *gateStore) CountSegments(id string) (int, error) {
	if s.countEntered != nil {
		s.countOnce.Do(func() {
			close(s.countEntered)
			<-s.countRelease
		})
	}
	return s.storeMock.CountSegments(id)
}

func (s *gateStore) EndSession(id string, endedAt time.Time, audioPath, queue string, opts ...storage.EndOption) error {
	if s.endEntered != nil {
		s.endOnce.Do(func() {
			close(s.endEntered)
			<-s.endRelease
		})
	}
	return s.storeMock.EndSession(id, endedAt, audioPath, queue, opts...)
}

//nolint:gocritic // Test double matches the production Store contract.
func (s *gateStore) AppendSegment(id string, seg transcribe.Segment) error {
	if s.holdText != "" && seg.Text == s.holdText {
		s.appendOnce.Do(func() {
			close(s.appendEntered)
			<-s.appendRelease
		})
	}
	if s.failText != "" && seg.Text == s.failText {
		s.failOnce.Do(func() {
			if s.duringFail != nil {
				s.duringFail()
			}
		})
		if s.failPanics {
			panic("the store's write panicked")
		}
		return errAppendRefused
	}
	return s.storeMock.AppendSegment(id, seg)
}

// TestARetryBeforeAFlushKeepsTheWindowWordsInTheFailedMeeting fails if a
// word captured after a session's recording closed, while its end saved the
// recording, goes to the next session when the save fails and the end is
// retried before any flush: the end failed, so the session went on, and the
// word is its. The failure decides it in its own hold (Settled, failed), and
// the meeting voice keeps it with the session that stores it.
func TestARetryBeforeAFlushKeepsTheWindowWordsInTheFailedMeeting(t *testing.T) {
	var rec *windowRecorder
	r := newOwnerRig(t, nil, func(dir string, real *audio.Recorder) Recorder {
		rec = newWindowRecorder(dir, real, true, 1)
		return rec
	})
	r.say(1, 2)
	r.mustHear(true, true, 0, "Bye.")
	first := r.active()
	r.say(3, 4)
	ended := r.endInBackground()
	rec.waitClosed(t) // the recording closed at 4 s
	r.say(10)
	r.mustHear(true, false, 4200*time.Millisecond, "WINDOW") // it waits in the buffer
	rec.release <- struct{}{}
	if err := receive(t, ended, "the end whose save fails"); err == nil {
		t.Fatal("control: the end whose save failed succeeded")
	}
	// The retry comes before any flush, as the silence timer's end does.
	if err := receive(t, r.endInBackground(), "the retried end"); err != nil {
		t.Fatal(err)
	}
	r.say(12)
	r.mustHear(true, true, 5200*time.Millisecond, "NEXT")
	next := r.active()
	if next == "" || next == first {
		t.Fatalf("the current session is %q; want the next one, opened by NEXT", next)
	}

	if got := wordsOf(r.capture, first); !slices.Contains(got, "WINDOW") {
		t.Errorf("%s stores %v; want WINDOW, which its failed end kept for it", first, got)
	}
	if got := wordsOf(r.capture, next); slices.Contains(got, "WINDOW") {
		t.Errorf("%s stores %v; WINDOW is the failed session's", next, got)
	}
	r.wantStoredWhereOwned()
	if o := r.ownerOfWord("WINDOW"); o.Kind != meeting.Undecided || o.Session != first {
		t.Errorf("WINDOW was placed %+v at its take; want it undecided, with %s as the ending session", o, first)
	} else {
		r.wantFact(meeting.Settled{Session: first, Epoch: o.Epoch, Why: meeting.SettleFailed})
	}
}

// TestAWordAfterAFailedEndGoesToTheFailedMeetingAtItsRetry fails if a word
// captured after a session's end failed, and before the end is retried, goes
// to the next session: the retry split the buffer at the recording's first
// close, which the word is after, though the session went on past it. The
// retry splits at its own claim. The word is taken before the retry, or
// after the retry's claim, while the retry saves the recording.
func TestAWordAfterAFailedEndGoesToTheFailedMeetingAtItsRetry(t *testing.T) {
	for _, afterClaim := range []bool{false, true} {
		name := "taken before the retry"
		holds := 1
		if afterClaim {
			name = "said before the retry and taken after its claim"
			holds = 2
		}
		t.Run(name, func(t *testing.T) {
			var rec *windowRecorder
			r := newOwnerRig(t, nil, func(dir string, real *audio.Recorder) Recorder {
				rec = newWindowRecorder(dir, real, true, holds)
				return rec
			})
			r.say(1, 2)
			r.mustHear(true, true, 0, "Bye.")
			first := r.active()
			r.say(3, 4)
			ended := r.endInBackground()
			rec.waitClosed(t) // the recording closed at 4 s
			rec.release <- struct{}{}
			if err := receive(t, ended, "the end whose save fails"); err == nil {
				t.Fatal("control: the end whose save failed succeeded")
			}
			r.say(11) // after the failure, before the retry
			var retried <-chan error
			if afterClaim {
				retried = r.endInBackground()
				rec.waitClosed(t) // the retry saves the recording, past its claim
			}
			r.mustHear(true, false, 4200*time.Millisecond, "AFTER") // it waits in the buffer
			if afterClaim {
				rec.release <- struct{}{}
			} else {
				retried = r.endInBackground()
			}
			if err := receive(t, retried, "the retried end"); err != nil {
				t.Fatal(err)
			}
			r.say(12)
			r.mustHear(true, true, 5200*time.Millisecond, "NEXT")
			next := r.active()
			if next == "" || next == first {
				t.Fatalf("the current session is %q; want the next one, opened by NEXT", next)
			}

			if got := wordsOf(r.capture, first); !slices.Contains(got, "AFTER") {
				t.Errorf("%s stores %v; want AFTER, said before its retried end claimed it", first, got)
			}
			if got := wordsOf(r.capture, next); slices.Contains(got, "AFTER") {
				t.Errorf("%s stores %v; AFTER is the failed session's", next, got)
			}
			r.wantStoredWhereOwned()
		})
	}
}

// TestAWordFinalizedAfterARetriedEndReturnsOpensTheNextMeeting fails if a
// word said after a session's end failed, and before the end is retried, is
// dropped when Deepgram finalizes it only once the retried end has returned:
// the floor stood at the retry's split, though the word's audio is in no
// recording of the session, which can no longer take it. It opens the next
// session, as a word said after the close does when no end failed. Finalized
// while the retried end has not returned, it is the session's (the retry's
// split); captured before the recording closed, it is in the session's
// recording, and dropped.
func TestAWordFinalizedAfterARetriedEndReturnsOpensTheNextMeeting(t *testing.T) {
	const (
		next    = "the next session"
		failed  = "the session whose end failed"
		dropped = "no session"
	)
	for _, tc := range []struct {
		name   string
		at     time.Duration // where the word starts on the stream
		during bool          // finalized while the retried end counts the segments
		want   string
	}{
		{name: "said after the failure, finalized once the retry returned", at: 4200 * time.Millisecond, want: next},
		{name: "said after the failure, finalized before the retry returned", at: 4200 * time.Millisecond, during: true, want: failed},
		{name: "captured before the recording closed, finalized once the retry returned", at: 3200 * time.Millisecond, want: dropped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &gateStore{countEntered: make(chan struct{}), countRelease: make(chan struct{})}
			var rec *windowRecorder
			r := newOwnerRig(t, store.on, func(dir string, real *audio.Recorder) Recorder {
				rec = newWindowRecorder(dir, real, true, 1)
				return rec
			})
			r.manager.SetMinSessionSegments(1)
			r.say(1, 2)
			r.mustHear(true, true, 0, "Bye.")
			first := r.active()
			r.say(3, 4)
			ended := r.endInBackground()
			rec.waitClosed(t) // the recording closed at 4 s
			rec.release <- struct{}{}
			if err := receive(t, ended, "the end whose save fails"); err == nil {
				t.Fatal("control: the end whose save failed succeeded")
			}
			r.say(11) // after the failure, before the retry: 4 s to 5 s
			retried := r.endInBackground()
			<-store.countEntered // the retry ended the session and has not returned
			if !tc.during {
				close(store.countRelease)
				if err := receive(t, retried, "the retried end"); err != nil {
					t.Fatal(err)
				}
			}
			kept, err := r.take(timedResult(t, true, true, tc.at, "LATE"), "LATE")
			if err != nil {
				t.Fatal(err)
			}
			if tc.during {
				close(store.countRelease)
				if err := receive(t, retried, "the retried end"); err != nil {
					t.Fatal(err)
				}
			}

			stored, in := r.storedIn()["LATE"]
			switch tc.want {
			case next:
				current := r.active()
				if current == "" || current == first {
					t.Fatalf("the current session is %q; want the next one, opened by LATE (LATE stored in %q)", current, stored)
				}
				if stored != current {
					t.Errorf("LATE is stored in %q; want %s, which it opened", stored, current)
				}
				if kept == nil {
					t.Error("the manager kept nothing of LATE's result; the voice hears it, as the next session's")
				}
				r.wantStoredWhereOwned()
			case failed:
				if stored != first {
					t.Errorf("LATE is stored in %q; want %s, said before its retried end claimed it", stored, first)
				}
			case dropped:
				if in || kept != nil {
					t.Errorf("LATE is stored in %q (kept %v); want it dropped: its audio is in %s's recording", stored, kept != nil, first)
				}
			}
		})
	}
}

// TestAResumeGivesTheBufferToTheCurrentMeeting fails if a final whose
// utterance had not ended when capture paused is dropped when capture
// resumes before the pause's end ends the meeting: the meeting voice holds
// it as the current meeting's, and the pause's end, had it come first, would
// have stored it there.
func TestAResumeGivesTheBufferToTheCurrentMeeting(t *testing.T) {
	r := newOwnerRig(t, nil, nil)
	r.say(1, 2)
	r.mustHear(true, true, 0, "Hello.")
	current := r.active()
	r.say(3)
	r.mustHear(true, false, 2200*time.Millisecond, "KEPT") // it waits for its utterance's end
	r.manager.PauseCapture()
	r.manager.ResumeCapture() // before the pause ends the meeting
	if err := r.manager.endCurrentSession(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := wordsOf(r.capture, current); !slices.Contains(got, "KEPT") {
		t.Errorf("%s stores %v; want KEPT, a final of it that the resume found in the buffer", current, got)
	}
	if got, ok := r.storedIn()["KEPT"]; ok && got != current {
		t.Errorf("KEPT is stored in %s; want %s", got, current)
	}
	r.wantStoredWhereOwned()
}

// TestADiscardedShortSessionIsEndedClosedThenDeleted fails if the meeting
// voice is not told that an end cleared a session (Ended), then returned
// (Closed), then deleted it as too short (Deleted), in that order: it keeps a
// deleted meeting's words in its seeds and rows. The control is a session
// long enough to keep: Ended and Closed, and no Deleted.
func TestADiscardedShortSessionIsEndedClosedThenDeleted(t *testing.T) {
	for _, keep := range []bool{false, true} {
		name := "a short session"
		if keep {
			name = "control: a session long enough to keep"
		}
		t.Run(name, func(t *testing.T) {
			r := newOwnerRig(t, nil, nil)
			r.manager.SetMinSessionSegments(2)
			r.say(1, 2)
			r.mustHear(true, true, 0, "Hello.")
			if keep {
				r.say(3)
				r.mustHear(true, true, 2200*time.Millisecond, "Again.")
			}
			id := r.active()
			if err := r.manager.endCurrentSession(context.Background()); err != nil {
				t.Fatal(err)
			}
			r.store.mu.Lock()
			discarded := r.store.status[id] == "discarded"
			r.store.mu.Unlock()
			if discarded == keep {
				t.Fatalf("control: the store shows %s discarded %v; want %v", id, discarded, !keep)
			}
			var got []Fact
			for _, f := range r.got() {
				switch f.(type) {
				case meeting.Ended, meeting.Closed, meeting.Deleted:
					got = append(got, f)
				}
			}
			want := []Fact{meeting.Ended{Session: id}, meeting.Closed{Session: id}}
			if !keep {
				want = append(want, meeting.Deleted{Session: id})
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("the end told the voice %v; want %v", describeFacts(got), describeFacts(want))
			}
		})
	}
}

// TestAFailedStoreAppendsLostForTheWordsNotStored fails if the meeting voice
// is not told of words a store failed to store, which no meeting has, or is
// told of words the store did store: it keeps lost words as the meeting's,
// in its seeds, heard text and calls. Every store of claimed words is
// covered: a flush's own store that is refused or panics, the store of an
// abandoned flush's words, and an end's late store once one has failed.
func TestAFailedStoreAppendsLostForTheWordsNotStored(t *testing.T) {
	t.Run("a store error", func(t *testing.T) {
		store := &gateStore{failText: "LOST"}
		r := newOwnerRig(t, store.on, nil)
		r.say(1, 2)
		r.mustHear(true, true, 0, "Hello.")
		id := r.active()
		r.say(3, 4)
		mr := timedResult(t, true, true, 2200*time.Millisecond, "KEPT", "LOST")
		second := 1
		mr.Channel.Alternatives[0].Words[1].Speaker = &second // two segments: KEPT, then LOST
		if _, err := r.take(mr, "KEPT", "LOST"); err == nil {
			t.Fatal("control: a flush whose store was refused returned no error")
		}
		if got := wordsOf(r.capture, id); !slices.Equal(got, []string{"Hello.", "KEPT"}) {
			t.Fatalf("control: %s stores %v; want Hello. and KEPT", id, got)
		}
		want := []LostFact{{Session: id, Words: []LostWord{lostWord(mr, 1)}}}
		if got := r.lostFacts(); !reflect.DeepEqual(got, want) {
			t.Errorf("the voice was told %+v is lost; want %+v, the segment the store refused", got, want)
		}
	})
	t.Run("a store panic", func(t *testing.T) {
		store := &gateStore{failText: "LOST", failPanics: true}
		r := newOwnerRig(t, store.on, nil)
		r.say(1, 2)
		r.mustHear(true, true, 0, "Hello.")
		id := r.active()
		r.say(3)
		mr := timedResult(t, true, true, 2200*time.Millisecond, "LOST")
		func() {
			defer func() {
				if recover() == nil {
					t.Error("control: the store's panic did not reach the caller")
				}
			}()
			_, _ = r.take(mr, "LOST")
		}()
		want := []LostFact{{Session: id, Words: []LostWord{lostWord(mr, 0)}}}
		if got := r.lostFacts(); !reflect.DeepEqual(got, want) {
			t.Errorf("the voice was told %+v is lost; want %+v", got, want)
		}
	})
	t.Run("an abandoned flush's store", func(t *testing.T) {
		store := &gateStore{holdText: "FIRST", appendEntered: make(chan struct{}), appendRelease: make(chan struct{}), failText: "LOST"}
		r := newOwnerRig(t, store.on, nil)
		r.say(1, 2)
		r.mustHear(true, true, 0, "Hello.")
		id := r.active()
		r.say(3)
		r.mustHear(true, false, 2200*time.Millisecond, "FIRST")
		first := make(chan error, 1)
		go func() { first <- r.manager.UtteranceEnd(nil) }()
		<-store.appendEntered
		r.say(4)
		mr := timedResult(t, true, false, 3200*time.Millisecond, "LOST")
		if _, err := r.take(mr, "LOST"); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		err := r.manager.flushBuffer(ctx) // it stops waiting behind FIRST's store
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if lost := r.lostFacts(); len(lost) != 0 {
			t.Fatalf("control: the voice was told %+v is lost before any store failed", lost)
		}
		close(store.appendRelease)
		if err := receive(t, first, "the flush of FIRST"); err != nil {
			t.Fatal(err)
		}
		want := []LostFact{{Session: id, Words: []LostWord{lostWord(mr, 0)}}}
		if got := r.lostFacts(); !reflect.DeepEqual(got, want) {
			t.Errorf("the voice was told %+v is lost; want %+v, the abandoned flush's words", got, want)
		}
	})
	t.Run("an end's late store once one has failed", func(t *testing.T) {
		store := &gateStore{endEntered: make(chan struct{}), endRelease: make(chan struct{}), failText: "LATE1"}
		r := newOwnerRig(t, store.on, func(string, *audio.Recorder) Recorder { return nil })
		late2 := timedResult(t, true, false, 3200*time.Millisecond, "LATE2")
		store.duringFail = func() { _, _ = r.take(late2, "LATE2") } // taken while LATE1's store runs
		r.say(1, 2)
		r.mustHear(true, true, 0, "Hello.")
		id := r.active()
		ended := r.endInBackground()
		<-store.endEntered // the end is sealed and writes the end
		r.say(3)
		late1 := timedResult(t, true, false, 2200*time.Millisecond, "LATE1")
		if _, err := r.take(late1, "LATE1"); err != nil {
			t.Fatal(err)
		}
		close(store.endRelease)
		if err := receive(t, ended, "the end"); err != nil {
			t.Fatal(err)
		}
		if got := wordsOf(r.capture, id); !slices.Equal(got, []string{"Hello."}) {
			t.Fatalf("control: %s stores %v; want only Hello.", id, got)
		}
		want := []LostFact{
			{Session: id, Words: []LostWord{lostWord(late1, 0)}}, // the store that failed
			{Session: id, Words: []LostWord{lostWord(late2, 0)}}, // taken after it, and stored nowhere
		}
		if got := r.lostFacts(); !reflect.DeepEqual(got, want) {
			t.Errorf("the voice was told %+v is lost; want %+v", got, want)
		}
	})
}

// TestAClaimErrorAppendsNoLost fails if words no session claimed are told to
// the meeting voice as lost from a session, or if their epoch is not decided
// as no meeting's: a claim while capture is paused, or a session start that
// fails.
func TestAClaimErrorAppendsNoLost(t *testing.T) {
	for _, tc := range []struct {
		name  string
		store *gateStore
		pause bool
	}{
		{name: "a claim while capture is paused", store: &gateStore{}, pause: true},
		{name: "a session start that fails", store: &gateStore{gateCreate: 1, createErr: errors.New("planted: the store refused the session")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newOwnerRig(t, tc.store.on, nil)
			if tc.pause {
				r.manager.PauseCapture()
			}
			r.say(1, 2)
			_, _ = r.take(timedResult(t, true, true, 0, "UNCLAIMED"), "UNCLAIMED")
			if id, ok := r.storedIn()["UNCLAIMED"]; ok {
				t.Fatalf("control: UNCLAIMED is stored in %s", id)
			}
			if lost := r.lostFacts(); len(lost) != 0 {
				t.Errorf("the voice was told %+v is lost; no session claimed the words", lost)
			}
			o := r.ownerOfWord("UNCLAIMED")
			if o.Kind != meeting.Undecided {
				t.Fatalf("UNCLAIMED was placed %+v; want it undecided, as no session was current", o)
			}
			r.wantFact(meeting.Settled{Session: "", Epoch: o.Epoch, Why: meeting.SettleDropped})
			r.wantStoredWhereOwned()
		})
	}
}

// TestAPauseAfterTheNextStartGivesTheOldMeetingNothing fails if a pause that
// comes after the next session started, while the last session's end has
// not returned, gives that session words the next one stores: the words
// opened the next session, whose start decided them, and a pause decides
// nothing.
func TestAPauseAfterTheNextStartGivesTheOldMeetingNothing(t *testing.T) {
	store := &gateStore{
		countEntered: make(chan struct{}), countRelease: make(chan struct{}),
		holdText: "W", appendEntered: make(chan struct{}), appendRelease: make(chan struct{}),
	}
	r := newOwnerRig(t, store.on, nil)
	r.manager.SetMinSessionSegments(1)
	r.say(1, 2)
	r.mustHear(true, true, 0, "Hello.")
	old := r.active()
	ended := r.endInBackground()
	<-store.countEntered // the end cleared the session; it has not returned
	r.say(3)
	taken := make(chan error, 1)
	go func() {
		_, err := r.take(timedResult(t, true, true, 2200*time.Millisecond, "W"), "W")
		taken <- err
	}()
	<-store.appendEntered // W started the next session, and is being stored in it
	next := r.active()
	if next == "" || next == old {
		t.Fatalf("control: the current session is %q; want the one W opened", next)
	}
	r.manager.PauseCapture()
	close(store.appendRelease)
	if err := receive(t, taken, "the take of W"); err != nil {
		t.Fatal(err)
	}
	close(store.countRelease)
	if err := receive(t, ended, "the end"); err != nil {
		t.Fatal(err)
	}

	if got := r.storedIn()["W"]; got != next {
		t.Fatalf("control: W is stored in %q; want %s", got, next)
	}
	o := r.ownerOfWord("W")
	if got, ok := ownerOf(t, r.got(), o); !ok || got != next {
		t.Errorf("W, placed %+v, resolves to %q (decided %v) over the facts %v; want %s, which stores it", o, got, ok, describeFacts(r.got()), next)
	}
	for _, f := range r.got() {
		if s, ok := f.(meeting.Settled); ok && s.Session == old {
			t.Errorf("the voice was told %+v: the ended session got words after the next one started", s)
		}
	}
}

// TestEachExitDecidesTheEpochOfTheWordsItMoves fails if words whose meeting
// was not fixed at their take leave the buffer with no fact that says where
// they went, in the hold that moves them: the meeting voice holds their
// exchange undecided, or decides it wrong. Each exit that moves them: a flush
// that starts a session, a flush while paused that gives them to the ending
// session, the take of an end while paused, a resume during an end, a resume
// with no meeting, and a start that panics.
func TestEachExitDecidesTheEpochOfTheWordsItMoves(t *testing.T) {
	t.Run("a flush that starts a session", func(t *testing.T) {
		r := newOwnerRig(t, nil, nil)
		r.say(1, 2)
		r.mustHear(true, true, 0, "First.")
		id := r.active()
		o := r.ownerOfWord("First.")
		if o.Kind != meeting.Undecided || o.Session != "" {
			t.Fatalf("First. was placed %+v; want it undecided, with no ending session", o)
		}
		var started []meeting.Started
		for _, f := range r.got() {
			if s, ok := f.(meeting.Started); ok {
				started = append(started, s)
			}
		}
		if len(started) != 1 || started[0].Session != id || !slices.Equal(started[0].Epochs, []uint64{o.Epoch}) {
			t.Errorf("the voice was told of the starts %+v; want one, of %s, deciding epoch %d", started, id, o.Epoch)
		}
		r.wantStoredWhereOwned()
	})
	t.Run("a flush while paused gives the words to the ending session", func(t *testing.T) {
		store := &gateStore{countEntered: make(chan struct{}), countRelease: make(chan struct{})}
		r := newOwnerRig(t, store.on, nil)
		r.manager.SetMinSessionSegments(1)
		r.say(1, 2)
		r.mustHear(true, true, 0, "Hello.")
		id := r.active()
		ended := r.endInBackground()
		<-store.countEntered
		r.say(3)
		r.mustHear(true, false, 2200*time.Millisecond, "W")
		r.manager.PauseCapture()
		if err := r.manager.UtteranceEnd(nil); err != nil {
			t.Fatal(err)
		}
		close(store.countRelease)
		if err := receive(t, ended, "the end"); err != nil {
			t.Fatal(err)
		}
		if got := r.storedIn()["W"]; got != id {
			t.Fatalf("control: W is stored in %q; want %s, the session whose end took it while paused", got, id)
		}
		o := r.ownerOfWord("W")
		if o.Kind != meeting.Undecided || o.Session != id {
			t.Fatalf("W was placed %+v; want it undecided, with %s as the ending session", o, id)
		}
		r.wantFact(meeting.Settled{Session: id, Epoch: o.Epoch, Why: meeting.SettlePaused})
		r.wantStoredWhereOwned()
	})
	for _, resume := range []bool{false, true} {
		name := "the take of an end while paused"
		if resume {
			name = "a resume during an end"
		}
		t.Run(name, func(t *testing.T) {
			var rec *windowRecorder
			r := newOwnerRig(t, nil, func(dir string, real *audio.Recorder) Recorder {
				rec = newWindowRecorder(dir, real, false, 1)
				return rec
			})
			r.say(1, 2)
			r.mustHear(true, true, 0, "Hello.")
			id := r.active()
			r.say(3, 4)
			ended := r.endInBackground()
			rec.waitClosed(t) // the recording closed at 4 s
			r.say(10)
			r.mustHear(true, false, 4200*time.Millisecond, "W")
			r.manager.PauseCapture()
			if resume {
				r.manager.ResumeCapture()
			}
			rec.release <- struct{}{}
			if err := receive(t, ended, "the end"); err != nil {
				t.Fatal(err)
			}
			if got := r.storedIn()["W"]; got != id {
				t.Fatalf("control: W is stored in %q; want %s, the session whose end took it", got, id)
			}
			o := r.ownerOfWord("W")
			if o.Kind != meeting.Undecided || o.Session != id {
				t.Fatalf("W was placed %+v; want it undecided, with %s as the ending session", o, id)
			}
			r.wantFact(meeting.Settled{Session: id, Epoch: o.Epoch, Why: meeting.SettlePaused})
			r.wantStoredWhereOwned()
		})
	}
	t.Run("a resume with no meeting", func(t *testing.T) {
		r := newOwnerRig(t, nil, nil)
		r.manager.PauseCapture()
		r.say(1, 2)
		r.mustHear(true, false, 0, "W")
		r.manager.ResumeCapture()
		o := r.ownerOfWord("W")
		if o.Kind != meeting.Undecided || o.Session != "" {
			t.Fatalf("W was placed %+v; want it undecided, with no ending session", o)
		}
		r.wantFact(meeting.Settled{Session: "", Epoch: o.Epoch, Why: meeting.SettleDropped})
		r.wantStoredWhereOwned()
	})
	t.Run("a start that panics", func(t *testing.T) {
		r := newOwnerRig(t, func(mock *storeMock) Store { return &createPanicStore{storeMock: mock, panics: true} }, nil)
		r.say(1, 2)
		func() {
			defer func() {
				if recover() == nil {
					t.Error("control: the start's panic did not reach the caller")
				}
			}()
			_, _ = r.take(timedResult(t, true, true, 0, "BOOM"), "BOOM")
		}()
		o := r.ownerOfWord("BOOM")
		if o.Kind != meeting.Undecided {
			t.Fatalf("BOOM was placed %+v; want it undecided", o)
		}
		r.wantFact(meeting.Settled{Session: "", Epoch: o.Epoch, Why: meeting.SettleDropped})
		r.wantStoredWhereOwned()
	})
}

// TestOneFactDecidesEachEpochWhenAStartFailsWhileAnEndIsOpen fails if the
// words a failed start took, or the words taken while it ran, get no fact or
// two, when the last session's end has not returned and capture pauses
// during the start: the failed start decides its own words as no meeting's,
// and the flush after it gives the rest to the ending session, each with its
// one fact.
func TestOneFactDecidesEachEpochWhenAStartFailsWhileAnEndIsOpen(t *testing.T) {
	store := &gateStore{
		countEntered: make(chan struct{}), countRelease: make(chan struct{}),
		gateCreate: 2, createEntered: make(chan struct{}), createRelease: make(chan struct{}),
		createErr: errors.New("planted: the store refused the session"),
	}
	r := newOwnerRig(t, store.on, nil)
	r.manager.SetMinSessionSegments(1)
	r.say(1, 2)
	r.mustHear(true, true, 0, "Hello.")
	old := r.active()
	ended := r.endInBackground()
	<-store.countEntered
	r.say(3)
	first := make(chan error, 1)
	go func() {
		_, err := r.take(timedResult(t, true, true, 2200*time.Millisecond, "W1"), "W1")
		first <- err
	}()
	<-store.createEntered // W1 starts the next session, whose start waits
	r.say(4)
	r.mustHear(true, false, 3200*time.Millisecond, "W2")
	r.manager.PauseCapture()
	close(store.createRelease)
	if err := receive(t, first, "the take of W1"); err == nil {
		t.Fatal("control: the flush whose session start failed returned no error")
	}
	if err := r.manager.UtteranceEnd(nil); err != nil {
		t.Fatal(err)
	}
	close(store.countRelease)
	if err := receive(t, ended, "the end"); err != nil {
		t.Fatal(err)
	}

	stored := r.storedIn()
	if got, ok := stored["W1"]; ok {
		t.Errorf("control: W1 is stored in %s; its session never started", got)
	}
	if got := stored["W2"]; got != old {
		t.Errorf("control: W2 is stored in %q; want %s, whose end took it while paused", got, old)
	}
	w1, w2 := r.ownerOfWord("W1"), r.ownerOfWord("W2")
	if w1.Kind != meeting.Undecided || w2.Kind != meeting.Undecided || w1.Epoch == w2.Epoch {
		t.Fatalf("W1 and W2 were placed %+v and %+v; want each undecided, in epochs of their own", w1, w2)
	}
	r.wantFact(meeting.Settled{Session: "", Epoch: w1.Epoch, Why: meeting.SettleDropped})
	r.wantFact(meeting.Settled{Session: old, Epoch: w2.Epoch, Why: meeting.SettlePaused})
	r.wantStoredWhereOwned()
}

// TestAPauseAndResumeInOneEndSplitTheWindowAtTheResume fails if, when capture
// pauses and resumes during one end, the words taken before the resume and
// those taken after it are not decided apart: the resume gives the first to
// the ending session, and the rest wait for the next one.
func TestAPauseAndResumeInOneEndSplitTheWindowAtTheResume(t *testing.T) {
	var rec *windowRecorder
	r := newOwnerRig(t, nil, func(dir string, real *audio.Recorder) Recorder {
		rec = newWindowRecorder(dir, real, false, 1)
		return rec
	})
	r.say(1, 2)
	r.mustHear(true, true, 0, "Hello.")
	old := r.active()
	r.say(3, 4)
	ended := r.endInBackground()
	rec.waitClosed(t) // the recording closed at 4 s
	r.say(10)
	r.mustHear(true, false, 4200*time.Millisecond, "W3")
	r.manager.PauseCapture()
	r.manager.ResumeCapture()
	r.say(11)
	r.mustHear(true, false, 5200*time.Millisecond, "W4")
	rec.release <- struct{}{}
	if err := receive(t, ended, "the end"); err != nil {
		t.Fatal(err)
	}
	next := r.active()
	stored := r.storedIn()
	if stored["W3"] != old || next == "" || next == old || stored["W4"] != next {
		t.Fatalf("control: W3 is stored in %q and W4 in %q; want %s, then the next session (%q)", stored["W3"], stored["W4"], old, next)
	}
	if w3, w4 := r.ownerOfWord("W3"), r.ownerOfWord("W4"); w3.Epoch == w4.Epoch {
		t.Errorf("W3 and W4 were placed %+v and %+v: one epoch, with two fates", w3, w4)
	}
	r.wantStoredWhereOwned()
}

// TestAStartDecidesTheEpochsOfTheClaimsThatWaitedForIt fails if a session
// start does not decide the words of a flush whose claim waited for it: the
// claim returns the started session, which stores them.
func TestAStartDecidesTheEpochsOfTheClaimsThatWaitedForIt(t *testing.T) {
	store := &gateStore{gateCreate: 1, createEntered: make(chan struct{}), createRelease: make(chan struct{})}
	r := newOwnerRig(t, store.on, nil)
	r.say(1, 2)
	takes := make(chan error, 2)
	go func() {
		_, err := r.take(timedResult(t, true, true, 0, "S1"), "S1")
		takes <- err
	}()
	<-store.createEntered
	r.say(3)
	go func() {
		_, err := r.take(timedResult(t, true, true, 2200*time.Millisecond, "S2"), "S2")
		takes <- err
	}()
	if !waitForManager(r.manager, func() bool { return len(r.manager.flushQueue) == 2 }) {
		t.Fatal("control: the second flush never queued its words behind the start")
	}
	close(store.createRelease)
	for range 2 {
		if err := receive(t, takes, "a take"); err != nil {
			t.Fatal(err)
		}
	}
	id := r.active()
	stored := r.storedIn()
	if stored["S1"] != id || stored["S2"] != id {
		t.Fatalf("control: S1 is stored in %q and S2 in %q; want both in %s", stored["S1"], stored["S2"], id)
	}
	s1, s2 := r.ownerOfWord("S1"), r.ownerOfWord("S2")
	var started []meeting.Started
	for _, f := range r.got() {
		if s, ok := f.(meeting.Started); ok {
			started = append(started, s)
		}
	}
	if len(started) != 1 || !slices.Equal(started[0].Epochs, []uint64{s1.Epoch, s2.Epoch}) {
		t.Errorf("the voice was told of the starts %+v; want one, deciding the epochs of S1 (%+v) and S2 (%+v)", started, s1, s2)
	}
	r.wantStoredWhereOwned()
}

// TestAResumeInEndFailedSealedDropsTheBuffer fails if a resume does not send
// the words of the buffer where the meeting's phase says, with the fact that
// decides them: a resume reads the phase, one case per phase. In
// PhaseEndFailedSealed the words wait for the next session, so the resume
// drops them.
func TestAResumeInEndFailedSealedDropsTheBuffer(t *testing.T) {
	// dropped checks that W is stored nowhere, and that its epoch is decided
	// as no meeting's.
	dropped := func(t *testing.T, r *ownerRig) {
		t.Helper()
		if got, ok := r.storedIn()["W"]; ok {
			t.Errorf("W is stored in %s; the resume drops it", got)
		}
		o := r.ownerOfWord("W")
		if o.Kind != meeting.Undecided {
			t.Fatalf("W was placed %+v; want it undecided", o)
		}
		r.wantFact(meeting.Settled{Session: "", Epoch: o.Epoch, Why: meeting.SettleDropped})
		r.wantStoredWhereOwned()
	}
	t.Run("PhaseNone", func(t *testing.T) {
		r := newOwnerRig(t, nil, nil)
		r.manager.PauseCapture()
		r.say(1, 2)
		r.mustHear(true, false, 0, "W")
		r.manager.ResumeCapture()
		dropped(t, r)
	})
	t.Run("PhaseNone, the last session's end not returned", func(t *testing.T) {
		store := &gateStore{countEntered: make(chan struct{}), countRelease: make(chan struct{})}
		r := newOwnerRig(t, store.on, nil)
		r.manager.SetMinSessionSegments(1)
		r.say(1, 2)
		r.mustHear(true, true, 0, "Hello.")
		id := r.active()
		ended := r.endInBackground()
		<-store.countEntered
		r.say(3)
		r.mustHear(true, false, 2200*time.Millisecond, "W")
		r.manager.PauseCapture()
		r.manager.ResumeCapture()
		close(store.countRelease)
		if err := receive(t, ended, "the end"); err != nil {
			t.Fatal(err)
		}
		if got := r.storedIn()["W"]; got != id {
			t.Errorf("W is stored in %q; want %s, the session whose end the resume gave it to", got, id)
		}
		r.wantFact(meeting.Settled{Session: id, Epoch: r.ownerOfWord("W").Epoch, Why: meeting.SettlePaused})
		r.wantStoredWhereOwned()
	})
	t.Run("PhaseStarting", func(t *testing.T) {
		store := &gateStore{gateCreate: 1, createEntered: make(chan struct{}), createRelease: make(chan struct{})}
		r := newOwnerRig(t, store.on, nil)
		r.say(1, 2)
		started := make(chan error, 1)
		go func() {
			_, err := r.take(timedResult(t, true, true, 0, "S1"), "S1")
			started <- err
		}()
		<-store.createEntered
		r.say(3)
		r.mustHear(true, false, 2200*time.Millisecond, "W")
		r.manager.PauseCapture()
		r.manager.ResumeCapture()
		close(store.createRelease)
		if err := receive(t, started, "the take of S1"); err != nil {
			t.Fatal(err)
		}
		if got := r.storedIn()["S1"]; got != r.active() {
			t.Fatalf("control: S1 is stored in %q; want %s, which it started", got, r.active())
		}
		dropped(t, r)
	})
	t.Run("PhaseRecording", func(t *testing.T) {
		r := newOwnerRig(t, nil, nil)
		r.say(1, 2)
		r.mustHear(true, true, 0, "Hello.")
		id := r.active()
		r.say(3)
		r.mustHear(true, false, 2200*time.Millisecond, "W")
		r.manager.PauseCapture()
		r.manager.ResumeCapture()
		if err := r.manager.endCurrentSession(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := r.storedIn()["W"]; got != id {
			t.Errorf("W is stored in %q; want %s, the current session", got, id)
		}
		if o := r.ownerOfWord("W"); o != (meeting.Owner{Kind: meeting.Decided, Session: id}) {
			t.Errorf("W was placed %+v; want it decided as %s's", o, id)
		}
		r.wantStoredWhereOwned()
	})
	t.Run("PhaseEnding", func(t *testing.T) {
		var rec *windowRecorder
		r := newOwnerRig(t, nil, func(dir string, real *audio.Recorder) Recorder {
			rec = newWindowRecorder(dir, real, false, 1)
			return rec
		})
		r.say(1, 2)
		r.mustHear(true, true, 0, "Hello.")
		id := r.active()
		r.say(3, 4)
		ended := r.endInBackground()
		rec.waitClosed(t)
		r.say(10)
		r.mustHear(true, false, 4200*time.Millisecond, "W")
		r.manager.PauseCapture()
		r.manager.ResumeCapture()
		rec.release <- struct{}{}
		if err := receive(t, ended, "the end"); err != nil {
			t.Fatal(err)
		}
		if got := r.storedIn()["W"]; got != id {
			t.Errorf("W is stored in %q; want %s, the ending session", got, id)
		}
		r.wantFact(meeting.Settled{Session: id, Epoch: r.ownerOfWord("W").Epoch, Why: meeting.SettlePaused})
		r.wantStoredWhereOwned()
	})
	t.Run("PhaseEndFailedRecording", func(t *testing.T) {
		var rec *windowRecorder
		r := newOwnerRig(t, nil, func(dir string, real *audio.Recorder) Recorder {
			rec = newWindowRecorder(dir, real, true, 1)
			return rec
		})
		r.say(1, 2)
		r.mustHear(true, true, 0, "Hello.")
		id := r.active()
		r.say(3, 4)
		ended := r.endInBackground()
		rec.waitClosed(t)
		rec.release <- struct{}{}
		if err := receive(t, ended, "the end whose save fails"); err == nil {
			t.Fatal("control: the end whose save failed succeeded")
		}
		if _, phase := r.manager.MeetingPhase(); phase != PhaseEndFailedRecording {
			t.Fatalf("control: the phase is %s; want %s", phase, PhaseEndFailedRecording)
		}
		r.say(11)
		r.mustHear(true, false, 4200*time.Millisecond, "W")
		r.manager.PauseCapture()
		r.manager.ResumeCapture()
		if err := r.manager.endCurrentSession(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := r.storedIn()["W"]; got != id {
			t.Errorf("W is stored in %q; want %s, the session whose end failed", got, id)
		}
		r.wantStoredWhereOwned()
	})
	t.Run("PhaseEndFailedSealed", func(t *testing.T) {
		r := newOwnerRig(t, nil, nil)
		r.say(1, 2)
		r.mustHear(true, true, 0, "Hello.")
		id := r.active()
		sealed := PhaseEndFailedSealed
		r.manager.mu.Lock()
		r.manager.phaseOverride = &sealed
		r.manager.mu.Unlock()
		r.say(3)
		r.mustHear(true, false, 2200*time.Millisecond, "W")
		r.manager.PauseCapture()
		r.manager.ResumeCapture()
		r.manager.mu.Lock()
		r.manager.phaseOverride = nil
		r.manager.mu.Unlock()
		if err := r.manager.endCurrentSession(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := wordsOf(r.capture, id); !slices.Equal(got, []string{"Hello."}) {
			t.Errorf("%s stores %v; want only Hello.: the sealed session stores no word", id, got)
		}
		dropped(t, r)
	})
}

// TestATakeThatPanicsWithdrawsItsSlot fails if a result whose take panics,
// here in the session start its flush's claim runs, leaves its slot in the
// stream undecided: the meeting voice waits at it for good, and hears
// nothing more.
func TestATakeThatPanicsWithdrawsItsSlot(t *testing.T) {
	r := newOwnerRig(t, func(mock *storeMock) Store { return &createPanicStore{storeMock: mock, panics: true} }, nil)
	r.say(1, 2)
	func() {
		defer func() {
			if recover() == nil {
				t.Error("control: the start's panic did not reach the caller")
			}
		}()
		_, _ = r.take(timedResult(t, true, true, 0, "BOOM"), "BOOM")
	}()
	r.mu.Lock()
	slot := r.heard[0].slot
	r.mu.Unlock()
	if slot == nil {
		t.Fatal("control: the take of BOOM appended no result to the stream")
	}
	if kept, _, _, ready := slot.Result(); !ready || kept != nil {
		t.Errorf("the slot of the result whose take panicked reads (%v, ready %v); want it withdrawn", kept, ready)
	}
	r.say(3)
	r.mustHear(true, true, 2200*time.Millisecond, "After.")
	r.mu.Lock()
	after := r.heard[1].slot
	r.mu.Unlock()
	if after == nil {
		t.Fatal("control: the take of After. appended no result to the stream")
	}
	if kept, _, _, ready := after.Result(); !ready || kept == nil {
		t.Errorf("control: the slot of a result kept reads (%v, ready %v); want it kept", kept, ready)
	}
}

// blockedStream is a clock stream whose first CapturedSince, which the
// manager reads between its two readings of the floor, waits for release.
type blockedStream struct {
	clockStream
	once             *sync.Once
	entered, release chan struct{}
}

func (s blockedStream) CapturedSince(at time.Duration) time.Duration {
	s.once.Do(func() {
		close(s.entered)
		<-s.release
	})
	return s.clockStream.CapturedSince(at)
}

// TestATakeThatReturnsEarlyWithdrawsItsSlot fails if a result whose words
// fall under the floor a resume raised while the manager took them leaves a
// slot in the stream that nothing fills: the take keeps nothing, so it
// appends nothing, and the facts after it reach the voice.
func TestATakeThatReturnsEarlyWithdrawsItsSlot(t *testing.T) {
	r := newOwnerRig(t, nil, nil)
	stream := blockedStream{clockStream: clockStream{r.capture}, once: &sync.Once{}, entered: make(chan struct{}), release: make(chan struct{})}
	r.manager.SetLiveStream(stream)
	r.say(1, 2)
	taken := make(chan error, 1)
	go func() {
		_, err := r.take(timedResult(t, true, true, 0, "EARLY"), "EARLY")
		taken <- err
	}()
	<-stream.entered // the take read the floor once, and holds the audio before the words
	r.say(3)
	r.manager.ResumeCapture() // the floor rises past EARLY
	close(stream.release)
	if err := receive(t, taken, "the take of EARLY"); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	early := r.heard[0].slot
	r.mu.Unlock()
	if early != nil {
		if _, _, _, ready := early.Result(); !ready {
			t.Errorf("the take of EARLY, which kept nothing, left its slot in the stream undecided")
		}
	}
	if got, ok := r.storedIn()["EARLY"]; ok {
		t.Fatalf("control: EARLY is stored in %s; the floor was past it", got)
	}
	r.say(4)
	r.mustHear(true, true, 3200*time.Millisecond, "After.")
	r.mu.Lock()
	after := r.heard[1].slot
	r.mu.Unlock()
	if after == nil {
		t.Fatal("control: the take of After. appended no result to the stream")
	}
	if kept, _, _, ready := after.Result(); !ready || kept == nil {
		t.Errorf("control: the slot of a result kept reads (%v, ready %v); want it kept", kept, ready)
	}
	// The facts reach a voice: a barrier after them runs.
	delivered := make(chan struct{})
	pump := NewFactPump(func(f Fact) {
		if b, ok := f.(meeting.Barrier); ok {
			b.Run()
		}
	})
	for _, f := range r.got() {
		pump.Append(f)
	}
	pump.Append(meeting.Barrier{Run: func() { close(delivered) }})
	ctx, cancel := context.WithCancel(context.Background())
	done := runPump(pump, ctx)
	select {
	case <-delivered:
	case <-time.After(5 * time.Second):
		t.Error("the voice never got past the facts of a take that kept nothing")
	}
	cancel()
	<-done
}
