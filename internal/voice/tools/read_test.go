package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

type fakeRecords struct {
	search func(context.Context, string, int) ([]dispatch.SearchHit, error)
	read   func(context.Context, string) (dispatch.Item, error)
}

func (f fakeRecords) Search(ctx context.Context, query string, limit int) ([]dispatch.SearchHit, error) {
	if f.search == nil {
		return nil, nil
	}
	return f.search(ctx, query, limit)
}

func (f fakeRecords) Read(ctx context.Context, ref string) (dispatch.Item, error) {
	if f.read == nil {
		return dispatch.Item{}, nil
	}
	return f.read(ctx, ref)
}

func (fakeRecords) Issue(context.Context, string) (*dispatch.Issue, error) { return nil, nil }
func (fakeRecords) RoleHolders(context.Context, string) ([]dispatch.RoleHolder, error) {
	return nil, nil
}

func (fakeRecords) People(context.Context, string) ([]dispatch.Person, error) { return nil, nil }

type fakeStore struct {
	segments            []transcribe.Segment
	segmentsErr         error
	segmentsSessionID   string
	segmentsFrom        time.Time
	segmentsTo          time.Time
	meetings            []storage.PastMeeting
	meetingsErr         error
	meetingQuery        string
	meetingLimit        int
	voiceItems          []storage.VoiceItem
	voiceItemsErr       error
	voiceItemsSessionID string
}

func (f *fakeStore) SegmentsBetween(sessionID string, from, to time.Time) ([]transcribe.Segment, error) {
	f.segmentsSessionID, f.segmentsFrom, f.segmentsTo = sessionID, from, to
	return f.segments, f.segmentsErr
}

func (f *fakeStore) PastMeetings(query string, limit int) ([]storage.PastMeeting, error) {
	f.meetingQuery, f.meetingLimit = query, limit
	return f.meetings, f.meetingsErr
}

func (*fakeStore) AddVoiceItem(storage.VoiceItem) (int64, bool, error) { return 0, false, nil }
func (*fakeStore) SetVoiceItem(int64, *storage.VoiceItemUpdate) error  { return nil }
func (*fakeStore) SetVoiceItemText(int64, string) error                { return nil }
func (f *fakeStore) VoiceItems(sessionID string) ([]storage.VoiceItem, error) {
	f.voiceItemsSessionID = sessionID
	return f.voiceItems, f.voiceItemsErr
}

type fakeState struct{ value WisprState }

func (f fakeState) State() WisprState { return f.value }

func runReadTool(t *testing.T, set *Set, name, sessionID string, args any) Result {
	t.Helper()
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return set.Run(context.Background(), Call{ID: name + "-call", Name: name, Args: encoded, SessionID: sessionID})
}

func decodeToolOutput[T any](t *testing.T, result Result) T {
	t.Helper()
	var output T
	if err := json.Unmarshal([]byte(result.Output), &output); err != nil {
		t.Fatalf("decode %s output %q: %v", result.Status, result.Output, err)
	}
	return output
}

func searchHit(t *testing.T, encoded string) dispatch.SearchHit {
	t.Helper()
	var hit dispatch.SearchHit
	if err := json.Unmarshal([]byte(encoded), &hit); err != nil {
		t.Fatal(err)
	}
	return hit
}

