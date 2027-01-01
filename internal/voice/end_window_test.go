package voice

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/recording"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// endHold holds the first call that waits on it until free, after closing
// held.
type endHold struct {
	held, release chan struct{}
	once, freed   sync.Once
}

// wait holds the first call until free, and reports whether it was that one.
func (h *endHold) wait() (first bool) {
	h.once.Do(func() { first = true; close(h.held); <-h.release })
	return first
}

func (h *endHold) free() { h.freed.Do(func() { close(h.release) }) }

// heldEndStore is the record, whose first session end waits on hold, if set,
// before it writes, and with fail set, is then refused, as a busy or full
// database refuses it.
type heldEndStore struct {
	*storage.SQLiteStore
	hold *endHold
	fail bool
}

func (s *heldEndStore) EndSession(id string, endedAt time.Time, audioPath, queueEvent string) error {
	if s.hold != nil && s.hold.wait() && s.fail {
		return errors.New("planted: the store refused the end")
	}
	return s.SQLiteStore.EndSession(id, endedAt, audioPath, queueEvent)
}

// heldSaveRecorder is the recorder, whose first end of a recording waits on
// hold, if set, once the recording closed and was saved. With fail set, that
// save fails, as on a full disk: the raw recording is away while it saves,
// so the recording stays closed and unsaved for the next end to save.
type heldSaveRecorder struct {
	*audio.Recorder
	hold   *endHold
	dir    string
	fail   bool
	failed sync.Once
}

func (r *heldSaveRecorder) EndSession(id string) (string, error) {
	failing := false
	if r.fail {
		r.failed.Do(func() { failing = true })
	}
	raw := recording.RawPath(r.dir, id)
	if failing {
		if err := os.Rename(raw, raw+".away"); err != nil {
			return "", err
		}
	}
	path, err := r.Recorder.EndSession(id)
	if failing {
		if back := os.Rename(raw+".away", raw); back != nil {
			return "", errors.Join(err, back)
		}
		if err == nil {
			return "", errors.New("control: the save of a recording with no raw file succeeded")
		}
	}
	if r.hold != nil {
		r.hold.wait()
	}
	return path, err
}

// micStream is the live stream over the audio a test captures, with no lag:
// a word at into the stream was captured at into the capture.
type micStream struct {
	mu   sync.Mutex
	said time.Duration
}

func (s *micStream) Captured() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.said
}

func (s *micStream) CapturedSince(at time.Duration) time.Duration { return max(s.Captured()-at, 0) }

func (*micStream) CapturedBefore(at time.Duration) time.Duration { return at }

func (*micStream) MaxBehind() time.Duration { return time.Minute }

// endWindow is the part of a meeting's end, after its recording closed, in
// which a test hears the room.
type endWindow string

const (
	// whileSaved: the recorder saves the recording; the end has not sealed
	// the session, so a flush stores the words captured before the close in
	// it.
	whileSaved endWindow = "while the recording is saved"
	// whileWritten: the end writes the session to the store; the words wait
	// for the end to sort them.
	whileWritten endWindow = "while the end is written"
)

// windowRig is a loop wired to a session manager over the record and the
// recorder as the unit wires them, whose first meeting's end the test holds
// in window.
type windowRig struct {
	*loopRig
	manager *session.Manager
	store   *storage.SQLiteStore
	stream  *micStream
	mic     io.Writer
	hold    *endHold
	ended   chan string // each session the ended hook told the loop of
	started chan string // each session the started hook told the loop of
}

func newWindowRig(t *testing.T, window endWindow) *windowRig {
	t.Helper()
	return newEndingWindowRig(t, window, false)
}

// newEndingWindowRig is newWindowRig, whose held end then fails, with fail
// set: the save fails while the recording is saved, and the write of the end
// is refused while it is written.
func newEndingWindowRig(t *testing.T, window endWindow, fail bool) *windowRig {
	t.Helper()
	dir := t.TempDir()
	db, err := storage.NewSQLiteStore(filepath.Join(dir, "record.db"))
	if err != nil {
		t.Fatal(err)
	}
	hold := &endHold{held: make(chan struct{}), release: make(chan struct{})}
	store := &heldEndStore{SQLiteStore: db}
	raw := audio.NewRecorder(dir)
	recorder := &heldSaveRecorder{Recorder: raw, dir: dir}
	if window == whileSaved {
		recorder.hold, recorder.fail = hold, fail
	} else {
		store.hold, store.fail = hold, fail
	}
	manager := session.NewManager(store, recorder, nil, nil, session.NewDetector(time.Hour), 0)
	w := &windowRig{manager: manager, store: db, stream: &micStream{}, mic: raw.Writer(io.Discard), hold: hold, ended: make(chan string, 8), started: make(chan string, 8)}
	manager.SetLiveStream(w.stream)
	w.loopRig = newLoopRig(t, true, func(cfg *LoopConfig, _ *loopRig) {
		cfg.Session, cfg.SessionMark, cfg.SessionOfStart, cfg.SessionMarkAndStart = manager.SettledSession, manager.SessionMark, manager.SessionOfStart, manager.SessionMarkAndStart
	})
	manager.SetSessionStartedHook(func(id string, seq uint64) {
		w.l.SessionStarted(id, seq)
		w.started <- id
	})
	manager.SetSessionEndedHook(func(id string) {
		w.l.SessionEnded(id)
		w.ended <- id
	})
	t.Cleanup(func() {
		hold.free()
		ctx, cancel := context.WithTimeout(context.Background(), testWait)
		defer cancel()
		_ = manager.ForceEndSession(ctx)
		_ = manager.StopBackground(ctx)
		_ = db.Close()
	})
	return w
}

