package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	recordingname "github.com/sjawhar/ghost-wispr/internal/recording"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// readingSummaries is sessionSummaries that also keeps the text each call
// read.
type readingSummaries struct {
	*sessionSummaries
	mu    sync.Mutex
	texts []string
}

func (s *readingSummaries) note(read ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.texts = append(s.texts, strings.Join(read, " | "))
}

func (s *readingSummaries) read() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.texts)
}

func (s *readingSummaries) Summarize(ctx context.Context, sessionID, text string) (string, string, string, string, error) {
	s.note(text)
	return s.sessionSummaries.Summarize(ctx, sessionID, text)
}

func (s *readingSummaries) SummarizeWithPreset(ctx context.Context, sessionID, text, preset string) (string, string, string, error) {
	s.note(text, preset)
	return s.sessionSummaries.SummarizeWithPreset(ctx, sessionID, text, preset)
}

func (s *readingSummaries) SummarizeReported(ctx context.Context, sessionID, text string) (string, string, string, string, string, error) {
	s.note(text)
	return s.sessionSummaries.SummarizeReported(ctx, sessionID, text)
}

// cutFixture is a session refined from a recording that holds a line to
// delete ("secret."). Its transcriber transcribes the recording as it is:
// "kept. secret." before the cut, "kept." after it, and keeps which it read.
// gate, when set, makes the first transcription of the recording before
// its cut wait until release.
type cutFixture struct {
	id, dir, path string
	store         *storage.SQLiteStore
	pre, cut      []byte
	cutHash       string
	transcriber   batchFunc

	mu      sync.Mutex
	heard   []string
	gate    bool
	held    bool
	entered chan struct{}
	release func()
}

func newCutFixture(t *testing.T, id string) *cutFixture {
	t.Helper()
	at := time.Date(2026, 11, 20, 8, 1, 42, 0, time.UTC)
	f := &cutFixture{id: id, dir: t.TempDir(), pre: []byte("synthetic fixture; no room audio; before the cut"), cut: []byte("synthetic fixture; no room audio; cut")}
	f.store = openResumeStore(t, filepath.Join(t.TempDir(), "cut-owner.db"))
	f.path = endedWithALine(t, f.store, f.dir, id, at)
	if err := os.WriteFile(f.path, f.pre, 0o600); err != nil {
		t.Fatal(err)
	}
	cutFile := filepath.Join(t.TempDir(), "cut.mp3")
	if err := os.WriteFile(cutFile, f.cut, 0o600); err != nil {
		t.Fatal(err)
	}
	var err error
	if f.cutHash, err = recordingname.SHA256(cutFile); err != nil {
		t.Fatal(err)
	}
	f.entered = make(chan struct{})
	releaseCh := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	f.release = func() { releaseOnce.Do(func() { close(releaseCh) }) }
	t.Cleanup(f.release)
	f.transcriber = func(ctx context.Context, p string) (transcribe.BatchResult, error) {
		b, err := os.ReadFile(p)
		if err != nil {
			return transcribe.BatchResult{}, err
		}
		words := []transcribe.TimestampedWord{{Text: "kept.", Start: 0, End: 1}}
		tag := "cut"
		if bytes.Equal(b, f.pre) {
			tag = "before the cut"
			words = append(words, transcribe.TimestampedWord{Text: "secret.", Start: 5, End: 6, Speaker: 1})
		}
		f.mu.Lock()
		f.heard = append(f.heard, tag)
		hold := f.gate && !f.held && tag == "before the cut"
		if hold {
			f.held = true
		}
		f.mu.Unlock()
		if hold {
			enterOnce.Do(func() { close(f.entered) })
			select {
			case <-releaseCh:
			case <-ctx.Done():
			}
		}
		return transcribe.BatchResult{Model: "fixture", Words: words}, nil
	}
	first := session.NewManager(f.store, nil, &sessionSummaries{}, nil, session.NewDetector(time.Hour), 0)
	first.SetBatchTranscriber(f.transcriber)
	if err := first.RefineSession(context.Background(), id, f.path, at); err != nil {
		t.Fatalf("UNKNOWN: the first refinement: %v", err)
	}
	if _, made := summaryMade(t, f.store, id, 10*time.Second); !made {
		t.Fatal("UNKNOWN: the first refinement made no summary")
	}
	_ = first.StopBackground(context.Background())
	f.heard = nil // what the test's passes transcribe
	return f
}

