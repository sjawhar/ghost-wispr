package session

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

// closedRecorder is a recorder whose recording closed since ago: that much
// audio has been captured after the close (SinceClose).
type closedRecorder struct {
	recorderMock
	closed bool
	since  time.Duration
}

func (r *closedRecorder) SinceClose() (time.Duration, bool) { return r.since, r.closed }

// countStream is a live stream with no lag whose capture count is captured: a
// word at into the stream was captured at into the count.
type countStream struct{ captured time.Duration }

func (s countStream) CapturedSince(at time.Duration) time.Duration { return max(s.captured-at, 0) }
func (s countStream) Captured() time.Duration                      { return s.captured }
func (countStream) CapturedBefore(at time.Duration) time.Duration  { return at }
func (countStream) MaxBehind() time.Duration                       { return time.Minute }

// resultAt is a Deepgram final with one word per start, each 0.5 s long.
func resultAt(t *testing.T, starts ...float64) *api.MessageResponse {
	t.Helper()
	type word struct {
		Word           string  `json:"word"`
		PunctuatedWord string  `json:"punctuated_word"`
		Start          float64 `json:"start"`
		End            float64 `json:"end"`
	}
	words := make([]word, len(starts))
	for i, s := range starts {
		words[i] = word{Word: "word", PunctuatedWord: "word", Start: s, End: s + 0.5}
	}
	raw, err := json.Marshal(map[string]any{
		"type": "Results", "is_final": true, "speech_final": true,
		"channel": map[string]any{"alternatives": []map[string]any{{"transcript": "word", "words": words}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var mr api.MessageResponse
	if err := json.Unmarshal(raw, &mr); err != nil {
		t.Fatal(err)
	}
	return &mr
}

// TestFiledInNamesTheSessionTheFlushGivesTheWords fails if filedInLocked
// names a session other than the one the words' flush stores them in
// (flushBuffer), or that the end of a sealed session, or the retry of an end
// that failed, leaves them to (raiseFloorToCloseLocked, openWaitingSession):
// "" is the next session. The words are timed as MessageKeptOn times them
// before it files them. The stream has captured 10 s; a recording that closed
// 4 s ago closed at 6 s into it, so a word at 5 s was captured before the
// close and a word at 7 s after it. A word from 5.8 s to 6.3 s is across the
// close, with most of it after; a word from 5.6 s to 6.1 s, with most of it
// before. An end's split of its buffer and its seal place such a word alike.
func TestFiledInNamesTheSessionTheFlushGivesTheWords(t *testing.T) {
	const old = "20261229000000"
	for _, tc := range []struct {
		name                   string
		starting, ending       bool
		sealed, paused, closed bool
		failed, noRecorder     bool
		starts                 []float64
		want                   string
	}{
		{name: "the session takes the words", starts: []float64{7}, want: old},
		{name: "a start is under way", starting: true, starts: []float64{7}, want: ""},
		{name: "it ends while capture is paused", ending: true, paused: true, closed: true, starts: []float64{7}, want: old},
		{name: "it ends with capture on, its recording still open", ending: true, starts: []float64{7}, want: old},
		{name: "it ends with capture on: words before the close", ending: true, closed: true, starts: []float64{4, 5}, want: old},
		{name: "it ends with capture on: words after the close", ending: true, closed: true, starts: []float64{7, 8}, want: ""},
		{name: "it ends with capture on: a result across the close", ending: true, closed: true, starts: []float64{5, 7}, want: ""},
		{name: "it ends with capture on: a word across the close, most of it after", ending: true, closed: true, starts: []float64{5.8}, want: ""},
		{name: "it ends with capture on: a word across the close, most of it before", ending: true, closed: true, starts: []float64{5.6}, want: old},
		{name: "its end seals it: words before the close", ending: true, sealed: true, closed: true, starts: []float64{4, 5}, want: old},
		{name: "its end seals it: words after the close", ending: true, sealed: true, closed: true, starts: []float64{7}, want: ""},
		{name: "its end seals it: a word across the close, most of it after", ending: true, sealed: true, closed: true, starts: []float64{5.8}, want: ""},
		{name: "its end seals it: a word across the close, most of it before", ending: true, sealed: true, closed: true, starts: []float64{5.6}, want: old},
		{name: "a failed end keeps it sealed: words after the close", sealed: true, closed: true, starts: []float64{7}, want: ""},
		{name: "its end seals it, no recorder", ending: true, sealed: true, noRecorder: true, starts: []float64{5}, want: ""},
		{name: "an end of it failed past the close, capture on: words before the close", failed: true, closed: true, starts: []float64{4, 5}, want: old},
		{name: "an end of it failed past the close, capture on: words after the close", failed: true, closed: true, starts: []float64{7}, want: ""},
		{name: "an end of it failed past the close, capture on: a result across the close", failed: true, closed: true, starts: []float64{5, 7}, want: ""},
		{name: "an end of it failed past the close, capture paused", failed: true, paused: true, closed: true, starts: []float64{7}, want: old},
		{name: "an end of it failed, no recorder", failed: true, noRecorder: true, starts: []float64{5}, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &closedRecorder{closed: tc.closed, since: 4 * time.Second}
			m := NewManager(nil, rec, nil, nil, NewDetector(time.Hour), 0)
			if tc.noRecorder {
				m.recorder = nil
			}
			m.mu.Lock()
			m.stream = countStream{captured: 10 * time.Second}
			m.currentSessionID = old
			if tc.starting {
				m.sessionStarts = 1
			}
			m.endingSession = tc.ending
			m.capturePaused = tc.paused
			if tc.sealed {
				m.sealedSession = old
			}
			if tc.failed {
				m.failedEnd = sessionEnd{sessionID: old, closeStored: true, saved: true}
			}
			words := liveWords(resultAt(t, tc.starts...))
			m.timeCapturedLocked(m.stream, words)
			got := m.filedInLocked(words)
			m.mu.Unlock()
			if got != tc.want {
				t.Errorf("filedInLocked = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestTheEndOfASessionLowersNoFloorAResumeRaised fails if the end of a session
// (raiseFloorToCloseLocked) sets the floor to where its recording closed when
// a resume raised it higher (ResumeCapture): Deepgram's late final for audio
// spoken after the close and before the pause then gets through, though the
// resume drops every word from before the pause. The recording closed at 6 s
// into the stream, capture went on to 9 s, paused and resumed there, and 1 s
// more was captured before the end was done. The control has no resume: the
// end's floor is the close.
func TestTheEndOfASessionLowersNoFloorAResumeRaised(t *testing.T) {
	for _, tc := range []struct {
		name   string
		resume bool
		starts []float64
		kept   bool
	}{
		{name: "a word after the close and before the pause", resume: true, starts: []float64{7.5}},
		{name: "control: a word after the resume", resume: true, starts: []float64{9.25}, kept: true},
		{name: "control, no resume: a word before the close", starts: []float64{5}},
		{name: "control, no resume: a word after the close", starts: []float64{7.5}, kept: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &closedRecorder{closed: true, since: 3 * time.Second}
			m := NewManager(nil, rec, nil, nil, NewDetector(time.Hour), 0)
			m.mu.Lock()
			m.stream = countStream{captured: 9 * time.Second}
			m.mu.Unlock()
			if tc.resume {
				m.ResumeCapture()
			}
			m.mu.Lock()
			m.stream = countStream{captured: 10 * time.Second}
			rec.since = 4 * time.Second
			m.raiseFloorToCloseLocked()
			kept := m.afterFloorLocked(m.stream, resultAt(t, tc.starts...)) != nil
			m.mu.Unlock()
			if kept != tc.kept {
				t.Errorf("after the end, a final at %v s was kept %v, want %v", tc.starts, kept, tc.kept)
			}
		})
	}
}

// TestAFlushThatPutsBackTheNextSessionsWordsRecordsNoFilingEvent fails if a
// flush records a filing event for the current session (flushBuffer) when it
// stores only the words from before the recording closed and puts the words
// filed for the next session back in the buffer: the record would then name
// the old session for the next meeting's opening words. The current session
// ends with capture on, its recording closed at 6 s; a final from before the
// close is buffered, and a final from after it ends the speech and flushes
// both. (Ported from a reviewer's probe of round 12.)
func TestAFlushThatPutsBackTheNextSessionsWordsRecordsNoFilingEvent(t *testing.T) {
	const old = "20261229000000"
	store := newStoreMock()
	rec := &closedRecorder{closed: true, since: 4 * time.Second}
	m := NewManager(store, rec, nil, nil, NewDetector(time.Hour), 0)
	m.mu.Lock()
	m.stream = countStream{captured: 10 * time.Second}
	m.currentSessionID = old
	m.endingSession = true
	m.mu.Unlock()

	before := resultAt(t, 4)
	before.SpeechFinal = false
	if kept, filed, err := m.MessageKeptOn(nil, before); err != nil || kept == nil || filed.Session != old {
		t.Fatalf("control: the final from before the close was kept %v, filed in %q, err %v; want kept, in %s", kept != nil, filed.Session, err, old)
	}
	kept, filed, err := m.MessageKeptOn(nil, resultAt(t, 7))
	if err != nil || kept == nil {
		t.Fatalf("control: the final from after the close was kept %v, err %v", kept != nil, err)
	}
	store.mu.Lock()
	stored := len(store.segments[old])
	store.mu.Unlock()
	m.mu.Lock()
	buffered := m.buffer.Len()
	m.mu.Unlock()
	if stored == 0 || buffered == 0 {
		t.Fatalf("control: the flush stored %d segments in the old session and left %d words in the buffer, want some of each", stored, buffered)
	}
	if filed.Session != "" {
		t.Errorf("the final from after the close, whose words wait in the buffer for the next session, was filed in %q", filed.Session)
	}
	if got, _ := m.SessionOfFiling(filed.After); got != "" {
		t.Errorf("before any start, the filing record names %q for the words the flush put back for the next session", got)
	}
}

// TestTheFilingRecordNamesTheSessionThatStoresTheWordsAFailedEndLeftForTheNext
// fails if the session the filing record names for words heard while an end
// seals their session (SessionOfFiling), after the close, is not the session
// that stores them once that end failed. The end that fails gives the words
// back to the session: a retry that stores what waits in the buffer first
// (forceEnd) stores them in it. A retry that does not, as the silence timer
// ends a session (NewManager), seals it again first, and its end leaves the
// words to the next session.
func TestTheFilingRecordNamesTheSessionThatStoresTheWordsAFailedEndLeftForTheNext(t *testing.T) {
	for _, flushFirst := range []bool{true, false} {
		name := "a retry that stores the buffer first"
		if !flushFirst {
			name = "a retry with no store first, as the silence timer's"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			c := newCapture(t)
			c.manager.SetLiveStream(clockStream{c})
			c.say(1, 2, 3)
			c.hear(timedResult(t, true, true, 0, "Good", "morning."))
			old, _ := c.manager.ActiveSession()
			if old == "" {
				t.Fatal("control: no session started")
			}
			// While the end waits before its write, its session sealed and its
			// recording closed, the room goes on.
			var once sync.Once
			var filed Filing
			var kept bool
			c.manager.SetBeforeSessionEndHook(func(string) {
				once.Do(func() {
					c.say(4, 5)
					got, f, err := c.manager.MessageKeptOn(nil, timedResult(t, true, true, 3*time.Second, "Late", "words."))
					if err != nil {
						t.Error(err)
					}
					filed, kept = f, got != nil
				})
			})
			c.store.mu.Lock()
			c.store.endSessionErr = errors.New("disk I/O error")
			c.store.mu.Unlock()
			if err := c.manager.ForceEndSessionOf(ctx, old); err == nil {
				t.Fatal("control: the end whose write the store refused succeeded")
			}
			c.store.mu.Lock()
			c.store.endSessionErr = nil
			c.store.mu.Unlock()
			retry := c.manager.ForceEndSessionOf
			if !flushFirst {
				retry = c.manager.endSession
			}
			if err := retry(ctx, old); err != nil {
				t.Fatalf("the end's retry: %v", err)
			}
			if !kept || filed.Session != "" {
				t.Fatalf("control: the words heard while the end sealed the session were kept %v and filed in %q, want kept, for the next session", kept, filed.Session)
			}
			storedIn := ""
			c.store.mu.Lock()
			for id, segments := range c.store.segments {
				for _, s := range segments {
					if s.Text == "Late words." {
						storedIn = id
					}
				}
			}
			c.store.mu.Unlock()
			next, _ := c.manager.ActiveSession()
			want := old
			if !flushFirst {
				want = next
			}
			if storedIn == "" || storedIn != want {
				t.Fatalf("control: the words were stored in %q (old %s, next %q), want %q", storedIn, old, next, want)
			}
			if got, _ := c.manager.SessionOfFiling(filed.After); got != storedIn {
				t.Errorf("the filing record names %q for the words, which session %s stores (old %s)", got, storedIn, old)
			}
		})
	}
}

// interimHeld is a hub whose next interim broadcast, once armed, waits until
// the test lets it go: MessageKeptOn then waits between the hold that files a
// final and the flush of a final that ends its speech.
type interimHeld struct {
	hubMock
	held             sync.Mutex
	entered, release chan struct{}
}

// arm holds the next interim broadcast: entered closes once it waits, and it
// goes on once release is closed.
func (h *interimHeld) arm() (entered, release chan struct{}) {
	h.held.Lock()
	defer h.held.Unlock()
	h.entered, h.release = make(chan struct{}), make(chan struct{})
	return h.entered, h.release
}

func (h *interimHeld) BroadcastLiveTranscriptInterim(sessionID string, speaker int, text string, startTime float64) {
	h.held.Lock()
	entered, release := h.entered, h.release
	h.entered, h.release = nil, nil
	h.held.Unlock()
	if entered != nil {
		close(entered)
		<-release
	}
	h.hubMock.BroadcastLiveTranscriptInterim(sessionID, speaker, text, startTime)
}

// storedIn is the session whose segments hold text, "" if none: a flush joins
// a speaker's buffered finals into one segment.
func storedIn(c *capture, text string) string {
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	for id, segments := range c.store.segments {
		for _, s := range segments {
			if strings.Contains(s.Text, text) {
				return id
			}
		}
	}
	return ""
}

// namedFor is the session the filing names: its session, or, for words filed
// for the next session, the session of its filing event (SessionOfFiling).
func namedFor(m *Manager, filed Filing) string {
	if filed.Session != "" {
		return filed.Session
	}
	id, _ := m.SessionOfFiling(filed.After)
	return id
}

// failEnd has the store refuse the clearing write of an end of session id
// once, past the recording's close, and checks that the end failed.
func failEnd(ctx context.Context, t *testing.T, c *capture, id string) {
	t.Helper()
	c.store.mu.Lock()
	c.store.endSessionErr = errors.New("disk I/O error")
	c.store.mu.Unlock()
	if err := c.manager.ForceEndSessionOf(ctx, id); err == nil {
		t.Fatal("control: the end whose write the store refused succeeded")
	}
	c.store.mu.Lock()
	c.store.endSessionErr = nil
	c.store.mu.Unlock()
}

// TestAFinalAfterAFailedEndIsFiledInTheSessionThatStoresIt fails if a final
// heard after an end failed past its recording's close, with capture on, is
// filed in a session other than the one that stores its words, when the end's
// retry comes between the hold that files the final and the flush of its
// words (MessageKeptOn). The silence timer's retry (NewManager) stores
// nothing first: it seals the session and leaves the words captured after
// the close to the next session, so the final must not be filed in the old
// one. A retry that stores the buffer first (forceEnd) stores them in the old
// session. The recording closed at 3 s into the stream; the final is at 4 s.
// The first control has no failed end: the silence timer's end closes the
// recording at 5 s, after the final, and drops its words, which no session
// stores, so they stay the old session's. The other controls run the retry
// after the final.
func TestAFinalAfterAFailedEndIsFiledInTheSessionThatStoresIt(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		fails, between, flushFirst bool
	}{
		{name: "control: no failed end, the silence timer's end comes between the filing and the flush", between: true},
		{name: "the silence timer's retry comes between the filing and the flush", fails: true, between: true},
		{name: "a retry that stores the buffer first comes between the filing and the flush", fails: true, between: true, flushFirst: true},
		{name: "control: the silence timer's retry comes after the final", fails: true},
		{name: "control: a retry that stores the buffer first comes after the final", fails: true, flushFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			c := newCapture(t)
			hub := &interimHeld{}
			c.manager.hub = hub
			c.manager.SetLiveStream(clockStream{c})
			c.say(1, 2, 3)
			c.hear(timedResult(t, true, true, 0, "Good", "morning."))
			old, _ := c.manager.ActiveSession()
			if old == "" {
				t.Fatal("control: no session started")
			}
			if tc.fails {
				failEnd(ctx, t, c, old)
			}
			c.say(4, 5)
			retry := func() {
				t.Helper()
				end := c.manager.endSession
				if tc.flushFirst {
					end = c.manager.ForceEndSessionOf
				}
				if err := end(ctx, old); err != nil {
					t.Fatalf("the end: %v", err)
				}
			}
			var entered, release chan struct{}
			if tc.between {
				entered, release = hub.arm()
			}
			type result struct {
				kept  bool
				filed Filing
				err   error
			}
			done := make(chan result, 1)
			go func() {
				kept, filed, err := c.manager.MessageKeptOn(nil, timedResult(t, true, true, 4*time.Second, "After."))
				done <- result{kept != nil, filed, err}
			}()
			if tc.between {
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatal("control: the final never reached its interim broadcast")
				}
				retry()
				close(release)
			}
			r := <-done
			if r.err != nil || !r.kept {
				t.Fatalf("control: the final was kept %v, err %v", r.kept, r.err)
			}
			if !tc.between {
				retry()
			}
			stored := storedIn(c, "After.")
			want := stored
			if want == "" {
				if tc.fails {
					t.Fatal("control: no session stores the words captured after the close")
				}
				want = old
			}
			if got := namedFor(c.manager, r.filed); got != want {
				t.Errorf("the final is filed in %q, which session %q stores (old %s)", got, stored, old)
			}
		})
	}
}

// TestAFinalAfterAFailedEndThatWaitsInTheBufferIsFiledInTheSessionThatStoresIt
// fails if a final heard after an end failed past its recording's close, with
// capture on, whose speech has not ended, is filed in a session other than
// the one that stores its words once the end's retry is done. A retry takes
// the manager's lock to claim the end, and again to seal the session
// (endSession); a flush that takes it between the two leaves the words
// captured after the close in the buffer (splitAtCloseLocked), and the retry
// then leaves them to the next session. The test sets endingSession for that
// flush as the retry's claim does, then lets the retry run. The control's
// retry stores the buffer first (forceEnd): the old session stores the words.
// The recording closed at 3 s into the stream; the final is at 4 s.
func TestAFinalAfterAFailedEndThatWaitsInTheBufferIsFiledInTheSessionThatStoresIt(t *testing.T) {
	for _, flushFirst := range []bool{true, false} {
		name := "control: a retry that stores the buffer first"
		if !flushFirst {
			name = "a flush between the retry's claim and its seal"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			c := newCapture(t)
			c.manager.SetLiveStream(clockStream{c})
			c.say(1, 2, 3)
			c.hear(timedResult(t, true, true, 0, "Good", "morning."))
			old, _ := c.manager.ActiveSession()
			if old == "" {
				t.Fatal("control: no session started")
			}
			failEnd(ctx, t, c, old)
			c.say(4, 5)
			kept, filed, err := c.manager.MessageKeptOn(nil, timedResult(t, true, false, 4*time.Second, "After."))
			if err != nil || kept == nil {
				t.Fatalf("control: the final was kept %v, err %v", kept != nil, err)
			}
			if flushFirst {
				if err := c.manager.ForceEndSessionOf(ctx, old); err != nil {
					t.Fatalf("the retry: %v", err)
				}
			} else {
				c.manager.mu.Lock()
				c.manager.endingSession = true
				c.manager.mu.Unlock()
				if err := c.manager.flushBuffer(); err != nil {
					t.Fatal(err)
				}
				c.manager.mu.Lock()
				c.manager.endingSession = false
				c.manager.mu.Unlock()
				if err := c.manager.endSession(ctx, old); err != nil {
					t.Fatalf("the retry: %v", err)
				}
			}
			next, _ := c.manager.ActiveSession()
			stored := storedIn(c, "After.")
			want := old
			if !flushFirst {
				want = next
			}
			if stored == "" || stored != want {
				t.Fatalf("control: the words were stored in %q (old %s, next %q), want %q", stored, old, next, want)
			}
			if got := namedFor(c.manager, filed); got != stored {
				t.Errorf("the final is filed in %q, which session %s stores (old %s)", got, stored, old)
			}
		})
	}
}

// TestAFlushDuringAStartThatFailsFilesTheWordsInTheSessionItOpens fails if
// the filing record names the id a failed start claimed for words that a
// flush, waiting for that start, stores in a session of its own: a start
// under way moves the manager to the id it claims (claimSessionLocked), so a
// final heard then is filed for the next session, and the flush of a final
// that ends its speech waits for the start to settle. The start fails, as a
// refused session row fails it (moveSessionLocked(""), finishSessionStart),
// and the flush opens its own session, which stores the words. (Ported from
// a reviewer's probe of round 12.)
func TestAFlushDuringAStartThatFailsFilesTheWordsInTheSessionItOpens(t *testing.T) {
	const claimed = "20261229000000"
	store := newStoreMock()
	m := NewManager(store, &recorderMock{}, nil, nil, NewDetector(time.Hour), 0)
	m.mu.Lock()
	m.currentSessionID = claimed
	m.sessionStarts = 1
	m.mu.Unlock()
	type result struct {
		kept  bool
		filed Filing
		err   error
	}
	done := make(chan result, 1)
	go func() {
		kept, filed, err := m.MessageKeptOn(nil, resultAt(t, 1))
		done <- result{kept != nil, filed, err}
	}()
	// The flush has taken the words once one runs; it then waits for the
	// start (claimSessionLocked).
	deadline := time.Now().Add(10 * time.Second)
	for {
		m.mu.Lock()
		running := m.flushesRunning
		m.mu.Unlock()
		if running > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("control: the flush never began")
		}
		time.Sleep(time.Millisecond)
	}
	m.mu.Lock()
	m.moveSessionLocked("")
	m.mu.Unlock()
	m.finishSessionStart()
	r := <-done
	if r.err != nil || !r.kept {
		t.Fatalf("control: the final was kept %v, err %v", r.kept, r.err)
	}
	stored := ""
	store.mu.Lock()
	for id, segments := range store.segments {
		if len(segments) > 0 {
			stored = id
		}
	}
	store.mu.Unlock()
	if stored == "" || stored == claimed {
		t.Fatalf("control: the words were stored in %q, want a session the flush opened (the failed start claimed %s)", stored, claimed)
	}
	if r.filed.Session != stored {
		t.Errorf("the final is filed in %q, but session %s stores its words (the failed start claimed %s)", r.filed.Session, stored, claimed)
	}
	if got, _ := m.SessionOfFiling(r.filed.After); got != stored {
		t.Errorf("the filing record names %q for the words, which session %s stores (the failed start claimed %s)", got, stored, claimed)
	}
}

// closingRecorder is the real recorder whose end runs afterClose once, after
// the recording closed (Recorder.EndSession): the session's end is then under
// way and has not sealed it.
type closingRecorder struct {
	*audio.Recorder
	afterClose func()
}

func (r *closingRecorder) EndSession(id string) (string, error) {
	path, err := r.Recorder.EndSession(id)
	if f := r.afterClose; f != nil {
		r.afterClose = nil
		f()
	}
	return path, err
}

// TestAWordAcrossTheCloseIsFiledInTheSessionThatStoresIt fails if a word
// that starts before its session's recording closed, and has its middle
// after the close, is filed in a session other than the one that stores it,
// or is stored in the old session. The end's split of the buffer
// (splitAtCloseLocked), its floor (raiseFloorToCloseLocked) and the filing
// (filedInLocked) place it by one rule, its middle: it goes to the next
// session. In the first order the word comes while the end runs, after the
// close and before the seal, and the seal finds it in the buffer. In the
// second it comes while the end seals the session, so it is filed for the
// next session; the end fails, a later word waits in the buffer, and a flush
// between the retry's claim and its seal splits the buffer (endSession). The
// test sets endingSession for that flush as the retry's claim does. Split by
// its start, the word would stay in the old session while the record gives
// it to the next meeting's voice with the later word. The recording closes
// at 3 s into the stream; the word is from 2.8 s to 3.3 s.
func TestAWordAcrossTheCloseIsFiledInTheSessionThatStoresIt(t *testing.T) {
	for _, splitByFlush := range []bool{false, true} {
		name := "the end's seal finds the word in the buffer"
		if splitByFlush {
			name = "a flush between a retry's claim and its seal splits the buffer"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var rec *closingRecorder
			c := newCaptureOn(t, func(r *audio.Recorder) Recorder {
				rec = &closingRecorder{Recorder: r}
				return rec
			})
			c.manager.SetLiveStream(clockStream{c})
			c.say(1, 2, 3)
			c.hear(timedResult(t, true, true, 0, "Good", "morning."))
			old, _ := c.manager.ActiveSession()
			if old == "" {
				t.Fatal("control: no session started")
			}
			var filed Filing
			var kept bool
			hear := func() {
				c.say(4, 5)
				got, f, err := c.manager.MessageKeptOn(nil, timedResult(t, true, false, 2800*time.Millisecond, "Edge."))
				if err != nil {
					t.Error(err)
				}
				filed, kept = f, got != nil
			}
			if !splitByFlush {
				rec.afterClose = hear
				if err := c.manager.endSession(ctx, old); err != nil {
					t.Fatalf("the end: %v", err)
				}
			} else {
				var once sync.Once
				c.manager.SetBeforeSessionEndHook(func(string) { once.Do(hear) })
				failEnd(ctx, t, c, old)
				if _, _, err := c.manager.MessageKeptOn(nil, timedResult(t, true, false, 4*time.Second, "After.")); err != nil {
					t.Fatal(err)
				}
				c.manager.mu.Lock()
				c.manager.endingSession = true
				c.manager.mu.Unlock()
				if err := c.manager.flushBuffer(); err != nil {
					t.Fatal(err)
				}
				c.manager.mu.Lock()
				c.manager.endingSession = false
				c.manager.mu.Unlock()
				if err := c.manager.endSession(ctx, old); err != nil {
					t.Fatalf("the retry: %v", err)
				}
			}
			next, _ := c.manager.ActiveSession()
			stored := storedIn(c, "Edge.")
			if !kept || stored == "" {
				t.Fatalf("control: the word was kept %v and stored in %q, want kept and stored", kept, stored)
			}
			if got := namedFor(c.manager, filed); got != stored {
				t.Errorf("the word across the close is filed in %q, which session %s stores (old %s, next %q): the voice keeps it under another meeting", got, stored, old, next)
			}
			if stored != next {
				t.Errorf("the word across the close, most of it captured after, is stored in %s, want the next session %q (old %s)", stored, next, old)
			}
		})
	}
}