// say captures seconds of audio, which the live stream counts first, as live
// transcription gets each chunk before the recorder.
func (w *windowRig) say(seconds int) {
	w.t.Helper()
	w.stream.mu.Lock()
	w.stream.said += time.Duration(seconds) * time.Second
	w.stream.mu.Unlock()
	if _, err := w.mic.Write(make([]byte, seconds*16000*2)); err != nil {
		w.t.Fatal(err)
	}
}

// heardWord is a word of a Deepgram result, and where it starts and ends in
// the live stream, in seconds.
type heardWord struct {
	text       string
	start, end float64
}

// hear hands the session manager a final Deepgram result of words that ends
// its speech, then hands the loop what the manager kept of it, with where
// the manager stores its words, as the unit's transcript callback does.
func (w *windowRig) hear(words ...heardWord) {
	w.t.Helper()
	w.hearFinal(true, words...)
}

// hearFinal is hear of a final that ends its speech, or with speechFinal
// false, one whose words wait in the manager's buffer for the end of their
// speech.
func (w *windowRig) hearFinal(speechFinal bool, words ...heardWord) {
	w.t.Helper()
	w.hearResult(true, speechFinal, words...)
}

// hearInterim is hear of an interim result.
func (w *windowRig) hearInterim(words ...heardWord) {
	w.t.Helper()
	w.hearResult(false, false, words...)
}

func (w *windowRig) hearResult(final, speechFinal bool, words ...heardWord) {
	w.t.Helper()
	if tr := w.take(final, speechFinal, words...); tr != nil {
		w.l.OnTranscript(tr)
	}
}

// take hands the session manager a Deepgram result of words, and returns
// what the loop is to read of it, with where the manager stores its words, as
// the unit's transcript callback hands it on; nil when the manager kept none.
// The loop reads it only when the test hands it on.
func (w *windowRig) take(final, speechFinal bool, words ...heardWord) *Transcript {
	w.t.Helper()
	speaker := 0
	alt := api.Alternative{}
	var text []string
	for _, word := range words {
		alt.Words = append(alt.Words, api.Word{Word: word.text, PunctuatedWord: word.text, Start: word.start, End: word.end, Speaker: &speaker})
		text = append(text, word.text)
	}
	alt.Transcript = strings.Join(text, " ")
	mr := &api.MessageResponse{Type: "Results", IsFinal: final, SpeechFinal: speechFinal, Start: words[0].start, Channel: api.Channel{Alternatives: []api.Alternative{alt}}}
	kept, placed, err := w.manager.MessagePlacedOn(nil, mr)
	if err != nil {
		w.t.Fatal(err)
	}
	if kept == nil {
		return nil
	}
	got := kept.Channel.Alternatives[0]
	tr := &Transcript{Text: got.Transcript, IsFinal: final, SpeechFinal: speechFinal, GateOpen: true, At: w.clock.Now()}
	for _, word := range got.Words {
		tr.Words = append(tr.Words, Word{Text: word.PunctuatedWord, Speaker: *word.Speaker, Start: word.Start, End: word.End})
	}
	placement := Placement(placed)
	tr.Placement = &placement
	return tr
}

// startMeeting starts a meeting on the first words, at 0.5 s into the
// stream, and records until 4 s, where its recording closes. It returns its
// session once the loop was told it started.
func (w *windowRig) startMeeting() string {
	w.t.Helper()
	w.say(2)
	w.hear(heardWord{"Opening", 0.5, 0.9}, heardWord{"words.", 1.0, 1.4})
	id := w.manager.SettledSession()
	if id == "" {
		w.t.Fatal("the first words started no meeting")
	}
	w.waitHook(w.started, id, "started")
	w.say(2)
	return id
}

