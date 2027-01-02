package session

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/meeting"
	"github.com/sjawhar/ghost-wispr/internal/stopping"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// countingSummarizer counts its calls and makes an empty summary.
type countingSummarizer struct{ calls atomic.Int32 }

func (s *countingSummarizer) Summarize(context.Context, string, string) (string, string, string, string, error) {
	s.calls.Add(1)
	return "", "", "", "", nil
}

// nopBatch is a batch transcriber that hears nothing.
type nopBatch struct{ calls atomic.Int32 }

func (b *nopBatch) Transcribe(context.Context, string) (transcribe.BatchResult, error) {
	b.calls.Add(1)
	return transcribe.BatchResult{}, errors.New("nothing heard")
}

// TestTheEndIsToldThroughWorkTheStopWaitsFor fails if StopBackground returns
// while the pump still hands the meeting voice an end (meeting.Ended) the
// manager told before the stop (the voice's part of it writes the store,
// which closes after the stop), if the manager tells the voice any fact
// after the stop, as of a session that ends then, or if a voice that never
// returns holds StopBackground past its context.
func TestTheEndIsToldThroughWorkTheStopWaitsFor(t *testing.T) {
	store := newStoreMock()
	manager := NewManager(store, nil, nil, nil, NewDetector(time.Hour), 0)
	entered, release := make(chan string, 2), make(chan struct{})
	pump := NewFactPump(func(f Fact) {
		if ended, ok := f.(meeting.Ended); ok {
			entered <- ended.Session
			<-release
		}
	})
	// The sink counts the facts the manager tells once the stop returned,
	// which the pump would drop in any case.
	var stoppedBefore atomic.Bool
	var toldAfter atomic.Int32
	manager.SetMeetingSink(func(f Fact) {
		if stoppedBefore.Load() {
			toldAfter.Add(1)
		}
		pump.Append(f)
	})
	manager.Go(pump.Run)
	end := func(manager *Manager, store *storeMock) {
		t.Helper()
		if err := manager.ensureSessionStarted(time.Now().UTC()); err != nil {
			t.Fatalf("start session: %v", err)
		}
		if err := store.AppendSegment(manager.currentSession(), transcribe.Segment{Text: "one segment"}); err != nil {
			t.Fatal(err)
		}
		if err := manager.endCurrentSession(context.Background()); err != nil {
			t.Fatalf("end session: %v", err)
		}
	}
	end(manager, store)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("control: the voice was never handed the end")
	}
	stopped := make(chan error, 1)
	go func() { stopped <- manager.StopBackground(context.Background()) }()
	select {
	case err := <-stopped:
		t.Fatalf("StopBackground returned (%v) while the voice was still handed the end", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("StopBackground did not return once the voice took the end")
	}
	stoppedBefore.Store(true)
	end(manager, store)
	select {
	case id := <-entered:
		t.Fatalf("a session that ended after the stop (%s) was told to the voice", id)
	case <-time.After(200 * time.Millisecond):
	}
	if n := toldAfter.Load(); n != 0 {
		t.Errorf("the manager told the voice %d facts after the stop, as of a session that started and ended then; want none", n)
	}

	// A voice that never takes the end holds the stop only up to its
	// context.
	heldStore := newStoreMock()
	held := NewManager(heldStore, nil, nil, nil, NewDetector(time.Hour), 0)
	never := make(chan struct{})
	defer close(never)
	heldPump := NewFactPump(func(f Fact) {
		if ended, ok := f.(meeting.Ended); ok {
			entered <- ended.Session
			<-never
		}
	})
	held.SetMeetingSink(heldPump.Append)
	held.Go(heldPump.Run)
	end(held, heldStore)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("control: the held voice was never handed the end")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	go func() { stopped <- held.StopBackground(ctx) }()
	select {
	case err := <-stopped:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("StopBackground past its context, with the voice still handed the end, = %v, want %v", err, context.DeadlineExceeded)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("StopBackground was held past its context by a voice that never took the end")
	}
}

// TestRefineAndSummarizeSessionAreRefusedOnceStopped fails if RefineSession
// or SummarizeSession runs once StopBackground has run, whoever calls them:
// the merge hook, Retry refinement, Delete text and a kept recording's save
// call them, and the store closes after the stop.
func TestRefineAndSummarizeSessionAreRefusedOnceStopped(t *testing.T) {
	summarizer := &countingSummarizer{}
	manager := NewManager(newStoreMock(), nil, summarizer, nil, NewDetector(time.Hour), 0)
	batch := &nopBatch{}
	manager.SetBatchTranscriber(batch)
	if err := manager.StopBackground(context.Background()); err != nil {
		t.Fatal(err)
	}
	started := time.Now().UTC()
	if err := manager.RefineSession(context.Background(), "s", "/audio/s.mp3", started); !errors.Is(err, stopping.ErrStopped) {
		t.Errorf("RefineSession after the stop = %v, want %v", err, stopping.ErrStopped)
	}
	if err := manager.SummarizeSession(context.Background(), "s", started); !errors.Is(err, stopping.ErrStopped) {
		t.Errorf("SummarizeSession after the stop = %v, want %v", err, stopping.ErrStopped)
	}
	if batch.calls.Load() != 0 || summarizer.calls.Load() != 0 {
		t.Fatalf("after the stop, the refinement ran %d times and the summary %d times; want neither", batch.calls.Load(), summarizer.calls.Load())
	}
}
