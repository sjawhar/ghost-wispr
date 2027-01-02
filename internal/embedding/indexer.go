package embedding

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/sjawhar/ghost-wispr/internal/retry"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

const (
	defaultChunkSize = 500
	chunkOverlap     = 50
	defaultModelName = "unknown"
)

type StoredEmbedding = storage.StoredEmbedding

type EmbeddingStore interface {
	StoreEmbeddingAtText(sessionID string, chunkIndex int, vector []float32, textHash, model string, text storage.IndexedText) error
	DeleteEmbeddingChunksAtOrAfterText(sessionID string, chunkIndex int, text storage.IndexedText) error
	// GetEmbeddings reads one session's stored chunks, for each index of it;
	// GetAllEmbeddings reads every session's, once a backfill (unfinished).
	GetEmbeddings(sessionID string) ([]StoredEmbedding, error)
	GetAllEmbeddings() ([]StoredEmbedding, error)
	GetSessionsWithoutEmbeddings() ([]string, error)
	GetCanonicalTranscriptWithGeneration(sessionID string) (transcript, source string, generation int, err error)
}

type Indexer struct {
	client      Client
	store       EmbeddingStore
	chunkSize   int
	model       string
	retryPolicy retry.Policy
}

func NewIndexer(client Client, store EmbeddingStore, chunkSize int) *Indexer {
	if chunkSize <= 0 {
		chunkSize = defaultChunkSize
	}
	return &Indexer{client: client, store: store, chunkSize: chunkSize, model: defaultModelName,
		retryPolicy: retry.Policy{MaxRetries: retry.DefaultMaxRetries, RateLimitBudget: retry.DefaultRateLimitBudget}}
}

func (i *Indexer) SetModel(model string) {
	if strings.TrimSpace(model) == "" {
		return
	}
	i.model = model
}

func SplitIntoChunks(text string, chunkSize int) []string {
	words := strings.Fields(text)
	if len(words) == 0 {
		return nil
	}
	if chunkSize <= 0 {
		chunkSize = defaultChunkSize
	}

	overlap := chunkOverlap
	if overlap >= chunkSize {
		overlap = chunkSize / 2
	}

	chunks := make([]string, 0, (len(words)/chunkSize)+1)
	for start := 0; start < len(words); {
		end := start + chunkSize
		if end > len(words) {
			end = len(words)
		}
		chunks = append(chunks, strings.Join(words[start:end], " "))
		if end == len(words) {
			break
		}
		next := end - overlap
		if next <= start {
			next = start + 1
		}
		start = next
	}

	return chunks
}

// IndexSessionAtGeneration indexes transcript, the session's canonical
// transcript as the caller read it with transcript generation generation. It
// writes and removes chunks only while the session still has that text at
// that generation (storage.IndexedText). When the store refuses a write, or
// the removal of the chunks past the text's end (sql.ErrNoRows: the session
// no longer has that text at that generation), the chunks written before it
// stay, and it reads the session's text again: while the generation is still
// generation and the text is another, it indexes that text, which replaces
// them, and again after each such refusal. So a writer that changes the text
// at the same generation and indexes nothing, as a Resummarize's read of it
// can, leaves the chunks of the text as it now is, also when every chunk of
// the text read was already stored. It returns the refusal once the text
// read is the one refused, or once the generation moved (a segment deletion,
// a merge): a moved generation stops the run, and the route that moved it
// owes the session's next summary, whose store starts an index of the text
// the session then has. A read that fails ends it with both errors.
func (i *Indexer) IndexSessionAtGeneration(ctx context.Context, sessionID, transcript string, generation int) error {
	for {
		err := i.indexSession(ctx, sessionID, transcript, generation)
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// The store refused a write or a removal: the session no longer has
		// transcript at generation. Its text as it now is is indexed while
		// the generation is the same. A moved generation stops the run: the
		// route that moved it owes the session's next summary, whose store
		// starts an index. The same text read again has no change to follow.
		now, _, nowGeneration, readErr := i.store.GetCanonicalTranscriptWithGeneration(sessionID)
		if readErr != nil {
			return errors.Join(err, fmt.Errorf("read the session's text again after the refused write: %w", readErr))
		}
		if nowGeneration != generation || now == transcript {
			return err
		}
		transcript = now
	}
}

