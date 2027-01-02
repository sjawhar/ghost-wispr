package main

// Review probes, round 7 (scratch tree only; not for commit). They use the
// round-6 helpers (zz_review_r6_probe_test.go).

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/config"
	recordingname "github.com/sjawhar/ghost-wispr/internal/recording"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// r9Summaries is sessionSummaries that also keeps what each call read and
// runs during, once, inside the first call.
type r9Summaries struct {
	*sessionSummaries
	mu     sync.Mutex
	texts  []string
	during func()
	once   sync.Once
}

func (s *r9Summaries) note(read ...string) {
	s.mu.Lock()
	s.texts = append(s.texts, strings.Join(read, " | "))
	during := s.during
	s.mu.Unlock()
	if during != nil {
		s.once.Do(during)
	}
}

func (s *r9Summaries) read() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.texts)
}

func (s *r9Summaries) Summarize(ctx context.Context, sessionID, text string) (string, string, string, string, error) {
	s.note(text)
	return s.sessionSummaries.Summarize(ctx, sessionID, text)
}

func (s *r9Summaries) SummarizeWithPreset(ctx context.Context, sessionID, a, b string) (string, string, string, error) {
	s.note(a, b)
	return s.sessionSummaries.SummarizeWithPreset(ctx, sessionID, a, b)
}

func (s *r9Summaries) SummarizeReported(ctx context.Context, sessionID, text string) (string, string, string, string, string, error) {
	s.note(text)
	return s.sessionSummaries.SummarizeReported(ctx, sessionID, text)
}

// r9NewStart is r6NewStart with an r9Summaries.
func r9NewStart(t *testing.T, store *storage.SQLiteStore, dir string, transcriber transcribe.BatchTranscriber) (*r6Start, *r9Summaries) {
	t.Helper()
	recovery := recoverAtStart(store)
	if _, err := store.RecoverInterruptedSummaries(); err != nil {
		t.Fatal(err)
	}
	sums := &r9Summaries{sessionSummaries: &sessionSummaries{}}
	manager := session.NewManager(store, nil, sums, nil, session.NewDetector(time.Hour), 0)
	t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
	manager.SetBatchTranscriber(transcriber)
	runner := deletionRunnerOf(t, store, manager, dir)
	recovery.retryRefused = runner.automaticRetryRefused
	recovery.summarizeOwed = runner.summarizeOwedAfterRetry
	return &r6Start{t: t, store: store, recovery: recovery, runner: runner, manager: manager, summarizer: sums.sessionSummaries}, sums
}

