package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/embedding"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/summary"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// summaryIndexWait bounds the stop's wait for the index runs a test starts.
const summaryIndexWait = 30 * time.Second

// summaryIndexUnit is a unit as main wires its search index: the session
// manager, the search indexer it indexes with (newSearchIndexer,
// session.Manager.SetIndexer), and publish, as every summary writer of this
// package is handed it (searchIndexer.indexAfter), here sending nothing to
// Envoy.
type summaryIndexUnit struct {
	manager *session.Manager
	publish func(sessionID string)
}

func newSummaryIndexUnit(t *testing.T, store *storage.SQLiteStore, summarizer session.Summarizer) *summaryIndexUnit {
	t.Helper()
	manager := session.NewManager(store, nil, summarizer, nil, session.NewDetector(time.Hour), 0)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	indexer := newSearchIndexer(context.Background(), manager, &countedEmbeddings{}, "embedding-model", "test/embedding-model", store, newWarningsRegistry())
	manager.SetIndexer(indexer)
	return &summaryIndexUnit{manager: manager, publish: indexer.indexAfter(func(string) {})}
}

// stop stops the manager's background work, the index runs among it, and
// waits until it has ended.
func (u *summaryIndexUnit) stop(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), summaryIndexWait)
	defer cancel()
	if err := u.manager.StopBackground(ctx); err != nil {
		t.Fatalf("stop the manager's background work, the index runs among it: %v", err)
	}
}

