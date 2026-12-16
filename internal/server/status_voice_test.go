package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// TestAPIStatusCountsMidAnswerGaps fails unless GET /api/status gives the
// meeting voice's count of mid-answer gaps as voice.mid_answer_gaps, read
// at each request, and leaves the voice object out with no hook.
func TestAPIStatusCountsMidAnswerGaps(t *testing.T) {
	gaps := int64(0)
	for _, tc := range []struct {
		name  string
		hook  func() int64
		set   int64
		want  any
		voice bool
	}{
		{name: "no hook"},
		{name: "none yet", hook: func() int64 { return gaps }, set: 0, want: float64(0), voice: true},
		{name: "two", hook: func() int64 { return gaps }, set: 2, want: float64(2), voice: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gaps = tc.set
			h, err := piHandler(testStaticFS(t), NewHub(), &apiStoreStub{
				sessionsByDate: map[string][]storage.Session{},
				sessions:       map[string]storage.Session{},
				segments:       map[string][]transcribe.Segment{},
			}, &ControlHooks{MidAnswerGaps: tc.hook}, "", nil)
			if err != nil {
				t.Fatalf("Handler failed: %v", err)
			}
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/status", nil))
			var resp map[string]any
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode status: %v (body=%s)", err, rr.Body.String())
			}
			voice, ok := resp["voice"].(map[string]any)
			if ok != tc.voice {
				t.Fatalf("voice = %v, want present %v", resp["voice"], tc.voice)
			}
			if tc.voice && voice["mid_answer_gaps"] != tc.want {
				t.Fatalf("voice.mid_answer_gaps = %v, want %v", voice["mid_answer_gaps"], tc.want)
			}
		})
	}
}
