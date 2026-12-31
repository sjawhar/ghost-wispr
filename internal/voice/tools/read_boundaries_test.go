package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

func TestDispatchReadPreservesAnAnsweredAsksDecision(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/asks/approval" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ask":{"id":"approval","question":"Ship the release?","kind":"approval","options":[{"id":"approve","label":"Approve"},{"id":"reject","label":"Request changes"}],"state":"answered","answer":{"user":"reviewer@example.test","selected":["Approve"],"text":"Ship after the repair.","at":"2026-12-02T06:53:41Z"}}}`))
	}))
	t.Cleanup(server.Close)
	client, err := dispatch.NewClient(server.URL, "test-token", "", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	set := New(&Config{Records: client})
	for _, ref := range []string{"dispatch://ABC-1/ask/approval", "dispatch://OPS/artifact/guide/ask/approval"} {
		result := runReadTool(t, set, "dispatch_read", "meeting", map[string]string{"ref": ref})
		if result.Status != StatusOK {
			t.Fatalf("dispatch_read = %+v", result)
		}
		item := decodeToolOutput[dispatch.Item](t, result)
		if item.Status != "answered" {
			t.Errorf("ask status = %q, want answered", item.Status)
		}
		_, encodedAnswer, found := strings.Cut(item.Text, "\nAnswer: ")
		var answer struct {
			Selected []string `json:"selected"`
			Text     string   `json:"text"`
		}
		if !found || json.Unmarshal([]byte(encodedAnswer), &answer) != nil || len(answer.Selected) != 1 || answer.Selected[0] != "Approve" || answer.Text != "Ship after the repair." {
			t.Errorf("ask lost its selected answer: %q", item.Text)
		}
		for _, want := range []string{"Ship the release?", "Approve", "Request changes", "Ship after the repair.", "reviewer@example.test", "2026-12-02T06:53:41Z"} {
			if !strings.Contains(item.Text, want) {
				t.Errorf("ask text %q omits %q", item.Text, want)
			}
		}
	}
}

func TestTranscriptTruncationKeepsNewestTextAndSpeaker(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		segments               []transcribe.Segment
		wantPrefix, wantSuffix string
		truncated              bool
	}{
		{"short control", []transcribe.Segment{{Speaker: 2, Text: "short answer"}}, "Speaker 2: short answer", "short answer", false},
		{"exact bound", []transcribe.Segment{{Speaker: 2, Text: strings.Repeat("x", 7978)}}, "Speaker 2: ", strings.Repeat("x", 100), false},
		{"one byte over", []transcribe.Segment{{Speaker: 2, Text: "OLDEST" + strings.Repeat("x", 7967) + "NEWEST"}}, "Speaker 2: … ", "NEWEST", true},
		{"many segments", []transcribe.Segment{{Speaker: 1, Text: strings.Repeat("old", 2700)}, {Speaker: 3, Text: "newest complete answer"}}, "Speaker 3: newest complete answer", "newest complete answer", true},
		{"oversized newest", []transcribe.Segment{{Speaker: 1, Text: "older segment"}, {Speaker: 7, Text: "OLDEST" + strings.Repeat("界\"\\\n", 3000) + "NEWEST界"}}, "Speaker 7: … ", "NEWEST界", true},
		{"unknown speaker", []transcribe.Segment{{Speaker: -1, Text: "OLDEST" + strings.Repeat("x", 9000) + "NEWEST"}}, "Unknown speaker: … ", "NEWEST", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := runReadTool(t, New(&Config{Store: &fakeStore{segments: tc.segments}}), "transcript", "meeting", map[string]string{})
			if result.Status != StatusOK || len(result.Output) > 8000 || !utf8.ValidString(result.Output) || !json.Valid([]byte(result.Output)) {
				t.Fatalf("invalid transcript result: status=%s bytes=%d", result.Status, len(result.Output))
			}
			output := decodeToolOutput[struct {
				Text      string `json:"text"`
				Truncated bool   `json:"truncated"`
			}](t, result)
			if output.Truncated != tc.truncated || !strings.HasPrefix(output.Text, tc.wantPrefix) || !strings.HasSuffix(output.Text, tc.wantSuffix) {
				t.Fatalf("truncated=%t, prefix/suffix mismatch: %.80q ... %.30q", output.Truncated, output.Text, output.Text[max(0, len(output.Text)-30):])
			}
			if tc.truncated && strings.Contains(output.Text, "OLDEST") {
				t.Fatal("truncation retained the oldest words")
			}
		})
	}
}

type transcriptSQLiteStore struct {
	fakeStore
	db *storage.SQLiteStore
}

func (s *transcriptSQLiteStore) SegmentsBetween(id string, from, to time.Time) ([]transcribe.Segment, error) {
	return s.db.SegmentsBetween(id, from, to)
}

func TestTranscriptRealStoreIsolatesSessionAndInclusiveWindow(t *testing.T) {
	store, err := storage.NewSQLiteStore(t.TempDir() + "/record.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)
	for _, id := range []string{"wanted", "other"} {
		if err := store.CreateSession(id, now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	for i, row := range []struct {
		session, text string
		ago           time.Duration
	}{
		{"wanted", "after upper bound", -time.Second},
		{"other", "other session", 5 * time.Minute},
		{"wanted", "at upper bound", 0},
		{"wanted", "before lower bound", 10*time.Minute + time.Second},
		{"wanted", "middle", 5 * time.Minute},
		{"wanted", "at lower bound", 10 * time.Minute},
	} {
		if err := store.AppendSegment(row.session, transcribe.Segment{Speaker: 2, Text: row.text, StartTime: float64(i), EndTime: float64(i) + 0.5, Timestamp: now.Add(-row.ago)}); err != nil {
			t.Fatal(err)
		}
	}
	set := New(&Config{Store: &transcriptSQLiteStore{db: store}, Clock: func() time.Time { return now }})
	result := runReadTool(t, set, "transcript", "wanted", map[string]string{})
	if result.Status != StatusOK {
		t.Fatalf("transcript = %+v", result)
	}
	output := decodeToolOutput[struct {
		Text string `json:"text"`
	}](t, result)
	const want = "Speaker 2: at lower bound\nSpeaker 2: middle\nSpeaker 2: at upper bound"
	if output.Text != want {
		t.Fatalf("transcript = %q, want %q", output.Text, want)
	}
}

func TestCancelStopsOnlyItsRunningRead(t *testing.T) {
	started := make(chan string, 2)
	release := make(chan struct{})
	defer close(release)
	set := New(&Config{Records: fakeRecords{read: func(ctx context.Context, ref string) (dispatch.Item, error) {
		started <- ref
		select {
		case <-ctx.Done():
			return dispatch.Item{}, ctx.Err()
		case <-release:
			return dispatch.Item{Text: ref}, nil
		}
	}}})
	first, second := make(chan Result, 1), make(chan Result, 1)
	parent, cancelParent := context.WithCancel(context.Background())
	defer cancelParent()
	go func() {
		first <- set.Run(context.Background(), Call{ID: "first", Name: "dispatch_read", Args: json.RawMessage(`{"ref":"first"}`)})
	}()
	go func() {
		second <- set.Run(parent, Call{ID: "second", Name: "dispatch_read", Args: json.RawMessage(`{"ref":"second"}`)})
	}()
	for range 2 {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("read did not start")
		}
	}
	set.Cancel("first")
	select {
	case result := <-first:
		if result.Status != StatusCancelled {
			t.Errorf("cancelled read status = %s, want cancelled", result.Status)
		}
	case <-time.After(time.Second):
		t.Fatal("Cancel did not stop its read")
	}
	select {
	case result := <-second:
		t.Fatalf("Cancel stopped another call: %+v", result)
	default:
	}
	cancelParent()
	select {
	case result := <-second:
		if result.Status != StatusCancelled {
			t.Errorf("parent-cancelled read status = %s, want cancelled", result.Status)
		}
	case <-time.After(time.Second):
		t.Fatal("parent cancellation did not stop its read")
	}
	// A cancelled invocation must not enter the reader even if the name is valid.
	result := set.Run(parent, Call{ID: "never", Name: "dispatch_read", Args: json.RawMessage(`{"ref":"never"}`)})
	if result.Status != StatusCancelled {
		t.Errorf("pre-cancelled Run = %+v", result)
	}
	select {
	case ref := <-started:
		t.Fatalf("pre-cancelled Run invoked reader for %q", ref)
	default:
	}
}
