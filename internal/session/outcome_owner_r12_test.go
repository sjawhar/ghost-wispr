package session

// The round-12 red baseline of outcome ownership in #353 (INFRA-9984): the
// Sol and red-team probes of findings R1 and R12 that run in this package.
// Each is red before the change, for the reason its finding states; each
// control passes.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// solGatedSummary is a summarizer whose first call closes entered, then waits
// until release is closed; a later call returns at once.
type solGatedSummary struct {
	entered, release chan struct{}
	calls            atomic.Int32
}

func (s *solGatedSummary) Summarize(_ context.Context, _ string, text string) (string, string, string, string, error) {
	if s.calls.Add(1) == 1 {
		close(s.entered)
		<-s.release
		return "old title", "OLD SUMMARY: " + text, "", "", nil
	}
	return "new title", "NEW SUMMARY: " + text, "", "", nil
}

// R1. An attempt refined the session and its summary is at the model; a
// newer attempt begins and waits for the session's lines to be sealed. The
// older summary, superseded, must leave the summary status the newer attempt
// owns as it is.
func TestSol2SupersededSummaryDoesNotReleaseNewOwnersStatus(t *testing.T) {
	runParallel(t)
	db := openStore(t, "release.db")
	const id = "20261120080131"
	audio := endedWithRecording(t, db, id)
	sums := &solGatedSummary{entered: make(chan struct{}), release: make(chan struct{})}
	m := NewManager(db, nil, sums, nil, NewDetector(time.Hour), 0)
	m.SetBatchTranscriber(batchTranscriberMock{transcript: "older text"})
	var hold atomic.Bool
	asked := make(chan struct{}, 1)
	m.SetSessionSealedHook(func(string) error {
		if hold.Load() {
			select {
			case asked <- struct{}{}:
			default:
			}
			return errors.New("still unsealed")
		}
		return nil
	})
	defer func() { _ = m.StopBackground(context.Background()) }()
	older := make(chan error, 1)
	go func() { older <- m.RefineSession(context.Background(), id, audio, time.Time{}) }()
	<-sums.entered
	hold.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	newer := make(chan error, 1)
	go func() { newer <- m.RefineSession(ctx, id, audio, time.Time{}) }()
	<-asked
	before, err := db.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if before.SummaryStatus != storage.SummaryRunning {
		t.Fatalf("control: before old returns summary=%s", before.SummaryStatus)
	}
	close(sums.release)
	oldErr := <-older
	after, err := db.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	backlog, err := db.GetSessionsForBackfill()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("older error=%v; newer owns and waits: summary before=%s after=%s; backfill candidates=%v", oldErr, before.SummaryStatus, after.SummaryStatus, backlog)
	cancel()
	t.Logf("the newer attempt, cancelled in its wait, returned %v", <-newer)
	// Control: the older attempt reached its summary and was overtaken there.
	// It committed its refinement before the newer press, so it may return
	// nil for its completed refinement (I7) or report that it was
	// superseded; either way its summary must not be stored.
	if calls := sums.calls.Load(); calls < 1 || strings.Contains(after.Summary, "OLD SUMMARY:") {
		t.Errorf("control: the older attempt was not overtaken at its summary (summarizer calls %d, stored summary %q)", calls, after.Summary)
	}
	if after.SummaryStatus != before.SummaryStatus {
		t.Error("superseded summary wrote pending after a newer refinement began")
	}
}

type rtTextSummaries struct{ calls atomic.Int32 }

func (s *rtTextSummaries) Summarize(_ context.Context, _ string, text string) (string, string, string, string, error) {
	s.calls.Add(1)
	return "title of " + strings.TrimSpace(text), "summary of " + text, "", "", nil
}

// R12. The real end (endCurrentSession) on a real store. The lines stay
// unsealed for longer than the end's summary waits for the refined
// transcript; they are then sealed and the end's refinement publishes. The
// session must then show a summary of its refined transcript: two summarizer
// calls, the second at the refined revision. The control seals them at once,
// within the wait: one summarizer call, at the refined revision.
func TestRTEndSummaryWhenTheSealOutlastsItsWait(t *testing.T) {
	for _, late := range []bool{false, true} {
		// The control's refinement must commit within the wait, also under
		// -race or load, so it waits long; the late case is held through the
		// sealed hook, so its short wait always runs out.
		name, calls, wait := "control-sealed-at-once", int32(1), 10*time.Second
		if late {
			name, calls, wait = "sealed-after-the-summary-wait", 2, 300*time.Millisecond
		}
		t.Run(name, func(t *testing.T) {
			db := openStore(t, "rt-end.db")
			t.Chdir(t.TempDir()) // recorderMock names data/audio/<id>.mp3
			summaries := &rtTextSummaries{}
			manager := NewManager(db, &recorderMock{}, summaries, nil, NewDetector(time.Hour), 0)
			manager.SetRefinementWaitTimeout(wait)
			manager.SetBatchTranscriber(batchTranscriberMock{transcript: "the refined line"})
			var sealed atomic.Bool
			sealed.Store(!late)
			manager.SetSessionSealedHook(func(id string) error {
				path := filepath.Join("data", "audio", id+".mp3")
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					return err
				}
				if err := os.WriteFile(path, []byte("synthetic fixture; no room audio"), 0o600); err != nil {
					return err
				}
				if sealed.Load() {
					return nil
				}
				return errors.New("the roster is not fixed yet")
			})
			t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
			id := endedMeeting(t, manager)
			wait := func(what string, cond func(s *storage.Session) bool) storage.Session {
				deadline := time.Now().Add(20 * time.Second)
				for {
					s, err := db.GetSession(id)
					if err != nil {
						t.Fatal(err)
					}
					if cond(&s) {
						return s
					}
					if time.Now().After(deadline) {
						t.Fatalf("harness: UNKNOWN: %s did not happen; %s %s %q", what, s.RefinementStatus, s.SummaryStatus, s.Title)
					}
					time.Sleep(5 * time.Millisecond)
				}
			}
			if late {
				s := wait("the end's summary", func(s *storage.Session) bool { return s.SummaryStatus == storage.SummaryCompleted })
				t.Logf("unsealed past the wait: refinement=%s summary=%s title=%q", s.RefinementStatus, s.SummaryStatus, s.Title)
				sealed.Store(true)
			}
			wait("the end's refinement", func(s *storage.Session) bool {
				return s.RefinementStatus == storage.RefinementCompleted && s.SummaryStatus == storage.SummaryCompleted
			})
			time.Sleep(time.Second)
			s := wait("nothing", func(*storage.Session) bool { return true })
			var summarized, refined int
			if err := db.DB().QueryRow(`SELECT summarized_revision, refined_revision FROM sessions WHERE id = ?`, id).Scan(&summarized, &refined); err != nil {
				t.Fatal(err)
			}
			t.Logf("after the seal: refinement=%s transcript=%q title=%q summarizer calls=%d summarized revision=%d refined revision=%d", s.RefinementStatus, s.RefinedTranscript, s.Title, summaries.calls.Load(), summarized, refined)
			if !strings.Contains(s.Title, "the refined line") {
				t.Errorf("FAULT: the refined session keeps the summary of its live lines: %q", s.Title)
			}
			if got := summaries.calls.Load(); got != calls {
				t.Errorf("FAULT: the end made %d summarizer calls; want %d", got, calls)
			}
			if summarized != refined {
				t.Errorf("FAULT: the stored summary is of transcript revision %d; the session shows revision %d", summarized, refined)
			}
		})
	}
}
