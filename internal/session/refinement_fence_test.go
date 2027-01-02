package session

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// gateTranscriber closes entered when a refinement reads its recording, and
// answers with result and err once release is closed.
type gateTranscriber struct {
	entered chan struct{}
	release chan struct{}
	result  transcribe.BatchResult
	err     error
}

func (g *gateTranscriber) Transcribe(context.Context, string) (transcribe.BatchResult, error) {
	close(g.entered)
	<-g.release
	return g.result, g.err
}

// A refinement that read the recording before a segment deletion, and
// finishes after the deletion's own refinement claimed the session, would
// bring the deleted words back (a completed one) or mark the newer
// refinement failed (a failed one). The older attempt's commit names its
// start's number, which the newer start took, and the generation it claimed
// at, which the deletion moved, so the newer refinement keeps the session.
func TestARefinementFromBeforeADeletionLeavesTheNewerRefinement(t *testing.T) {
	for _, old := range []struct {
		name   string
		result transcribe.BatchResult
		err    error
	}{
		{"completed", transcribe.BatchResult{Transcript: "before bridge private deletion token after bridge", Model: "nova-old-run"}, nil},
		{"failed", transcribe.BatchResult{}, errors.New("deepgram: 503")},
	} {
		t.Run(old.name, func(t *testing.T) {
			store, segmentID := r3SessionStore(t)
			deleteSegment := r3Deletion(t, store, segmentID)
			transcriber := &gateTranscriber{entered: make(chan struct{}), release: make(chan struct{}), result: old.result, err: old.err}
			manager := NewManager(store, nil, nil, nil, nil, 0)
			manager.SetBatchTranscriber(transcriber)

			done := make(chan error, 1)
			go func() {
				done <- manager.RefineSession(context.Background(), "r3", "recording.mp3", time.Time{})
			}()
			waitR3(t, transcriber.entered, "the refinement did not read the recording")
			deleteSegment()
			newer, err := store.StartRefinement("r3", storage.OwesRefinement)
			if err != nil {
				t.Fatalf("the deletion's refinement did not start: %v", err)
			}
			if _, claimed, err := store.ClaimRefinement(newer, "recording.mp3"); err != nil || !claimed {
				t.Fatalf("the deletion's refinement did not claim the session: %v, %v", claimed, err)
			}
			close(transcriber.release)
			var older error
			select {
			case older = <-done:
			case <-time.After(owedWait):
				t.Fatal("the refinement did not finish")
			}
			if !errors.Is(older, ErrRefinementSuperseded) {
				t.Errorf("the older attempt returned %v, want ErrRefinementSuperseded", older)
			}

			sess, err := store.GetSession("r3")
			if err != nil {
				t.Fatalf("get session: %v", err)
			}
			if strings.Contains(sess.RefinedTranscript, "private") || strings.Contains(sess.CanonicalTranscript, "private") {
				t.Errorf("refined transcript %q, canonical transcript %q: the deleted words came back", sess.RefinedTranscript, sess.CanonicalTranscript)
			}
			if sess.RefinementStatus != storage.RefinementRunning || sess.RefinementModel != "" {
				t.Errorf("refinement status %q, model %q; want the newer refinement's: %q, no model", sess.RefinementStatus, sess.RefinementModel, storage.RefinementRunning)
			}
		})
	}
}