// endInWindow ends the meeting under way, holds its end in the rig's window
// once its recording closed at 4 s, and captures 2 s after the close. The end
// reports to the channel it returns once the rig is freed.
func (w *windowRig) endInWindow() <-chan error {
	w.t.Helper()
	done := make(chan error, 1)
	go func() { done <- w.manager.ForceEndSession(context.Background()) }()
	waitClosed(w.t, "the held part of the meeting's end", w.hold.held)
	w.say(2)
	return done
}

// finishEnd lets the end of meeting ended finish (endFinishes), and returns
// the meeting that opened after it (nextStarted).
func (w *windowRig) finishEnd(done <-chan error, ended string) string {
	w.t.Helper()
	w.endFinishes(done, ended)
	return w.nextStarted(ended)
}

// endFinishes lets the end of meeting ended finish, and returns once the loop
// was told that ended ended.
func (w *windowRig) endFinishes(done <-chan error, ended string) {
	w.t.Helper()
	if err := w.endReturns(done, ended); err != nil {
		w.t.Fatalf("the end of %s: %v", ended, err)
	}
	w.waitHook(w.ended, ended, "ended")
}

// endReturns lets the held end of meeting ended go on, and returns what it
// returned.
func (w *windowRig) endReturns(done <-chan error, ended string) error {
	w.t.Helper()
	w.hold.free()
	select {
	case err := <-done:
		return err
	case <-time.After(testWait):
		w.t.Fatalf("the end of %s did not finish", ended)
		return nil
	}
}

// nextStarted is the meeting that opened after ended, once the loop was told
// that it started. A meeting whose end failed takes a start again once it
// stores words (session.Manager.SetSessionStartedHook): a start of ended told
// meanwhile is passed over.
func (w *windowRig) nextStarted(ended string) string {
	w.t.Helper()
	next := w.manager.SettledSession()
	if next == "" || next == ended {
		w.t.Fatalf("no meeting opened after %s ended (current %q)", ended, next)
	}
	for {
		select {
		case got := <-w.started:
			switch got {
			case next:
				return next
			case ended:
			default:
				w.t.Fatalf("the started hook told the loop of %s, want %s", got, next)
			}
		case <-time.After(testWait):
			w.t.Fatalf("the started hook did not tell the loop of %s", next)
		}
	}
}

func (w *windowRig) waitHook(hook <-chan string, id, what string) {
	w.t.Helper()
	select {
	case got := <-hook:
		if got != id {
			w.t.Fatalf("the %s hook told the loop of %s, want %s", what, got, id)
		}
	case <-time.After(testWait):
		w.t.Fatalf("the %s hook did not tell the loop of %s", what, id)
	}
}

// storedText is the text of session id's stored segments.
func (w *windowRig) storedText(id string) string {
	w.t.Helper()
	segments, err := w.store.GetSegments(id)
	if err != nil {
		w.t.Fatal(err)
	}
	var text []string
	for _, s := range segments {
		text = append(text, s.Text)
	}
	return strings.Join(text, " ")
}

// seed is the seed of a new conversation in session id.
func (w *windowRig) seed(id string) Seed {
	w.l.mu.Lock()
	defer w.l.mu.Unlock()
	return w.l.seedLocked(meeting{session: id})
}

// drop deletes meeting id as del names it, and tells the loop: "segment
// delete" deletes its words, "session delete" the meeting, and any other
// deletes nothing.
func (w *windowRig) drop(del, id string) {
	w.t.Helper()
	switch del {
	case "segment delete":
		w.l.SegmentsDeleted(id)
	case "session delete":
		if _, err := w.store.DeleteSession(id, w.t.TempDir()); err != nil {
			w.t.Fatal(err)
		}
		w.l.SessionsDeleted([]string{id})
	}
}