func TestDispatchSearchReturnsHits(t *testing.T) {
	hits := []dispatch.SearchHit{
		searchHit(t, `{"kind":"issue","issue_key":"ABC-1","title":"Issue","status":"in_progress","snippet":"issue snippet","href":"/issues/ABC-1"}`),
		searchHit(t, `{"kind":"document","issue_key":"ABC-1","title":"Issue","status":"in_progress","snippet":"spec snippet","href":"/issues/ABC-1/spec?q=voice#b-spec"}`),
		searchHit(t, `{"kind":"document","issue_key":"ABC-1","title":"Issue","status":"in_progress","snippet":"artifact snippet","href":"/issues/ABC-1/artifacts/design#b-design"}`),
		searchHit(t, `{"kind":"document","snippet":"project snippet","href":"/projects/OPS/documents/guide#b-guide"}`),
		searchHit(t, `{"kind":"comment","issue_key":"ABC-1","snippet":"issue document comment","href":"/issues/ABC-1/spec?comment=issue-comment"}`),
		searchHit(t, `{"kind":"comment","snippet":"project comment one","href":"/projects/OPS/documents/guide?comment=comment-2"}`),
		searchHit(t, `{"kind":"comment","snippet":"project comment two","href":"/projects/OPS/documents/guide?comment=comment-3"}`),
		searchHit(t, `{"kind":"ask","issue_key":"ABC-1","snippet":"ask on spec","href":"/issues/ABC-1/spec?ask=ask-1#b-spec"}`),
		searchHit(t, `{"kind":"ask","snippet":"project ask","href":"/projects/OPS/documents/guide?ask=ask-2"}`),
		searchHit(t, `{"kind":"message","issue_key":"ABC-1","snippet":"message snippet","href":"/issues/ABC-1/messages/message-1"}`),
	}
	set := New(&Config{Records: fakeRecords{search: func(_ context.Context, query string, limit int) ([]dispatch.SearchHit, error) {
		if query != "meeting voice" || limit != 10 {
			t.Errorf("Search(%q, %d), want meeting voice and 10", query, limit)
		}
		return hits, nil
	}}})
	result := runReadTool(t, set, "dispatch_search", "meeting", map[string]string{"query": "meeting voice"})
	if result.Status != StatusOK {
		t.Fatalf("dispatch_search status = %q, output = %q", result.Status, result.Output)
	}
	output := decodeToolOutput[struct {
		Hits []struct {
			Kind     string `json:"kind"`
			IssueKey string `json:"issue_key"`
			Title    string `json:"title"`
			Status   string `json:"status"`
			Snippet  string `json:"snippet"`
			Ref      string `json:"ref"`
		} `json:"hits"`
	}](t, result)
	if len(output.Hits) != 10 {
		t.Fatalf("dispatch_search returned %d hits, want 10", len(output.Hits))
	}
	wantRefs := []string{
		"dispatch://ABC-1",
		"dispatch://ABC-1/spec#b-spec",
		"dispatch://ABC-1/artifact/design#b-design",
		"dispatch://OPS/artifact/guide#b-guide",
		"dispatch://ABC-1/comment/issue-comment",
		"dispatch://OPS/artifact/guide/comment/comment-2",
		"dispatch://OPS/artifact/guide/comment/comment-3",
		"dispatch://ABC-1/spec#b-spec",
		"dispatch://OPS/artifact/guide/ask/ask-2",
		"dispatch://ABC-1/message/message-1",
	}
	for i, want := range wantRefs {
		got := output.Hits[i]
		if got.Ref != want || got.Kind == "" || got.Snippet == "" {
			t.Errorf("hit %d = %+v, want reference %q, kind, and snippet", i, got, want)
		}
	}
	if output.Hits[0].IssueKey != "ABC-1" || output.Hits[0].Title != "Issue" || output.Hits[0].Status != "in_progress" {
		t.Errorf("issue hit = %+v, want issue metadata", output.Hits[0])
	}
}

