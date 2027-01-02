package session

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
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/storage/storagetest"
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
	return newRecordedFenceSession(t, text, "recording.mp3")
}

// newRecordedFenceSession stores session "s" as newFenceSession does,
// recorded to recording.
func newRecordedFenceSession(t *testing.T, text, recording string) *storage.SQLiteStore {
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
	if err := store.EndSession("s", fenceStarted.Add(time.Duration(len(words))*time.Second), recording, ""); err != nil {
		t.Fatal(err)
	}
	return store
}

// publishFenceRefinement publishes a refinement of session id whose words
// are text, as a refinement attempt does (storagetest.Refine: a start, a
// claim, and the publication under it): the session's text changes, and its
// transcript generation does not. It returns the claim of the summary the
// publication started, which the refinement's commit makes next
// (refineFence).
func publishFenceRefinement(t *testing.T, store *storage.SQLiteStore, id, text string) storage.SummaryClaim {
	t.Helper()
	fields := strings.Fields(text)
	words := make([]storage.RefinedWord, 0, len(fields))
	for i, word := range fields {
		words = append(words, storage.RefinedWord{RecordingPath: "recording.mp3", RecordingSHA256: "sha", Ordinal: i, Text: word, Start: float64(i), End: float64(i + 1)})
	}
	segments := []storage.RefinedSegment{{RecordingPath: "recording.mp3", RecordingSHA256: "sha", FirstWordOrdinal: 0, LastWordOrdinal: len(words) - 1, Text: text, Start: 0, End: float64(len(words))}}
	_, claim := storagetest.Refine(t, store, id, storage.RefinedTranscript(words), "nova-3", words, segments)
	return claim
}

// refineFence refines session id to words text as a refinement's commit
// does (commitRefinement): it publishes the refinement
// (publishFenceRefinement), then makes the summary the publication started,
// under its claim (summarizeUnder), which indexes the refined text.
func refineFence(t *testing.T, manager *Manager, store *storage.SQLiteStore, id, text string) {
	t.Helper()
	manager.summarizeUnder(context.Background(), id, fenceStarted, publishFenceRefinement(t, store, id, text))
}

// commitFenceRefinement refines session id, recorded to recording, as a
// Retry does (RefineSession): the attempt transcribes the recording with the
// manager's batch transcriber, and its commit publishes the words and makes
// the summary the publication started (commitRefinement, summarizeUnder),
// which indexes the refined text.
func commitFenceRefinement(t *testing.T, manager *Manager, id, recording string) {
	t.Helper()
	if err := manager.RefineSession(context.Background(), id, recording, fenceStarted); err != nil {
		t.Fatalf("refine session %s: %v", id, err)
	}
}