// H1: a comma in the audio directory. The recorder names a session's
// recording filepath.Join(audio_dir, <id>.mp3) (internal/audio), and the
// readers split an audio path on commas (recording.Entries). Rows: the audio
// directory without a comma (the control, where every check passes) and
// with one.
func TestReviewR10ProbeACommaInTheAudioDirectory(t *testing.T) {
	const id = "20261120080141"
	at := time.Date(2026, 11, 20, 8, 1, 41, 0, time.UTC)
	for _, name := range []string{"audio", "audio,old"} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), name)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(name, ",") {
				cfgStore, _, err := config.NewStore("")
				if err != nil {
					t.Fatal(err)
				}
				updateErr := cfgStore.Update(func(c *config.Config) { c.AudioDir = dir })
				t.Setenv(config.EnvPrefix+"AUDIO_DIR", dir)
				_, _, loadErr := config.Load("")
				t.Logf("a settings change to %q: %v; a load with %sAUDIO_DIR=%q: %v; the store's audio dir after %q", dir, updateErr, config.EnvPrefix, dir, loadErr, cfgStore.Get().AudioDir)
				if updateErr == nil || !strings.Contains(updateErr.Error(), "comma") {
					t.Errorf("FINDING: a settings change to the comma directory was not refused: %v", updateErr)
				}
				if loadErr == nil || !strings.Contains(loadErr.Error(), "comma") {
					t.Errorf("FINDING: a load with the comma directory was not refused: %v", loadErr)
				}
				if updateErr == nil {
					t.Log("the change was accepted; the rest shows what such a directory breaks")
				} else {
					return
				}
				os.Unsetenv(config.EnvPrefix + "AUDIO_DIR")
			}
			store := openResumeStore(t, filepath.Join(t.TempDir(), "r9.db"))
			endedWithALine(t, store, dir, id, at)
			var mu sync.Mutex
			var opened []string
			transcriber := batchFunc(func(_ context.Context, p string) (transcribe.BatchResult, error) {
				mu.Lock()
				opened = append(opened, p)
				mu.Unlock()
				if _, err := os.ReadFile(p); err != nil {
					return transcribe.BatchResult{}, err
				}
				return transcribe.BatchResult{Model: "fixture", Words: []transcribe.TimestampedWord{{Text: "resumed", Start: 0, End: 1}}}, nil
			})
			s, _ := r9NewStart(t, store, dir, transcriber)
			ctx := context.Background()
			sess, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("audio path %q, entries %q", sess.AudioPath, recordingname.Entries(sess.AudioPath))
			checkErr := s.runner.checkRefinementRecording(ctx, id)
			entryErr := s.runner.automaticRetryRefused(ctx, id)
			set, ensureErr := s.runner.ensureRecordings(ctx, sess)
			t.Logf("Retry refinement's check: %v; the start retry's entry check: %v; a deletion's recordings: %q, %v", checkErr, entryErr, set.Paths, ensureErr)
			s.summarizer.setPhase("end")
			refineErr := s.manager.RefineSession(ctx, id, sess.AudioPath, at)
			got, made := summaryMade(t, store, id, 10*time.Second)
			s.join()
			mu.Lock()
			heard := slices.Clone(opened)
			mu.Unlock()
			t.Logf("the end's refinement: %v; transcriber opened %q; refinement %q %q; summary %q; summarizer calls %d", refineErr, heard, got.RefinementStatus, got.RefinementError, got.SummaryStatus, s.summarizer.total(id))
			if !made || s.summarizer.total(id) != 1 {
				t.Errorf("FINDING: summary %q after %d summarizer calls; want one summary", got.SummaryStatus, s.summarizer.total(id))
			}
			if got.RefinementStatus != storage.RefinementCompleted {
				t.Errorf("FINDING: the refinement is %q (%s); want completed", got.RefinementStatus, got.RefinementError)
			}
			if ensureErr != nil || len(set.Paths) != 1 {
				t.Errorf("FINDING: a deletion's recordings are %q, %v; want the one recording", set.Paths, ensureErr)
			}
			if checkErr != nil || entryErr != nil {
				t.Errorf("FINDING: Retry refinement's check says %v, the start retry's %v; want no refusal", checkErr, entryErr)
			}
		})
	}
}

