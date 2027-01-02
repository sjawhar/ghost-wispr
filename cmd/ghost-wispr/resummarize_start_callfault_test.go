//go:build callfault

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/storage/storagetest"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// textsSummarizer answers every summary call, and keeps the text of each.
type textsSummarizer struct {
	mu    sync.Mutex
	texts []string
}

func (s *textsSummarizer) heard(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.texts = append(s.texts, text)
}

func (s *textsSummarizer) list() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.texts...)
}

func (s *textsSummarizer) Summarize(_ context.Context, _, text string) (string, string, string, string, error) {
	s.heard(text)
	return "regenerated title", "regenerated summary of " + text, "general", "{}", nil
}

func (s *textsSummarizer) SummarizeWithPreset(_ context.Context, _, text, _ string) (string, string, string, error) {
	s.heard(text)
	return "regenerated title", "regenerated summary of " + text, "{}", nil
}

func (s *textsSummarizer) SummarizeReported(_ context.Context, _, text string) (string, string, string, string, string, error) {
	s.heard(text)
	return "regenerated title", "regenerated summary of " + text, "general", "{}", "model", nil
}

// TestARegenerateSummarizesTheTextAtItsStart (R5c): a refinement's commit
// lands just before a person's Regenerate starts its summary, in the
// manager's run of that start (resummarizeStartHook, the callfault build's).
// The Regenerate's start takes the summary from the commit's, so the
// Regenerate makes it: of the text at its start, the refined words, as the
// summary of the revision the session shows. A Regenerate that read the
// text before its start would summarize the live words, and store the
// summary of a revision the session no longer shows.
func TestARegenerateSummarizesTheTextAtItsStart(t *testing.T) {
	const id = "20261120090000"
	dir := t.TempDir()
	store := openResumeStore(t, filepath.Join(dir, "regenerate.db"))
	recording := filepath.Join(dir, id+".mp3")
	if err := os.WriteFile(recording, []byte("synthetic fixture; no room audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	if err := store.CreateSession(id, at); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendSegment(id, transcribe.Segment{Text: "the live words", StartTime: 0, EndTime: 1, Timestamp: at}); err != nil {
		t.Fatal(err)
	}
	if err := store.EndSession(id, at.Add(time.Minute), recording, ""); err != nil {
		t.Fatal(err)
	}
	manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	summarizer := &textsSummarizer{}
	start := resummarizeUntilStop(manager, store, fixedSummarizerOf(summarizer), &recordingBroadcaster{}, func(string) {})

	published := 0
	resummarizeStartHook = func(sessionID string) {
		if sessionID != id || published != 0 {
			return
		}
		words := []storage.RefinedWord{
			{RecordingPath: recording, RecordingSHA256: "before", Ordinal: 0, Text: "the", Start: 0, End: 0.3},
			{RecordingPath: recording, RecordingSHA256: "before", Ordinal: 1, Text: "refined", Start: 0.4, End: 0.7},
			{RecordingPath: recording, RecordingSHA256: "before", Ordinal: 2, Text: "words.", Start: 0.8, End: 1},
		}
		revision, _, err := storagetest.PublishRefinement(store, id, storage.RefinedTranscript(words), "nova-3", words, storage.BuildRefinedSegments(words))
		if err != nil {
			t.Errorf("the refinement's commit before the Regenerate's start: %v", err)
			return
		}
		published = revision
	}
	t.Cleanup(func() { resummarizeStartHook = nil })

	summarize, err := start(context.Background(), id, "")
	if err != nil {
		t.Fatalf("the Regenerate's start: %v", err)
	}
	if published == 0 {
		t.Fatal("control: no refinement was committed before the Regenerate's start")
	}
	summarize(context.Background())

	var summary, status string
	var summarized, refined int
	if err := store.DB().QueryRow(`SELECT summary, summary_status, summarized_revision, refined_revision FROM sessions WHERE id = ?`, id).
		Scan(&summary, &status, &summarized, &refined); err != nil {
		t.Fatal(err)
	}
	heard := summarizer.list()
	t.Logf("refined revision %d committed before the start; summarizer heard %q; summary %s %q of revision %d, session revision %d",
		published, heard, status, summary, summarized, refined)
	if len(heard) != 1 || !strings.Contains(heard[0], "refined words") {
		t.Errorf("FAULT: the Regenerate's summarizer heard %q; want the text at its start, the refined words", heard)
	}
	if status != storage.SummaryCompleted || summarized != refined {
		t.Errorf("FAULT: the Regenerate stored a summary %s of revision %d; the session shows revision %d", status, summarized, refined)
	}
}