// summarizeFence starts session id's summary and makes it, as an end with no
// refinement does (generateSummary), and fails the test if the start fails.
// The summary's index runs in the manager's background.
func summarizeFence(t *testing.T, manager *Manager, id string) {
	t.Helper()
	if err := manager.generateSummary(context.Background(), id, fenceStarted); err != nil {
		t.Fatal(err)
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
// run of the search index over a session's older text, which goes on after a
// run over its newer text ended, leaves a chunk of the older text stored, or
// embeds a chunk once it goes on. The session's summary indexes its live
// words. That run waits before its first read of the stored chunks while a
// refinement publishes other words at the same transcript generation, and
// the summary the publication started, made as the refinement's commit
// makes it, indexes them. Then the older run goes on. Its first write, the
// removal of the chunks past its text's end, must be refused, since the
// session no longer has that text; it then reads the newer text, every chunk
// of which is stored, and embeds nothing. Only the newer run's chunks may be
// left.
// The chunks alone do not show a removal the store took although the text
// changed: when the newer text is longer, the older run removes the newer
// run's chunks past its own end, and its re-read embeds them and writes them
// back. The older run's embedding calls show it, in both cases.
func TestAnOlderIndexThatEndsAfterANewerOneLeavesOnlyTheNewerChunks(t *testing.T) {
	for _, tc := range []struct{ name, older, newer string }{
		{"the newer text is shorter", fenceLongText, fenceShortText},
		{"the newer text is longer", fenceShortText, fenceLongText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFenceSession(t, tc.older)
			held := newHeldReadStore(store)
			embedder := &wordCountEmbedder{}
			manager := NewManager(store, nil, summarizerMock{}, nil, nil, 0)
			manager.SetIndexer(embedding.NewIndexer(embedder, held, fenceChunkWords))

			held.armed.Store(true)
			summarizeFence(t, manager, "s")
			waitForFence(t, "the index of the live words to read the stored chunks", held.entered)

			refineFence(t, manager, store, "s", tc.newer)
			want := fenceChunksOf(tc.newer)
			waitForFenceChunks(t, store, "s", want)
			callsBefore := embedder.calls.Load()

			close(held.release)
			stopFenceManager(t, manager)
			if got := fenceStoredChunks(t, store, "s"); !maps.Equal(got, want) {
				t.Fatalf("after the older run ended, the session has chunks %v; want only the newer run's, %v (the older text's are %v)", got, want, fenceChunksOf(tc.older))
			}
			if calls := embedder.calls.Load() - callsBefore; calls != 0 {
				t.Fatalf("the older run made %d embedding calls once it went on; want none: the store must refuse its removal of the chunks past its text's end, and every chunk of the newer text is stored", calls)
			}
		})
	}
}

// TestABackfillThatReadTheTextBeforeTheSummaryRefusedOnceItChanges fails if
// a backfill of the search index, which read a session's text before the
// summary of the refined text read it, stores chunks of the text it read
// once the text has changed. A backfill reads the session's text, the live
// words, and waits before its first read of the stored chunks. A refinement
// publishes other words at the same transcript generation, and the summary
// the publication started, made as the refinement's commit makes it, reads
// the refined text and indexes it. Then the backfill goes on. Only the
// refined text's chunks may be left.
func TestABackfillThatReadTheTextBeforeTheSummaryRefusedOnceItChanges(t *testing.T) {
	store := newFenceSession(t, fenceLongText)
	if _, _, err := store.Canonicalize("s"); err != nil {
		t.Fatal(err)
	}
	held := newHeldReadStore(store)
	indexer := embedding.NewIndexer(&wordCountEmbedder{}, held, fenceChunkWords)
	manager := NewManager(store, nil, summarizerMock{}, nil, nil, 0)
	manager.SetIndexer(indexer)

	held.armed.Store(true)
	backfilled := make(chan struct{})
	go func() {
		defer close(backfilled)
		_ = indexer.BackfillMissing(context.Background())
	}()
	waitForFence(t, "the backfill to read the stored chunks", held.entered)

	refineFence(t, manager, store, "s", fenceShortText)
	want := fenceChunksOf(fenceShortText)
	waitForFenceChunks(t, store, "s", want)

	close(held.release)
	waitForFence(t, "the backfill to end", backfilled)
	stopFenceManager(t, manager)
	if got := fenceStoredChunks(t, store, "s"); !maps.Equal(got, want) {
		t.Fatalf("after the backfill ended, the session has chunks %v; want only the refined text's, %v (the live words' are %v)", got, want, fenceChunksOf(fenceLongText))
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
			summarizeFence(t, manager, "s")
			waitForFence(t, "the first index to wait", entered)

			summarizeFence(t, manager, "s")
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

// heldOnceSummarizer summarizes each text it is given. Once armed, it holds
// its next call until release closes.
type heldOnceSummarizer struct {
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (s *heldOnceSummarizer) Summarize(_ context.Context, _, transcript string) (string, string, string, string, error) {
	if s.armed.CompareAndSwap(true, false) {
		close(s.entered)
		<-s.release
	}
	return "A title", "About " + transcript, "default", "{}", nil
}

// TestARefinementPublishedAfterTheSummaryReadTheLiveWordsIsIndexed fails if
// a session whose refinement is published after its summary read the live
// words ends without a completed summary, or without its refined text's
// chunks and only those. The end's summary reads the live words (an end
// that started no refinement, generateSummary); the refinement, late,
// publishes other words at the same transcript generation, during the
// summarizer call or during the index of the live words, through a Retry's
// commit, which makes the summary the publication started
// (commitFenceRefinement). Then the end's summary, or its index, goes on.
func TestARefinementPublishedAfterTheSummaryReadTheLiveWordsIsIndexed(t *testing.T) {
	for _, tc := range []struct {
		name string
		// start starts the end's summary of session s and returns once the
		// refinement may publish: the summary or its index is held in its
		// call, and release lets it go on.
		start func(t *testing.T, store *storage.SQLiteStore) (manager *Manager, release func())
	}{
		{"published during the summarizer call", func(t *testing.T, store *storage.SQLiteStore) (*Manager, func()) {
			summarizer := &heldOnceSummarizer{entered: make(chan struct{}), release: make(chan struct{})}
			summarizer.armed.Store(true)
			manager := NewManager(store, nil, summarizer, nil, nil, 0)
			manager.SetIndexer(embedding.NewIndexer(&wordCountEmbedder{}, store, fenceChunkWords))
			done := make(chan struct{})
			go func() {
				defer close(done)
				if err := manager.generateSummary(context.Background(), "s", fenceStarted); err != nil {
					t.Error(err)
				}
			}()
			waitForFence(t, "the summarizer call", summarizer.entered)
			return manager, func() {
				close(summarizer.release)
				waitForFence(t, "the summary of the live words to end", done)
			}
		}},
		{"published during the index of the live words", func(t *testing.T, store *storage.SQLiteStore) (*Manager, func()) {
			embedder := &wordCountEmbedder{entered: make(chan struct{}), release: make(chan struct{})}
			embedder.armed.Store(true)
			manager := NewManager(store, nil, summarizerMock{}, nil, nil, 0)
			manager.SetIndexer(embedding.NewIndexer(embedder, store, fenceChunkWords))
			summarizeFence(t, manager, "s")
			waitForFence(t, "the index of the live words to embed its first chunk", embedder.entered)
			return manager, func() { close(embedder.release) }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recording := filepath.Join(t.TempDir(), "recording.mp3")
			if err := os.WriteFile(recording, []byte("synthetic fixture"), 0o600); err != nil {
				t.Fatal(err)
			}
			store := newRecordedFenceSession(t, fenceLongText, recording)
			manager, release := tc.start(t, store)
			manager.SetBatchTranscriber(batchTranscriberMock{transcript: fenceShortText, model: "nova-3"})
			commitFenceRefinement(t, manager, "s", recording)
			release()
			stopFenceManager(t, manager)

			session, err := store.GetSession("s")
			if err != nil {
				t.Fatal(err)
			}
			want := fenceChunksOf(fenceShortText)
			if got := fenceStoredChunks(t, store, "s"); session.SummaryStatus != storage.SummaryCompleted || !maps.Equal(got, want) {
				t.Fatalf("the session's summary is %q and it has chunks %v; want a completed summary and the refined text's chunks, %v (the live words' are %v)", session.SummaryStatus, got, want, fenceChunksOf(fenceLongText))
			}
		})
	}
}
