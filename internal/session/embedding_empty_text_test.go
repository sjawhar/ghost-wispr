package session

import (
	"context"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/embedding"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/storage/storagetest"
)

// TestARefinementWithNoWordsLeavesTheSessionNoChunks fails if a session
// whose live words were indexed keeps their chunks once a refinement
// publishes no words at the same transcript generation: a text with no
// words has no chunks. The end's summary indexes the live words. Then a
// refinement with no words is published, and the summary the publication
// started, made as the refinement's commit makes it (summarizeUnder),
// completes empty.
func TestARefinementWithNoWordsLeavesTheSessionNoChunks(t *testing.T) {
	store := newFenceSession(t, fenceLongText)
	manager := NewManager(store, nil, summarizerMock{}, nil, nil, 0)
	manager.SetIndexer(embedding.NewIndexer(&wordCountEmbedder{}, store, fenceChunkWords))
	summarizeFence(t, manager, "s")
	waitForFenceChunks(t, store, "s", fenceChunksOf(fenceLongText))
	_, _, before, err := store.GetCanonicalTranscriptWithGeneration("s")
	if err != nil {
		t.Fatal(err)
	}

	_, claim := storagetest.Refine(t, store, "s", "", "nova-3", nil, nil)
	manager.summarizeUnder(context.Background(), "s", fenceStarted, claim)
	stopFenceManager(t, manager)

	text, _, generation, err := store.GetCanonicalTranscriptWithGeneration("s")
	if err != nil {
		t.Fatal(err)
	}
	if text != "" || generation != before {
		t.Fatalf("after the refinement the session has text %q at generation %d; want no words at generation %d", text, generation, before)
	}
	session, err := store.GetSession("s")
	if err != nil {
		t.Fatal(err)
	}
	if session.SummaryStatus != storage.SummaryCompleted {
		t.Fatalf("the session's summary is %q; want the refinement's empty summary completed", session.SummaryStatus)
	}
	if got := fenceStoredChunks(t, store, "s"); len(got) != 0 {
		t.Fatalf("the session, whose text has no words, has chunks %v; want none (the live words' are %v)", got, fenceChunksOf(fenceLongText))
	}
}