func TestEachSearchHitsReferenceReadsItsItem(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/search":
			_, _ = w.Write([]byte(`{"results":[
				{"kind":"issue","issue":{"key":"ABC-1","title":"Voice work","status":"in_progress"},"snippet":"issue","href":"/issues/ABC-1"},
				{"kind":"document","issue":{"key":"ABC-1","title":"Voice work","status":"in_progress"},"snippet":"spec","href":"/issues/ABC-1/spec"},
				{"kind":"document","issue":{"key":"ABC-1","title":"Voice work","status":"in_progress"},"snippet":"artifact","href":"/issues/ABC-1/artifacts/design"},
				{"kind":"comment","issue":{"key":"ABC-1","title":"Voice work","status":"in_progress"},"snippet":"document comment","href":"/issues/ABC-1/spec?comment=issue-comment-1"},
				{"kind":"comment","issue":{"key":"ABC-1","title":"Voice work","status":"in_progress"},"snippet":"direct comment","href":"/issues/ABC-1/comments/issue-comment-2"},
				{"kind":"ask","issue":{"key":"ABC-1","title":"Voice work","status":"in_progress"},"snippet":"block ask","href":"/issues/ABC-1/spec?ask=ask-on-block#b-plan"},
				{"kind":"comment","snippet":"project comment one","href":"/projects/OPS/documents/guide?comment=project-comment-1"},
				{"kind":"comment","snippet":"project comment two","href":"/projects/OPS/documents/guide?comment=project-comment-2"},
				{"kind":"ask","snippet":"project ask","href":"/projects/OPS/documents/guide?ask=project-ask"},
				{"kind":"message","issue":{"key":"ABC-1","title":"Voice work","status":"in_progress"},"snippet":"reply","href":"/issues/ABC-1/messages/reply-1"}
			]}`))
		case "/api/v1/issues/ABC-1":
			_, _ = w.Write([]byte(`{"key":"ABC-1","title":"Voice work","status":"in_progress","primary_artifact_id":"spec","artifacts":[{"id":"spec","slug":"spec"}]}`))
		case "/api/v1/issues/ABC-1/artifacts/spec/text":
			_, _ = w.Write([]byte(`{"markdown":"prefix block text suffix","blocks":[{"id":"plan","from":7,"to":17}]}`))
		case "/api/v1/issues/ABC-1/artifacts/design/text":
			_, _ = w.Write([]byte(`{"markdown":"design text"}`))
		case "/api/v1/projects/OPS/artifacts/guide/text":
			_, _ = w.Write([]byte(`{"markdown":"guide text"}`))
		case "/api/v1/comments/issue-comment-1":
			_, _ = w.Write([]byte(`{"comment":{"body":"issue document comment"}}`))
		case "/api/v1/comments/issue-comment-2":
			_, _ = w.Write([]byte(`{"comment":{"body":"issue direct comment"}}`))
		case "/api/v1/comments/project-comment-1":
			_, _ = w.Write([]byte(`{"comment":{"body":"project comment one"}}`))
		case "/api/v1/comments/project-comment-2":
			_, _ = w.Write([]byte(`{"comment":{"body":"project comment two"}}`))
		case "/api/v1/asks/project-ask":
			_, _ = w.Write([]byte(`{"ask":{"question":"project ask"}}`))
		case "/api/v1/messages/reply-1":
			_, _ = w.Write([]byte(`{"message":{"id":"message-1","body":"message root"},"replies":[{"id":"reply-1","body":"message reply"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	client, err := dispatch.NewClient(server.URL, "test-token", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	set := New(&Config{Records: client})
	search := runReadTool(t, set, "dispatch_search", "meeting", map[string]string{"query": "voice"})
	if search.Status != StatusOK {
		t.Fatalf("dispatch_search status = %q, output = %q", search.Status, search.Output)
	}
	output := decodeToolOutput[struct {
		Hits []struct{ Ref string } `json:"hits"`
	}](t, search)
	want := map[string]string{
		"dispatch://ABC-1":                                        "",
		"dispatch://ABC-1/spec":                                   "prefix block text suffix",
		"dispatch://ABC-1/artifact/design":                        "design text",
		"dispatch://ABC-1/comment/issue-comment-1":                "issue document comment",
		"dispatch://ABC-1/comment/issue-comment-2":                "issue direct comment",
		"dispatch://ABC-1/spec#b-plan":                            "block text",
		"dispatch://OPS/artifact/guide/comment/project-comment-1": "project comment one",
		"dispatch://OPS/artifact/guide/comment/project-comment-2": "project comment two",
		"dispatch://OPS/artifact/guide/ask/project-ask":           "project ask",
		"dispatch://ABC-1/message/reply-1":                        "message reply",
	}
	if len(output.Hits) != len(want) {
		t.Fatalf("dispatch_search returned %d hits, want %d", len(output.Hits), len(want))
	}
	for _, hit := range output.Hits {
		wantText, ok := want[hit.Ref]
		if !ok {
			t.Errorf("unexpected search reference %q", hit.Ref)
			continue
		}
		read := runReadTool(t, set, "dispatch_read", "meeting", map[string]string{"ref": hit.Ref})
		if read.Status != StatusOK {
			t.Errorf("dispatch_read(%q) status = %q, output = %q", hit.Ref, read.Status, read.Output)
			continue
		}
		item := decodeToolOutput[dispatch.Item](t, read)
		if item.Ref != hit.Ref || item.Text != wantText {
			t.Errorf("dispatch_read(%q) = %+v, want text %q", hit.Ref, item, wantText)
		}
	}
}

func TestAnUnreachableDispatchIsStatusUnreachable(t *testing.T) {
	set := New(&Config{Records: fakeRecords{search: func(context.Context, string, int) ([]dispatch.SearchHit, error) {
		return nil, dispatch.ErrUnreachable
	}}})
	result := runReadTool(t, set, "dispatch_search", "meeting", map[string]string{"query": "voice"})
	if result.Status != StatusUnreachable {
		t.Fatalf("dispatch_search unreachable status = %q, want %q", result.Status, StatusUnreachable)
	}
}

func TestARefusedDispatchReadIsStatusRefused(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	client, err := dispatch.NewClient(server.URL, "test-token", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	result := runReadTool(t, New(&Config{Records: client}), "dispatch_read", "meeting", map[string]string{"ref": "https://dispatch.example/issues/ABC-1"})
	if result.Status != StatusRefused {
		t.Fatalf("dispatch_read invalid reference status = %q, want %q", result.Status, StatusRefused)
	}
}

func TestTranscriptReadsThisSessionWithSpeakers(t *testing.T) {
	now := time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)
	store := &fakeStore{segments: []transcribe.Segment{
		{Speaker: 2, Text: "the new recorder is ready", Timestamp: now.Add(-9 * time.Minute)},
		{Speaker: -1, Text: "please deploy it", Timestamp: now.Add(-time.Minute)},
	}}
	set := New(&Config{Store: store, Clock: func() time.Time { return now }})
	result := runReadTool(t, set, "transcript", "this-session", map[string]string{})
	if result.Status != StatusOK {
		t.Fatalf("transcript status = %q, output = %q", result.Status, result.Output)
	}
	output := decodeToolOutput[struct {
		Text string `json:"text"`
	}](t, result)
	if store.segmentsSessionID != "this-session" || !store.segmentsFrom.Equal(now.Add(-10*time.Minute)) || !store.segmentsTo.Equal(now) {
		t.Errorf("transcript session/range = %q, %v to %v, want this-session and last ten minutes", store.segmentsSessionID, store.segmentsFrom, store.segmentsTo)
	}
	if !strings.Contains(output.Text, "Speaker 2: the new recorder is ready") || !strings.Contains(output.Text, "Unknown speaker: please deploy it") {
		t.Errorf("transcript text = %q, want speaker-labelled lines", output.Text)
	}
}

func TestTranscriptKeepsTheLastTenMinutesAcrossASocketRotation(t *testing.T) {
	now := time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)
	store := &fakeStore{segments: []transcribe.Segment{{Speaker: 3, Text: "the replacement socket continued", StartTime: 1, Timestamp: now.Add(-9 * time.Minute)}}}
	set := New(&Config{Store: store, Clock: func() time.Time { return now }})
	result := runReadTool(t, set, "transcript", "meeting", map[string]string{})
	if result.Status != StatusOK {
		t.Fatalf("transcript status = %q, output = %q", result.Status, result.Output)
	}
	if store.segmentsSessionID != "meeting" || !store.segmentsFrom.Equal(now.Add(-10*time.Minute)) || !strings.Contains(result.Output, "replacement socket continued") {
		t.Fatalf("transcript after rotation = session %q, range %v to %v, output %q", store.segmentsSessionID, store.segmentsFrom, store.segmentsTo, result.Output)
	}
}

func TestTranscriptWithOlderToDefaultsToThePrecedingTenMinutes(t *testing.T) {
	now := time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)
	to := now.Add(-30 * time.Minute)
	store := &fakeStore{}
	set := New(&Config{Store: store, Clock: func() time.Time { return now }})
	result := runReadTool(t, set, "transcript", "meeting", map[string]string{"to": to.Format(time.RFC3339)})
	if result.Status != StatusOK {
		t.Fatalf("transcript status = %q, output = %q", result.Status, result.Output)
	}
	if store.segmentsSessionID != "meeting" || !store.segmentsTo.Equal(to) || !store.segmentsFrom.Equal(to.Add(-10*time.Minute)) {
		t.Errorf("transcript session/range = %q, %v to %v, want meeting and %v to %v", store.segmentsSessionID, store.segmentsFrom, store.segmentsTo, to.Add(-10*time.Minute), to)
	}
}

func TestPastMeetingsCallsTheStore(t *testing.T) {
	started := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	store := &fakeStore{meetings: []storage.PastMeeting{{ID: "past", Title: "Voice planning", Summary: "We chose the recorder.", StartedAt: started}}}
	set := New(&Config{Store: store})
	result := runReadTool(t, set, "past_meetings", "meeting", map[string]string{"query": "recorder"})
	if result.Status != StatusOK {
		t.Fatalf("past_meetings status = %q, output = %q", result.Status, result.Output)
	}
	if store.meetingQuery != "recorder" || store.meetingLimit <= 0 {
		t.Errorf("PastMeetings(%q, %d), want recorder and a positive bound", store.meetingQuery, store.meetingLimit)
	}
	output := decodeToolOutput[struct {
		Meetings []storage.PastMeeting `json:"meetings"`
	}](t, result)
	if !slices.EqualFunc(output.Meetings, store.meetings, func(a, b storage.PastMeeting) bool {
		return a.ID == b.ID && a.Title == b.Title && a.Summary == b.Summary && a.StartedAt.Equal(b.StartedAt)
	}) {
		t.Errorf("past_meetings = %+v, want %+v", output.Meetings, store.meetings)
	}
}

func TestWisprStateGivesStateLightHeldAndHelp(t *testing.T) {
	replyTo := int64(2)
	store := &fakeStore{voiceItems: []storage.VoiceItem{
		{Kind: "said", Text: "The recording is ready.", Held: true, Status: storage.VoiceDeliveryHeld},
		{ID: 1, Kind: "message", Name: "ask_agent", Text: "Ask the release agent.", Target: "INFRA-1", EventID: "message-1", Status: "ok"},
		{ID: 2, Kind: "message", Name: "ask_agent", Text: "Already answered.", Status: "ok"},
		{Kind: "reply", ReplyTo: &replyTo},
	}}
	set := New(&Config{Store: store, State: fakeState{value: WisprState{Capture: "recording", Light: "red", Engine: "gptlive"}}})
	result := runReadTool(t, set, "wispr_state", "meeting", map[string]string{})
	if result.Status != StatusOK {
		t.Fatalf("wispr_state status = %q, output = %q", result.Status, result.Output)
	}
	if store.voiceItemsSessionID != "meeting" {
		t.Fatalf("wispr_state read VoiceItems for %q, want meeting", store.voiceItemsSessionID)
	}
	output := decodeToolOutput[struct {
		Capture      string   `json:"capture"`
		Light        string   `json:"light"`
		Engine       string   `json:"engine"`
		HeldResults  []string `json:"held_results"`
		ReplyPending []struct {
			Text    string `json:"text"`
			Target  string `json:"target"`
			EventID string `json:"event_id"`
		} `json:"reply_pending"`
		Help string `json:"help"`
	}](t, result)
	if output.Capture != "recording" || output.Light != "red" || output.Engine != "gptlive" {
		t.Errorf("state = %+v, want capture, light, and engine", output)
	}
	if !slices.Equal(output.HeldResults, []string{"The recording is ready."}) {
		t.Errorf("held results = %q, want the held result text", output.HeldResults)
	}
	if len(output.ReplyPending) != 1 || output.ReplyPending[0].Text != "Ask the release agent." || output.ReplyPending[0].Target != "INFRA-1" || output.ReplyPending[0].EventID != "message-1" {
		t.Errorf("reply pending = %+v, want the pending message", output.ReplyPending)
	}
	if !strings.HasPrefix(output.Help, "## Meeting voice\n") || !strings.Contains(output.Help, "Wispr, go ahead") || strings.Contains(output.Help, "## Deployment") {
		t.Errorf("help is not the embedded README Meeting voice section")
	}
}

func TestWisprStateSaysWhenItCannotReadTheRecord(t *testing.T) {
	set := New(&Config{Store: &fakeStore{voiceItemsErr: errors.New("database unavailable")}, State: fakeState{}})
	result := runReadTool(t, set, "wispr_state", "meeting", map[string]string{})
	if result.Status != StatusError {
		t.Fatalf("wispr_state with a failed VoiceItems read = %q, want %q", result.Status, StatusError)
	}
}

var _ Records = fakeRecords{}
var _ Store = (*fakeStore)(nil)
var _ StateReader = fakeState{}
