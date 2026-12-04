package gptlive

import (
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

func TestHeldSpeechUsesTheHundredMillisecondAudioBoundary(t *testing.T) {
	at := time.Unix(100, 0)
	s := &session{}
	first := s.heldSpeechLocked(at)
	s.heldAudioAt = at
	s.appendHeldLocked("first answer", at)
	if id := s.heldSpeechLocked(at.Add(99 * time.Millisecond)); id != first {
		t.Fatalf("speech after 99ms without audio = %d, want the first speech %d", id, first)
	}
	id := s.heldSpeechLocked(at.Add(100 * time.Millisecond))
	if id == 0 || id == first {
		t.Fatalf("speech after 100ms without audio = %d, want a new speech after %d", id, first)
	}
	if saved := s.Saved(); len(saved) != 1 || saved[0].Text != "first answer" {
		t.Fatalf("Saved after the held audio boundary = %+v, want the completed first answer", saved)
	}
	if later := s.heldSpeechLocked(at.Add(time.Second)); later != id {
		t.Fatalf("speech with no new audio = %d, want the already allocated next speech %d", later, id)
	}
}

func TestTextOnlyHeldAnswerStartsWithNoAudioTimestamp(t *testing.T) {
	output := audio.NewOutput(audio.OutputConfig{})
	t.Cleanup(func() { _ = output.Close() })
	s, _ := openLifecycleSession(t, output, nil)
	old := speechOwners.Add(1)
	s.mu.Lock()
	s.current = &speech{id: old, transcriptBounded: true, savedIndex: -1, done: make(chan struct{})}
	s.mu.Unlock()
	s.HoldAudio(true)
	s.said("fresh answer prefix")
	s.mu.Lock()
	first, audioAt := s.heldSpeech, s.heldAudioAt
	later := s.heldSpeechLocked(time.Now().Add(250 * time.Millisecond))
	s.mu.Unlock()
	if first == 0 || first == old || !audioAt.IsZero() {
		t.Fatalf("text-only owner=%d, old=%d, audio timestamp=%v; want a fresh owner with no audio timestamp", first, old, audioAt)
	}
	if later != first {
		t.Fatalf("text-only owner changed from %d to %d before its audio began", first, later)
	}
}

func TestHeldTailAndFreshAnswerUseIndependentAudioClocks(t *testing.T) {
	at := time.Unix(100, 0)
	old := speechOwners.Add(1)
	s := &session{heldTailSpeech: old, heldTailAt: at}
	fresh := s.heldSpeechLocked(at.Add(time.Millisecond))
	s.appendHeldLocked("fresh answer prefix", at.Add(time.Millisecond))
	if fresh == old || !s.heldAudioAt.IsZero() {
		t.Fatal("fresh text inherited the old tail's owner or audio time")
	}
	for _, elapsed := range []time.Duration{99 * time.Millisecond, 198 * time.Millisecond} {
		now := at.Add(elapsed)
		if owner := s.heldAudioOwnerLocked(now); owner != old {
			t.Fatalf("contiguous tail at %v got owner %d, want %d", elapsed, owner, old)
		}
		if s.heldSpeech != fresh || !s.heldAudioAt.IsZero() || !s.heldTailAt.Equal(now) {
			t.Fatal("old tail changed fresh answer timing or did not refresh its own timing")
		}
	}
	start := at.Add(298 * time.Millisecond)
	if owner := s.heldAudioOwnerLocked(start); owner != fresh {
		t.Fatalf("delayed first answer audio got owner %d, want fresh owner %d", owner, fresh)
	}
	if s.heldTailSpeech != 0 || !s.heldTailAt.IsZero() || !s.heldAudioAt.Equal(start) {
		t.Fatal("expired tail survived into the fresh answer's own audio")
	}
	if owner := s.heldAudioOwnerLocked(start.Add(99 * time.Millisecond)); owner != fresh {
		t.Fatalf("answer audio within its own gap got owner %d, want %d", owner, fresh)
	}
	next := s.heldAudioOwnerLocked(start.Add(199 * time.Millisecond))
	if next == 0 || next == fresh || next == old {
		t.Fatalf("separate answer after its own 100ms silence got old owner %d", next)
	}
}
