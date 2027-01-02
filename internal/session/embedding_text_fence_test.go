package session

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

// fenceChunkWords is the chunk size, in words, of the search index these
// tests run: small, so that a short text is several chunks.
const fenceChunkWords = 4

// The texts a session has in these tests. fenceLongText is three chunks of
// fenceChunkWords words; fenceShortText is one chunk. They share no word, so
// no chunk of one is a chunk of the other.
const (
	fenceLongText  = "alpha bravo charlie delta echo foxtrot golf hotel"
	fenceShortText = "india juliet kilo"
)

// fenceWait bounds each wait of these tests for work that always ends.
const fenceWait = 30 * time.Second

var fenceStarted = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// heldReadStore is the store of the index these tests run. Once armed, it
// holds the next read of a session's stored chunks (GetEmbeddings), which is
// the first read of an index run, until release closes: that run has read
// its text and written nothing yet.
type heldReadStore struct {
	*storage.SQLiteStore
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func newHeldReadStore(store *storage.SQLiteStore) *heldReadStore {
	return &heldReadStore{SQLiteStore: store, entered: make(chan struct{}), release: make(chan struct{})}
}

func (s *heldReadStore) GetEmbeddings(sessionID string) ([]storage.StoredEmbedding, error) {
	if s.armed.CompareAndSwap(true, false) {
		close(s.entered)
		<-s.release
	}
	return s.SQLiteStore.GetEmbeddings(sessionID)
}

// wordCountEmbedder embeds each text as its number of words. Any vector
// does: the tests read the text hash stored with each chunk. Once armed, it
// holds its next call until release closes.
type wordCountEmbedder struct {
	calls   atomic.Int32
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (e *wordCountEmbedder) Embed(_ context.Context, texts []string, _ embedding.TaskType) ([][]float32, error) {
	e.calls.Add(1)
	if e.armed.CompareAndSwap(true, false) {
		close(e.entered)
		<-e.release
	}
	vectors := make([][]float32, len(texts))
	for i, text := range texts {
		vectors[i] = []float32{float32(len(strings.Fields(text)))}
	}
	return vectors, nil
}

// fenceChunksOf is what an index of text stores: each chunk's index and the
// hash of its text.
func fenceChunksOf(text string) map[int]string {
	chunks := map[int]string{}
	for i, chunk := range embedding.SplitIntoChunks(text, fenceChunkWords) {
		sum := sha256.Sum256([]byte(chunk))
		chunks[i] = hex.EncodeToString(sum[:])
	}
	return chunks
}

// fenceStoredChunks is what session id has stored: each chunk's index and
// the hash of its text. A chunk index stored twice fails the test.
func fenceStoredChunks(t *testing.T, store *storage.SQLiteStore, id string) map[int]string {
	t.Helper()
	embeddings, err := store.GetEmbeddings(id)
	if err != nil {
		t.Fatal(err)
	}
	chunks := make(map[int]string, len(embeddings))
	for _, e := range embeddings {
		if _, twice := chunks[e.ChunkIndex]; twice {
			t.Fatalf("chunk %d of session %s is stored twice", e.ChunkIndex, id)
		}
		chunks[e.ChunkIndex] = e.TextHash
	}
	return chunks
}

// waitForFenceChunks waits until session id has stored exactly want.
func waitForFenceChunks(t *testing.T, store *storage.SQLiteStore, id string, want map[int]string) {
	t.Helper()
	deadline := time.Now().Add(fenceWait)
	for {
		got := fenceStoredChunks(t, store, id)
		if maps.Equal(got, want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("session %s has chunks %v; waited for %v", id, got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitForFence(t *testing.T, what string, c <-chan struct{}) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(fenceWait):
		t.Fatalf("waited %s for %s", fenceWait, what)
	}
}

// newFenceSession stores session "s", ended, recorded to recording.mp3, with
// one live segment for each word of text.
func newFenceSession(t *testing.T, text string) *storage.SQLiteStore {
	t.Helper()
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "fence.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.CreateSession("s", fenceStarted); err != nil {
		t.Fatal(err)
	}
	words := strings.Fields(text)
	for i, word := range words {
		at := fenceStarted.Add(time.Duration(i) * time.Second)
		if err := store.AppendSegment("s", transcribe.Segment{Text: word, StartTime: float64(i), EndTime: float64(i + 1), Timestamp: at}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.EndSession("s", fenceStarted.Add(time.Duration(len(words))*time.Second), "recording.mp3", ""); err != nil {
		t.Fatal(err)
	}
	return store
}

// publishFenceRefinement publishes a refinement of session id whose words
// are text, as a refinement that keeps its words does
// (PublishRefinementAtGeneration): the session's text changes, and its
// transcript generation does not.
func publishFenceRefinement(t *testing.T, store *storage.SQLiteStore, id, text string) {
	t.Helper()
	fields := strings.Fields(text)
	words := make([]storage.RefinedWord, 0, len(fields))
	for i, word := range fields {
		words = append(words, storage.RefinedWord{RecordingPath: "recording.mp3", RecordingSHA256: "sha", Ordinal: i, Text: word, Start: float64(i), End: float64(i + 1)})
	}
	segments := []storage.RefinedSegment{{RecordingPath: "recording.mp3", RecordingSHA256: "sha", FirstWordOrdinal: 0, LastWordOrdinal: len(words) - 1, Text: text, Start: 0, End: float64(len(words))}}
	generation, err := store.DeletionGeneration(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PublishRefinementAtGeneration(id, storage.RefinedTranscript(words), "nova-3", words, segments, generation); err != nil {
		t.Fatalf("publish the refinement: %v", err)
	}
}

// storeWordlessFenceRefinement stores a refinement of session id whose text
// is text, as a refinement from before refinements kept their words was
// stored (UpdateRefinementAtGeneration): the session's canonical transcript
// stays as it is until a summary canonicalizes the session.
func storeWordlessFenceRefinement(t *testing.T, store *storage.SQLiteStore, id, text string) {
	t.Helper()
	generation, err := store.DeletionGeneration(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateRefinementAtGeneration(id, text, storage.RefinementCompleted, "nova-3", generation); err != nil {
		t.Fatalf("store the refinement: %v", err)
	}
}

func stopFenceManager(t *testing.T, manager *Manager) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), fenceWait)
	defer cancel()
	if err := manager.StopBackground(ctx); err != nil {
		t.Fatalf("stop the manager's background work: %v", err)
	}
}

// TestAnOlderIndexThatEndsAfterANewerOneLeavesOnlyTheNewerChunks fails if a
// run of the search index over a session's older text, which ends after a
// run over its newer text, leaves a chunk of the older text stored. The
// session's summary indexes its live words. That run waits before its first
// read of the stored chunks while a refinement publishes other words at the
// same transcript generation, and the summary of the refined text indexes
// them. Then the older run goes on. Only the newer run's chunks may be left.
// When the newer text is shorter, the older run's writes would leave chunks
// past the newer text's end; when it is longer, the older run's removal of
// the chunks past its own end would take the newer run's.
func TestAnOlderIndexThatEndsAfterANewerOneLeavesOnlyTheNewerChunks(t *testing.T) {
	for _, tc := range []struct{ name, older, newer string }{
		{"the newer text is shorter", fenceLongText, fenceShortText},
		{"the newer text is longer", fenceShortText, fenceLongText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFenceSession(t, tc.older)
			held := newHeldReadStore(store)
			manager := NewManager(store, nil, summarizerMock{}, nil, nil, 0)
			manager.SetIndexer(embedding.NewIndexer(&wordCountEmbedder{}, held, fenceChunkWords))

			held.armed.Store(true)
			manager.generateSummary(context.Background(), "s", fenceStarted)
			waitForFence(t, "the index of the live words to read the stored chunks", held.entered)

			publishFenceRefinement(t, store, "s", tc.newer)
			manager.generateSummary(context.Background(), "s", fenceStarted)
			want := fenceChunksOf(tc.newer)
			waitForFenceChunks(t, store, "s", want)

			close(held.release)
			stopFenceManager(t, manager)
			if got := fenceStoredChunks(t, store, "s"); !maps.Equal(got, want) {
				t.Fatalf("after the older run ended, the session has chunks %v; want only the newer run's, %v (the older text's are %v)", got, want, fenceChunksOf(tc.older))
			}
		})
	}
}

// TestABackfillThatReadTheTextBeforeTheSummaryRefusedOnceItChanges fails if
// a backfill of the search index, which read a session's text before the
// session's summary read the refined text, stores chunks of the text it read
// once the text has changed. The session's summary starts while the
// refinement runs, and waits for the refined text. A backfill reads the
// session's text, the live words, and waits before its first read of the
// stored chunks. The refinement completes, and the summary reads the refined
// text and indexes it. Then the backfill goes on. Only the summary's chunks
// may be left. A refinement that keeps its words changes the session's text
// when it is published; one from before refinements kept their words changes
// it when the summary canonicalizes the session.
func TestABackfillThatReadTheTextBeforeTheSummaryRefusedOnceItChanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		refine func(t *testing.T, store *storage.SQLiteStore, id, text string)
	}{
		{"a refinement that keeps its words", publishFenceRefinement},
		{"a refinement from before refinements kept their words", storeWordlessFenceRefinement},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFenceSession(t, fenceLongText)
			if _, _, err := store.Canonicalize("s"); err != nil {
				t.Fatal(err)
			}
			if _, claimed, err := store.ClaimRefinement("s", "recording.mp3"); err != nil || !claimed {
				t.Fatalf("claim the refinement: %v, %v", claimed, err)
			}
			held := newHeldReadStore(store)
			indexer := embedding.NewIndexer(&wordCountEmbedder{}, held, fenceChunkWords)
			manager := NewManager(store, nil, summarizerMock{}, nil, nil, 0)
			manager.SetIndexer(indexer)
			manager.SetBatchTranscriber(batchTranscriberMock{})
			manager.SetRefinementWaitTimeout(fenceWait)

			summarized := make(chan struct{})
			go func() {
				defer close(summarized)
				manager.generateSummary(context.Background(), "s", fenceStarted)
			}()
			deadline := time.Now().Add(fenceWait)
			for {
				sess, err := store.GetSession("s")
				if err != nil {
					t.Fatal(err)
				}
				if sess.SummaryStatus == storage.SummaryRunning {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the summary did not start: summary status %q", sess.SummaryStatus)
				}
				time.Sleep(10 * time.Millisecond)
			}

			held.armed.Store(true)
			backfilled := make(chan struct{})
			go func() {
				defer close(backfilled)
				_ = indexer.BackfillMissing(context.Background())
			}()
			waitForFence(t, "the backfill to read the stored chunks", held.entered)

			tc.refine(t, store, "s", fenceShortText)
			waitForFence(t, "the summary of the refined text", summarized)
			want := fenceChunksOf(fenceShortText)
			waitForFenceChunks(t, store, "s", want)

			close(held.release)
			waitForFence(t, "the backfill to end", backfilled)
			stopFenceManager(t, manager)
			if got := fenceStoredChunks(t, store, "s"); !maps.Equal(got, want) {
				t.Fatalf("after the backfill ended, the session has chunks %v; want only the summary's, %v (the live words' are %v)", got, want, fenceChunksOf(fenceLongText))
			}
		})
	}
}

