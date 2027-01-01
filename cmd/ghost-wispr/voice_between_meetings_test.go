package main

import (
	"context"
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

// hookSignals is the session manager, whose start and end hooks also send
// each session they told of to started and ended, where set. With gate set,
// the end hook tells the voice only once gate closes.
type hookSignals struct {
	*session.Manager
	started, ended chan<- string
	gate           <-chan struct{}
}

func (m hookSignals) SetSessionStartedHook(hook func(string, uint64)) {
	m.Manager.SetSessionStartedHook(func(id string, seq uint64) {
		hook(id, seq)
		if m.started != nil {
			m.started <- id
		}
	})
}

func (m hookSignals) SetSessionEndedHook(hook func(string)) {
	m.Manager.SetSessionEndedHook(func(id string) {
		if m.gate != nil {
			<-m.gate
		}
		hook(id)
		m.ended <- id
	})
}

// stopAfterTake is the session manager, which runs stop, when set, as soon as
// MessagePlacedOn has taken a result holding word.
type stopAfterTake struct {
	*session.Manager
	word string
	stop func()
}

func (m *stopAfterTake) MessagePlacedOn(stream session.LiveStream, mr *api.MessageResponse) (*api.MessageResponse, session.Placement, error) {
	kept, placed, err := m.Manager.MessagePlacedOn(stream, mr)
	if m.stop != nil && kept != nil && strings.Contains(kept.Channel.Alternatives[0].Transcript, m.word) {
		m.stop()
	}
	return kept, placed, err
}

// stopBeforeVoice is the voice, which runs stop, when set, before it reads a
// result holding word: the session manager has taken the result, and the
// voice reads it once stop has returned.
type stopBeforeVoice struct {
	*voiceLink
	word string
	stop func()
}

func (v *stopBeforeVoice) OnTranscript(t *voice.Transcript) {
	if v.stop != nil && strings.Contains(t.Text, v.word) {
		v.stop()
	}
	v.voiceLink.OnTranscript(t)
}

// TestAFinalOfAStoppedMeetingIsNotInTheNextMeetingsSeed fails if, with the
// voice as startVoice builds it, the session hooks as main wires them and the
// transcript callback handing on each result, a final the session manager
// stored in meeting A, which reaches the voice after A has stopped and before
// meeting B starts, is in the seed of B's first conversation, with or without
// a delete of A or of A's words: B does not store it, and a delete of A must
// find it wherever the voice holds it. A stops just before the voice reads
// the final, or as soon as the call that takes the final returns. A's end
// reaches the voice before the final, or after it. The control is the same
// final read before A stops: A's conversation is seeded with it, and B's is
// not.
func TestAFinalOfAStoppedMeetingIsNotInTheNextMeetingsSeed(t *testing.T) {
	for _, when := range []string{"stopped before the voice reads it", "stopped once the manager took it", "its end reaches the voice after the final", "control: read before the meeting stopped"} {
		for _, del := range []string{"no delete", "segment delete", "session delete"} {
			t.Run(when+"/"+del, func(t *testing.T) {
				runParallel(t)
				stoppedMeetingsFinal(t, when, del)
			})
		}
	}
}

// stoppedMeetingsFinal runs one case of
// TestAFinalOfAStoppedMeetingIsNotInTheNextMeetingsSeed.
func stoppedMeetingsFinal(t *testing.T, when, del string) {
	dir := t.TempDir()
	db, err := storage.NewSQLiteStore(filepath.Join(dir, "record.db"))
	if err != nil {
		t.Fatal(err)
	}
	manager := session.NewManager(db, audio.NewRecorder(dir), nil, nil, session.NewDetector(time.Hour), 0)
	gate := make(chan struct{})
	var gateOnce sync.Once
	openGate := func() { gateOnce.Do(func() { close(gate) }) }
	t.Cleanup(func() {
		openGate()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = manager.ForceEndSession(ctx)
		_ = manager.StopBackground(ctx)
		_ = db.Close()
	})
	output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return nil, 0, context.Canceled }})
	t.Cleanup(func() { _ = output.Close() })
	opened := make(chan *voice.Start, 4)
	started := make(chan string, 8)
	ended := make(chan string, 8)
	endLate := when == "its end reaches the voice after the final"
	hooks := hookSignals{Manager: manager, started: started, ended: ended}
	if endLate {
		hooks.gate = gate
	}
	var link voiceLink
	wireVoiceSessionHooks(hooks, &link)
	if err := startVoice(&voiceDeps{
		output: output, tap: voice.NewTap(), link: &link,
		live:    func() (voice.Voice, error) { return loopVoice{opened: opened}, nil },
		enabled: func() bool { return true }, wakePhrases: []string{"Wispr"},
		session: manager.SettledSession, mark: manager.SessionMark, ofStart: manager.SessionOfStart, markStarts: manager.SessionMarkAndStarts,
		red: func() bool { return true }, notify: func(string, string) {},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(link.Close)
	taker := &stopAfterTake{Manager: manager, word: "A-LATE"}
	listener := &stopBeforeVoice{voiceLink: &link, word: "A-LATE"}
	callback := transcriptCallback{manager: manager, voice: listener}
	if when == "stopped once the manager took it" {
		callback.manager = taker
	}
	hear := func(words ...string) {
		t.Helper()
		if err := callback.Message(spokenResult(0, words...)); err != nil {
			t.Fatal(err)
		}
	}
	told := func(hook <-chan string, id, what string) {
		t.Helper()
		select {
		case got := <-hook:
			if got != id {
				t.Fatalf("the %s hook told the voice of %s, want %s", what, got, id)
			}
		case <-time.After(time.Minute):
			t.Fatalf("the %s hook did not tell the voice of %s", what, id)
		}
	}
	conversation := func(what string) *voice.Start {
		t.Helper()
		select {
		case s := <-opened:
			return s
		case <-time.After(time.Minute):
			t.Fatalf("%s opened no conversation of the voice", what)
			return nil
		}
	}

	a, err := manager.ManualStartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	told(started, a, "started")
	var stopped sync.Once
	stopA := func() {
		stopped.Do(func() {
			if err := manager.StopSession(context.Background(), a); err != nil {
				t.Error(err)
			}
			if !endLate {
				told(ended, a, "ended")
			}
		})
	}
	if !strings.HasPrefix(when, "control") {
		taker.stop, listener.stop = stopA, stopA
	}
	hear("A-LATE", "words.")
	if endLate {
		openGate()
		told(ended, a, "ended")
	}
	segments, err := db.GetSegments(a)
	if err != nil {
		t.Fatal(err)
	}
	if len(segments) != 1 || !strings.Contains(segments[0].Text, "A-LATE") {
		t.Fatalf("meeting %s stores %+v; want the final it took before it stopped", a, segments)
	}
	if strings.HasPrefix(when, "control") {
		hear("Wispr,", "what", "was", "said?")
		in := conversation("a wake in " + a)
		if in.SessionID != a || !seedHolds(in.Seed, "A-LATE") {
			t.Fatalf("control: a conversation of %q was seeded with %q; want one of %s seeded with its own final", in.SessionID, seedTexts(in.Seed), a)
		}
		stopA()
	}
	switch del {
	case "segment delete":
		link.SegmentsDeleted(a)
	case "session delete":
		if _, err := db.DeleteSession(a, dir); err != nil {
			t.Fatal(err)
		}
		link.SessionsDeleted([]string{a})
	}

	b, err := manager.ManualStartSession(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if b == a {
		t.Fatalf("the next meeting reuses %s", a)
	}
	told(started, b, "started")
	hear("Wispr,", "B-OPEN", "question?")
	next := conversation("a wake in " + b)
	if next.SessionID != b || !seedHolds(next.Seed, "B-OPEN") {
		t.Fatalf("control: the first conversation after %s opened in %q seeded with %q; want one of %s seeded with its wake", a, next.SessionID, seedTexts(next.Seed), b)
	}
	if seedHolds(next.Seed, "A-LATE") {
		t.Errorf("the first conversation of %s was seeded with %q, which holds a final %s stored", b, seedTexts(next.Seed), a)
	}
	if err := manager.StopSession(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	told(ended, b, "ended")
}

// TestAFirstFinalReadAfterItsMeetingWasDeletedReachesNoVoice fails if, with
// the voice as startVoice builds it, the session hooks as main wires them and
// the transcript callback handing on each result, a wake that meeting A
// stores, which reaches the voice once A stopped and was deleted, opens a
// conversation or is in the seed of one: its words are A's, deleted. The wake
// is A's first final, which the session manager took before it started A for
// it, or, for the control, a final of A started by hand. The next meeting's
// first conversation opens, and holds none of the wake.
func TestAFirstFinalReadAfterItsMeetingWasDeletedReachesNoVoice(t *testing.T) {
	for _, first := range []bool{true, false} {
		name := "the wake starts A"
		if !first {
			name = "control: A started by hand"
		}
		t.Run(name, func(t *testing.T) {
			runParallel(t)
			dir := t.TempDir()
			db, err := storage.NewSQLiteStore(filepath.Join(dir, "record.db"))
			if err != nil {
				t.Fatal(err)
			}
			manager := session.NewManager(db, audio.NewRecorder(dir), nil, nil, session.NewDetector(time.Hour), 0)
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				_ = manager.ForceEndSession(ctx)
				_ = manager.StopBackground(ctx)
				_ = db.Close()
			})
			output := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) { return nil, 0, context.Canceled }})
			t.Cleanup(func() { _ = output.Close() })
			opened := make(chan *voice.Start, 4)
			started, ended := make(chan string, 8), make(chan string, 8)
			var link voiceLink
			wireVoiceSessionHooks(hookSignals{Manager: manager, started: started, ended: ended}, &link)
			if err := startVoice(&voiceDeps{
				output: output, tap: voice.NewTap(), link: &link, recorder: db,
				live:    func() (voice.Voice, error) { return loopVoice{opened: opened}, nil },
				enabled: func() bool { return true }, wakePhrases: []string{"Wispr"},
				session: manager.SettledSession, mark: manager.SessionMark, ofStart: manager.SessionOfStart, markStarts: manager.SessionMarkAndStarts,
				red: func() bool { return true }, notify: func(string, string) {},
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(link.Close)
			told := func(hook <-chan string, what string) string {
				t.Helper()
				select {
				case id := <-hook:
					return id
				case <-time.After(time.Minute):
					t.Fatalf("the %s hook did not tell the voice", what)
					return ""
				}
			}
			var a string
			if !first {
				if a, err = manager.ManualStartSession(context.Background(), ""); err != nil {
					t.Fatal(err)
				}
				told(started, "started")
			}
			callback := transcriptCallback{manager: manager, voice: &stopBeforeVoice{voiceLink: &link, word: "FIRST-DELETED", stop: func() {
				if first {
					a = told(started, "started")
				}
				if err := manager.StopSession(context.Background(), a); err != nil {
					t.Error(err)
				}
				told(ended, "ended")
				if _, err := db.DeleteSession(a, dir); err != nil {
					t.Error(err)
				}
				link.SessionsDeleted([]string{a})
			}}}
			if err := callback.Message(spokenResult(0, "Wispr,", "FIRST-DELETED", "private", "question?")); err != nil {
				t.Fatal(err)
			}
			if a == "" {
				t.Fatal("control: no meeting was started and deleted")
			}
			select {
			case s := <-opened:
				t.Errorf("the wake of %s, read once %s was deleted, opened a conversation of %q seeded with %q", a, a, s.SessionID, seedTexts(s.Seed))
			case <-time.After(250 * time.Millisecond):
			}

			b, err := manager.ManualStartSession(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			if id := told(started, "started"); id != b {
				t.Fatalf("the started hook told the voice of %s, want %s", id, b)
			}
			if err := callback.Message(spokenResult(5, "Wispr,", "B-OPEN", "question?")); err != nil {
				t.Fatal(err)
			}
			select {
			case s := <-opened:
				if s.SessionID != b || !seedHolds(s.Seed, "B-OPEN") {
					t.Fatalf("control: the first conversation after %s opened in %q seeded with %q; want one of %s seeded with its wake", a, s.SessionID, seedTexts(s.Seed), b)
				}
				if seedHolds(s.Seed, "FIRST-DELETED") {
					t.Errorf("the first conversation of %s was seeded with %q, which holds the words of %s, deleted", b, seedTexts(s.Seed), a)
				}
			case <-time.After(time.Minute):
				t.Fatalf("a wake in %s opened no conversation of the voice", b)
			}
		})
	}
}

// seedTexts is the text of each recent turn of seed.
func seedTexts(seed voice.Seed) []string {
	var texts []string
	for _, turn := range seed.Recent {
		texts = append(texts, turn.Text)
	}
	return texts
}

// seedHolds reports whether a recent turn of seed holds text.
func seedHolds(seed voice.Seed, text string) bool {
	for _, turn := range seed.Recent {
		if strings.Contains(turn.Text, text) {
			return true
		}
	}
	return false
}