// deleteSecret commits "Delete text and audio" of the line "secret.". Its
// cut of the recording has not run: a stop, or the deletion runner, comes
// after.
func (f *cutFixture) deleteSecret(t *testing.T) {
	t.Helper()
	sess, err := f.store.GetSession(f.id)
	if err != nil {
		t.Fatal(err)
	}
	segments, err := f.store.GetSegments(f.id)
	if err != nil {
		t.Fatal(err)
	}
	var secret *transcribe.Segment
	for i := range segments {
		if strings.Contains(segments[i].Text, "secret") && segments[i].TranscriptRevision == sess.RefinedRevision {
			secret = &segments[i]
		}
	}
	if secret == nil {
		t.Fatalf("UNKNOWN: no refined line holds the word to delete: %+v", segments)
	}
	preHash, err := recordingname.SHA256(f.path)
	if err != nil {
		t.Fatal(err)
	}
	span := storage.DeletedSpan{AudioPath: f.path, Start: secret.StartTime - 0.05, End: secret.EndTime + 0.05, SHA256Before: preHash, SHA256After: f.cutHash}
	if err := f.store.DeleteRefinedSegmentAudio(f.id, secret.ID, sess.RefinedRevision, &span); err != nil {
		t.Fatalf("UNKNOWN: the deletion: %v", err)
	}
	if pending, err := f.store.HasPendingSplice(f.id); err != nil || !pending {
		t.Fatalf("UNKNOWN: after the deletion the cut is pending %t (%v); the case needs it pending", pending, err)
	}
}

// cutPasses are one run's passes over the fixture's store, wired as main
// wires them: the deletion runner, whose cut writes the recording's bytes
// after the cut, and, at a start, the start's recovery of the automatic
// retries.
type cutPasses struct {
	f          *cutFixture
	manager    *session.Manager
	runner     *segmentDeleteRunner
	recovery   *stopRecovery
	summarizer *readingSummaries
}

func (f *cutFixture) passes(t *testing.T, atStart bool) *cutPasses {
	t.Helper()
	p := &cutPasses{f: f, summarizer: &readingSummaries{sessionSummaries: &sessionSummaries{}}}
	if atStart {
		p.recovery = recoverAtStart(f.store)
		if _, err := f.store.RecoverInterruptedSummaries(); err != nil {
			t.Fatal(err)
		}
	}
	p.manager = session.NewManager(f.store, nil, p.summarizer, nil, session.NewDetector(time.Hour), 0)
	t.Cleanup(func() { _ = p.manager.StopBackground(context.Background()) })
	p.manager.SetBatchTranscriber(f.transcriber)
	p.runner = deletionRunnerOf(t, f.store, p.manager, f.dir)
	p.runner.splice = func(_ context.Context, path string, _, _ float64) (string, error) {
		if err := os.WriteFile(path, f.cut, 0o600); err != nil {
			return "", err
		}
		return recordingname.SHA256(path)
	}
	if p.recovery != nil {
		p.recovery.retryRefused = p.runner.automaticRetryRefused
		p.recovery.summarizeOwed = p.runner.summarizeOwedAfterRetry
	}
	return p
}

// deletion runs the deletion's recovery pass: it finishes the pending cut,
// then refines the session (recoverPendingSplices).
func (p *cutPasses) deletion() {
	p.summarizer.setPhase("deletion")
	p.runner.recoverAtStart(context.Background(), nil, newWarningsRegistry())
}

// startRetry starts the start's automatic retries in the background.
func (p *cutPasses) startRetry() {
	p.summarizer.setPhase("retry")
	p.recovery.retry(context.Background(), newWarningsRegistry(), p.runner.retryRefinement)
}

