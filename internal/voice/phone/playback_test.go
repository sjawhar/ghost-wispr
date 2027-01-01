package phone

import (
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// The tests of the fifth review lane: what the page may hold, and what the
// voice played for the echo check. Their helpers start with play.

// playWarnings keeps the messages of the warnings logged to the default
// logger while a test runs: the Output warns there when a take-back is more
// than it keeps.
type playWarnings struct {
	mu   sync.Mutex
	msgs []string
}

func (w *playWarnings) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelWarn }

//nolint:gocritic // slog.Handler passes the Record by value.
func (w *playWarnings) Handle(_ context.Context, r slog.Record) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.msgs = append(w.msgs, r.Message)
	return nil
}

func (w *playWarnings) WithAttrs([]slog.Attr) slog.Handler { return w }

func (w *playWarnings) WithGroup(string) slog.Handler { return w }

func (w *playWarnings) count(part string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, m := range w.msgs {
		if strings.Contains(m, part) {
			n++
		}
	}
	return n
}

// playCaptureWarnings sends the default logger's warnings to a playWarnings
// until the test ends. The logger is the process's: no test that calls it
// may run in parallel.
func playCaptureWarnings(t *testing.T) *playWarnings {
	t.Helper()
	w := &playWarnings{}
	prev := slog.Default()
	slog.SetDefault(slog.New(w))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return w
}

// playPausedOutput is the call's Output on a Speaker whose page paused for
// Sami: the page reports every 50 ms that it played nothing more, and
// answers a flush at once. The Output is given 6 s of speech on the voice
// input, by the playback it returns.
func playPausedOutput(t *testing.T) (*Speaker, *pageSink, *audio.Output, *audio.Playback) {
	t.Helper()
	page := &pageSink{}
	s := NewSpeaker(page.send)
	page.onFlush = func(gen int64) { s.Flushed(gen-1, 0) }
	out := audio.NewOutput(audio.OutputConfig{Device: "phone", Open: func(string) (audio.PlaybackStream, int, error) {
		s.reopen()
		return s, SpeakerRate, nil
	}})
	t.Cleanup(func() { _ = out.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.Pause(true) // Sami talks: the page plays nothing more
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
				s.Played(s.Gen(), 0) // the paused page still reports: nothing played
			}
		}
	}()
	pcm := make([]byte, 2*6*SpeakerRate) // 6 s of speech
	for i := 0; i < len(pcm); i += 2 {
		binary.LittleEndian.PutUint16(pcm[i:], 1000)
	}
	pb := out.Begin(audio.InputVoice, nil)
	go func() {
		_ = pb.WriteAll(ctx, pcm, audio.AudioFormat{SampleRate: SpeakerRate, Channels: 1, Encoding: audio.EncodingPCM16})
	}()
	return s, page, out, pb
}

// playFlushes is how many flushes the page was sent.
func playFlushes(page *pageSink) int {
	page.mu.Lock()
	defer page.mu.Unlock()
	n := 0
	for _, c := range page.texts {
		if c.Type == "flush" {
			n++
		}
	}
	return n
}

// TestAPausedPageHoldsOnlyWhatTheSpeakerReportsAndACancelFreesIt fails if
// a page paused for Sami is given more audio than Speaker.BufferFrames says
// it holds (finding 13 at 080f74a: it was given 1.3 s, and a frame more for
// each second of the stall, against the 300 ms reported, so the Output kept
// too little history and closed idle too soon), if a cancellation of the
// Output (the call's barge-in, or an engine's cut of its playback) does not
// flush the page within 200 ms with no other word to the speaker, or if the
// take-back it brings is more than the Output keeps (the Output warns that
// it "took back more than the Output keeps", and that audio is lost). The
// controls: with no cancellation, no flush comes and nothing is dropped.
func TestAPausedPageHoldsOnlyWhatTheSpeakerReportsAndACancelFreesIt(t *testing.T) {
	for _, how := range []string{"Cancel", "CancelPlaybacks"} {
		t.Run(how, func(t *testing.T) {
			warnings := playCaptureWarnings(t)
			s, page, out, pb := playPausedOutput(t)
			bound := int64(s.BufferFrames())
			waitFor(t, "the mixer to fill the paused page", func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				return s.written-s.played >= bound-frame20ms
			})
			// The page plays nothing for 1.5 s: it is never given more than
			// the speaker reports it holds.
			var most int64
			for end := time.Now().Add(1500 * time.Millisecond); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
				s.mu.Lock()
				most = max(most, s.written-s.played+s.discarded)
				s.mu.Unlock()
			}
			if most > bound {
				t.Errorf("the paused page held %d frames unplayed, past the %d that BufferFrames reports", most, bound)
			}
			// The control: no cancellation, no flush, and nothing dropped.
			s.mu.Lock()
			discarded := s.discarded
			s.mu.Unlock()
			if n := playFlushes(page); n != 0 || discarded != 0 {
				t.Fatalf("control: %d flushes and %d frames dropped with no cancellation", n, discarded)
			}
			at := time.Now()
			if how == "Cancel" {
				out.Cancel(audio.InputVoice)
			} else {
				out.CancelPlaybacks(pb)
			}
			for playFlushes(page) == 0 && time.Since(at) < 200*time.Millisecond {
				time.Sleep(5 * time.Millisecond)
			}
			if playFlushes(page) == 0 {
				waitFor(t, "the flush", func() bool { return playFlushes(page) > 0 })
				t.Errorf("the Output's %s flushed the paused page %v after it, want within 200 ms", how, time.Since(at).Round(10*time.Millisecond))
			}
			// The page answers the flush at once, and the Output plays again
			// what it took back.
			time.Sleep(300 * time.Millisecond)
			if n := warnings.count("took back more than the Output keeps"); n != 0 {
				t.Errorf("the take-back was more than the Output keeps (%d warnings): the page held more than BufferFrames", n)
			}
		})
	}
}