// wantSummaryAndTextIndexed fails the test unless session id's summary is
// completed and its stored chunks are the chunks of its text as it now is,
// one or more.
func wantSummaryAndTextIndexed(t *testing.T, store *storage.SQLiteStore, id string) {
	t.Helper()
	sess, err := store.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	text, _, _, err := store.GetCanonicalTranscriptWithGeneration(id)
	if err != nil {
		t.Fatal(err)
	}
	want := map[int]string{}
	for i, chunk := range embedding.SplitIntoChunks(text, searchIndexChunkWords) {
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
	if sess.SummaryStatus != storage.SummaryCompleted || len(want) == 0 || len(embeddings) != len(want) || !maps.Equal(got, want) {
		t.Fatalf("session %s has summary %q and %d chunks %v; want a completed summary and the chunks of its text %q, %v", id, sess.SummaryStatus, len(embeddings), got, text, want)
	}
}

// TestTheRefinedTextIsIndexedWhenAResummarizeOvertakesItsSummary fails if a
// session ends with a completed summary and without the chunks of its text
// when a Resummarize took the summary while the refinement's commit made it.
// The refinement is published (RefineSession), and its commit makes the
// summary the publication started. During that summary's summarizer call a
// person presses Resummarize, which starts a newer summary attempt, reads
// the refined text and stores its summary (resummarize). The commit's
// summary is then refused, and the commit indexes nothing. The control is
// the same refinement with no Resummarize: the commit's summary indexes the
// refined text.
func TestTheRefinedTextIsIndexedWhenAResummarizeOvertakesItsSummary(t *testing.T) {
	runParallel(t)
	for _, tc := range []struct {
		name        string
		resummarize bool
	}{
		{"no Resummarize (the control)", false},
		{"a Resummarize during the summarizer call", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "session"
			dir := t.TempDir()
			store := openResumeStore(t, filepath.Join(dir, "overtaken.db"))
			recording := filepath.Join(dir, "recording.mp3")
			if err := os.WriteFile(recording, []byte("synthetic fixture"), 0o600); err != nil {
				t.Fatal(err)
			}
			started := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
			if err := store.CreateSession(id, started); err != nil {
				t.Fatal(err)
			}
			for i, word := range strings.Fields("alpha bravo charlie delta") {
				at := started.Add(time.Duration(i) * time.Second)
				if err := store.AppendSegment(id, transcribe.Segment{Text: word, StartTime: float64(i), EndTime: float64(i + 1), Timestamp: at}); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.EndSession(id, started.Add(4*time.Second), recording, ""); err != nil {
				t.Fatal(err)
			}

			commitSummarizer := &racingSummarizer{}
			unit := newSummaryIndexUnit(t, store, commitSummarizer)
			refined := strings.Fields("echo foxtrot golf hotel india")
			unit.manager.SetBatchTranscriber(batchFunc(func(context.Context, string) (transcribe.BatchResult, error) {
				result := transcribe.BatchResult{Transcript: strings.Join(refined, " "), Model: "nova-3"}
				for i, word := range refined {
					result.Words = append(result.Words, transcribe.TimestampedWord{Text: word, Start: float64(i), End: float64(i) + 0.5})
				}
				return result, nil
			}))
			hub := &recordingBroadcaster{}
			if tc.resummarize {
				commitSummarizer.during = func() {
					if err := resummarize(context.Background(), store, &racingSummarizer{}, hub, unit.publish, id, ""); err != nil {
						t.Errorf("the Resummarize during the commit's summary: %v", err)
					}
				}
			}

			if err := unit.manager.RefineSession(context.Background(), id, recording, started); err != nil {
				t.Fatalf("refine the session: %v", err)
			}
			unit.stop(t)
			if tc.resummarize {
				hub.mu.Lock()
				events := append([]summaryEvent(nil), hub.events...)
				hub.mu.Unlock()
				if len(events) == 0 || events[len(events)-1].status != storage.SummaryCompleted {
					t.Fatalf("UNKNOWN: the Resummarize announced %+v; the test needs its summary stored, which refuses the commit's", events)
				}
			}
			wantSummaryAndTextIndexed(t, store, id)
		})
	}
}

// TestABacklogsSummaryIndexesTheSessionsText fails if a session whose
// summary a backlog makes online (newOnlineSummaries: the start's backlog,
// POST /api/sessions/backfill) ends with a completed summary and without
// the chunks of its text. Nothing else indexes it.
func TestABacklogsSummaryIndexesTheSessionsText(t *testing.T) {
	runParallel(t)
	const id = "20261120090000"
	store := openResumeStore(t, filepath.Join(t.TempDir(), "backlog.db"))
	endedSessionWithWords(t, store, id, storage.SummaryPending)
	unit := newSummaryIndexUnit(t, store, nil)

	newOnlineSummaries(store, fixedSummarizerOf(fixedSummarizer{}), &recordingBroadcaster{}, unit.publish)(context.Background(), []string{id})
	unit.stop(t)
	wantSummaryAndTextIndexed(t, store, id)
}

// TestAMergedSessionsSummaryIndexesItsText fails if a session a merge made,
// whose refinement this unit does not run (it refines no recording), ends
// with a completed summary and without the chunks of its text. The merge
// hook makes its summary at once (mergedSessionHook, summarizeMergedSession),
// and nothing else indexes it.
func TestAMergedSessionsSummaryIndexesItsText(t *testing.T) {
	runParallel(t)
	store := openResumeStore(t, filepath.Join(t.TempDir(), "merge.db"))
	at := time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)
	sources := []string{"20261231090003", "20261231090004"}
	for i, id := range sources {
		start := at.Add(time.Duration(i) * time.Hour)
		if err := store.CreateSession(id, start); err != nil {
			t.Fatal(err)
		}
		if err := store.AppendSegment(id, transcribe.Segment{Text: "synthetic words of " + id, StartTime: 0, EndTime: 1, Timestamp: start}); err != nil {
			t.Fatal(err)
		}
		if err := store.EndSession(id, start.Add(time.Minute), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.MergeSessions("merged", sources, at, at.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	unit := newSummaryIndexUnit(t, store, nil)
	if unit.manager.RefinesRecordings() {
		t.Fatal("UNKNOWN: the unit refines recordings; the test needs a merge that makes its summary at once")
	}
	retry := func(context.Context, string) error {
		t.Error("the merge restored a recording for a refinement it is not owed")
		return nil
	}

	mergedSessionHook(unit.manager, store, fixedSummarizerOf(fixedSummarizer{}), &recordingBroadcaster{}, unit.publish, retry)(context.Background(), "merged")
	unit.stop(t)
	wantSummaryAndTextIndexed(t, store, "merged")
}

// TestABatchJobsSummaryIndexesTheSessionsText fails if a session whose
// summary a batch job's result stores (applySummaryBatchResults, as the
// job's poll stores it) ends with a completed summary and without the
// chunks of its text. Nothing else indexes it.
func TestABatchJobsSummaryIndexesTheSessionsText(t *testing.T) {
	runParallel(t)
	store, _, batchName, _ := r4BatchStore(t, "a")
	unit := newSummaryIndexUnit(t, store, nil)

	succeeded, _, err := applySummaryBatchResults(store, &recordingBroadcaster{}, unit.publish, batchName, []summary.BatchResult{{SessionID: "a", Title: "A", Summary: "A summary", PresetName: "default", SpeakerNames: "{}"}})
	if err != nil || succeeded != 1 {
		t.Fatalf("apply the batch job's result = %d stored, %v; want 1, nil", succeeded, err)
	}
	unit.stop(t)
	wantSummaryAndTextIndexed(t, store, "a")
}