// TestAWordHeardAfterAClosedRecordingGoesWithTheMeetingThatStoresIt fails if
// a final captured after a meeting's recording closed, heard while that
// meeting's end is still under way, is dropped from the voice's recent words
// by that meeting's end, although the next meeting stores it. The control is a
// final captured before the close, heard in the same window: the next meeting
// stores none of it, and its seed lacks it.
func TestAWordHeardAfterAClosedRecordingGoesWithTheMeetingThatStoresIt(t *testing.T) {
	for _, window := range []endWindow{whileSaved, whileWritten} {
		t.Run(string(window), func(t *testing.T) {
			runParallel(t)
			w := newWindowRig(t, window)
			ended := w.startMeeting()
			done := w.endInWindow()
			w.hear(heardWord{"BEFORE-CLOSE", 3.0, 3.4}, heardWord{"words.", 3.4, 3.8})
			w.hear(heardWord{"AFTER-CLOSE", 4.5, 4.9}, heardWord{"words.", 5.0, 5.4})
			next := w.finishEnd(done, ended)
			if stored := w.storedText(next); !strings.Contains(stored, "AFTER-CLOSE") || strings.Contains(stored, "BEFORE-CLOSE") {
				t.Fatalf("the next meeting %s stores %q; want the words captured after %s's recording closed, and none from before", next, stored, ended)
			}
			seed := w.seed(next)
			if !seedHas(seed, "AFTER-CLOSE") {
				t.Errorf("the end of %s dropped a word captured after its recording closed, which %s stores; seed %+v", ended, next, seed.Recent)
			}
			if seedHas(seed, "BEFORE-CLOSE") {
				t.Errorf("control: a word captured before %s's recording closed is in the seed of %s; seed %+v", ended, next, seed.Recent)
			}
		})
	}
}

// TestAFinalAcrossTheCloseGoesWhereTheManagerStoresEachWord fails if the
// voice keeps the words of one final, captured across the close of a
// meeting's recording, with other meetings than the session manager stores
// them in: the next meeting's seed must hold exactly the words that meeting
// stores. A final heard while the recording is saved is stored when it is
// heard, or, while its speech goes on, waits in the buffer until the end
// sorts it.
func TestAFinalAcrossTheCloseGoesWhereTheManagerStoresEachWord(t *testing.T) {
	for _, tc := range []struct {
		window   endWindow
		buffered bool
	}{{whileSaved, false}, {whileSaved, true}, {whileWritten, false}} {
		name := string(tc.window)
		if tc.buffered {
			name += ", buffered through the end"
		}
		t.Run(name, func(t *testing.T) {
			runParallel(t)
			w := newWindowRig(t, tc.window)
			ended := w.startMeeting()
			done := w.endInWindow()
			// The close is at 4 s: ACROSS-TWO starts before it and its
			// middle is after it.
			w.hearFinal(!tc.buffered, heardWord{"ACROSS-ONE", 3.0, 3.5}, heardWord{"ACROSS-TWO", 3.9, 4.5}, heardWord{"ACROSS-THREE", 4.6, 5.0})
			next := w.finishEnd(done, ended)
			stored := acrossWords(w.storedText(next))
			if len(stored) == 0 || len(stored) == 3 {
				t.Fatalf("control: the next meeting %s stores %v of the final; want part of it", next, stored)
			}
			var seeded []string
			for _, turn := range w.seed(next).Recent {
				seeded = append(seeded, acrossWords(turn.Text)...)
			}
			if !slices.Equal(seeded, stored) {
				t.Errorf("the seed of %s holds %v of the final across %s's close; %s stores %v", next, seeded, ended, next, stored)
			}
		})
	}
}

// acrossWords is the ACROSS- words of text, in order.
func acrossWords(text string) []string {
	var out []string
	for _, f := range strings.Fields(text) {
		if strings.HasPrefix(f, "ACROSS-") {
			out = append(out, f)
		}
	}
	return out
}

// TestAWakeAfterAClosedRecordingBindsTheMeetingThatStoresIt fails if an
// exchange opened by a wake captured after a meeting's recording closed,
// heard while that meeting's end is still under way, binds to that meeting,
// whose end then ends it, instead of the next meeting, which stores the wake.
// The control is a wake captured before the close: its exchange binds to the
// ending meeting, whose end ends it. Words captured after the wake open the
// next meeting in both.
func TestAWakeAfterAClosedRecordingBindsTheMeetingThatStoresIt(t *testing.T) {
	for _, window := range []endWindow{whileSaved, whileWritten} {
		for _, after := range []bool{true, false} {
			name := string(window) + "/after the close"
			from := 4.2
			if !after {
				name = string(window) + "/control: before the close"
				from = 3.0
			}
			t.Run(name, func(t *testing.T) {
				runParallel(t)
				w := newWindowRig(t, window)
				ended := w.startMeeting()
				done := w.endInWindow()
				w.hear(heardWord{"Wispr,", from, from + 0.3}, heardWord{"what", from + 0.4, from + 0.6}, heardWord{"next?", from + 0.7, from + 0.9})
				w.waitOpen()
				w.l.mu.Lock()
				ex := w.l.ex
				w.l.mu.Unlock()
				if ex == nil {
					t.Fatal("the wake opened no exchange")
				}
				w.hear(heardWord{"LATER", 5.3, 5.7})
				next := w.finishEnd(done, ended)
				w.l.mu.Lock()
				defer w.l.mu.Unlock()
				if after && (ex.ended || ex.sessionID != next) {
					t.Errorf("the exchange of a wake captured after %s's recording closed is bound to %q, ended %t; want open and bound to %s, which stores the wake", ended, ex.sessionID, ex.ended, next)
				}
				if !after && (!ex.ended || ex.sessionID != ended) {
					t.Errorf("control: the exchange of a wake captured before %s's recording closed is bound to %q, ended %t; want ended with %s", ended, ex.sessionID, ex.ended, ended)
				}
			})
		}
	}
}