// H2: the start's deletion recovery finishes a pending splice of a session
// the start's automatic retry owns, then refines it (recoverPendingSplice,
// refineAfterDeletion), with no read of ownership. The state as this branch
// reaches it: a person's Retry refinement of a refined session waits for the
// sealed lines (seal_wait, the refinement still completed), "Delete text and
// audio" of one line commits, and a stop comes before its splice replaces
// the recording. The next start marks the retry owed. Rows: the order of the
// two passes. Control: no Retry was waiting, so no retry is owed. Set
// REVIEW9_H2_BREAK=1 to make the splice leave the recording uncut, a fault
// every row must catch.
func TestReviewR10ProbeARecoveredSpliceOfASessionTheStartsRetryOwns(t *testing.T) {
	const id = "20261120080142"
	at := time.Date(2026, 11, 20, 8, 1, 42, 0, time.UTC)
	pre := []byte("synthetic fixture; no room audio; before the cut")
	cut := []byte("synthetic fixture; no room audio; cut")
	rows := []string{
		"control: no retry owed",
		"the deletion recovery, then the retry",
		"the retry, then the deletion recovery",
		"the deletion recovery while the retry transcribes",
		"as main starts them",
	}
	for _, row := range rows {
		t.Run(row, func(t *testing.T) {
			dir := t.TempDir()
			store := openResumeStore(t, filepath.Join(t.TempDir(), "r9.db"))
			path := endedWithALine(t, store, dir, id, at)
			if err := os.WriteFile(path, pre, 0o600); err != nil {
				t.Fatal(err)
			}
			cutFile := filepath.Join(t.TempDir(), "cut.mp3")
			if err := os.WriteFile(cutFile, cut, 0o600); err != nil {
				t.Fatal(err)
			}
			preHash, err := recordingname.SHA256(path)
			if err != nil {
				t.Fatal(err)
			}
			cutHash, err := recordingname.SHA256(cutFile)
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var heard []string
			gate := false
			enteredPre, releasePre := make(chan struct{}), make(chan struct{})
			var enterOnce, releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releasePre) }) }
			t.Cleanup(release)
			transcriber := batchFunc(func(ctx context.Context, p string) (transcribe.BatchResult, error) {
				b, err := os.ReadFile(p)
				if err != nil {
					return transcribe.BatchResult{}, err
				}
				words := []transcribe.TimestampedWord{{Text: "kept.", Start: 0, End: 1}}
				tag := "cut"
				if bytes.Equal(b, pre) {
					tag = "before the cut"
					words = append(words, transcribe.TimestampedWord{Text: "secret.", Start: 5, End: 6, Speaker: 1})
				}
				mu.Lock()
				heard = append(heard, tag)
				hold := gate && tag == "before the cut"
				mu.Unlock()
				if hold {
					enterOnce.Do(func() { close(enteredPre) })
					select {
					case <-releasePre:
					case <-ctx.Done():
					}
				}
				return transcribe.BatchResult{Model: "fixture", Words: words}, nil
			})

			// Before the stop: the session is refined, with a line to delete.
			first := session.NewManager(store, nil, &sessionSummaries{}, nil, session.NewDetector(time.Hour), 0)
			first.SetBatchTranscriber(transcriber)
			if err := first.RefineSession(context.Background(), id, path, at); err != nil {
				t.Fatalf("UNKNOWN: the first refinement: %v", err)
			}
			if _, made := summaryMade(t, store, id, 10*time.Second); !made {
				t.Fatal("UNKNOWN: the first refinement made no summary")
			}
			_ = first.StopBackground(context.Background())
			sess, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			segments, err := store.GetSegments(id)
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
			if row != "control: no retry owed" {
				// A person's Retry refinement waits for the sealed lines.
				if _, err := store.StartRefinement(id, storage.OwesRefinement); err != nil {
					t.Fatalf("UNKNOWN: the Retry's start: %v", err)
				}
			}
			// "Delete text and audio" commits; the stop comes before its splice.
			span := storage.DeletedSpan{AudioPath: path, Start: secret.StartTime - 0.05, End: secret.EndTime + 0.05, SHA256Before: preHash, SHA256After: cutHash}
			if err := store.DeleteRefinedSegmentAudio(id, secret.ID, sess.RefinedRevision, &span); err != nil {
				t.Fatalf("UNKNOWN: the deletion: %v", err)
			}

			s, sums := r9NewStart(t, store, dir, transcriber)
			s.runner.splice = func(_ context.Context, p string, _, _ float64) (string, error) {
				if os.Getenv("REVIEW9_H2_BREAK") == "1" {
					return cutHash, nil
				}
				if err := os.WriteFile(p, cut, 0o600); err != nil {
					return "", err
				}
				return recordingname.SHA256(p)
			}
			owned := store.StartRetryOwns(id)
			pending, err := store.PendingSplices(dir)
			if err != nil {
				t.Fatal(err)
			}
			resume, _, _ := r6Revisions(t, store, id)
			t.Logf("at the start: the retry owns it %t, resume %q, pending splices %d", owned, resume, len(pending))
			if len(pending) != 1 {
				t.Fatal("UNKNOWN: the start is not the state under test: no pending cut")
			}
			if owned || resume != "" {
				t.Errorf("FINDING: the start owes the retry of a session whose cut is pending (owned %t, mark %q)", owned, resume)
			}
			mu.Lock()
			heard = nil
			mu.Unlock()
			ctx := context.Background()
			switch row {
			case "control: no retry owed", "the deletion recovery, then the retry":
				s.deletion()
				s.retry(ctx)
			case "the retry, then the deletion recovery":
				s.retry(ctx)
				s.deletion()
			case "the deletion recovery while the retry transcribes":
				mu.Lock()
				gate = true
				mu.Unlock()
				s.summarizer.setPhase("retry")
				s.recovery.retry(ctx, newWarningsRegistry(), s.runner.retryRefinement)
				ended := make(chan struct{})
				go func() { s.recovery.retries.Wait(); close(ended) }()
				select {
				case <-enteredPre:
					t.Log("a retry transcribes the recording before its cut")
				case <-ended:
					t.Log("the retries ended without transcribing it")
					release()
				case <-time.After(10 * time.Second):
					t.Fatal("UNKNOWN: the retries neither transcribed nor ended")
				}
				s.deletion()
				release()
				s.recovery.retries.Wait()
			case "as main starts them":
				s.summarizer.setPhase("retry")
				s.recovery.retry(ctx, newWarningsRegistry(), s.runner.retryRefinement)
				s.deletion()
				s.recovery.retries.Wait()
			}
			got, made := summaryMade(t, store, id, 10*time.Second)
			s.join()
			got, _ = store.GetSession(id)
			var canonical, refined string
			if err := store.DB().QueryRow(`SELECT canonical_transcript, refined_transcript FROM sessions WHERE id = ?`, id).Scan(&canonical, &refined); err != nil {
				t.Fatal(err)
			}
			onDisk, _ := os.ReadFile(path)
			splicePending, _ := store.HasPendingSplice(id)
			mu.Lock()
			transcribed := slices.Clone(heard)
			mu.Unlock()
			read := sums.read()
			secretReads := 0
			for _, text := range read {
				if strings.Contains(text, "secret") {
					secretReads++
				}
			}
			t.Logf("transcribed %q; refinement %q %q; summary %q (made %t); summarizer calls %v, total %d, %d of them read the deleted word; transcript %q; recording cut %t; splice pending %t",
				transcribed, got.RefinementStatus, got.RefinementError, got.SummaryStatus, made, s.counts(id), s.summarizer.total(id), secretReads, canonical, bytes.Equal(onDisk, cut), splicePending)
			if strings.Contains(canonical, "secret") || strings.Contains(refined, "secret") {
				t.Errorf("FINDING: the deleted word is back in the transcript: %q", canonical)
			}
			if secretReads > 0 {
				t.Errorf("FINDING: %d summarizer calls read the deleted word", secretReads)
			}
			if len(transcribed) != 1 || transcribed[0] != "cut" {
				t.Errorf("FINDING: refinements transcribed %q; want one, of the cut recording", transcribed)
			}
			if n := s.summarizer.total(id); n != 1 {
				t.Errorf("FINDING: %d summarizer calls %v; want one", n, s.counts(id))
			}
		})
	}
}

