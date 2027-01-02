package embedding

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// rereadChunkWords is the chunk size, in words, of the index these tests
// run: small, so that a short text is several chunks.
const rereadChunkWords = 4

// rereadBound bounds each wait of these tests for an index run, which ends
// at once when it stops as it should.
const rereadBound = 10 * time.Second

// rereadStore stores session "s" whose canonical transcript is text, and
// returns the store and the session's transcript generation.
func rereadStore(t *testing.T, text string) (*storage.SQLiteStore, int) {
	t.Helper()
	store := newTestStore(t)
	if err := store.CreateSession("s", time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE sessions SET canonical_transcript = ? WHERE id = 's'`, text); err != nil {
		t.Fatal(err)
	}
	_, _, generation, err := store.GetCanonicalTranscriptWithGeneration("s")
	if err != nil {
		t.Fatal(err)
	}
	return store, generation
}

// rereadChunksOf is what an index of text stores: each chunk's index and the
// hash of its text.
func rereadChunksOf(text string) map[int]string {
	chunks := map[int]string{}
	for i, chunk := range SplitIntoChunks(text, rereadChunkWords) {
		chunks[i] = textHash(chunk)
	}
	return chunks
}

// rereadStoredChunks is what session s has stored: each chunk's index and the
// hash of its text.
func rereadStoredChunks(t *testing.T, store *storage.SQLiteStore) map[int]string {
	t.Helper()
	embeddings, err := store.GetEmbeddings("s")
	if err != nil {
		t.Fatal(err)
	}
	chunks := make(map[int]string, len(embeddings))
	for _, e := range embeddings {
		chunks[e.ChunkIndex] = e.TextHash
	}
	return chunks
}

// awaitIndex waits up to rereadBound for the index run what names to return
// on done, and fails the test if it has not.
func awaitIndex(t *testing.T, done <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(rereadBound):
		t.Fatalf("the index %s has not returned %s after it started", what, rereadBound)
		return nil
	}
}

// refusingWrites is a store that refuses every chunk write (sql.ErrNoRows,
// as the store answers a write of text the session no longer has), while the
// session still has the text.
type refusingWrites struct{ *storage.SQLiteStore }

func (refusingWrites) StoreEmbeddingAtText(string, int, []float32, string, string, storage.IndexedText) error {
	return sql.ErrNoRows
}

// TestAnIndexWhoseWritesAreRefusedWhileItsTextIsUnchangedEnds fails if an
// index run, each of whose chunk writes is refused while the session still
// has the run's text at its generation, does not end with sql.ErrNoRows: the
// text read again after a refusal is the text refused, so there is no change
// to follow, and the run stops. A run that indexed that text again after each
// refusal would never end: the test then fails after rereadBound instead of
// hanging.
func TestAnIndexWhoseWritesAreRefusedWhileItsTextIsUnchangedEnds(t *testing.T) {
	const text = "alpha bravo charlie delta echo"
	store, generation := rereadStore(t, text)
	indexer := NewIndexer(&gateClient{}, refusingWrites{store}, rereadChunkWords)
	done := make(chan error, 1)
	go func() { done <- indexer.IndexSessionAtGeneration(context.Background(), "s", text, generation) }()
	if err := awaitIndex(t, done, "of a text whose writes are all refused"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("the index of a text whose writes are all refused returned %v; want sql.ErrNoRows", err)
	}
}

// countingReads counts the reads of a session's stored chunks
// (GetEmbeddings): one at the start of each pass of an index run over a
// text.
type countingReads struct {
	*storage.SQLiteStore
	reads atomic.Int32
}

func (s *countingReads) GetEmbeddings(sessionID string) ([]storage.StoredEmbedding, error) {
	s.reads.Add(1)
	return s.SQLiteStore.GetEmbeddings(sessionID)
}

// firstCallHeldClient counts its calls and holds the first until release
// closes.
type firstCallHeldClient struct {
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (c *firstCallHeldClient) Embed(_ context.Context, texts []string, _ TaskType) ([][]float32, error) {
	if c.calls.Add(1) == 1 {
		close(c.entered)
		<-c.release
	}
	vectors := make([][]float32, len(texts))
	for i := range vectors {
		vectors[i] = []float32{1}
	}
	return vectors, nil
}

// TestAnIndexStopsOnceTheGenerationMoved fails if an index run whose text
// the session lost to a moved transcript generation with a new text (a
// segment deletion, a merge) stores a chunk of either text, or goes on to
// index the new text: a moved generation stops the run. The run is held in
// its first embedding call while the generation moves and the text changes;
// then it goes on. Its one write is refused, and it must not start another
// pass: no second read of the stored chunks, and no embedding call past the
// first.
func TestAnIndexStopsOnceTheGenerationMoved(t *testing.T) {
	const (
		older = "alpha bravo charlie delta echo"
		newer = "foxtrot golf hotel india juliet"
	)
	store, generation := rereadStore(t, older)
	reads := &countingReads{SQLiteStore: store}
	client := &firstCallHeldClient{entered: make(chan struct{}), release: make(chan struct{})}
	indexer := NewIndexer(client, reads, rereadChunkWords)
	done := make(chan error, 1)
	go func() { done <- indexer.IndexSessionAtGeneration(context.Background(), "s", older, generation) }()
	select {
	case <-client.entered:
	case err := <-done:
		t.Fatalf("the index returned %v before its first embedding call", err)
	case <-time.After(rereadBound):
		t.Fatalf("waited %s for the index's first embedding call", rereadBound)
	}
	if _, err := store.DB().Exec("UPDATE sessions SET deletion_generation = deletion_generation + 1, canonical_transcript = ? WHERE id = ?", newer, "s"); err != nil {
		t.Fatal(err)
	}
	close(client.release)

	err := awaitIndex(t, done, "once the generation moved")
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("the index once the generation moved returned %v; want sql.ErrNoRows", err)
	}
	if got := rereadStoredChunks(t, store); len(got) != 0 {
		t.Fatalf("the session has chunks %v; want none (the older text's are %v, the newer's %v)", got, rereadChunksOf(older), rereadChunksOf(newer))
	}
	if calls, passes := client.calls.Load(), reads.reads.Load(); calls != 1 || passes != 1 {
		t.Fatalf("the run made %d embedding calls and %d passes; want 1 and 1: once the generation moved it indexes neither text again", calls, passes)
	}
}

// indexStoredText indexes text, session s's text at generation, and fails
// the test unless every chunk of it is then stored.
func indexStoredText(t *testing.T, store *storage.SQLiteStore, indexer *Indexer, text string, generation int) {
	t.Helper()
	if err := indexer.IndexSessionAtGeneration(context.Background(), "s", text, generation); err != nil {
		t.Fatalf("index %q: %v", text, err)
	}
	if got := rereadStoredChunks(t, store); !maps.Equal(got, rereadChunksOf(text)) {
		t.Fatalf("UNKNOWN: after its index the session has chunks %v; the test needs every chunk of %q, %v", got, text, rereadChunksOf(text))
	}
}

// TestAnIndexOfStoredTextFollowsTheTextThatReplacedIt fails if an index run
// of a text whose every chunk is stored leaves those chunks once the
// session's text changed at the same generation. The run has nothing to
// embed or write, so the one write the store can refuse is its removal of
// the chunks past its text's end: that refusal must make it read the text
// again and index the new one, as a refused chunk write does.
func TestAnIndexOfStoredTextFollowsTheTextThatReplacedIt(t *testing.T) {
	const (
		older = "alpha bravo charlie delta echo"
		newer = "foxtrot golf hotel"
	)
	store, generation := rereadStore(t, older)
	indexer := NewIndexer(&gateClient{}, store, rereadChunkWords)
	indexStoredText(t, store, indexer, older, generation)
	if _, err := store.DB().Exec(`UPDATE sessions SET canonical_transcript = ? WHERE id = 's'`, newer); err != nil {
		t.Fatal(err)
	}

	if err := indexer.IndexSessionAtGeneration(context.Background(), "s", older, generation); err != nil {
		t.Fatalf("the index of the older text once the session has the newer returned %v; want the newer text indexed", err)
	}
	if got := rereadStoredChunks(t, store); !maps.Equal(got, rereadChunksOf(newer)) {
		t.Fatalf("the session has chunks %v; want the newer text's, %v (the older's are %v)", got, rereadChunksOf(newer), rereadChunksOf(older))
	}
}

// TestAnIndexOfATextWithNoWordsRemovesTheSessionsChunks fails if an index
// that ends with the session's text having no words leaves the chunks of
// the text it had: a text with no words has no chunks. The session's text,
// whose every chunk is stored, is emptied at the same generation; then an
// index runs of the empty text, or of the former text, which the store
// refuses, so the run reads the empty text again.
func TestAnIndexOfATextWithNoWordsRemovesTheSessionsChunks(t *testing.T) {
	const older = "alpha bravo charlie delta echo"
	for _, tc := range []struct{ name, indexed string }{
		{"an index of the empty text", ""},
		{"an index of the former text, which reads the empty text again", older},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, generation := rereadStore(t, older)
			indexer := NewIndexer(&gateClient{}, store, rereadChunkWords)
			indexStoredText(t, store, indexer, older, generation)
			if _, err := store.DB().Exec(`UPDATE sessions SET canonical_transcript = '' WHERE id = 's'`); err != nil {
				t.Fatal(err)
			}

			if err := indexer.IndexSessionAtGeneration(context.Background(), "s", tc.indexed, generation); err != nil {
				t.Fatalf("the index returned %v; want nil", err)
			}
			if got := rereadStoredChunks(t, store); len(got) != 0 {
				t.Fatalf("the session, whose text has no words, has chunks %v; want none (the former text's are %v)", got, rereadChunksOf(older))
			}
		})
	}
}

// TestABackfillRemovesTheChunksOfASessionWhoseTextHasNoWords fails if a
// backfill leaves the chunks of a session whose text now has no words: the
// chunks it has stored do not cover that text, which has none. In the
// control the session keeps the text its chunks were cut from, and keeps
// them.
func TestABackfillRemovesTheChunksOfASessionWhoseTextHasNoWords(t *testing.T) {
	const older = "alpha bravo charlie delta echo"
	for _, tc := range []struct {
		name, now string
		want      map[int]string
	}{
		{"control: the session keeps its text", older, rereadChunksOf(older)},
		{"the session's text has no words", "", map[int]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, generation := rereadStore(t, older)
			indexer := NewIndexer(&gateClient{}, store, rereadChunkWords)
			indexStoredText(t, store, indexer, older, generation)
			if _, err := store.DB().Exec(`UPDATE sessions SET canonical_transcript = ? WHERE id = 's'`, tc.now); err != nil {
				t.Fatal(err)
			}

			if err := indexer.BackfillMissing(context.Background()); err != nil {
				t.Fatalf("the backfill returned %v; want nil", err)
			}
			if got := rereadStoredChunks(t, store); !maps.Equal(got, tc.want) {
				t.Fatalf("after the backfill the session, whose text is %q, has chunks %v; want %v", tc.now, got, tc.want)
			}
		})
	}
}
