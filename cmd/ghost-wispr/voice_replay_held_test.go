package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/genai"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// nativeLiveFake stands in for GPT-Live as Sol's fourth review's probe of
// the held answer does: each session it serves hands the turn to the client
// (a delegation) 0.3 s of the recording after the first it heard, unless
// delegates says it does not; and it speaks each commentary in words of its
// own, "Read aloud: " and the commentary, then 0.3 s of audible audio.
type nativeLiveFake struct {
	t         *testing.T
	delegates func(session int) bool

	mu       sync.Mutex
	sessions int
	comments []string
}

func startNativeLiveFake(t *testing.T, delegates func(session int) bool) (*nativeLiveFake, string) {
	t.Helper()
	f := &nativeLiveFake{t: t, delegates: delegates}
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/live/sessions" || r.Header.Get("Authorization") != "Bearer "+liveFakeKey {
			http.Error(w, "refused", http.StatusUnauthorized)
			return
		}
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		f.mu.Lock()
		f.sessions++
		index := f.sessions
		f.mu.Unlock()
		go f.serve(ws, index)
	}))
	t.Cleanup(srv.Close)
	return f, srv.URL + "/v1"
}

func (f *nativeLiveFake) serve(ws *websocket.Conn, index int) {
	defer func() { _ = ws.Close() }()
	send := func(v any) { _ = ws.WriteJSON(v) }
	threshold, delegated := -1, false
	for {
		var ev struct {
			Type    string `json:"type"`
			EventID string `json:"event_id"`
			Audio   string `json:"audio"`
			Content string `json:"content"`
		}
		if err := ws.ReadJSON(&ev); err != nil {
			return
		}
		switch ev.Type {
		case "session.start":
			send(map[string]any{"type": "session.started", "event_id": "srv_started"})
		case "session.input_audio.append":
			data, err := base64.StdEncoding.DecodeString(ev.Audio)
			if err != nil {
				f.t.Errorf("undecodable input audio: %v", err)
				continue
			}
			first, last := -1, -1
			for i := 0; i+1 < len(data); i += 2 {
				if b := markerOf(int16(binary.LittleEndian.Uint16(data[i:]))); b >= 0 {
					last = max(last, b)
					if first < 0 {
						first = b
					}
				}
			}
			if threshold < 0 && first >= 0 {
				threshold = first + 3
			}
			if !delegated && f.delegates(index) && threshold >= 0 && last >= threshold {
				delegated = true
				send(map[string]any{"type": "session.delegation.created", "event_id": "srv_delegation", "delegation": map[string]any{"id": "del_1", "target": "client"}})
			}
		case "session.instructions.append", "session.thinking.append", "session.commentary.append":
			send(map[string]any{"type": strings.TrimSuffix(ev.Type, "append") + "appended", "event_id": "ack_" + ev.EventID, "client_event_id": ev.EventID})
			if ev.Type == "session.commentary.append" && strings.TrimSpace(ev.Content) != "" {
				f.mu.Lock()
				f.comments = append(f.comments, ev.Content)
				f.mu.Unlock()
				// Not the text the voice was given: GPT-Live's own words
				// are what the replay keeps and scores.
				send(map[string]any{"type": "session.output_transcript.delta", "delta": "Read aloud: " + ev.Content})
				speech := make([]byte, 2*2400) // 100 ms at 24 kHz
				for i := 0; i < len(speech); i += 2 {
					binary.LittleEndian.PutUint16(speech[i:], 3000)
				}
				for range 3 {
					send(map[string]any{"type": "session.output_audio.delta", "delta": base64.StdEncoding.EncodeToString(speech)})
				}
			}
		case "session.close":
			send(map[string]any{"type": "session.closed", "event_id": "srv_closed"})
		}
	}
}

// repeatingModel is the Concierge's model in the held-answer replay: asked
// to repeat the held answer, it reads Wispr's state, speaks the held answer
// of ABC-12 it lists (speak_held), and ends quietly; asked anything else, it
// answers as askingModel does.
type repeatingModel struct{}

