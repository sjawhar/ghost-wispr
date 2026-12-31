package main

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// endWritingStore is the record, whose first session end waits for release
// before it writes, after closing writing.
type endWritingStore struct {
	*storage.SQLiteStore
	writing, release chan struct{}
	once             sync.Once
}

func (s *endWritingStore) EndSession(id string, endedAt time.Time, audioPath, queueEvent string) error {
	s.once.Do(func() {
		close(s.writing)
		<-s.release
	})
	return s.SQLiteStore.EndSession(id, endedAt, audioPath, queueEvent)
}

// countedStream is the live stream over the audio a test captures, with no
// lag: a word at into the stream was captured at into the capture.
type countedStream struct {
	mu   sync.Mutex
	said time.Duration
}

func (s *countedStream) Captured() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.said
}

func (s *countedStream) CapturedSince(at time.Duration) time.Duration {
	return max(s.Captured()-at, 0)
}

func (*countedStream) CapturedBefore(at time.Duration) time.Duration { return at }

func (*countedStream) MaxBehind() time.Duration { return time.Minute }

// endSignalled is the session manager, whose session-ended hook also sends
// each session it told of to ended.
type endSignalled struct {
	*session.Manager
	ended chan<- string
}

func (m endSignalled) SetSessionEndedHook(hook func(string)) {
	m.Manager.SetSessionEndedHook(func(id string) {
		hook(id)
		m.ended <- id
	})
}

// spokenResult is a final Deepgram result that ends its speech, of words
// from start into the live stream, each 0.3 s long and 0.1 s apart.
func spokenResult(start float64, words ...string) *api.MessageResponse {
	speaker := 0
	alt := api.Alternative{Transcript: strings.Join(words, " ")}
	for i, w := range words {
		at := start + 0.4*float64(i)
		alt.Words = append(alt.Words, api.Word{Word: w, PunctuatedWord: w, Start: at, End: at + 0.3, Speaker: &speaker})
	}
	return &api.MessageResponse{Type: "Results", IsFinal: true, SpeechFinal: true, Start: start, Channel: api.Channel{Alternatives: []api.Alternative{alt}}}
}

// TestTheVoiceKeepsWordsHeardAfterAClosedRecordingWithTheNextMeeting fails
// if, with the voice as startVoice builds it, the session hooks as main wires
// them and the transcript callback handing on each result, a final captured
// after a meeting's recording closed, heard while that meeting's end is
// written, is missing from the seed of the next meeting's first conversation:
// the ended meeting's end dropped it, although the next meeting stores it.
// The control is a final captured before the close, heard in the same
// window: the next meeting does not store it, and the seed lacks it.
func TestTheVoiceKeepsWordsHeardAfterAClosedRecordingWithTheNextMeeting(t *testing.T) {
	runParallel(t)
	dir := t.TempDir()
	db, err := storage.NewSQLiteStore(filepath.Join(dir, "record.db"))
	if err != nil {
		t.Fatal(err)
	}
	store := &endWritingStore{SQLiteStore: db, writing: make(chan struct{}), release: make(chan struct{})}
	var released sync.Once
	release := func() { released.Do(func() { close(store.release) }) }
	recorder := audio.NewRecorder(dir)
	manager := session.NewManager(store, recorder, nil, nil, session.NewDetector(time.Hour), 0)
	stream := &countedStream{}
	manager.SetLiveStream(stream)
	t.Cleanup(func() {
		release()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = manager.ForceEndSession(ctx)
		_ = manager.StopBackground(ctx)
		_ = db.Close()
	})
	mic := recorder.Writer(io.Discard)
	say := func(seconds int) {
		t.Helper()
		stream.mu.Lock()
		stream.said += time.Duration(seconds) * time.Second
		stream.mu.Unlock()
		if _, err := mic.Write(make([]byte, seconds*16000*2)); err != nil {
			t.Fatal(err)
		}
	}

	output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return nil, 0, context.Canceled }})
	t.Cleanup(func() { _ = output.Close() })
	opened := make(chan *voice.Start, 4)
	ended := make(chan string, 8)
	var link voiceLink
	wireVoiceSessionHooks(endSignalled{Manager: manager, ended: ended}, &link)
	if err := startVoice(&voiceDeps{
		output: output, tap: voice.NewTap(), link: &link,
		live:    func() (voice.Voice, error) { return loopVoice{opened: opened}, nil },
		enabled: func() bool { return true }, wakePhrases: []string{"Wispr"},
		session: manager.SettledSession, mark: manager.SessionMark, ofStart: manager.SessionOfStart,
		red: func() bool { return true }, notify: func(string, string) {},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(link.Close)
	callback := transcriptCallback{manager: manager, voice: &link}
	hear := func(mr *api.MessageResponse) {
		t.Helper()
		if err := callback.Message(mr); err != nil {
			t.Fatal(err)
		}
	}

	say(2)
	hear(spokenResult(0.5, "Opening", "words."))
	first := manager.SettledSession()
	if first == "" {
		t.Fatal("the first words started no meeting")
	}
	say(2) // the recording closes at 4 s
	done := make(chan error, 1)
	go func() { done <- manager.ForceEndSession(context.Background()) }()
	select {
	case <-store.writing:
	case <-time.After(time.Minute):
		t.Fatalf("the end of %s did not begin writing", first)
	}
	say(2)
	hear(spokenResult(3.0, "BEFORE-CLOSE", "words."))
	hear(spokenResult(4.5, "AFTER-CLOSE", "words."))
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the end of %s: %v", first, err)
		}
	case <-time.After(time.Minute):
		t.Fatalf("the end of %s did not finish", first)
	}
	select {
	case id := <-ended:
		if id != first {
			t.Fatalf("the voice was told %s ended, want %s", id, first)
		}
	case <-time.After(time.Minute):
		t.Fatalf("the voice was not told %s ended", first)
	}
	next := manager.SettledSession()
	if next == "" || next == first {
		t.Fatalf("no meeting opened after %s ended (current %q)", first, next)
	}
	segments, err := db.GetSegments(next)
	if err != nil {
		t.Fatal(err)
	}
	var stored []string
	for _, s := range segments {
		stored = append(stored, s.Text)
	}
	if text := strings.Join(stored, " "); !strings.Contains(text, "AFTER-CLOSE") || strings.Contains(text, "BEFORE-CLOSE") {
		t.Fatalf("the next meeting %s stores %q; want the words captured after %s's recording closed, and none from before", next, text, first)
	}

	say(2)
	hear(spokenResult(6.2, "Wispr,", "what", "was", "said?"))
	var start *voice.Start
	select {
	case start = <-opened:
	case <-time.After(time.Minute):
		t.Fatal("the wake opened no session of the voice")
	}
	var recent []string
	for _, turn := range start.Seed.Recent {
		recent = append(recent, turn.Text)
	}
	seed := strings.Join(recent, " | ")
	if !strings.Contains(seed, "AFTER-CLOSE") {
		t.Errorf("the voice's first session in %s was seeded with %q; the end of %s dropped the words captured after its recording closed, which %s stores", next, seed, first, next)
	}
	if strings.Contains(seed, "BEFORE-CLOSE") {
		t.Errorf("control: the voice's first session in %s was seeded with %q, words captured before %s's recording closed", next, seed, first)
	}
}