// TestTwoIndexRunsOfTheSameTextLeaveEachChunkOnce fails if two runs of the
// search index over a session's unchanged text leave a chunk twice, or leave
// one out. The session's summary indexes its text, and that run waits while
// a second summary of the same text (a re-summary) indexes it; then the first
// run goes on. The text is still the session's, so the first run writes on.
// When it waited before it read the stored chunks, it finds each stored and
// embeds none. When it waited in its first embedding call, it had found none
// stored, so it embeds and writes every chunk again over the second run's:
// the embedding calls show that it did.
func TestTwoIndexRunsOfTheSameTextLeaveEachChunkOnce(t *testing.T) {
	for _, tc := range []struct {
		name    string
		inEmbed bool
		calls   int32
	}{
		{"the first run waits before it reads the stored chunks", false, 3},
		{"the first run waits in its first embedding call", true, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFenceSession(t, fenceLongText)
			held := newHeldReadStore(store)
			embedder := &wordCountEmbedder{entered: make(chan struct{}), release: make(chan struct{})}
			manager := NewManager(store, nil, summarizerMock{}, nil, nil, 0)
			manager.SetIndexer(embedding.NewIndexer(embedder, held, fenceChunkWords))

			entered, release := held.entered, held.release
			if tc.inEmbed {
				embedder.armed.Store(true)
				entered, release = embedder.entered, embedder.release
			} else {
				held.armed.Store(true)
			}
			manager.generateSummary(context.Background(), "s", fenceStarted)
			waitForFence(t, "the first index to wait", entered)

			manager.generateSummary(context.Background(), "s", fenceStarted)
			want := fenceChunksOf(fenceLongText)
			waitForFenceChunks(t, store, "s", want)

			close(release)
			stopFenceManager(t, manager)
			if got := fenceStoredChunks(t, store, "s"); !maps.Equal(got, want) {
				t.Fatalf("after both runs ended, the session has chunks %v; want each chunk of its text once, %v", got, want)
			}
			if calls := embedder.calls.Load(); calls != tc.calls {
				t.Fatalf("%d embedding calls of both runs; want %d", calls, tc.calls)
			}
		})
	}
}