// check fails the test unless the session ends refined from its recording
// after the cut, once, with one summarizer call, and no transcript or
// summarizer call read the deleted word.
func (p *cutPasses) check(t *testing.T) {
	t.Helper()
	f := p.f
	got, made := summaryMade(t, f.store, f.id, 10*time.Second)
	joinCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = p.manager.StopBackground(joinCtx)
	got, _ = f.store.GetSession(f.id)
	var canonical, refined string
	if err := f.store.DB().QueryRow(`SELECT canonical_transcript, refined_transcript FROM sessions WHERE id = ?`, f.id).Scan(&canonical, &refined); err != nil {
		t.Fatal(err)
	}
	onDisk, _ := os.ReadFile(f.path)
	cutPending, _ := f.store.HasPendingSplice(f.id)
	f.mu.Lock()
	transcribed := slices.Clone(f.heard)
	f.mu.Unlock()
	secretReads := 0
	for _, text := range p.summarizer.read() {
		if strings.Contains(text, "secret") {
			secretReads++
		}
	}
	calls := p.summarizer.total(f.id)
	t.Logf("transcribed %q; refinement %q %q, mark %q; summary %q (made %t); summarizer calls %d (%d read the deleted word); transcript %q; recording cut %t; cut pending %t",
		transcribed, got.RefinementStatus, got.RefinementError, resumeOf(t, f.store, f.id), got.SummaryStatus, made, calls, secretReads, canonical, bytes.Equal(onDisk, f.cut), cutPending)
	if strings.Contains(canonical, "secret") || strings.Contains(refined, "secret") {
		t.Errorf("FAULT: the deleted word is back in the transcript: %q", canonical)
	}
	if secretReads > 0 {
		t.Errorf("FAULT: %d summarizer calls read the deleted word", secretReads)
	}
	if len(transcribed) != 1 || transcribed[0] != "cut" {
		t.Errorf("FAULT: refinements transcribed %q; want one, of the recording after its cut", transcribed)
	}
	if calls != 1 {
		t.Errorf("FAULT: %d summarizer calls; want one", calls)
	}
	if got.RefinementStatus != storage.RefinementCompleted || resumeOf(t, f.store, f.id) != "" {
		t.Errorf("FAULT: refinement %q, mark %q; want completed and nothing owed", got.RefinementStatus, resumeOf(t, f.store, f.id))
	}
}

// TestAPendingCutIsRefinedOnceAfterTheCut fails if a session whose
// deletion's cut a stop left pending is refined from its recording before
// the cut, or more than once, or summarized more than once, at the next
// start. A person's Retry refinement of the refined session waited for the
// sealed lines (seal_wait, the refinement still completed), "Delete text
// and audio" of one line committed, and a stop came before its cut. The
// start's deletion recovery owns the session (storage's
// RecoverStaleRefinements owes no automatic retry while a cut is pending):
// it finishes the cut, then refines and summarizes the session once. Rows:
// the order of the deletion recovery and the start's retries. Control: no
// Retry waited, so no retry could be owed.
func TestAPendingCutIsRefinedOnceAfterTheCut(t *testing.T) {
	runParallel(t)
	const id = "20261120080142"
	for _, row := range []string{
		"control: no retry owed",
		"the deletion recovery then the retry",
		"the retry then the deletion recovery",
		"the deletion recovery while the retry transcribes",
		"as main starts them",
	} {
		t.Run(row, func(t *testing.T) {
			f := newCutFixture(t, id)
			if row != "control: no retry owed" {
				// A person's Retry refinement waits for the sealed lines.
				if _, err := f.store.StartRefinement(id, storage.OwesRefinement); err != nil {
					t.Fatalf("UNKNOWN: the Retry's start: %v", err)
				}
			}
			f.deleteSecret(t) // the stop comes before the cut
			p := f.passes(t, true)
			t.Logf("at the start: the retry owns it %t, mark %q", f.store.StartRetryOwns(id), resumeOf(t, f.store, id))
			if f.store.StartRetryOwns(id) || resumeOf(t, f.store, id) != "" {
				t.Errorf("FAULT: the start owes the retry of a session whose cut is pending (mark %q); the deletion recovery owns it", resumeOf(t, f.store, id))
			}
			switch row {
			case "control: no retry owed", "the deletion recovery then the retry":
				p.deletion()
				p.startRetry()
				p.recovery.retries.Wait()
			case "the retry then the deletion recovery":
				p.startRetry()
				p.recovery.retries.Wait()
				p.deletion()
			case "the deletion recovery while the retry transcribes":
				f.mu.Lock()
				f.gate = true
				f.mu.Unlock()
				p.startRetry()
				ended := make(chan struct{})
				go func() { p.recovery.retries.Wait(); close(ended) }()
				select {
				case <-f.entered: // a retry transcribes the recording before its cut
				case <-ended: // the retries ended without it
					f.release()
				case <-time.After(10 * time.Second):
					t.Fatal("UNKNOWN: the retries neither transcribed nor ended")
				}
				p.deletion()
				f.release()
				p.recovery.retries.Wait()
			case "as main starts them":
				p.startRetry()
				p.deletion()
				p.recovery.retries.Wait()
			}
			p.check(t)
		})
	}
}

