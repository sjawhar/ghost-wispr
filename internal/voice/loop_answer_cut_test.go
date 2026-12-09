package voice

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

// answerCutRig is a loop whose held result plays the answer sound, and whose
// voice, and the light's red, a test can take away.
type answerCutRig struct {
	*loopRig
	noVoice atomic.Bool
	notRed  atomic.Bool
}

func newAnswerCutRig(t *testing.T) *answerCutRig {
	t.Helper()
	a := &answerCutRig{}
	a.loopRig = newLoopRig(t, true, func(c *LoopConfig, r *loopRig) {
		c.Recorder = &heldRecorder{fakeLoopRecorder: r.rec}
		c.Waiting = &fakeWaitingLight{}
		c.Red = func() bool { return !a.notRed.Load() }
		c.Voice = func() (Voice, error) {
			if a.noVoice.Load() {
				return nil, errors.New("no voice configured")
			}
			return r.voice, nil
		}
	})
	return a
}

// chimeSpeeches are the speeches on the chime input, starts and ends, in
// order.
func (r *loopRig) chimeSpeeches() []audio.SpeechEvent {
	r.speechMu.Lock()
	defer r.speechMu.Unlock()
	var out []audio.SpeechEvent
	for _, e := range r.speeches {
		if e.Input == audio.InputChime {
			out = append(out, e)
		}
	}
	return out
}

// answerSoundPlaying delivers an agent's message, so the answer sound
// plays, and returns the speaker's number of its speech once it began.
func (a *answerCutRig) answerSoundPlaying(t *testing.T) uint64 {
	t.Helper()
	if err := a.l.Deliver(context.Background(), message()); err != nil {
		t.Fatal(err)
	}
	var speech uint64
	eventually(t, "the answer sound begins", func() bool {
		for _, e := range a.chimeSpeeches() {
			if e.Started {
				speech = e.Speech
				return true
			}
		}
		return false
	})
	if n := a.count("answer_chime"); n != 1 {
		t.Fatalf("control: %d answer sounds, want the one the message plays", n)
	}
	// Some of it plays first, as in the room.
	time.Sleep(60 * time.Millisecond)
	return speech
}

// answerSoundCut fails t unless speech, the answer sound, ended cut
// (audio.SpeechEvent.Cancelled) within bound of now.
func (a *answerCutRig) answerSoundCut(t *testing.T, speech uint64, bound time.Duration) {
	t.Helper()
	deadline := time.Now().Add(bound)
	for {
		for _, e := range a.chimeSpeeches() {
			if e.Speech == speech && !e.Started {
				if !e.Cancelled {
					t.Fatal("the answer sound played on to its end after the wake")
				}
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the answer sound still played %v after the wake", bound)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestAWakeCutsTheAnswerChime fails if the answer sound of a held result
// plays on over the wake sound of a new call (R4: the wake sound within
// 300 ms of the transcript event), or if the wake sound itself is cut.
func TestAWakeCutsTheAnswerChime(t *testing.T) {
	a := newAnswerCutRig(t)
	answer := a.answerSoundPlaying(t)
	a.hear("Wispr, what is new?", true)
	a.waitOpen()
	a.answerSoundCut(t, answer, 200*time.Millisecond)
	eventually(t, "the whole wake sound", func() bool {
		for _, e := range a.chimeSpeeches() {
			if e.Speech > answer && !e.Started {
				if e.Cancelled {
					t.Fatal("the wake sound was cut")
				}
				return true
			}
		}
		return false
	})
}

// TestAWakeThatStartsNoExchangeStillCutsTheAnswerChime fails if the answer
// sound plays on after a wake whose exchange does not start, as one whose
// voice cannot be built, which plays the error sound instead (from review
// 6004985046 of #144), or one heard as the light stops being red.
func TestAWakeThatStartsNoExchangeStillCutsTheAnswerChime(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fail     func(a *answerCutRig)
		opens    bool
		errSound bool
	}{
		{"the voice cannot be built", func(a *answerCutRig) { a.noVoice.Store(true) }, false, true},
		{"the light is not red", func(a *answerCutRig) { a.notRed.Store(true) }, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAnswerCutRig(t)
			answer := a.answerSoundPlaying(t)
			tc.fail(a)
			a.hear("Wispr, what is new?", true)
			a.answerSoundCut(t, answer, 200*time.Millisecond)
			if tc.errSound {
				eventually(t, "the error sound", func() bool { return a.count("error_sound") == 1 })
			}
			if !tc.opens {
				a.noOpen("control: the wake opened a voice", 100*time.Millisecond)
			}
		})
	}
}