// playStart sends the start of speech's audio and returns once the call
// has taken it.
func playStart(t *testing.T, c *Call, conv *fakeConv, speech uint64) {
	t.Helper()
	conv.events <- voice.TalkEvent{Kind: voice.SpeechStarted, Speech: speech}
	waitFor(t, fmt.Sprint("the call to take the start of speech ", speech), func() bool {
		for _, e := range c.cfg.Audit.Events() {
			if e.Event == "speech_started" && e.Fields["speech"] == speech {
				return true
			}
		}
		return false
	})
}

// playAudio has the call's page play d of the voice's audio, or of silence,
// as the Output sends it: each 20 ms frame sent, then reported played.
func playAudio(t *testing.T, c *Call, d time.Duration, sound bool) {
	t.Helper()
	s := c.Speaker()
	frame := make([]int16, frame20ms)
	if sound {
		for i := range frame {
			frame[i] = 1000
		}
	}
	for range int(d / (20 * time.Millisecond)) {
		if err := s.Write(frame); err != nil {
			t.Fatal(err)
		}
		s.mu.Lock()
		gen, written := s.gen, s.written
		s.mu.Unlock()
		s.Played(gen, written)
	}
}

// playSamiSays has Sami say text while the voice speaks. It fails the test
// unless the call took the words as his: not its echo, his words, and a cut
// of the voice.
func playSamiSays(t *testing.T, c *Call, conv *fakeConv, text string) {
	t.Helper()
	conv.hear(text)
	deadline := time.Now().Add(5 * time.Second)
	for {
		echo, cut := false, false
		for _, e := range c.cfg.Audit.Events() {
			if e.Fields["text"] != text {
				continue
			}
			switch e.Event {
			case "echo_suspect":
				echo = true
			case "barge_in":
				cut = true
			}
		}
		switch {
		case echo:
			t.Errorf("Sami's %q was taken for the voice's echo of words it never played", text)
			return
		case cut:
			c.mu.Lock()
			heard := c.heard
			c.mu.Unlock()
			if !strings.Contains(heard, text) {
				t.Errorf("Sami's words are %q, without %q", heard, text)
			}
			return
		case time.Now().After(deadline):
			t.Fatalf("the call took %q neither for echo nor as Sami's words that cut the voice", text)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestOnlyWordsThePagePlayedAreTheVoicesEcho fails if words of a speech
// that started count as the voice's echo when its played audio cannot hold
// them (finding 15 at 080f74a: every unknown or undecided fragment of a
// speech whose first frame played was compared whole), so that Sami saying
// them is dropped and does not cut the voice. Silence the page played, and
// a later speech's audio, are no audio of the speech. The controls: words
// of a fragment the engine confirmed played, and those of an undecided one
// that the audio played so far holds, are still the voice's echo.
func TestOnlyWordsThePagePlayedAreTheVoicesEcho(t *testing.T) {
	t.Run("an unknown fragment after silence", func(t *testing.T) {
		t.Parallel()
		c, conv, _ := rcptCall(t, 5*time.Second)
		playStart(t, c, conv, 1)
		rcptSaid(conv, 1, "1.0", "Keep it one more quarter.")
		rcptDelivered(conv, 1, voice.OutcomeConfirmed, "1.0")
		playAudio(t, c, 500*time.Millisecond, true)
		playAudio(t, c, 2*time.Second, false) // the next words' audio has not come
		rcptSaid(conv, 1, "1.1", " Cut the hosted query service now.")
		rcptDelivered(conv, 1, voice.OutcomeUnknown, "1.1")
		playSamiSays(t, c, conv, "Cut the hosted query service now.")
		if !rcptEchoed(t, c, conv, "keep it one more quarter") {
			t.Error("control: the echo of a fragment the engine confirmed played was taken as Sami's")
		}
	})
	t.Run("an undecided speech past what played", func(t *testing.T) {
		t.Parallel()
		c, conv, _ := rcptCall(t, 5*time.Second)
		playStart(t, c, conv, 1)
		rcptSaid(conv, 1, "1.0", "Approve option two.")
		rcptSaid(conv, 1, "1.1", " Then close the hosted query service for good.")
		playAudio(t, c, time.Second, true)
		playSamiSays(t, c, conv, "Close the hosted query service for good.")
		if !rcptEchoed(t, c, conv, "approve option two") {
			t.Error("control: the echo of the words the page played of an undecided speech was taken as Sami's")
		}
	})
	t.Run("a later speech's audio", func(t *testing.T) {
		t.Parallel()
		c, conv, _ := rcptCall(t, 5*time.Second)
		playStart(t, c, conv, 1)
		rcptSaid(conv, 1, "1.0", "Approve option two.")
		rcptSaid(conv, 1, "1.1", " Then close the hosted query service for good.")
		playAudio(t, c, time.Second, true)
		conv.events <- voice.TalkEvent{Kind: voice.SpeechEnded, Speech: 1}
		playStart(t, c, conv, 2)
		rcptSaid(conv, 2, "2.0", "Here is the next ask.")
		rcptDelivered(conv, 2, voice.OutcomeConfirmed, "2.0")
		playAudio(t, c, 3*time.Second, true)
		playSamiSays(t, c, conv, "Close the hosted query service for good.")
		if !rcptEchoed(t, c, conv, "approve option two") {
			t.Error("control: the echo of the words the page played of the speech before was taken as Sami's")
		}
	})
}
