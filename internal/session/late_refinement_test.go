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
// session ends with no summary of the refined words, or with a speaker map
// keyed by the live words' speaker numbers: whether the summary of the live
// words is still being made when the refinement lands, fails after it, or
// was stored before it. The refinement numbers the voice of "Morning, all."
// 1, where the live words numbered it 0.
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
				sess := session()
				return sess.SpeakerNames == refinedMap && sess.SummaryStatus == storage.SummaryCompleted
			}, describe)
			reads := summarizer.transcripts()
			if len(reads) != 2 || !strings.Contains(reads[0], "Speaker 0: Morning, all.") || !strings.Contains(reads[1], "Speaker 1: Morning, all.") {
				t.Errorf("summaries read %q; want the live words, then the refined words", reads)
			}
		})
	}
}
