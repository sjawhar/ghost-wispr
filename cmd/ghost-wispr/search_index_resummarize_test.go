package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/embedding"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/storage/storagetest"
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

// firstReadHeldStore is the store of an index that
// TestAResummarizeThatRewritesTheTextUnderAnIndexLeavesTheTextIndexed runs.
// Once armed, it holds the next read of a session's stored chunks
// (GetEmbeddings), the first read of an index run, until release closes:
// that run has read its text and written nothing yet.
type firstReadHeldStore struct {
	*storage.SQLiteStore
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (s *firstReadHeldStore) GetEmbeddings(sessionID string) ([]storage.StoredEmbedding, error) {
	if s.armed.CompareAndSwap(true, false) {
		close(s.entered)
		<-s.release
	}
	return s.SQLiteStore.GetEmbeddings(sessionID)
}

// TestAResummarizeThatRewritesTheTextUnderAnIndexLeavesTheTextIndexed fails
// if a session ends with no chunks of its text as it now is after a
// Resummarize rewrote the text while an index of it ran. A Resummarize reads
// the text again (storage's CanonicalizeForSummaryAt), which can write it at
// the same transcript generation, and it indexes nothing. The session is
// refined, as a refinement's commit refines it (RefineSession): the
// publication, then the summary the publication started, whose index of the
// refined text waits before its first read of the stored chunks. A person's
// Retry then claims the refinement (storagetest.ClaimRefinement), so the
// refinement runs, and the session's text is the refined segments' again,
// one line each, once a summary reads it. A Resummarize reads it so. Then
// the index goes on.
func TestAResummarizeThatRewritesTheTextUnderAnIndexLeavesTheTextIndexed(t *testing.T) {
	runParallel(t)
	const (
		id         = "session"
		chunkWords = 4
		live       = "alpha bravo charlie delta echo foxtrot golf hotel"
		wait       = 30 * time.Second
	)
	refined := strings.Fields("india juliet kilo. lima mike november.")
	dir := t.TempDir()
	store, err := storage.NewSQLiteStore(filepath.Join(dir, "rewrite-index.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	recording := filepath.Join(dir, "recording.mp3")
	if err := os.WriteFile(recording, []byte("the recording"), 0o600); err != nil {
		t.Fatal(err)
	}
	started := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	if err := store.CreateSession(id, started); err != nil {
		t.Fatal(err)
	}
	words := strings.Fields(live)
	for i, word := range words {
		at := started.Add(time.Duration(i) * time.Second)
		if err := store.AppendSegment(id, transcribe.Segment{Text: word, StartTime: float64(i), EndTime: float64(i + 1), Timestamp: at}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.EndSession(id, started.Add(time.Duration(len(words))*time.Second), recording, ""); err != nil {
		t.Fatal(err)
	}

	held := &firstReadHeldStore{SQLiteStore: store, entered: make(chan struct{}), release: make(chan struct{})}
	manager := session.NewManager(store, nil, &racingSummarizer{}, nil, session.NewDetector(time.Hour), 0)
	manager.SetIndexer(embedding.NewIndexer(&countedEmbeddings{}, held, chunkWords))
	manager.SetBatchTranscriber(batchFunc(func(context.Context, string) (transcribe.BatchResult, error) {
		result := transcribe.BatchResult{Transcript: strings.Join(refined, " "), Model: "nova-3"}
		for i, word := range refined {
			result.Words = append(result.Words, transcribe.TimestampedWord{Text: word, Start: float64(i), End: float64(i) + 0.5})
		}
		return result, nil
	}))
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })

	held.armed.Store(true)
	if err := manager.RefineSession(context.Background(), id, recording, started); err != nil {
		t.Fatalf("refine the session: %v", err)
	}
	select {
	case <-held.entered:
	case <-time.After(wait):
		t.Fatalf("waited %s for the index of the refined text to read the stored chunks", wait)
	}
	indexed, _, generation, err := store.GetCanonicalTranscriptWithGeneration(id)
	if err != nil {
		t.Fatal(err)
	}

	storagetest.ClaimRefinement(t, store, id)
	if err := resummarize(context.Background(), store, &racingSummarizer{}, &recordingBroadcaster{}, func(string) {}, id, ""); err != nil {
		t.Fatalf("resummarize: %v", err)
	}
	now, _, nowGeneration, err := store.GetCanonicalTranscriptWithGeneration(id)
	if err != nil {
		t.Fatal(err)
	}
	if now == indexed || nowGeneration != generation {
		t.Fatalf("UNKNOWN: after the Resummarize the session has text %q at transcript generation %d, and had %q at %d; the test needs the text rewritten at the same generation", now, nowGeneration, indexed, generation)
	}

	close(held.release)
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if err := manager.StopBackground(ctx); err != nil {
		t.Fatalf("stop the manager's background work, the index among it: %v", err)
	}
	want := map[int]string{}
	for i, chunk := range embedding.SplitIntoChunks(now, chunkWords) {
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
		t.Fatalf("after the index ended, the session has %d chunks %v; want the chunks of its text as it now is, %q: %v", len(embeddings), got, now, want)
	}
}
