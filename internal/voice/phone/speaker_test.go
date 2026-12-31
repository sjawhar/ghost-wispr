package phone

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

type pageSink struct {
	mu      sync.Mutex
	texts   []control
	frames  int
	onFlush func(gen int64)
}

func (p *pageSink) send(text bool, data []byte) error {
	p.mu.Lock()
	if !text {
		p.frames += len(data) / 2
		p.mu.Unlock()
		return nil
	}
	var c control
	_ = json.Unmarshal(data, &c)
	p.texts = append(p.texts, c)
	on := p.onFlush
	p.mu.Unlock()
	if c.Type == "flush" && on != nil {
		go on(c.Gen)
	}
	return nil
}

const frame20ms = SpeakerRate / 50 // 480

func fill(t *testing.T, s *Speaker, frames int) {
	t.Helper()
	for range frames / frame20ms {
		if err := s.Write(make([]int16, frame20ms)); err != nil {
			t.Fatal(err)
		}
	}
}

// TestWriteWaitsWhileThePageHoldsTheHold fails if Write sends more than
// speakerHold (300 ms) ahead of what the page reported played, or still
// waits once the page reports.
func TestWriteWaitsWhileThePageHoldsTheHold(t *testing.T) {
	page := &pageSink{}
	s := NewSpeaker(page.send)
	if s.BufferFrames() != 7200 {
		t.Fatalf("BufferFrames = %d, want 300 ms at 24 kHz (7200)", s.BufferFrames())
	}
	fill(t, s, 7200)
	done := make(chan error, 1)
	go func() { done <- s.Write(make([]int16, frame20ms)) }()
	select {
	case err := <-done:
		t.Fatalf("Write returned (%v) past the hold with nothing played", err)
	case <-time.After(250 * time.Millisecond):
	}
	s.Played(0, frame20ms)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Write still waits after the page played a frame")
	}
	if d, _ := s.Delay(); d != 300*time.Millisecond {
		t.Fatalf("Delay = %v, want the 300 ms unplayed", d)
	}
}

// TestASilentPageFailsTheStream fails if Write waits on forever when the
// page stops reporting, or fails while it still reports.
func TestASilentPageFailsTheStream(t *testing.T) {
	page := &pageSink{}
	s := NewSpeaker(page.send)
	fill(t, s, 7200)
	var mu sync.Mutex
	now := time.Now()
	s.mu.Lock()
	s.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	s.mu.Unlock()
	done := make(chan error, 1)
	go func() { done <- s.Write(make([]int16, frame20ms)) }()
	select {
	case err := <-done:
		t.Fatalf("control: Write ended (%v) while the page had reported just now", err)
	case <-time.After(250 * time.Millisecond):
	}
	mu.Lock()
	now = now.Add(speakerSilent + time.Second)
	mu.Unlock()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Write succeeded with a silent page")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Write still waits on a page silent past speakerSilent")
	}
}

// TestDropCountsWhatThePageDidNotPlay fails if Drop does not start a new
// generation, report the frames sent that the page's answer says it did not
// play (or, with no answer, its last report), or lets a report of the old
// generation count in the new one.
func TestDropCountsWhatThePageDidNotPlay(t *testing.T) {
	t.Run("the page answers", func(t *testing.T) {
		page := &pageSink{}
		s := NewSpeaker(page.send)
		page.onFlush = func(gen int64) { s.Flushed(gen-1, 3000) }
		fill(t, s, 7200)
		s.Played(0, 2400)
		n, err := s.Drop()
		if err != nil || n != 4200 {
			t.Fatalf("Drop = %d, %v; want 4200 unplayed by the page's answer", n, err)
		}
		if s.Gen() != 1 {
			t.Fatalf("generation %d, want 1", s.Gen())
		}
		s.Played(0, 7200) // a late report of the old generation
		if d, _ := s.Delay(); d != 0 {
			t.Fatalf("Delay = %v after a stale report; want 0 (nothing sent in generation 1)", d)
		}
	})
	t.Run("no answer", func(t *testing.T) {
		page := &pageSink{}
		s := NewSpeaker(page.send)
		fill(t, s, 7200)
		s.Played(0, 2400)
		start := time.Now()
		n, err := s.Drop()
		if err != nil || n != 4800 {
			t.Fatalf("Drop = %d, %v; want 4800 by the last report", n, err)
		}
		if waited := time.Since(start); waited < flushWait/2 || waited > 3*flushWait {
			t.Fatalf("Drop waited %v for an answer, want about %v", waited, flushWait)
		}
	})
}

// TestAPausedPageIsSentNoMoreThanTheHold fails if a page that paused for
// Sami is sent more than speakerHold unplayed (finding 13 at 080f74a: the
// pause let 1 s more go, and the stall a frame each second past that,
// while BufferFrames reported 300 ms), or if a flush leaves the pause on.
// The control: a Write the paused page holds goes once the page plays.
func TestAPausedPageIsSentNoMoreThanTheHold(t *testing.T) {
	page := &pageSink{}
	s := NewSpeaker(page.send)
	s.Pause(true)
	fill(t, s, 7200)
	held := make(chan error, 1)
	go func() { held <- s.Write(make([]int16, frame20ms)) }()
	select {
	case err := <-held:
		t.Fatalf("Write returned (%v) past the hold on a paused page", err)
	case <-time.After(1500 * time.Millisecond):
	}
	s.Played(0, frame20ms)
	select {
	case err := <-held:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("control: the Write still waits after the paused page played a frame")
	}
	if _, err := s.Drop(); err != nil {
		t.Fatal(err)
	}
	if s.Paused() {
		t.Fatal("the pause outlived the flush")
	}
}

