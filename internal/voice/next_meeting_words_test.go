package voice

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"

	"github.com/sjawhar/ghost-wispr/internal/fakeclock"
	"github.com/sjawhar/ghost-wispr/internal/session"
	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// finalOf is a Deepgram final that ends its speech, with words a second apart.
func finalOf(t *testing.T, words ...string) *api.MessageResponse {
	t.Helper()
	type word struct {
		Word           string  `json:"word"`
		PunctuatedWord string  `json:"punctuated_word"`
		Start          float64 `json:"start"`
		End            float64 `json:"end"`
	}
	timed := make([]word, len(words))
	for i, w := range words {
		timed[i] = word{Word: w, PunctuatedWord: w, Start: float64(i), End: float64(i) + 0.5}
	}
	raw, err := json.Marshal(map[string]any{
		"type": "Results", "is_final": true, "speech_final": true,
		"channel": map[string]any{"alternatives": []map[string]any{{"transcript": strings.Join(words, " "), "words": timed}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var mr api.MessageResponse
	if err := json.Unmarshal(raw, &mr); err != nil {
		t.Fatal(err)
	}
	return &mr
}

// endRefusedOnce is a store whose next end (EndSession) is refused once, as a
// full disk would, when refuse is set.
type endRefusedOnce struct {
	*storage.SQLiteStore
	mu     sync.Mutex
	refuse bool
}

func (s *endRefusedOnce) EndSession(id string, endedAt time.Time, audioPath, queue string) error {
	s.mu.Lock()
	refuse := s.refuse
	s.refuse = false
	s.mu.Unlock()
	if refuse {
		return errors.New("disk I/O error")
	}
	return s.SQLiteStore.EndSession(id, endedAt, audioPath, queue)
}

// seedTexts are the texts of the room's recent words in the seed of a
// conversation of sessionID's meeting.
func seedTexts(l *Loop, sessionID string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var texts []string
	for _, turn := range l.seedLocked(sessionID, sessionID).Recent {
		texts = append(texts, turn.Text)
	}
	return texts
}

// TestTheWordsThatOpenTheNextMeetingDuringTheOldEndStayInItsVoiceContext
// fails if the words the room says while the old meeting's end runs, or while
// a failed end keeps it sealed, are lost from the voice context of the next
// meeting, which those words open: the session manager files them in the next
// meeting, so the old meeting's end must not drop them from the room's recent
// words. The loop is wired to a real session.Manager as main wires it
// (Session: SettledSession, SessionOfFiling), and each final reaches it with
// where its words are filed (session.Manager.MessageKeptOn), as main's
// transcript callback hands it on. The control hears the words after the old
// end. Found by the tester's and the reviewer's probes at e8172e70.
func TestTheWordsThatOpenTheNextMeetingDuringTheOldEndStayInItsVoiceContext(t *testing.T) {
	const words = "Next meeting opens here."
	const (
		pauseWait = "a pause resumed while the old end waits"
		gateOpen  = "an end with the gate open"
		failed    = "a pause, a failed end, a resume, then the retry"
		late      = "control: the words come after the old end"
	)
	for _, mode := range []string{pauseWait, gateOpen, failed, late} {
		t.Run(mode, func(t *testing.T) {
			runParallel(t)
			db := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
			store := &endRefusedOnce{SQLiteStore: db}
			manager := session.NewManager(store, nil, nil, nil, session.NewDetector(time.Hour), 0)
			clock := fakeclock.New(t, time.Now().UTC())
			l := NewLoop(&LoopConfig{
				Recorder: db, Clock: clock, Detector: transcript.New([]string{"Wispr"}),
				Enabled: func() bool { return true },
				Session: manager.SettledSession, SessionOfFiling: manager.SessionOfFiling,
			})
			defer l.Close()
			// The manager runs its start hook in its own goroutine. The test
			// waits for the old meeting's hook before it ends it, as a meeting
			// runs longer than that goroutine's start, and for the next
			// meeting's before it reads that meeting's seed.
			started := make(chan string, 4)
			manager.SetSessionStartedHook(func(id string, seq uint64) {
				l.SessionStarted(id, seq)
				started <- id
			})
			startHookRan := func(id string) {
				t.Helper()
				timeout := time.After(10 * time.Second)
				for got := ""; got != id; {
					select {
					case got = <-started:
					case <-timeout:
						t.Fatalf("the start hook of meeting %s did not run", id)
					}
				}
			}
			manager.SetSessionEndedHook(l.SessionEnded)
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			hold := mode != failed
			manager.SetBeforeSessionEndHook(func(id string) {
				l.BeforeSessionEnd(id)
				if hold {
					once.Do(func() { close(entered); <-release })
				}
			})
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			old, err := manager.ManualStartSession(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			startHookRan(old)
			hear := func() {
				kept, filed, err := manager.MessageKeptOn(nil, finalOf(t, strings.Fields(words)...))
				if err != nil {
					t.Fatal(err)
				}
				if kept == nil {
					t.Fatal("control: the manager kept nothing of the result for the voice")
				}
				l.OnTranscript(&Transcript{Text: words, IsFinal: true, SpeechFinal: true, GateOpen: true, At: clock.Now(),
					Words: []Word{{Text: words, At: clock.Now()}}, Filed: true, FiledIn: filed.Session, FiledAfter: filed.After})
			}
			if mode != gateOpen {
				manager.PauseCapture()
			}
			if mode == failed {
				store.mu.Lock()
				store.refuse = true
				store.mu.Unlock()
				if err := manager.ForceEndSessionOf(ctx, old); err == nil {
					t.Fatal("control: the end whose write was refused succeeded")
				}
				manager.ResumeCapture()
				hear()
				if err := manager.ForceEndSessionOf(ctx, old); err != nil {
					t.Fatalf("the retry: %v", err)
				}
			} else {
				ended := make(chan error, 1)
				go func() { ended <- manager.ForceEndSessionOf(ctx, old) }()
				waitFor(t, entered, "the old end to wait before its write")
				if mode != gateOpen {
					manager.ResumeCapture()
				}
				if mode != late {
					hear()
				}
				close(release)
				if err := <-ended; err != nil {
					t.Fatal(err)
				}
				if mode == late {
					hear()
				}
			}
			if err := manager.StopBackground(ctx); err != nil {
				t.Fatal(err)
			}
			next, _ := manager.ActiveSession()
			if next == "" || next == old {
				t.Fatalf("control: after the old end the current meeting is %q (old %s), want the one the words opened", next, old)
			}
			segments, err := db.GetSegments(next)
			if err != nil {
				t.Fatal(err)
			}
			var filed []string
			for _, s := range segments {
				filed = append(filed, s.Text)
			}
			oldSegments, err := db.GetSegments(old)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(filed, []string{words}) || len(oldSegments) != 0 {
				t.Fatalf("control: the manager filed %q in the next meeting and %d segments in the old, want the words in the next only", filed, len(oldSegments))
			}
			startHookRan(next)
			if got := seedTexts(l, next); !slices.Equal(got, []string{words}) {
				t.Errorf("the next meeting, which these words opened, has %q in its voice seed after the old meeting's end, want %q", got, []string{words})
			}
		})
	}
}

// TestAFinalWhoseFilingRecordIsForgottenReachesNoMeetingsVoice fails if a
// final the session manager filed for a meeting it could not name yet
// reaches a meeting's voice once the record of filing events has forgotten
// where those words went. A record that has not come yet leaves the words
// waiting for the meeting that takes them; a record that is forgotten names
// no meeting ever again, so the words belong to a meeting this loop cannot
// name and no meeting's voice may hear them. The control is the same final
// while its filing event has not come yet, which the meeting that takes it
// still gets.
func TestAFinalWhoseFilingRecordIsForgottenReachesNoMeetingsVoice(t *testing.T) {
	const words = "The first meeting chose amber."
	const (
		forgottenRecord = "the record has forgotten the filing event"
		notYet          = "control: the filing event has not come yet"
	)
	for _, mode := range []string{forgottenRecord, notYet} {
		t.Run(mode, func(t *testing.T) {
			runParallel(t)
			db := noticeStore(t, filepath.Join(t.TempDir(), "voice.db"))
			clock := fakeclock.New(t, time.Now().UTC())
			l := NewLoop(&LoopConfig{
				Recorder: db, Clock: clock, Detector: transcript.New([]string{"Wispr"}),
				Enabled: func() bool { return true },
				Session: func() string { return "" },
				SessionOfFiling: func(uint64) (string, bool) {
					return "", mode == forgottenRecord
				},
			})
			defer l.Close()
			l.OnTranscript(&Transcript{Text: words, IsFinal: true, SpeechFinal: true, GateOpen: true, At: clock.Now(),
				Words: []Word{{Text: words, At: clock.Now()}}, Filed: true, FiledAfter: 1})
			got := seedTexts(l, "a-later-meeting")
			switch mode {
			case forgottenRecord:
				if len(got) != 0 {
					t.Errorf("a later meeting's voice opened with %q in its seed, words whose meeting the filing record has forgotten", got)
				}
			case notYet:
				if !slices.Equal(got, []string{words}) {
					t.Errorf("control: the meeting that takes the waiting words opened with %q in its seed, want %q", got, []string{words})
				}
			}
		})
	}
}

// TestAnExchangeWhoseStartTheRecordForgotSettlesOnNoMeeting fails if an
// exchange that opened before any meeting had settled waits for a meeting
// for ever once the record of starts has forgotten the start it waits for.
// A later start belongs to some other meeting, so the exchange must settle
// on no meeting and refuse what waited for one. The control is the same
// exchange while that start has not settled yet, which still waits.
func TestAnExchangeWhoseStartTheRecordForgotSettlesOnNoMeeting(t *testing.T) {
	const (
		forgottenRecord = "the record has forgotten the start"
		notYet          = "control: the start has not settled yet"
	)
	for _, mode := range []string{forgottenRecord, notYet} {
		t.Run(mode, func(t *testing.T) {
			runParallel(t)
			l := NewLoop(&LoopConfig{
				Clock: fakeclock.New(t, time.Now().UTC()), Detector: transcript.New([]string{"Wispr"}),
				Enabled: func() bool { return true },
				Session: func() string { return "" },
				SessionOfStart: func(uint64) (string, bool) {
					return "", mode == forgottenRecord
				},
			})
			defer l.Close()
			ex := &loopExchange{}
			l.mu.Lock()
			l.bindLocked(ex)
			bound, sessionID := ex.bound, ex.sessionID
			l.mu.Unlock()
			switch mode {
			case forgottenRecord:
				if !bound || sessionID != "" {
					t.Errorf("an exchange whose start the record forgot is bound %v to meeting %q, want settled on no meeting", bound, sessionID)
				}
			case notYet:
				if bound {
					t.Errorf("control: an exchange whose start has not settled is bound to meeting %q, want still waiting", sessionID)
				}
			}
		})
	}
}