func (repeatingModel) GenerateContentStream(ctx context.Context, model string, contents []*genai.Content, cfg *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
	if !strings.Contains(contents[0].Parts[0].Text, "repeat the held answer") {
		return askingModel{text: "ABC-12 is ready."}.GenerateContentStream(ctx, model, contents, cfg)
	}
	id := ""
	for _, content := range contents {
		for _, part := range content.Parts {
			if r := part.FunctionResponse; r != nil && r.Name == "wispr_state" {
				raw, _ := json.Marshal(r.Response)
				var state any
				_ = json.Unmarshal(raw, &state)
				id = heldTaskOf(state, "ABC-12")
			}
		}
	}
	return func(yield func(*genai.GenerateContentResponse, error) bool) {
		call := &genai.FunctionCall{ID: "quiet", Name: "end_quietly", Args: map[string]any{}}
		switch {
		case len(contents) == 1:
			call = &genai.FunctionCall{ID: "state", Name: "wispr_state", Args: map[string]any{}}
		case id != "" && len(contents) < 4:
			call = &genai.FunctionCall{ID: "repeat", Name: "speak_held", Args: map[string]any{"id": id}}
		}
		yield(&genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: call}}}}}}, nil)
	}
}

// heldTaskOf is the id of a task of issue key in v, Wispr's state as JSON.
func heldTaskOf(v any, key string) string {
	switch x := v.(type) {
	case map[string]any:
		if issue, _ := x["issue_key"].(string); issue == key {
			if id, _ := x["id"].(string); id != "" {
				return id
			}
		}
		for _, child := range x {
			if id := heldTaskOf(child, key); id != "" {
				return id
			}
		}
	case []any:
		for _, child := range x {
			if id := heldTaskOf(child, key); id != "" {
				return id
			}
		}
	}
	return ""
}

// TestARepeatedHeldAnswerIsScoredByTheSpeechThatPlayedIt (Sol's fourth review
// of the audio replay, finding 6) replays voice B through a held answer: the
// room asks an agent about ABC-12, the reply comes and waits, the room says
// go ahead and voice B speaks it, then asks to repeat it, and the
// Concierge's model speaks it again (speak_held). GPT-Live says each in its
// own words, "Read aloud: " before the text it was given. It fails if any of
// the three requests is not useful: the repeat counts once the Supervisor
// reports the held answer it took heard, its speech played to its end,
// whatever words GPT-Live said it in.
func TestARepeatedHeldAnswerIsScoredByTheSpeechThatPlayedIt(t *testing.T) {
	// The go-ahead's session, the second, hands no turn to the client: the
	// Supervisor speaks the held answer itself.
	live, liveURL := startNativeLiveFake(t, func(session int) bool { return session != 2 })
	segments := []transcribe.Segment{
		streamSegment("Wispr, ask the agent on ABC-12 whether the tap is ready.", 1, 2.5),
		streamSegment("Wispr, stop.", 4, 4.5),
		streamSegment("Wispr, go ahead.", 8, 9),
		streamSegment("Wispr, stop.", 12, 12.5),
		streamSegment("Wispr, repeat the held answer about ABC-12.", 14, 15),
		streamSegment("Wispr, stop.", 18, 18.5),
	}
	configPath := wakeUnit(t, liveURL, segments, 23*time.Second)
	hub, hubURL := startReplayHub(t)
	t.Setenv("GHOST_WISPR_CONCIERGE_ENVOY_URL", hubURL)
	requests := []any{withOutcomes(
		map[string]any{"id": "ask", "session": voiceBSession, "from": segments[0].Timestamp, "to": segments[0].Timestamp},
		map[string]any{"act": "ask_agent", "target": map[string]any{"issue": "ABC-12"}})}
	for _, i := range []int{2, 4} {
		requests = append(requests, withOutcomes(
			map[string]any{"id": fmt.Sprint(i), "session": voiceBSession, "from": segments[i].Timestamp, "to": segments[i].Timestamp},
			map[string]any{"speak_held": map[string]any{"issue": "ABC-12"}}))
	}
	corpus := writeJSON(t, "corpus.json", map[string]any{"requests": requests, "replies": []corpusReply{
		{Session: voiceBSession, At: voiceBStart.Add(6 * time.Second), Issue: "ABC-12", From: "agent-7", Text: "ABC-12 is ready."},
	}})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	var stdout, stderr cliOutput
	code := runVoiceReplay(ctx, []string{"--session", voiceBSession, "--corpus", corpus, "--dry-run-acts", "--json"}, configPath, &replayDeps{tail: 1500 * time.Millisecond, generator: repeatingModel{}}, &stdout, &stderr)
	var report audioReport
	if err := json.Unmarshal([]byte(stdout.String()), &report); err != nil {
		t.Fatalf("the report is no JSON document (%v); exit %d, stderr %s", err, code, stderr.String())
	}
	live.mu.Lock()
	comments := live.comments
	live.mu.Unlock()
	t.Logf("exit %d; GPT-Live was given %q", code, comments)
	if len(report.Requests) != 3 {
		t.Fatalf("UNKNOWN: the report holds %d requests, want 3; stderr %s", len(report.Requests), stderr.String())
	}
	if n := strings.Count(strings.Join(comments, "\n"), "ABC-12 is ready."); n < 2 {
		t.Fatalf("UNKNOWN: GPT-Live was given the held answer %d times, want it spoken and repeated: %q", n, comments)
	}
	for _, r := range report.Requests {
		if !r.CodeCheck.Useful {
			t.Errorf("request %s is not useful: %s; spoken %+v", r.ID, r.CodeCheck.Why, r.Spoken)
		}
	}
	if sent := hub.sent(); len(sent) != 0 {
		t.Errorf("the replay sent Envoy messages: %v", sent)
	}
}