// TestAWakeAcrossTheCloseHearsOnlyItsMeetingsWords fails if the exchange of a
// wake said as a meeting's recording closes, heard while that meeting's end
// is under way, hears the words captured after the close, or its
// conversation is seeded with them: the next meeting stores them, and its
// delete would leave them in the ending meeting's voice record and
// conversation. The words come in the wake's final, in an interim of it that
// the meeting's end overtakes before its final comes, or in a final of their
// own. The control is a word captured before the close in the wake's final,
// which the ending meeting's exchange hears.
func TestAWakeAcrossTheCloseHearsOnlyItsMeetingsWords(t *testing.T) {
	const (
		inFinal   = "in the wake's final"
		inInterim = "in the wake's interim, then the end"
		ownFinal  = "in a final of their own"
		control   = "control: a word before the close in the wake's final"
	)
	for _, window := range []endWindow{whileSaved, whileWritten} {
		for _, shape := range []string{inFinal, inInterim, ownFinal, control} {
			t.Run(string(window)+"/"+shape, func(t *testing.T) {
				runParallel(t)
				w := newWindowRig(t, window)
				ended := w.startMeeting()
				done := w.endInWindow()
				// The close is at 4 s.
				wake := []heardWord{{"Wispr,", 3.0, 3.3}, {"OLD-ASK", 3.4, 3.7}}
				tail := heardWord{"NEXT-TAIL", 4.3, 4.7}
				switch shape {
				case inFinal:
					w.hear(append(wake, tail)...)
				case inInterim:
					w.hearInterim(append(wake, tail)...)
				case ownFinal:
					w.hear(wake...)
					w.hear(tail)
					// The conversation's own seed is read on another goroutine,
					// which can come before the tail; this read comes after it.
					if seedHas(w.seed(ended), tail.text) {
						t.Errorf("a new conversation of %s would be seeded with a word the next meeting stores: %+v", ended, w.seed(ended).Recent)
					}
				default:
					w.hear(append(wake, heardWord{"OLD-TAIL", 3.75, 3.95})...)
					tail = heardWord{"LATER", 5.3, 5.7}
					w.hear(tail)
				}
				c := w.waitOpen()
				w.l.mu.Lock()
				ex := w.l.ex
				var heard string
				if ex != nil {
					heard, _, _ = ex.heardText()
				}
				w.l.mu.Unlock()
				if ex == nil {
					t.Fatal("the wake opened no exchange")
				}
				// The interim settled no meeting: the next one starts on the
				// final that follows the end.
				w.endFinishes(done, ended)
				if shape == inInterim {
					w.hear(append(wake, tail)...)
				}
				next := w.nextStarted(ended)
				drainRecord(t, w.loopRig)
				if !strings.Contains(w.storedText(next), tail.text) || strings.Contains(w.storedText(ended), tail.text) {
					t.Fatalf("control: %s stores %q and %s stores %q; want the word after the close in %s only", ended, w.storedText(ended), next, w.storedText(next), next)
				}
				var rows []string
				for _, item := range w.rec.rows("heard") {
					if item.SessionID == ended {
						rows = append(rows, item.Text)
					}
				}
				if !slices.ContainsFunc(rows, func(row string) bool { return strings.Contains(row, "OLD-ASK") }) {
					t.Fatalf("control: %s's heard rows %q lack its wake", ended, rows)
				}
				holds := func(word string) bool {
					return strings.Contains(heard, word) || slices.ContainsFunc(rows, func(row string) bool { return strings.Contains(row, word) })
				}
				if shape == control {
					if !strings.Contains(heard, "OLD-TAIL") || !slices.ContainsFunc(rows, func(row string) bool { return strings.Contains(row, "OLD-TAIL") }) {
						t.Errorf("control: the exchange of %s lacks its own word: heard %q, heard rows %q", ended, heard, rows)
					}
					return
				}
				if holds(tail.text) {
					t.Errorf("the exchange of %s holds a word %s stores: heard %q, heard rows %q", ended, next, heard, rows)
				}
				if seedHas(c.start.Seed, tail.text) {
					t.Errorf("the conversation of %s is seeded with a word %s stores: %+v", ended, next, c.start.Seed.Recent)
				}
			})
		}
	}
}

