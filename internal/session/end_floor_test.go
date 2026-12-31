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
