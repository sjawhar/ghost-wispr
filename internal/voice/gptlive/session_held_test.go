package gptlive

import (
	"testing"
	"time"
)

func TestHeldSpeechUsesTheHundredMillisecondAudioBoundary(t *testing.T) {
	at := time.Unix(100, 0)
	s := &session{nextSpeech: 1, heldSpeech: 1, heldAudioAt: at}
	s.appendHeldLocked("first answer", at)
	if id := s.heldSpeechLocked(at.Add(99 * time.Millisecond)); id != 1 {
		t.Fatalf("speech after 99ms without audio = %d, want the first speech", id)
	}
	id := s.heldSpeechLocked(at.Add(100 * time.Millisecond))
	if id == 0 || id == 1 {
		t.Fatalf("speech after 100ms without audio = %d, want a new speech", id)
	}
	if saved := s.Saved(); len(saved) != 1 || saved[0].Text != "first answer" {
		t.Fatalf("Saved after the held audio boundary = %+v, want the completed first answer", saved)
	}
	if later := s.heldSpeechLocked(at.Add(time.Second)); later != id {
		t.Fatalf("speech with no new audio = %d, want the already allocated next speech %d", later, id)
	}
}
