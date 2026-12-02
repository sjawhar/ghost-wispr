package voice

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

// handOnFloor is the floor's entry for hand id's agent, as the Concierge reads
// it (Exchange.Floor), and the floor.
func handOnFloor(t *testing.T, r *rig, key string) (Waiting, Floor) {
	t.Helper()
	f := r.s.floorNow()
	for _, w := range f.Waiting {
		if w.Hand && w.IssueKey == key {
			return w, f
		}
	}
	t.Fatalf("no hand of %s on the floor: %+v", key, f.Waiting)
	return Waiting{}, f
}

// TestTheFloorSaysWhichSoundsOfferHoldsBack fails if the floor the
// Concierge reads (Exchange.Floor) does not hold back a sound that offer
// would not start now: while another sound plays, in the gap after a word
// (SoundGap), or while the voice speaks; so wispr_state's may_sound_now
// lists it (the parent's ruling on Sol's second review of #225, finding 8).
// The controls: each sound plays once its gate opens, and the floor then
// marks it sounded and holds nothing back.
func TestTheFloorSaysWhichSoundsOfferHoldsBack(t *testing.T) {
	// released waits for the hand's own sound once its gate opened, and for
	// the floor to hold nothing back once that sound played out; held: the
	// chime input's drain is held, and its sound is the second, so the test
	// ends it itself once all its frames are queued. A hand is sounded as
	// offer chooses its sound, before the sound's goroutine writes a frame,
	// and the fake speaker's finish ends only frames already written: ended
	// sooner, under load, the sound played on and held the floor (Sol's run
	// of #226 at 69517483).
	released := func(t *testing.T, r *rig, key string, held bool) {
		t.Helper()
		eventually(t, "the hand sound of "+key+" once its gate opened", func() bool {
			w, _ := handOnFloorQuiet(r, key)
			return w.Sounded
		})
		if held {
			eventually(t, "every frame of the second hand sound queued", func() bool {
				return r.speaker.written(audio.InputChime) >= 2*chimeFrames(HandChime())
			})
			r.speaker.finish(audio.InputChime)
		}
		eventually(t, "the floor holding nothing back once the sound played out", func() bool {
			_, f := handOnFloorQuiet(r, key)
			return !f.HandSoundHeld
		})
	}
	t.Run("another sound plays", func(t *testing.T) {
		r, _, _ := newHandsWaitingRig(t)
		r.speaker.holdDrain(audio.InputChime)
		if err := r.s.RaiseHand(testHand("h1", "ABC-12", time.Minute)); err != nil {
			t.Fatal(err)
		}
		eventually(t, "every frame of the first hand sound queued", func() bool {
			return r.speaker.written(audio.InputChime) >= chimeFrames(HandChime())
		})
		if err := r.s.RaiseHand(testHand("h2", "XYZ-9", time.Minute)); err != nil {
			t.Fatal(err)
		}
		if w, f := handOnFloor(t, r, "XYZ-9"); w.Sounded || !f.HandSoundHeld {
			t.Errorf("while the first sound plays, the second hand is sounded %v and its sound held %v; want it unsounded and held", w.Sounded, f.HandSoundHeld)
		}
		r.speaker.finish(audio.InputChime)
		released(t, r, "XYZ-9", true)
	})
	t.Run("the gap after a word", func(t *testing.T) {
		// A gap well inside eventually's 2 s, so the sound it holds back
		// plays within the wait once it ends.
		r := newRigWith(t, newFakeConcierge(), func(cfg *SupervisorConfig, _ *rig) { cfg.SoundGap = time.Second })
		r.heard("We talked about the budget.", true, false)
		if err := r.s.RaiseHand(testHand("h1", "ABC-12", time.Minute)); err != nil {
			t.Fatal(err)
		}
		if w, f := handOnFloor(t, r, "ABC-12"); w.Sounded || !f.HandSoundHeld {
			t.Errorf("right after a word, the hand is sounded %v and its sound held %v; want it unsounded and held", w.Sounded, f.HandSoundHeld)
		}
		if slices.Contains(r.speaker.soundsPlayed(), "hand") {
			t.Fatal("control: the hand sound played inside the gap after a word")
		}
		released(t, r, "ABC-12", false)
	})
	t.Run("the voice speaks", func(t *testing.T) {
		r, _, _ := newHandsWaitingRig(t)
		pb := r.speaker.Begin(audio.InputVoice, nil)
		if err := pb.Write(context.Background(), make([]byte, 960), audio.AudioFormat{SampleRate: 24000, Channels: 1, Encoding: audio.EncodingPCM16}); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the voice speaking", func() bool {
			r.s.mu.Lock()
			defer r.s.mu.Unlock()
			return r.s.voiceSpeaking
		})
		if err := r.s.RaiseHand(testHand("h1", "ABC-12", time.Minute)); err != nil {
			t.Fatal(err)
		}
		if w, f := handOnFloor(t, r, "ABC-12"); w.Sounded || !f.HandSoundHeld {
			t.Errorf("while the voice speaks, the hand is sounded %v and its sound held %v; want it unsounded and held", w.Sounded, f.HandSoundHeld)
		}
		never(t, "the hand sound while the voice speaks", 300*time.Millisecond, func() bool { return slices.Contains(r.speaker.soundsPlayed(), "hand") })
		r.speaker.finish(audio.InputVoice)
		r.speaker.endSpeech(audio.InputVoice)
		released(t, r, "ABC-12", false)
	})
}

// handOnFloorQuiet is handOnFloor, with a zero entry when the hand is not on
// the floor.
func handOnFloorQuiet(r *rig, key string) (Waiting, Floor) {
	f := r.s.floorNow()
	for _, w := range f.Waiting {
		if w.Hand && w.IssueKey == key {
			return w, f
		}
	}
	return Waiting{}, f
}
