package session

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/storage/storagetest"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// rowPublisher records the session's row as each summary_ready send reads
// it, as Envoy's publisher does (it sends a summary that is completed, or
// failed with text, and that Envoy does not have).
type rowPublisher struct {
	store *storage.SQLiteStore
	mu    sync.Mutex
	rows  []storage.Session
}

func (p *rowPublisher) PublishSummaryReady(_ context.Context, sessionID string) error {
	row, err := p.store.GetSession(sessionID)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rows = append(p.rows, row)
	return nil
}

func (*rowPublisher) PublishSessionStarted(context.Context, string) error { return nil }
func (*rowPublisher) PublishSessionEnded(context.Context, string) error   { return nil }

// sendable reports whether one of the sends read the row with summary_status
// failed, text, and Envoy's delivery of it still owed.
func (p *rowPublisher) sendable(text string) (bool, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var seen []string
	for i := range p.rows {
		row := &p.rows[i]
		seen = append(seen, row.SummaryStatus+"/"+row.EnvoyPublishStatus+"/"+row.Summary)
		if row.SummaryStatus == storage.SummaryFailed && row.Summary == text &&
			row.EnvoyPublishStatus != storage.EnvoyPublishPublished && row.EnvoyPublishStatus != storage.EnvoyPublishSkipped {
			return true, seen
		}
	}
	return false, seen
}

// repairThenFailSummarizer repairs the session's kept summary while its own
// summary runs, as the structured-summary repair can, and then fails.
type repairThenFailSummarizer struct {
	repair func()
	err    error
}

func (s repairThenFailSummarizer) Summarize(context.Context, string, string) (string, string, string, string, error) {
	s.repair()
	return "", "", "", "", s.err
}

// A repair that rewrites the kept summary while a newer summary runs queues
// it for Envoy, but its own send finds the summary running, which Envoy's
// publisher does not send. When that summary then fails, the session keeps
// the repaired text, and the failure sends it at once, so Envoy does not
// wait for the next sweep.
func TestAFailedSummarySendsTheRepairedSummaryItKeeps(t *testing.T) {
	runParallel(t)
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	const id = "20270101060000"
	started := time.Date(2027, 1, 1, 6, 0, 0, 0, time.UTC)
	if err := store.CreateSession(id, started); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := store.AppendSegment(id, transcribe.Segment{Text: "We agreed to move the launch to Friday.", StartTime: 0, EndTime: 3, Timestamp: started}); err != nil {
		t.Fatalf("append segment: %v", err)
	}
	if err := store.EndSession(id, started.Add(time.Minute), "", ""); err != nil {
		t.Fatalf("end session: %v", err)
	}
	const raw = `{"title":"Launch planning","summary":"We moved the launch to Friday."}`
	const readable = "We moved the launch to Friday."
	if err := storagetest.StoreSummary(store, id, storage.SummaryFields{Title: "Launch planning", Summary: raw, Preset: "default", SpeakerNames: "{}"}); err != nil {
		t.Fatalf("store the raw summary: %v", err)
	}
	sess, err := store.GetSession(id)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if ok, err := store.UpdateEnvoyPublishStatusAtVersion(id, sess.SummaryVersion, storage.EnvoyPublishPublished); err != nil || !ok {
		t.Fatalf("mark the raw summary sent: %v, %v", ok, err)
	}
	generation, err := store.DeletionGeneration(id)
	if err != nil {
		t.Fatalf("read the generation: %v", err)
	}

	pub := &rowPublisher{store: store}
	cause := errors.New("summarize: model unavailable (503)")
	summarizer := repairThenFailSummarizer{err: cause, repair: func() {
		repaired, err := store.RepairStructuredSummary(id, raw, "Launch planning", generation, "", readable, "{}")
		if err != nil || !repaired {
			t.Errorf("repair the kept summary: %v, %v", repaired, err)
		}
		// The repair's own send: the summary runs, so Envoy's publisher
		// sends nothing.
		_ = pub.PublishSummaryReady(context.Background(), id)
	}}
	manager := NewManager(store, nil, summarizer, nil, NewDetector(time.Hour), 0)
	manager.SetEventPublisher(pub)
	_ = manager.generateSummary(context.Background(), id, started)

	sess, err = store.GetSession(id)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	if sess.SummaryStatus != storage.SummaryFailed || sess.Summary != readable || !strings.Contains(sess.SummaryError, cause.Error()) {
		t.Fatalf("row = status %q summary %q error %q; want failed, the repaired summary, and the cause", sess.SummaryStatus, sess.Summary, sess.SummaryError)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		ok, seen := pub.sendable(readable)
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no summary_ready send read the failed row with the repaired summary still owed to Envoy within 5 s; the sends read (status/envoy/summary): %q", seen)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