// TestAnInterruptDropsAWriteThatWouldWaitAndCountsIt fails if, after
// Interrupt, a Write on a page that paused for Sami still waits, sends its
// frame past the hold, or is not counted unplayed: by Delay until the Drop,
// and by the Drop. The controls: Cut alone drops nothing, and after the
// Drop a Write past the hold waits again.
func TestAnInterruptDropsAWriteThatWouldWaitAndCountsIt(t *testing.T) {
	page := &pageSink{}
	s := NewSpeaker(page.send)
	s.Pause(true)
	fill(t, s, 7200)
	done := make(chan error, 1)
	go func() { done <- s.Write(make([]int16, frame20ms)) }()
	s.Cut()
	select {
	case err := <-done:
		t.Fatalf("control: a Write past the hold returned (%v) after a Cut alone", err)
	case <-time.After(250 * time.Millisecond):
	}
	s.Interrupt()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("a Write after an interruption still waits on the paused page")
	}
	page.mu.Lock()
	sent := page.frames
	page.mu.Unlock()
	if sent != 7200 {
		t.Fatalf("the page was sent %d frames, want the 7200 of the hold: the interrupted Write sent its frame", sent)
	}
	if d, _ := s.Delay(); d != 300*time.Millisecond+20*time.Millisecond {
		t.Fatalf("Delay = %v, want 320 ms: the hold and the frame the interruption dropped", d)
	}
	n, err := s.Drop()
	if err != nil || n != 7200+frame20ms {
		t.Fatalf("Drop = %d, %v; want %d: all sent and the frame the interruption dropped", n, err, 7200+frame20ms)
	}
	fill(t, s, 7200)
	again := make(chan error, 1)
	go func() { again <- s.Write(make([]int16, frame20ms)) }()
	select {
	case err := <-again:
		t.Fatalf("control: a Write past the hold after the Drop returned (%v); the interruption outlived it", err)
	case <-time.After(250 * time.Millisecond):
	}
	_ = s.Close()
	select {
	case err := <-again:
		if !errors.Is(err, errSpeakerClosed) {
			t.Errorf("the held Write returned %v on Close, want %v", err, errSpeakerClosed)
		}
	case <-time.After(time.Second):
		t.Fatal("a Write held by the paused page did not return when the Speaker closed")
	}
}

// uninterruptible is a Speaker as a stream that does not hear of a
// take-back (no Interrupt), as a device's stream: the control below.
type uninterruptible struct{ s *Speaker }

var (
	_ audio.PlaybackStream         = uninterruptible{}
	_ audio.PlaybackDelayStream    = uninterruptible{}
	_ audio.BufferedPlaybackStream = uninterruptible{}
)

func (u uninterruptible) Write(frame []int16) error     { return u.s.Write(frame) }
func (u uninterruptible) Drop() (int, error)            { return u.s.Drop() }
func (u uninterruptible) Close() error                  { return u.s.Close() }
func (u uninterruptible) Delay() (time.Duration, error) { return u.s.Delay() }
func (u uninterruptible) BufferFrames() int             { return u.s.BufferFrames() }

// TestTheOutputsInterruptFreesAWriteHeldByAPausedPage fails if, through
// the Output's own mixer, a barge-in (Output.Cancel alone) does not flush
// within 500 ms a page that paused for Sami while the mixer's Write waits
// on it: the cut would reach the page only when it resumed (the finding on
// dabfbb7). The control: the same Speaker behind a stream without
// Interrupt leaves the flush held, so the test sees the hold, until the
// page plays.
func TestTheOutputsInterruptFreesAWriteHeldByAPausedPage(t *testing.T) {
	for _, interrupt := range []bool{true, false} {
		t.Run(fmt.Sprint("interrupt ", interrupt), func(t *testing.T) {
			page := &pageSink{}
			s := NewSpeaker(page.send)
			page.onFlush = func(gen int64) { s.Flushed(gen-1, 0) }
			out := audio.NewOutput(audio.OutputConfig{Device: "phone", Open: func(string) (audio.PlaybackStream, int, error) {
				s.reopen()
				if !interrupt {
					return uninterruptible{s}, SpeakerRate, nil
				}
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
			pcm := make([]byte, 2*3*SpeakerRate) // 3 s of speech
			for i := 0; i < len(pcm); i += 2 {
				binary.LittleEndian.PutUint16(pcm[i:], 1000)
			}
			go func() {
				_ = out.Begin(audio.InputVoice, nil).WriteAll(ctx, pcm, audio.AudioFormat{SampleRate: SpeakerRate, Channels: 1, Encoding: audio.EncodingPCM16})
			}()
			waitFor(t, "the mixer to fill the paused page", func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				return s.written-s.played >= s.hold-frame20ms
			})
			time.Sleep(100 * time.Millisecond) // the mixer's next Write waits on the page
			flushes := func() int {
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
			out.Cancel(audio.InputVoice)
			deadline := time.Now().Add(500 * time.Millisecond)
			for flushes() == 0 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			switch {
			case interrupt && flushes() == 0:
				t.Fatal("the cancel did not flush the paused page within 500 ms")
			case !interrupt && flushes() != 0:
				t.Fatal("control: a stream without Interrupt flushed the page; the test does not see the held Write")
			case !interrupt:
				s.mu.Lock()
				written := s.written
				s.mu.Unlock()
				s.Played(s.Gen(), written)
				waitFor(t, "the flush once the page played", func() bool { return flushes() > 0 })
			}
		})
	}
}