// TestNoAttemptReadsARecordingWhoseCutIsPending fails if an attempt at a
// session's refinement reads its recording while a deletion's cut of it is
// pending, in the run that made the deletion (storage's StartRefinement and
// ClaimRefinement refuse with ErrSplicePending). A person's press of Retry
// refinement then is refused with that reason, and starts nothing. A
// person's Retry started before the deletion, and waiting to claim, gives
// way when it would claim. The deletion's refinement after its cut refines
// and summarizes the session once.
func TestNoAttemptReadsARecordingWhoseCutIsPending(t *testing.T) {
	runParallel(t)
	const id = "20261120080144"
	for _, row := range []string{
		"a person's press while the cut is pending",
		"a person's Retry started before the deletion claims while the cut is pending",
	} {
		t.Run(row, func(t *testing.T) {
			f := newCutFixture(t, id)
			p := f.passes(t, false)
			ctx := context.Background()
			switch row {
			case "a person's press while the cut is pending":
				f.deleteSecret(t)
				p.summarizer.setPhase("person")
				before, err := f.store.GetSession(id)
				if err != nil {
					t.Fatal(err)
				}
				rest, err := p.runner.pressRetryRefinement(ctx, id)
				if rest != nil {
					rest(ctx)
				}
				after, _ := f.store.GetSession(id)
				t.Logf("the press: %v; mark %q", err, resumeOf(t, f.store, id))
				if !errors.Is(err, storage.ErrSplicePending) || rest != nil || resumeOf(t, f.store, id) != "" || after.RefinementStatus != before.RefinementStatus {
					t.Errorf("FAULT: the press returned %v and started %t (mark %q); want ErrSplicePending and nothing started", err, rest != nil, resumeOf(t, f.store, id))
				}
			case "a person's Retry started before the deletion claims while the cut is pending":
				p.summarizer.setPhase("person")
				press, err := p.runner.startRefinement(ctx, id)
				if err != nil {
					t.Fatalf("UNKNOWN: the Retry's start: %v", err)
				}
				f.deleteSecret(t)
				err = p.runner.retryRefinement(press, id)
				t.Logf("the Retry's attempt: %v", err)
				if !refinementGaveWay(err) || !errors.Is(err, storage.ErrSplicePending) {
					t.Errorf("FAULT: the Retry's attempt ended %v; want it to give way to the deletion's pending cut", err)
				}
			}
			p.deletion()
			p.check(t)
		})
	}
}