// indexSession embeds each chunk of transcript whose stored vector is
// missing, of other text or of another model, one chunk a call, and stores
// each vector as it comes: a call refused past the retry policy fails the
// index with the chunks embedded before it kept, and the next index of the
// session (BackfillMissing finds it) sends only the rest. A transcript with
// no words has no chunks: its index removes the session's chunks.
func (i *Indexer) indexSession(ctx context.Context, sessionID, transcript string, generation int) error {
	text := storage.IndexedText{Transcript: transcript, Generation: generation}
	chunks := SplitIntoChunks(transcript, i.chunkSize)
	if len(chunks) == 0 {
		return i.store.DeleteEmbeddingChunksAtOrAfterText(sessionID, 0, text)
	}

	// The session's own chunks only: a backfill indexes many sessions, and a
	// read of every session's for each would read the corpus once a session.
	existing, err := i.store.GetEmbeddings(sessionID)
	if err != nil {
		return fmt.Errorf("get embeddings: %w", err)
	}

	byChunk := make(map[int]StoredEmbedding, len(existing))
	for _, emb := range existing {
		byChunk[emb.ChunkIndex] = emb
	}

	// Chunks past the transcript's end go first, so none outlives a failure.
	if err := i.store.DeleteEmbeddingChunksAtOrAfterText(sessionID, len(chunks), text); err != nil {
		return err
	}
	for idx, chunk := range chunks {
		h := textHash(chunk)
		if emb, ok := byChunk[idx]; ok && emb.TextHash == h && emb.Model == i.model {
			continue
		}
		var vectors [][]float32
		if err := retry.DoWith(ctx, func() error {
			var embedErr error
			vectors, embedErr = i.client.Embed(ctx, []string{chunk}, TaskTypeDocument)
			return embedErr
		}, i.retryPolicy); err != nil {
			return fmt.Errorf("embed chunk %d: %w", idx, err)
		}
		if len(vectors) != 1 {
			return fmt.Errorf("embed returned %d vectors for chunk %d", len(vectors), idx)
		}
		if err := i.store.StoreEmbeddingAtText(sessionID, idx, vectors[0], h, i.model, text); err != nil {
			return fmt.Errorf("store embedding chunk %d: %w", idx, err)
		}
	}
	return nil
}

// BackfillMissing indexes each ended session with no embeddings, and each
// session whose stored chunks do not cover its transcript (unfinished), two
// at a time. It returns only once every worker it started has ended, also
// when ctx ends first: a worker writes the store, which its caller may close
// next.
func (i *Indexer) BackfillMissing(ctx context.Context) error {
	ids, err := i.store.GetSessionsWithoutEmbeddings()
	if err != nil {
		return fmt.Errorf("get sessions without embeddings: %w", err)
	}
	unfinished, err := i.unfinished()
	if err != nil {
		return err
	}
	ids = append(ids, unfinished...)
	if len(ids) == 0 {
		return nil
	}

	sem := make(chan struct{}, 2)
	var wg sync.WaitGroup
	var firstErr atomic.Value

	for _, id := range ids {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return ctx.Err()
		}

		wg.Add(1)
		go func(sessionID string) {
			defer wg.Done()
			defer func() { <-sem }()

			transcript, _, generation, err := i.store.GetCanonicalTranscriptWithGeneration(sessionID)
			if err != nil {
				slog.Error("embedding backfill failed to load canonical transcript", "session_id", sessionID, "error", err)
				setFirstErr(&firstErr, fmt.Errorf("get canonical transcript for %s: %w", sessionID, err))
				return
			}

			if err := i.IndexSessionAtGeneration(ctx, sessionID, transcript, generation); err != nil {
				slog.Error("embedding backfill failed", "session_id", sessionID, "error", err)
				setFirstErr(&firstErr, fmt.Errorf("index session %s: %w", sessionID, err))
			}
		}(id)
	}

	wg.Wait()
	if v := firstErr.Load(); v != nil {
		return v.(error)
	}

	return nil
}

// unfinished are the sessions with stored chunks that do not cover their
// transcript: a chunk missing or of other text, or one past its end, as the
// chunks of a session whose text now has no words are. An index a refused
// call stopped part way leaves one, as does a re-index that failed. The
// model is not compared: a session whose chunks a former model embedded is
// embedded again when it is next indexed, as before.
func (i *Indexer) unfinished() ([]string, error) {
	all, err := i.store.GetAllEmbeddings()
	if err != nil {
		return nil, fmt.Errorf("get embeddings: %w", err)
	}
	hashes := map[string]map[int]string{} // session → chunk index → text hash
	for _, emb := range all {
		if hashes[emb.SessionID] == nil {
			hashes[emb.SessionID] = map[int]string{}
		}
		hashes[emb.SessionID][emb.ChunkIndex] = emb.TextHash
	}
	var ids []string
	for _, sessionID := range slices.Sorted(maps.Keys(hashes)) {
		transcript, _, _, err := i.store.GetCanonicalTranscriptWithGeneration(sessionID)
		if err != nil {
			slog.Warn("embedding backfill cannot read a transcript to check its chunks", "session_id", sessionID, "error", err)
			continue
		}
		if !covers(hashes[sessionID], SplitIntoChunks(transcript, i.chunkSize)) {
			ids = append(ids, sessionID)
		}
	}
	return ids, nil
}

// covers says whether stored, chunk index → text hash, holds chunks and no
// more. A transcript with no words has no chunks, so any stored chunk is
// past its end.
func covers(stored map[int]string, chunks []string) bool {
	if len(stored) != len(chunks) {
		return false
	}
	for idx, chunk := range chunks {
		if stored[idx] != textHash(chunk) {
			return false
		}
	}
	return true
}

func setFirstErr(slot *atomic.Value, err error) {
	if err == nil {
		return
	}
	if slot.Load() != nil {
		return
	}
	slot.Store(err)
}

func textHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}
