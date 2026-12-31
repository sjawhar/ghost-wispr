package phone

import (
	"encoding/json"
	"sync"
	"testing"
	"time"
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
