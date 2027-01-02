package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/embedding"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// secondCallHeldEmbedder holds its second call until release closes: an
// index has stored its first chunk and embeds its second.
type secondCallHeldEmbedder struct {
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (e *secondCallHeldEmbedder) Embed(_ context.Context, texts []string, _ embedding.TaskType) ([][]float32, error) {
	if e.calls.Add(1) == 2 {
		close(e.entered)
		<-e.release
	}
	vectors := make([][]float32, len(texts))
	for i := range vectors {
		vectors[i] = []float32{1}
	}
	return vectors, nil
}

// TestAResummarizeOfUnchangedTextLetsTheRunningIndexFinish fails if a
// Resummarize stops the search index that runs over the session's text when
// the text has not changed. A Resummarize starts a new summary attempt and
// reads the text as it is, and it indexes nothing, so an index it stopped
// would leave the session part indexed until the next backfill. The
// session's text is three chunks. The index stores the first, and its call
// for the second waits while a Resummarize runs to its end. Then the index
// goes on, and must store every chunk.
func TestAResummarizeOfUnchangedTextLetsTheRunningIndexFinish(t *testing.T) {
	runParallel(t)
	const (
		id         = "session"
		chunkWords = 4
		text       = "alpha bravo charlie delta echo foxtrot golf hotel"
		wait       = 30 * time.Second
	)
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "resummarize-index.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	started := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	if err := store.CreateSession(id, started); err != nil {
		t.Fatal(err)
	}
	words := strings.Fields(text)
	for i, word := range words {
		at := started.Add(time.Duration(i) * time.Second)
		if err := store.AppendSegment(id, transcribe.Segment{Text: word, StartTime: float64(i), EndTime: float64(i + 1), Timestamp: at}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.EndSession(id, started.Add(time.Duration(len(words))*time.Second), "recording.mp3", ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Canonicalize(id); err != nil {
		t.Fatal(err)
	}
	transcript, _, generation, err := store.GetCanonicalTranscriptWithGeneration(id)
	if err != nil {
		t.Fatal(err)
	}

	embedder := &secondCallHeldEmbedder{entered: make(chan struct{}), release: make(chan struct{})}
	indexer := embedding.NewIndexer(embedder, store, chunkWords)
	indexed := make(chan error, 1)
	go func() { indexed <- indexer.IndexSessionAtGeneration(context.Background(), id, transcript, generation) }()
	select {
	case <-embedder.entered:
	case err := <-indexed:
		t.Fatalf("the index ended before it embedded its second chunk: %v", err)
	case <-time.After(wait):
		t.Fatalf("waited %s for the index to embed its second chunk", wait)
	}

	if err := resummarize(context.Background(), store, &racingSummarizer{}, &recordingBroadcaster{}, func(string) {}, id, ""); err != nil {
		t.Fatalf("resummarize: %v", err)
	}
	sess, err := store.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if sess.SummaryStatus != storage.SummaryCompleted || !strings.HasPrefix(sess.Title, "About ") {
		t.Fatalf("the Resummarize left summary status %q, title %q; want its summary stored", sess.SummaryStatus, sess.Title)
	}

	close(embedder.release)
	select {
	case err := <-indexed:
		if err != nil {
			t.Fatalf("the index after a Resummarize of the same text: %v; want every chunk stored", err)
		}
	case <-time.After(wait):
		t.Fatalf("waited %s for the index to end", wait)
	}
	want := map[int]string{}
	for i, chunk := range embedding.SplitIntoChunks(text, chunkWords) {
		sum := sha256.Sum256([]byte(chunk))
		want[i] = hex.EncodeToString(sum[:])
	}
	embeddings, err := store.GetEmbeddings(id)
	if err != nil {
		t.Fatal(err)
	}
	got := map[int]string{}
	for _, e := range embeddings {
		got[e.ChunkIndex] = e.TextHash
	}
	if len(embeddings) != len(want) || !maps.Equal(got, want) {
		t.Fatalf("the session has %d chunks %v; want each chunk of its text, %v", len(embeddings), got, want)
	}
}