// TestARepeatedHeldAnswerCountsByTheSupervisorsReport (finding 6) fails if
// the code check of a repeated held answer reads the words the voice said
// rather than the Supervisor's report that the held answer it took played to
// its end (heardHeld): the voice's own words may add an introduction, or
// join two texts in one speech. Its negative controls: the same words never
// played, which the Supervisor never reports heard; another answer heard;
// and the answer heard outside the request's span. Its control: the exact
// text, heard. It replaces the round-1 test of a repeat by its text, played.
func TestARepeatedHeldAnswerCountsByTheSupervisorsReport(t *testing.T) {
	now := time.Now()
	first := now.Add(-time.Minute)
	for _, c := range []struct {
		name, words string
		played      bool
		heard       string        // the task the Supervisor reports heard, "" for none
		heardAfter  time.Duration // when, after now
		want        bool
	}{
		{"the control: the exact text", "ABC-12 is ready.", true, "reply-1", 200 * time.Millisecond, true},
		{"the voice adds an introduction", "Read aloud: ABC-12 is ready.", true, "reply-1", 200 * time.Millisecond, true},
		{"two texts share a speech", "ABC-12 is ready. DEF-34 is in review.", true, "reply-1", 200 * time.Millisecond, true},
		{"the same words, never played", "ABC-12 is ready.", false, "", 0, false},
		{"another answer played", "DEF-34 is ready.", true, "reply-2", 200 * time.Millisecond, false},
		{"heard outside the span", "ABC-12 is ready.", true, "reply-1", 5 * time.Second, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			speech := spokenText{Own: true, Text: c.words, At: now.Add(-400 * time.Millisecond), Length: 100 * time.Millisecond}
			if c.played {
				speech.Played, speech.Ended, speech.Through = now, true, speech.Length
			}
			run := &requestRun{
				from: now.Add(-time.Second), to: now.Add(time.Second),
				tasks: []storage.VoiceTask{
					{ID: "reply-1", IssueKey: "ABC-12", SpokenAt: &first},
					{ID: "reply-2", IssueKey: "DEF-34", SpokenAt: &first},
				},
				spoken:     []spokenText{speech},
				heldSpeaks: []heldSpeak{{At: now.Add(-500 * time.Millisecond), Task: "reply-1", Text: "ABC-12 is ready."}},
			}
			if c.heard != "" {
				run.heard = []heardHeld{{At: now.Add(c.heardAfter), Task: c.heard}}
			}
			got := codeCheck(&corpusRequest{Outcomes: []corpusOutcome{{SpeakHeld: &corpusTarget{Issue: "ABC-12"}}}}, run)
			if got.Useful != c.want {
				t.Errorf("useful %v, want %v: %s", got.Useful, c.want, got.Why)
			}
		})
	}
}
