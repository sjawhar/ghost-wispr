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
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

// releasedTranscriber answers each transcription with result once release
// is closed.
type releasedTranscriber struct {
	release chan struct{}
	result  transcribe.BatchResult
}

func (g releasedTranscriber) Transcribe(ctx context.Context, _ string) (transcribe.BatchResult, error) {
	select {
	case <-g.release:
		return g.result, nil
	case <-ctx.Done():
		return transcribe.BatchResult{}, ctx.Err()
	}
}

// mapSummarizer answers each summary with the speaker map, or the error,
// answer gives the transcript it reads, keeping each transcript.
type mapSummarizer struct {
	answer func(call int, transcript string) (string, error)

	mu    sync.Mutex
	reads []string
}

func (s *mapSummarizer) Summarize(_ context.Context, _, transcript string) (string, string, string, string, error) {
	s.mu.Lock()
	s.reads = append(s.reads, transcript)
	call := len(s.reads)
	s.mu.Unlock()
	names, err := s.answer(call, transcript)
	return "Standup", "We agreed to ship.", "default", names, err
}

func (s *mapSummarizer) transcripts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.reads...)
}

// eventually fails the test unless done holds within ten seconds, then
// names the state it last read (state).
func eventually(t *testing.T, done func() bool, state func() string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("not reached in 10 s: %s", state())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestALateRefinementOwesTheSessionANewSummary fails if, for a session in no
// meeting whose refinement lands after its summary read the live words, the
// owed-summary pass (SummarizeOwed) does not make a summary of the refined
// words, or the session keeps a speaker map keyed by the live words' speaker
// numbers: whether the summary of the live words is still being made when
// the refinement lands, fails after it, or was stored before it. The
// refinement numbers the voice of "Morning, all." 1, where the live words
// numbered it 0.
func TestALateRefinementOwesTheSessionANewSummary(t *testing.T) {
	const (
		liveMap    = `{"0":{"name":"Wen","confidence":"mentioned"}}`
		refinedMap = `{"1":{"name":"Wen","confidence":"mentioned"}}`
	)
	for _, tc := range []struct {
		name string
		// duringSummary releases the refinement inside the first summary,
		// which then answers failed if it fails; otherwise the test
		// releases it once that summary is stored.
		duringSummary, fails bool
	}{
		{"the summary of the live words is being made", true, false},
		{"the summary of the live words fails after the refinement", true, true},
		{"the summary of the live words was stored", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			recording := filepath.Join(t.TempDir(), "recording.mp3")
			release := make(chan struct{})
			words := timedWords(0, "Morning, all.")
			for i := range words {
				words[i].Speaker = 1
			}
			ship := timedWords(1, "Ship it.")
			transcriber := releasedTranscriber{release: release, result: refinementResult("nova-3", words, ship)}
			var sessionID string
			refined := func() bool {
				_, status, err := store.GetRefinement(sessionID)
				return err == nil && status == storage.RefinementCompleted
			}
			summarizer := &mapSummarizer{answer: func(call int, transcript string) (string, error) {
				if call > 1 {
					return refinedMap, nil
				}
				if tc.duringSummary {
					close(release)
					for deadline := time.Now().Add(10 * time.Second); !refined() && time.Now().Before(deadline); {
						time.Sleep(20 * time.Millisecond)
					}
				}
				if tc.fails {
					return "", errors.New("summarize: model unavailable (503)")
				}
				return liveMap, nil
			}}
			manager := NewManager(store, &recorderMock{recordingPath: recording}, summarizer, nil, NewDetector(time.Hour), 0)
			manager.SetBatchTranscriber(transcriber)
			manager.SetRefinementWaitTimeout(10 * time.Millisecond)
			t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })

			started := time.Now().UTC()
			if err := manager.ensureSessionStarted(started); err != nil {
				t.Fatal(err)
			}
			sessionID = manager.currentSession()
			for _, segment := range []transcribe.Segment{
				{Speaker: 0, Text: "Morning, all.", StartTime: 0, EndTime: 1, Timestamp: started},
				{Speaker: 0, Text: "Ship it.", StartTime: 1, EndTime: 2, Timestamp: started.Add(time.Second)},
			} {
				if err := store.AppendSegment(sessionID, segment); err != nil {
					t.Fatal(err)
				}
			}
			if err := manager.endCurrentSession(context.Background()); err != nil {
				t.Fatal(err)
			}
			session := func() storage.Session {
				t.Helper()
				sess, err := store.GetSession(sessionID)
				if err != nil {
					t.Fatal(err)
				}
				return sess
			}
			describe := func() string {
				sess := session()
				return "summary " + sess.SummaryStatus + ", map " + sess.SpeakerNames + ", summaries read " + strings.Join(summarizer.transcripts(), " | ")
			}
			if !tc.duringSummary {
				eventually(t, func() bool { return session().SpeakerNames == liveMap }, describe)
				close(release)
			}
			eventually(t, func() bool {
				return refined() && session().SummaryStatus != storage.SummaryRunning
			}, describe)
			if got := session().SpeakerNames; got == liveMap {
				t.Errorf("after the refinement the session keeps the live words' map %s", got)
			}

			manager.SummarizeOwed(context.Background())
			if sess := session(); sess.SpeakerNames != refinedMap || sess.SummaryStatus != storage.SummaryCompleted {
				t.Errorf("after the owed-summary pass: %s; want map %s, completed", describe(), refinedMap)
			}
			reads := summarizer.transcripts()
			if len(reads) != 2 || !strings.Contains(reads[0], "Speaker 0: Morning, all.") || !strings.Contains(reads[1], "Speaker 1: Morning, all.") {
				t.Errorf("summaries read %q; want the live words, then the refined words", reads)
			}
		})
	}
}

