package session

import (
	"encoding/json"
	"testing"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"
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
// (flushBuffer), or that the end of a sealed session leaves them to
// (raiseFloorToCloseLocked, openWaitingSession): "" is the next session. The
// words are timed as MessageKeptOn times them before it files them. The
// stream has captured 10 s; a recording that closed 4 s ago closed at 6 s
// into it, so a word at 5 s was captured before the close and a word at 7 s
// after it.
func TestFiledInNamesTheSessionTheFlushGivesTheWords(t *testing.T) {
	const old = "20261229000000"
	for _, tc := range []struct {
		name                   string
		starting, ending       bool
		sealed, paused, closed bool
		noRecorder             bool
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
		{name: "its end seals it: words before the close", ending: true, sealed: true, closed: true, starts: []float64{4, 5}, want: old},
		{name: "its end seals it: words after the close", ending: true, sealed: true, closed: true, starts: []float64{7}, want: ""},
		{name: "a failed end keeps it sealed: words after the close", sealed: true, closed: true, starts: []float64{7}, want: ""},
		{name: "its end seals it, no recorder", ending: true, sealed: true, noRecorder: true, starts: []float64{5}, want: ""},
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