// TestTheNextMeetingsInterimIsInNoVoiceRecordOfTheOldOne fails if, with a
// real session manager, the next meeting's interim and first final, which
// come while the manager names no session, join the old meeting's exchange,
// whose end reaches the loop after them: its heard row would hold them, and
// end after its own words. The rows hand the loop the manager's placement,
// as the unit does, or none, with or without a final of the old meeting
// before its end, which the heard row must hold.
func TestTheNextMeetingsInterimIsInNoVoiceRecordOfTheOldOne(t *testing.T) {
	for _, placed := range []bool{true, false} {
		for _, oldFinal := range []bool{false, true} {
			name := "placed"
			if !placed {
				name = "no placement"
			}
			if oldFinal {
				name += "/after a final of the old meeting"
			}
			t.Run(name, func(t *testing.T) {
				runParallel(t)
				manager := session.NewManager(scopeStore(t), nil, nil, nil, nil, 0)
				t.Cleanup(func() {
					ctx, cancel := context.WithTimeout(context.Background(), testWait)
					defer cancel()
					_ = manager.StopBackground(ctx)
				})
				old, err := manager.ManualStartSession(context.Background(), "")
				if err != nil {
					t.Fatal(err)
				}
				r := newLoopRig(t, false, func(cfg *LoopConfig, _ *loopRig) {
					cfg.Session, cfg.SessionMark, cfg.SessionOfStart, cfg.SessionMarkAndStart = manager.SettledSession, manager.SessionMark, manager.SessionOfStart, manager.SessionMarkAndStart
				})
				r.wake("OLD-MEETING question")
				forward := func(text string, final bool) {
					t.Helper()
					tr := r.result(text, final)
					speaker := 0
					alt := api.Alternative{Transcript: text}
					for _, word := range tr.Words {
						alt.Words = append(alt.Words, api.Word{Word: word.Text, PunctuatedWord: word.Text, Start: word.Start, End: word.End, Speaker: &speaker})
					}
					mr := &api.MessageResponse{Type: "Results", IsFinal: final, SpeechFinal: final, Start: tr.Words[0].Start, Channel: api.Channel{Alternatives: []api.Alternative{alt}}}
					kept, where, err := manager.MessagePlacedOn(nil, mr)
					if err != nil || kept == nil {
						t.Fatalf("the manager kept %v of %q: %v", kept, text, err)
					}
					if placed {
						placement := Placement(where)
						tr.Placement = &placement
					}
					r.l.OnTranscript(tr)
				}
				if oldFinal {
					forward("OLD-MEETING more words", true)
				}
				r.l.mu.Lock()
				ex := r.l.ex
				var oldTo time.Time
				if ex != nil {
					oldTo = ex.heardTo
				}
				r.l.mu.Unlock()
				if ex == nil {
					t.Fatal("the wake opened no exchange")
				}
				if err := manager.ForceEndSession(context.Background()); err != nil {
					t.Fatal(err)
				}
				// The next meeting's words come later, so a heard row that held
				// them would end after the old meeting's words.
				r.clock.Advance(500 * time.Millisecond)
				forward("NEXT-MEETING words", false)
				forward("NEXT-MEETING words", true)
				r.l.SessionEnded(old)
				drainRecord(t, r)
				rows := r.rec.rows("heard")
				if len(rows) != 1 || rows[0].SessionID != old || !strings.Contains(rows[0].Text, "OLD-MEETING") || strings.Contains(rows[0].Text, "NEXT-MEETING") {
					t.Fatalf("the old meeting's exchange stored heard rows %+v, want one of %s with its own words and none of the next meeting's", rows, old)
				}
				if oldFinal && !strings.Contains(rows[0].Text, "more words") {
					t.Errorf("the old meeting's heard row %q lacks its own final", rows[0].Text)
				}
				if rows[0].HeardTo == nil || !rows[0].HeardTo.Equal(oldTo) {
					t.Errorf("the old meeting's heard row ends at %v, want %v, where its own words end", rows[0].HeardTo, oldTo)
				}
			})
		}
	}
}