// H3: a person's press inside the summary the start's retry owes. The retry's
// entry check refuses it (the recording is on neither the unit nor Drive),
// so it drops its mark and makes the owed summary (summarizeOwedAfterRetry).
// The press brings the recording back and starts its attempt
// (pressRetryRefinement's start), then refines after the retry's pass (its
// rest). Rows: the press after the retry's reads (the session, and from
// b7ac6f8b RefinementStartHolds) and before its summary's start; and while
// its summary call runs. Control: no press.
func TestReviewR10ProbeAPressInsideTheRetrysOwedSummary(t *testing.T) {
	const id = "20261120080143"
	at := time.Date(2026, 11, 20, 8, 1, 43, 0, time.UTC)
	rows := []string{"control: no press", "the press after the retry's reads, before its summary's start", "the press while the retry's summary call runs"}
	for _, row := range rows {
		t.Run(row, func(t *testing.T) {
			dir := t.TempDir()
			store := openResumeStore(t, filepath.Join(t.TempDir(), "r9.db"))
			path := endedWithALine(t, store, dir, id, at)
			cutOffRefinement(t, store, id, path)
			saved, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			heard := &transcriptions{}
			s, sums := r9NewStart(t, store, dir, heard)
			ctx := context.Background()
			var rest func(context.Context)
			var pressErr error
			pressed := false
			press := func() {
				pressed = true
				if err := os.WriteFile(path, saved, 0o600); err != nil {
					t.Error(err)
				}
				rest, pressErr = s.runner.pressRetryRefinement(ctx, id)
			}
			var ran *bool
			switch row {
			case "the press after the retry's reads, before its summary's start":
				ran = s.inRetrysWindow(press)
			case "the press while the retry's summary call runs":
				sums.during = func() {
					done := make(chan struct{})
					go func() { defer close(done); press() }()
					select {
					case <-done:
					case <-time.After(10 * time.Second):
						t.Error("UNKNOWN: the press did not return inside the summary call")
					}
				}
			}
			s.retry(ctx)
			afterRetry, err := store.GetSession(id)
			if err != nil {
				t.Fatal(err)
			}
			_, revisionAfterRetry, _ := r6Revisions(t, store, id)
			if rest != nil {
				s.summarizer.setPhase("person")
				rest(ctx)
			}
			got, made := summaryMade(t, store, id, 10*time.Second)
			s.join()
			got, _ = store.GetSession(id)
			resume, summarized, refined := r6Revisions(t, store, id)
			t.Logf("press %t: %v (started %t); after the retry: summary %q of revision %d; at the end: transcribed %v, refinement %q resume %q, summary %q (revision %d, refined %d); calls %v",
				pressed, pressErr, rest != nil, afterRetry.SummaryStatus, revisionAfterRetry, heard.list(), got.RefinementStatus, resume, got.SummaryStatus, summarized, refined, s.counts(id))
			if row != "control: no press" {
				if ran != nil && !*ran {
					t.Fatal("UNKNOWN: the retry made no owed summary, so the window never came")
				}
				if rest == nil {
					t.Fatalf("UNKNOWN: the press started nothing: %v", pressErr)
				}
				if got.RefinementStatus != storage.RefinementCompleted || summarized != refined {
					t.Errorf("FINDING: refinement %q; the summary is of revision %d, the refined one %d", got.RefinementStatus, summarized, refined)
				}
			}
			if !made {
				t.Fatalf("UNKNOWN: summary %q; none made", got.SummaryStatus)
			}
			if n := s.summarizer.total(id); n != 1 {
				t.Errorf("FINDING: %d summarizer calls %v; want one (the retry's summary was stored: %t)", n, s.counts(id), afterRetry.SummaryStatus == storage.SummaryCompleted)
			}
		})
	}
}