// TestARetryALiveCutRefusesLeavesNothingHeld fails if a person's Retry
// refinement that gives way to a deletion's pending cut leaves its session
// marked held, in the run that made the deletion. The Retry waited for the
// sealed lines (seal_wait, the refinement still completed), "Delete text
// and audio" of one line committed, and the Retry's claim came before the
// cut was done (storage's ClaimRefinement refuses it, ErrSplicePending).
// The deletion runner then replaces the recording, marks the cut complete
// and summarizes (deletion_actions.go, after its commit): it refines
// nothing, so nothing would run or clear a mark the Retry left. GC keeps a
// held session's recording, the backfill skips it, and the next start fails
// its completed refinement and owes it a retry. It fails too if the deleted
// word comes back in the transcript or a summarizer call, or a refinement
// reads the recording before its cut. Rows: the Retry claims while the cut
// is pending; it claims after the cut, and refines. Control: no Retry waits.
func TestARetryALiveCutRefusesLeavesNothingHeld(t *testing.T) {
	runParallel(t)
	const id = "20261120080145"
	for _, row := range []string{"control: no Retry waits", "the Retry claims while the cut is pending", "the Retry claims after the cut"} {
		t.Run(row, func(t *testing.T) {
			f := newCutFixture(t, id)
			p := f.passes(t, false)
			ctx := context.Background()
			var press context.Context
			if row != "control: no Retry waits" {
				var err error
				p.summarizer.setPhase("person")
				if press, err = p.runner.startRefinement(ctx, id); err != nil {
					t.Fatalf("UNKNOWN: the Retry's start: %v", err)
				}
				if mark := resumeOf(t, f.store, id); mark != "seal_wait" {
					t.Fatalf("UNKNOWN: the Retry's start left mark %q; the case needs seal_wait", mark)
				}
			}
			f.deleteSecret(t)
			if row == "the Retry claims while the cut is pending" {
				err := p.runner.retryRefinement(press, id)
				t.Logf("the Retry's attempt: %v", err)
				if !refinementGaveWay(err) || !errors.Is(err, storage.ErrSplicePending) {
					t.Errorf("FAULT: the Retry's attempt ended %v; want it to give way to the pending cut", err)
				}
			}
			// The deletion runner after its commit: it replaces the
			// recording, marks the cut complete and summarizes. It holds
			// the cut's span from its commit; PendingSplices lists a cut
			// only while its recording is as before it.
			spans, err := f.store.PendingSplices(f.dir)
			if err != nil || len(spans) != 1 {
				t.Fatalf("UNKNOWN: pending cuts %d (%v); the case needs one", len(spans), err)
			}
			if err := os.WriteFile(f.path, f.cut, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := f.store.MarkSpliceComplete(&spans[0]); err != nil {
				t.Fatal(err)
			}
			sess, err := f.store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			p.summarizer.setPhase("deletion")
			if err := p.runner.summarize(ctx, id, sess.StartedAt); err != nil {
				t.Fatalf("UNKNOWN: the deletion's summary: %v", err)
			}
			if row == "the Retry claims after the cut" {
				p.summarizer.setPhase("person")
				if err := p.runner.retryRefinement(press, id); err != nil {
					t.Errorf("FAULT: the Retry after the cut ended %v; want it to refine the recording after its cut", err)
				}
			}
			joinCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = p.manager.StopBackground(joinCtx)
			got, err := f.store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			var canonical, refined string
			if err := f.store.DB().QueryRow(`SELECT canonical_transcript, refined_transcript FROM sessions WHERE id = ?`, id).Scan(&canonical, &refined); err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			transcribed := slices.Clone(f.heard)
			f.mu.Unlock()
			secretReads := 0
			for _, text := range p.summarizer.read() {
				if strings.Contains(text, "secret") {
					secretReads++
				}
			}
			mark := resumeOf(t, f.store, id)
			t.Logf("transcribed %q; refinement %q %q, mark %q; summary %q; summarizer calls deletion %d, person %d; transcript %q",
				transcribed, got.RefinementStatus, got.RefinementError, mark, got.SummaryStatus, p.summarizer.count("deletion", id), p.summarizer.count("person", id), canonical)
			if strings.Contains(canonical, "secret") || strings.Contains(refined, "secret") || secretReads > 0 {
				t.Errorf("FAULT: the deleted word is back (transcript %q, %d summarizer calls read it)", canonical, secretReads)
			}
			for _, tag := range transcribed {
				if tag != "cut" {
					t.Errorf("FAULT: a refinement read the recording before its cut: %q", transcribed)
				}
			}
			if got.RefinementStatus != storage.RefinementCompleted || mark != "" {
				t.Errorf("FAULT: after the run the refinement is %q and the session keeps mark %q, with no attempt under way; want completed and no mark", got.RefinementStatus, mark)
			}
			// The next start.
			_ = recoverAtStart(f.store)
			next, err := f.store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("at the next start: refinement %q %q, mark %q, the start's retry owns it %t", next.RefinementStatus, next.RefinementError, resumeOf(t, f.store, id), f.store.StartRetryOwns(id))
			if next.RefinementStatus != storage.RefinementCompleted || f.store.StartRetryOwns(id) {
				t.Errorf("FAULT: at the next start the completed refinement reads %q (%s), and the start owes it a retry %t", next.RefinementStatus, next.RefinementError, f.store.StartRetryOwns(id))
			}
		})
	}
}

// TestTheStartsRetryMakesNoSummaryWhileALiveCutIsPending fails if the
// start's automatic retry makes the summary it owes while a deletion's cut
// of the session's recording is pending, in the run that made the deletion
// (storage's StartUnownedSummary). A stop cut off a person's Retry
// refinement, so the start owes the session one automatic retry. Before
// that retry reaches the session, a person's Retry refines it, and "Delete
// text and audio" of one line commits, which leaves the summary pending and
// the cut pending. The retry then cannot claim the refinement, and makes the
// summary it owes (summarizeOwedAfterRetry) only if no other maker owns it:
// the deletion does, after its cut. The deletion runner then replaces the
// recording, marks the cut complete and summarizes, once. The retry makes
// no summarizer call, and no call after the deletion reads the deleted word.
func TestTheStartsRetryMakesNoSummaryWhileALiveCutIsPending(t *testing.T) {
	runParallel(t)
	const id = "20261120080146"
	f := newCutFixture(t, id)
	// A person's Retry refinement waits for the sealed lines; a stop comes.
	if _, err := f.store.StartRefinement(id, storage.OwesRefinement); err != nil {
		t.Fatalf("UNKNOWN: the Retry's start: %v", err)
	}
	p := f.passes(t, true)
	if !f.store.StartRetryOwns(id) {
		t.Fatalf("UNKNOWN: the start's retries %v; the case needs the session's", f.store.StartRetries())
	}
	ctx := context.Background()
	// A person's Retry refines the session before the start's retry
	// reaches it.
	p.summarizer.setPhase("person")
	press, err := p.runner.startRefinement(ctx, id)
	if err != nil {
		t.Fatalf("UNKNOWN: the person's Retry start: %v", err)
	}
	if err := p.runner.retryRefinement(press, id); err != nil {
		t.Fatalf("UNKNOWN: the person's Retry: %v", err)
	}
	refined, err := f.store.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if refined.RefinementStatus != storage.RefinementCompleted || resumeOf(t, f.store, id) != "" {
		t.Fatalf("UNKNOWN: after the person's Retry the refinement is %q and the mark %q; the case needs completed and no mark", refined.RefinementStatus, resumeOf(t, f.store, id))
	}
	f.deleteSecret(t)
	deleted, err := f.store.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	if deleted.SummaryStatus != storage.SummaryPending {
		t.Fatalf("UNKNOWN: after the deletion the summary is %q; the case needs it pending", deleted.SummaryStatus)
	}
	readBefore := len(p.summarizer.read())
	// The start's retry reaches the session while the cut is pending.
	p.startRetry()
	p.recovery.retries.Wait()
	afterRetry := resumeOf(t, f.store, id)
	// The deletion runner after its commit: it replaces the recording,
	// marks the cut complete and summarizes. It holds the cut's span from
	// its commit; PendingSplices lists a cut only while its recording is as
	// before it.
	spans, err := f.store.PendingSplices(f.dir)
	if err != nil || len(spans) != 1 {
		t.Fatalf("UNKNOWN: pending cuts %d (%v); the case needs one", len(spans), err)
	}
	if err := os.WriteFile(f.path, f.cut, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.store.MarkSpliceComplete(&spans[0]); err != nil {
		t.Fatal(err)
	}
	sess, err := f.store.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	p.summarizer.setPhase("deletion")
	if err := p.runner.summarize(ctx, id, sess.StartedAt); err != nil {
		t.Fatalf("UNKNOWN: the deletion's summary: %v", err)
	}
	joinCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = p.manager.StopBackground(joinCtx)
	got, err := f.store.GetSession(id)
	if err != nil {
		t.Fatal(err)
	}
	var canonical string
	if err := f.store.DB().QueryRow(`SELECT canonical_transcript FROM sessions WHERE id = ?`, id).Scan(&canonical); err != nil {
		t.Fatal(err)
	}
	secretReads := 0
	for _, text := range p.summarizer.read()[readBefore:] {
		if strings.Contains(text, "secret") {
			secretReads++
		}
	}
	retryCalls, deletionCalls := p.summarizer.count("retry", id), p.summarizer.count("deletion", id)
	t.Logf("mark after the retry %q; refinement %q, mark %q; summary %q; summarizer calls: person %d, retry %d, deletion %d (%d after the deletion read the deleted word); transcript %q",
		afterRetry, got.RefinementStatus, resumeOf(t, f.store, id), got.SummaryStatus, p.summarizer.count("person", id), retryCalls, deletionCalls, secretReads, canonical)
	if retryCalls != 0 || deletionCalls != 1 {
		t.Errorf("FAULT: the summarizer was called %d times in the retry and %d after the cut; want none in the retry and the deletion's one", retryCalls, deletionCalls)
	}
	if secretReads > 0 || strings.Contains(canonical, "secret") {
		t.Errorf("FAULT: the deleted word is back (transcript %q, %d summarizer calls after the deletion read it)", canonical, secretReads)
	}
	if got.SummaryStatus != storage.SummaryCompleted {
		t.Errorf("FAULT: the summary is %q after the deletion's; want completed", got.SummaryStatus)
	}
}
