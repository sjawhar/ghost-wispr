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

// TestAPausedPageDoesNotHoldTheMixer fails if Write waits on a page that
// paused for Sami while it holds less than speakerPauseAhead past the hold:
// the mixer would sit in that Write, and the cut that follows would flush
// the page only when it resumed (the finding on 61d2dcd: three reports of
// 1024 frames, the cut held). It fails too if a paused page is sent more
// than the hold and the pause ahead, or if a flush leaves the pause on.
// The control: the same Write on a page that did not pause waits.
func TestAPausedPageDoesNotHoldTheMixer(t *testing.T) {
	page := &pageSink{}
	s := NewSpeaker(page.send)
	fill(t, s, 7200)
	blocked := make(chan error, 1)
	go func() { blocked <- s.Write(make([]int16, frame20ms)) }()
	select {
	case err := <-blocked:
		t.Fatalf("control: Write returned (%v) past the hold on a page that did not pause", err)
	case <-time.After(250 * time.Millisecond):
	}
	s.Pause(true)
	select {
	case err := <-blocked:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Write still waits after the page paused")
	}
	ahead := int(speakerPauseAhead * SpeakerRate / time.Second)
	fill(t, s, ahead-frame20ms) // up to the hold and the pause ahead, with no report
	more := make(chan error, 1)
	go func() { more <- s.Write(make([]int16, frame20ms)) }()
	select {
	case err := <-more:
		t.Fatalf("Write returned (%v) past the pause ahead", err)
	case <-time.After(250 * time.Millisecond):
	}
	if _, err := s.Drop(); err != nil {
		t.Fatal(err)
	}
	if err := <-more; err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	paused := s.paused
	s.mu.Unlock()
	if paused {
		t.Fatal("the pause outlived the flush")
	}
}

// TestACutDropsAWriteThatWouldWaitAndCountsIt fails if, after Cut, a Write
// on a page that paused for Sami still waits, or if Drop does not count the
// frame it dropped as unplayed. The control: after the Drop, a Write past
// the hold waits again.
func TestACutDropsAWriteThatWouldWaitAndCountsIt(t *testing.T) {
	page := &pageSink{}
	s := NewSpeaker(page.send)
	s.Pause(true)
	ahead := int(speakerPauseAhead * SpeakerRate / time.Second)
	fill(t, s, 7200+ahead)
	s.Cut()
	done := make(chan error, 1)
	go func() { done <- s.Write(make([]int16, frame20ms)) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("a Write after a cut still waits on the paused page")
	}
	n, err := s.Drop()
	if err != nil || n != 7200+ahead+frame20ms {
		t.Fatalf("Drop = %d, %v; want %d: all sent and the frame the cut dropped", n, err, 7200+ahead+frame20ms)
	}
	fill(t, s, 7200)
	again := make(chan error, 1)
	go func() { again <- s.Write(make([]int16, frame20ms)) }()
	select {
	case err := <-again:
		t.Fatalf("control: a Write past the hold after the Drop returned (%v); the cut outlived it", err)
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

// TestACutFreesAWriteHeldByAPausedPage fails if, through the Output's own
// mixer, a barge-in (Output.Cancel, then Speaker.Cut) does not flush a page
// that paused for Sami while the mixer's Write waits on it: the cut would
// reach the page only when it resumed (the finding on dabfbb7: with the
// pause ahead full, the Write held the mixer from the Drop). The control:
// Cancel alone leaves the flush held, so the test can see the hold; a Cut
// then frees it.
func TestACutFreesAWriteHeldByAPausedPage(t *testing.T) {
	for _, cut := range []bool{true, false} {
		t.Run(fmt.Sprint("cut ", cut), func(t *testing.T) {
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
			pcm := make([]byte, 2*3*SpeakerRate) // 3 s of speech
			for i := 0; i < len(pcm); i += 2 {
				binary.LittleEndian.PutUint16(pcm[i:], 1000)
			}
			go func() {
				_ = out.Begin(audio.InputVoice, nil).WriteAll(ctx, pcm, audio.AudioFormat{SampleRate: SpeakerRate, Channels: 1, Encoding: audio.EncodingPCM16})
			}()
			limit := s.hold + int64(speakerPauseAhead)*SpeakerRate/int64(time.Second)
			waitFor(t, "the mixer to fill the paused page", func() bool {
				s.mu.Lock()
				defer s.mu.Unlock()
				return s.written-s.played >= limit-frame20ms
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
			if cut {
				s.Cut()
			}
			deadline := time.Now().Add(500 * time.Millisecond)
			for flushes() == 0 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			switch {
			case cut && flushes() == 0:
				t.Fatal("the cut did not flush the paused page within 500 ms")
			case !cut && flushes() != 0:
				t.Fatal("control: Cancel alone flushed the page; the test does not see the held Write")
			case !cut:
				s.Cut()
				waitFor(t, "the flush once the cut came", func() bool { return flushes() > 0 })
			}
		})
	}
}