// TestAWordPlacedInAMeetingThatEndedSinceIsNotKept fails if the loop keeps a
// final, or opens an exchange on a wake, that the session manager placed in
// a meeting whose end came after the placement, and whose end's hook ran
// before the loop read the final: no later end drops the words, and an
// exchange then lives on in a meeting that has ended, or holds its words in
// the next one. The controls are the same placement read while the meeting
// is current, and a wake placed in the next meeting, whose exchange takes
// that meeting.
func TestAWordPlacedInAMeetingThatEndedSinceIsNotKept(t *testing.T) {
	runParallel(t)
	r := newLoopRig(t, true, nil)
	placed := func(text, session string) *Transcript {
		tr := r.result(text, true)
		tr.Placement = &Placement{Split: len(tr.Words), Session: session, Starts: 1}
		return tr
	}
	kept := func(prefix string) bool {
		r.l.mu.Lock()
		defer r.l.mu.Unlock()
		return slices.ContainsFunc(r.l.recent, func(turn recentTurn) bool { return strings.HasPrefix(turn.Text, prefix) })
	}
	r.l.OnTranscript(placed("CONTROL-WORD the room says while sess-1 records.", "sess-1"))
	if !kept("CONTROL-WORD") {
		t.Fatal("control: the loop did not keep a word placed in the current meeting")
	}
	r.endSession()
	r.l.OnTranscript(placed("LATE-WORD the manager placed in sess-1 before its end.", "sess-1"))
	if kept("LATE-WORD") {
		t.Error("the loop kept a word placed in sess-1, read after sess-1's end")
	}
	r.l.OnTranscript(placed("Wispr, OLD-WAKE what was said?", "sess-1"))
	if r.exchangeOpen() {
		t.Fatal("a wake placed in sess-1, read after sess-1's end, opened an exchange")
	}
	r.l.OnTranscript(placed("Wispr, NEXT-WAKE what is next?", ""))
	r.waitOpen()
	r.startSession("sess-2")
	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	ex := r.l.ex
	if ex == nil {
		t.Fatal("control: the wake placed in the next meeting opened no exchange")
	}
	if ex.sessionID != "sess-2" {
		t.Errorf("control: the exchange of a wake placed in the next meeting is bound to %q; want sess-2", ex.sessionID)
	}
}

// TestAWakeInNoMeetingReadAfterTheNextStartOpensNoExchange fails if a wake
// that the session manager placed in no meeting, as the end of the meeting
// it was said in wrote that meeting, opens an exchange of the next meeting
// when the loop reads it only after that meeting started: the words are the
// ended meeting's, and a delete of it would not reach them there. The
// control is the same wake read while the ending meeting is still current,
// whose exchange takes that meeting.
func TestAWakeInNoMeetingReadAfterTheNextStartOpensNoExchange(t *testing.T) {
	for _, nextStarted := range []bool{false, true} {
		name := "control: read while sess-1 ends"
		if nextStarted {
			name = "read after sess-2 started"
		}
		t.Run(name, func(t *testing.T) {
			runParallel(t)
			r := newLoopRig(t, true, nil)
			wake := r.result("Wispr, OLD-WAKE what was the figure?", true)
			wake.Placement = &Placement{Gone: len(wake.Words), Split: len(wake.Words), Starts: 1}
			if nextStarted {
				r.endSession()
				r.startSession("sess-2")
			}
			r.l.OnTranscript(wake)
			if nextStarted {
				if r.exchangeOpen() {
					t.Error("a wake placed in no meeting as sess-1 ended, read after sess-2 started, opened an exchange")
				}
				return
			}
			r.waitOpen()
			r.l.mu.Lock()
			defer r.l.mu.Unlock()
			if ex := r.l.ex; ex == nil || ex.sessionID != "sess-1" {
				t.Errorf("control: a wake placed in no meeting, read while sess-1 ends, opened no exchange of sess-1: %+v", ex)
			}
		})
	}
}

// TestWordsInNoMeetingReadAfterTheNextStartAreNotHeardThere fails if an
// exchange of the next meeting hears words that the session manager placed
// in no meeting as the end of the meeting before wrote it, when the loop
// reads them only after the next meeting started: a delete of the meeting
// they were said in would not reach them there. The control is words placed
// in no meeting while the exchange's own meeting ends, which are its
// meeting's.
func TestWordsInNoMeetingReadAfterTheNextStartAreNotHeardThere(t *testing.T) {
	for _, before := range []bool{true, false} {
		name := "placed as sess-1 ended"
		starts := uint64(1)
		if !before {
			name = "control: placed as sess-2 ends"
			starts = 2
		}
		t.Run(name, func(t *testing.T) {
			runParallel(t)
			r := newLoopRig(t, true, nil)
			r.endSession()
			r.startSession("sess-2")
			wake := r.result("Wispr, NEXT-WAKE what is next?", true)
			wake.Placement = &Placement{Split: len(wake.Words), Session: "sess-2", Starts: 2}
			r.l.OnTranscript(wake)
			r.waitOpen()
			late := r.result("UNPLACED-WORD said as a meeting ended.", true)
			late.Placement = &Placement{Gone: len(late.Words), Split: len(late.Words), Starts: starts}
			r.l.OnTranscript(late)
			r.l.mu.Lock()
			defer r.l.mu.Unlock()
			ex := r.l.ex
			if ex == nil {
				t.Fatal("the exchange of sess-2 ended")
			}
			heard, _, _ := ex.heardText()
			if before && strings.Contains(heard, "UNPLACED-WORD") {
				t.Errorf("the exchange of sess-2 heard words placed in no meeting as sess-1 ended: %q", heard)
			}
			if !before && !strings.Contains(heard, "UNPLACED-WORD") {
				t.Errorf("control: the exchange of sess-2 did not hear words placed in no meeting as sess-2 ends: %q", heard)
			}
		})
	}
}