// TestTheOwedSummaryPassMakesASummaryAnotherRunLeftOwed fails if the
// owed-summary pass (SummarizeOwed) starts a summary while another run's
// summary of the session runs, or does not make the owed summary of the
// refined words once that run, which read the live words, was refused and
// put back to pending; or if, with no summarizer, it changes the session's
// summary at all.
func TestTheOwedSummaryPassMakesASummaryAnotherRunLeftOwed(t *testing.T) {
	const (
		liveMap    = `{"0":{"name":"Wen","confidence":"mentioned"}}`
		refinedMap = `{"1":{"name":"Wen","confidence":"mentioned"}}`
	)
	store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "ghost-wispr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	started := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	if err := store.CreateSession("s", started); err != nil {
		t.Fatal(err)
	}
	for _, segment := range []transcribe.Segment{
		{Speaker: 0, Text: "Morning, all.", StartTime: 0, EndTime: 1, Timestamp: started},
		{Speaker: 1, Text: "Ship it.", StartTime: 1, EndTime: 2, Timestamp: started.Add(time.Second)},
	} {
		if err := store.AppendSegment("s", segment); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.EndSession("s", started.Add(5*time.Minute), "s.mp3", ""); err != nil {
		t.Fatal(err)
	}
	read := func() storage.SummaryRead {
		t.Helper()
		_, _, read, err := store.CanonicalizeForSummary("s")
		if err != nil {
			t.Fatal(err)
		}
		return read
	}
	if err := store.UpdateSummaryAtRead("s", "Standup", "We agreed to ship.", storage.SummaryCompleted, "default", liveMap, "", read()); err != nil {
		t.Fatal(err)
	}
	other, err := store.StartSummary("s")
	if err != nil {
		t.Fatal(err)
	}
	otherRead := read()
	words := []storage.RefinedWord{
		{RecordingPath: "s.mp3", RecordingSHA256: "hs", Ordinal: 0, Text: "Morning,", Speaker: 1, Start: 0, End: 0.5},
		{RecordingPath: "s.mp3", RecordingSHA256: "hs", Ordinal: 1, Text: "all.", Speaker: 1, Start: 0.5, End: 1},
		{RecordingPath: "s.mp3", RecordingSHA256: "hs", Ordinal: 2, Text: "Ship", Speaker: 0, Start: 1, End: 1.5},
		{RecordingPath: "s.mp3", RecordingSHA256: "hs", Ordinal: 3, Text: "it.", Speaker: 0, Start: 1.5, End: 2},
	}
	if _, err := store.PublishRefinementAtGeneration("s", storage.RefinedTranscript(words), "nova-3", words, storage.BuildRefinedSegments(words), 0); err != nil {
		t.Fatal(err)
	}
	summarizer := &mapSummarizer{answer: func(int, string) (string, error) { return refinedMap, nil }}
	manager := NewManager(store, nil, summarizer, nil, nil, 0)
	idle := NewManager(store, nil, nil, nil, nil, 0)
	t.Cleanup(func() {
		_ = manager.StopBackground(context.Background())
		_ = idle.StopBackground(context.Background())
	})
	session := func() storage.Session {
		t.Helper()
		sess, err := store.GetSession("s")
		if err != nil {
			t.Fatal(err)
		}
		return sess
	}

	manager.SummarizeOwed(context.Background())
	if reads := summarizer.transcripts(); len(reads) != 0 {
		t.Errorf("the pass summarized %q while another run's summary runs", reads)
	}
	if err := store.UpdateSummaryAtClaim("s", "Standup", "We agreed to ship.", storage.SummaryCompleted, "default", liveMap, "",
		storage.SummaryClaim{Generation: otherRead.Generation, Revision: otherRead.Revision, Attempt: other}); !errors.Is(err, storage.ErrSummaryRevisionMoved) {
		t.Fatalf("control: the other run's summary of the live words: %v, want ErrSummaryRevisionMoved", err)
	}
	if _, err := store.ReleaseSummary("s", other); err != nil {
		t.Fatal(err)
	}

	idle.SummarizeOwed(context.Background())
	if sess := session(); sess.SummaryStatus != storage.SummaryPending || sess.Summary != "We agreed to ship." {
		t.Errorf("after the pass with no summarizer, summary %s %q; want it pending, unchanged", sess.SummaryStatus, sess.Summary)
	}

	manager.SummarizeOwed(context.Background())
	reads := summarizer.transcripts()
	if len(reads) != 1 || !strings.Contains(reads[0], "Speaker 1: Morning, all.") {
		t.Errorf("the pass summarized %q; want the refined words once", reads)
	}
	if sess := session(); sess.SpeakerNames != refinedMap || sess.SummaryStatus != storage.SummaryCompleted {
		t.Errorf("after the pass, map %s, summary %s; want %s, completed", sess.SpeakerNames, sess.SummaryStatus, refinedMap)
	}
	if owed, err := store.OwedSummaries(); err != nil || len(owed) != 0 {
		t.Errorf("owed summaries after the pass = %v, %v; want none", owed, err)
	}
}
