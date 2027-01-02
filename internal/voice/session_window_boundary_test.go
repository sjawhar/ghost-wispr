package voice

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
)

// savingRecorder is a recorder whose end holds until the test lets it go,
// as a slow save of the recording does: the session manager has closed the
// recording but has not finished its end, so its mark still names the
// meeting.
type savingRecorder struct {
	closed  chan struct{}
	release chan struct{}
	mu      sync.Mutex
	shut    bool
	once    sync.Once
}

func (r *savingRecorder) StartSession(string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.shut = false
	return nil
}

func (r *savingRecorder) StartTestSession(id string) error { return r.StartSession(id) }

func (r *savingRecorder) EndSession(string) (string, error) {
	r.mu.Lock()
	r.shut = true
	r.mu.Unlock()
	r.once.Do(func() { close(r.closed); <-r.release })
	return "test.wav", nil
}

func (*savingRecorder) DiscardUnsaved() string    { return "" }
func (*savingRecorder) HoldPreroll(time.Duration) {}
func (*savingRecorder) ReleasePreroll()           {}
func (*savingRecorder) SetLookback(time.Duration) {}
func (*savingRecorder) Pending() time.Duration    { return 0 }

func (r *savingRecorder) SinceClose() (time.Duration, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return time.Second, r.shut
}

// finalMessage is a speech-final result of text whose first word starts at
// at seconds.
func finalMessage(t *testing.T, text string, at float64) *api.MessageResponse {
	t.Helper()
	var words []string
	for i, w := range strings.Fields(text) {
		words = append(words, fmt.Sprintf(`{"word":%q,"punctuated_word":%q,"start":%f,"end":%f,"speaker":0}`, w, w, at+float64(i)*.2, at+float64(i)*.2+.15))
	}
	var m api.MessageResponse
	raw := fmt.Sprintf(`{"type":"Results","is_final":true,"speech_final":true,"start":%f,"channel":{"alternatives":[{"transcript":%q,"words":[%s]}]}}`, at, text, strings.Join(words, ","))
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	return &m
}

// TestAWordSaidWhileTheRecordingIsSavedOutlivesAnOlderMeetingsEvent records
// what the loop does at a boundary it cannot see; it is not a goal. While the
// current meeting's recording is being saved, the session manager's mark
// still names that meeting, and a word said then is stored in the next
// meeting. The loop cannot tell that word from the current meeting's own, so
// an end, delete or line delete of an older meeting keeps it, as it keeps the
// current meeting's words, and a wake in that window seeds the current
// meeting's conversation with it. Without such an event the seed has it too,
// and the next meeting stores it, in every row. A change that places such
// words by the meeting that stores them changes this test.
func TestAWordSaidWhileTheRecordingIsSavedOutlivesAnOlderMeetingsEvent(t *testing.T) {
	const older = "20000101000000" // a meeting the session manager started before the current one
	for _, event := range []struct {
		name string
		run  func(l *Loop)
	}{
		{"no event", nil},
		{"an older meeting's line delete", func(l *Loop) { l.SegmentsDeleted(older) }},
		{"an older meeting's delete", func(l *Loop) { l.SessionsDeleted([]string{older}) }},
		{"an older meeting's end", func(l *Loop) { l.SessionEnded(older) }},
	} {
		t.Run(event.name, func(t *testing.T) {
			store, err := storage.NewSQLiteStore(filepath.Join(t.TempDir(), "record.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			recorder := &savingRecorder{closed: make(chan struct{}), release: make(chan struct{})}
			release := sync.OnceFunc(func() { close(recorder.release) })
			t.Cleanup(release)
			manager := session.NewManager(store, recorder, nil, nil, nil, 0)
			manager.PauseCapture()
			if err := manager.ArmTestSessions(); err != nil {
				t.Fatal(err)
			}
			manager.ResumeCapture()
			type start struct {
				id  string
				seq uint64
			}
			starts := make(chan start, 8)
			manager.SetSessionStartedHook(func(id string, seq uint64) { starts <- start{id, seq} })
			manager.SetSessionEndedHook(func(string) {})
			t.Cleanup(func() { _ = manager.StopBackground(context.Background()) })
			r := newLoopRig(t, true, func(c *LoopConfig, _ *loopRig) {
				c.Session = manager.SettledSession
				c.SessionMark = manager.SessionMark
				c.SessionOfStart = manager.SessionOfStart
				c.StartSettledAt = manager.StartSettledAt
				c.Recorder = store
			})
			at := 1.0
			say := func(text string) {
				t.Helper()
				entered := r.clock.Now()
				kept, err := manager.MessageKeptOn(nil, finalMessage(t, text, at))
				if err != nil || kept == nil {
					t.Fatalf("the session manager kept %q as %v: %v", text, kept, err)
				}
				at += 5
				tr := r.result(kept.Channel.Alternatives[0].Transcript, true)
				tr.At = entered
				r.l.OnTranscript(tr)
			}
			say("CURRENT-FIRST")
			var current start
			select {
			case current = <-starts:
			case <-time.After(testWait):
				t.Fatal("the current meeting never started")
			}
			if current.id <= older {
				t.Fatalf("setup: the current meeting %q does not sort after the older one %q", current.id, older)
			}
			r.l.SessionStarted(current.id, current.seq)
			r.clock.Advance(time.Millisecond)
			stopped := make(chan error, 1)
			go func() { stopped <- manager.StopSession(context.Background(), current.id) }()
			select {
			case <-recorder.closed:
			case <-time.After(testWait):
				t.Fatal("the current recording never closed")
			}
			r.clock.Advance(time.Millisecond)
			say("WINDOW-WORD")
			if event.run != nil {
				event.run(r.l)
			}
			r.clock.Advance(time.Millisecond)
			say("Wispr, WINDOW-WAKE")
			c := r.waitOpen()
			c.toldAtOpen(t)
			seeded, seedSession := seedHas(c.start.Seed, "WINDOW-WORD"), c.start.SessionID
			release()
			select {
			case err := <-stopped:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(testWait):
				t.Fatal("the current meeting's stop never ended")
			}
			var next start
			select {
			case next = <-starts:
			case <-time.After(testWait):
				t.Fatal("the next meeting never started")
			}
			segments, err := store.GetSegments(next.id)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(fmt.Sprint(segments), "WINDOW-WORD") {
				t.Fatalf("setup: the next meeting does not store the word said while the recording was saved: %+v", segments)
			}
			if seedSession != current.id {
				t.Fatalf("setup: the wake opened a conversation of %q, want the current meeting %q", seedSession, current.id)
			}
			if !seeded {
				t.Errorf("after %s the current meeting's conversation is not seeded with the word said while its recording was saved: %+v", event.name, c.start.Seed)
			}
		})
	}
}