// exchangeInSess1 is a loop whose conversations are not kept, with an
// exchange of sess-1 open and its conversation opened, that exchange, and the
// count of starts sess-1's start brought the rig to.
func exchangeInSess1(t *testing.T) (*loopRig, *loopExchange, uint64) {
	t.Helper()
	r := newLoopRig(t, false, nil)
	r.startSession("sess-1")
	r.wake("OLD-MEETING question")
	r.waitConversation()
	r.l.mu.Lock()
	ex := r.l.ex
	r.l.mu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	return r, ex, r.seq
}

// TestAResultPlacedInAnExchangesMeetingDoesNotEndIt fails if a result the
// session manager placed in the meeting of the open exchange, read once the
// manager has settled the next meeting but before either meeting's hook
// reached the loop, ends that exchange: the words are its meeting's, which
// stores them, and that meeting's end ends the exchange. The control is a
// result placed in the next meeting, which ends it.
func TestAResultPlacedInAnExchangesMeetingDoesNotEndIt(t *testing.T) {
	for _, placedIn := range []string{"sess-1", "sess-2"} {
		name := "placed in the exchange's meeting"
		if placedIn == "sess-2" {
			name = "control: placed in the next meeting"
		}
		t.Run(name, func(t *testing.T) {
			runParallel(t)
			r, ex, starts := exchangeInSess1(t)
			if placedIn == "sess-2" {
				starts++
			}
			r.setSession("sess-2")
			tr := r.result("LATE-WORDS the room says", true)
			tr.Placement = &Placement{Split: len(tr.Words), Session: placedIn, Starts: starts}
			r.l.OnTranscript(tr)
			r.l.mu.Lock()
			defer r.l.mu.Unlock()
			if ex.sessionID != "sess-1" {
				t.Fatalf("setup: the exchange is bound to %q, want sess-1", ex.sessionID)
			}
			if placedIn == "sess-1" && ex.ended {
				t.Error("a result placed in sess-1, read while sess-2 is current, ended sess-1's exchange")
			}
			if placedIn == "sess-2" && !ex.ended {
				t.Error("control: a result placed in sess-2 left sess-1's exchange open")
			}
		})
	}
}

// TestALastFinalReadAfterItsMeetingStoppedIsHeardOnlyWhenPlaced fails if a
// final of the open exchange's meeting, read once the session manager names
// no session and before that meeting's end reached the loop, is handled
// otherwise than the PR's limit says. With no placement the loop cannot tell
// it from the next meeting's first words, so it ends the exchange, and the
// final is not in that meeting's voice record. With the placement the session
// manager gives it, the exchange stays open and its record holds the final.
func TestALastFinalReadAfterItsMeetingStoppedIsHeardOnlyWhenPlaced(t *testing.T) {
	for _, placed := range []bool{false, true} {
		name := "no placement"
		if placed {
			name = "control: placed in its meeting"
		}
		t.Run(name, func(t *testing.T) {
			runParallel(t)
			r, ex, starts := exchangeInSess1(t)
			r.setSession("")
			tr := r.result("A-LAST words of the meeting.", true)
			if placed {
				tr.Placement = &Placement{Split: len(tr.Words), Session: "sess-1", Starts: starts}
			}
			r.l.OnTranscript(tr)
			r.l.mu.Lock()
			ended := ex.ended
			r.l.mu.Unlock()
			if placed == ended {
				t.Fatalf("the exchange ended=%v, want %v", ended, !placed)
			}
			r.l.SessionEnded("sess-1")
			drainRecord(t, r)
			var heard []string
			for _, item := range r.rec.rows("heard") {
				if item.SessionID == "sess-1" {
					heard = append(heard, item.Text)
				}
			}
			if len(heard) != 1 || !strings.Contains(heard[0], "OLD-MEETING") {
				t.Fatalf("control: sess-1's heard rows are %q, want one with its question", heard)
			}
			if has := strings.Contains(heard[0], "A-LAST"); has != placed {
				t.Errorf("sess-1's voice record %q holds its last final: %v, want %v", heard[0], has, placed)
			}
		})
	}
}