// Live flow, no stop: a person's Retry refinement waits for the sealed lines
// (seal_wait), "Delete text and audio" of one line commits, and the deletion
// runner replaces the recording, marks the cut complete and summarizes
// (deletion_actions.go DeleteRefinedAudio, after its commit). Rows: no Retry
// waits (control); the Retry's attempt claims between the deletion's commit
// and the cut's end; it claims after the cut. Then the next start.
func TestReviewR10ProbeALiveDeletionUnderAWaitingRetry(t *testing.T) {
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
			}
			markAfterPress := resumeOf(t, f.store, id)
			f.deleteSecret(t)
			var pressErr error
			if row == "the Retry claims while the cut is pending" {
				pressErr = p.runner.retryRefinement(press, id)
			}
			// The deletion runner after its commit: rename, cut complete, summarize.
			// The span is read before the rename (PendingSplices completes a
			// span whose recording already holds the cut bytes).
			spans, err := f.store.PendingSplices(f.dir)
			if err != nil || len(spans) != 1 {
				t.Fatalf("UNKNOWN: pending cuts %d (%v)", len(spans), err)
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
				pressErr = p.runner.retryRefinement(press, id)
			}
			joinCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = p.manager.StopBackground(joinCtx)
			got, _ := f.store.GetSession(id)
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
			t.Logf("mark after the press %q; the Retry's attempt: %v; transcribed %q; refinement %q %q, mark %q; summary %q; summarizer calls deletion %d, person %d, %d read the deleted word; transcript %q",
				markAfterPress, pressErr, transcribed, got.RefinementStatus, got.RefinementError, mark, got.SummaryStatus,
				p.summarizer.count("deletion", id), p.summarizer.count("person", id), secretReads, canonical)
			if strings.Contains(canonical, "secret") || strings.Contains(refined, "secret") || secretReads > 0 {
				t.Errorf("FINDING: the deleted word is back (transcript %q, %d summarizer reads)", canonical, secretReads)
			}
			for _, tag := range transcribed {
				if tag != "cut" {
					t.Errorf("FINDING: a refinement read the recording before its cut: %q", transcribed)
				}
			}
			if mark != "" {
				t.Errorf("FINDING: after the run the session keeps mark %q, with no attempt under way", mark)
			}
			// The next start.
			_ = recoverAtStart(f.store)
			next, _ := f.store.GetSession(id)
			warnings, _ := f.store.RefinementWarnings()
			warned := strings.Contains(fmt.Sprintf("%+v", warnings), id)
			t.Logf("at the next start: refinement %q %q, mark %q, the start's retry owns it %t, a refinement warning %t", next.RefinementStatus, next.RefinementError, resumeOf(t, f.store, id), f.store.StartRetryOwns(id), warned)
			if next.RefinementStatus != storage.RefinementCompleted || f.store.StartRetryOwns(id) {
				t.Errorf("FINDING: at the next start the completed refinement reads %q (%s), and the start owes a retry %t", next.RefinementStatus, next.RefinementError, f.store.StartRetryOwns(id))
			}
		})
	}
}
