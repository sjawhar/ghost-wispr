package voice

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

// The tests here hold a sound to what the speaker still plays of it: a
// notification belongs to its answers or hands until its last frame has
// played, however late the speaker plays it, and an error sound for a
// meeting plays only while the recorder holds that meeting.

// chimeFrames is how many 20 ms frames a sound is written in.
func chimeFrames(pcm []byte) int { return (len(pcm) + 959) / 960 }

// TestANotificationKeepsItsOwnersUntilItDrains fails if a hand sound whose
// frames are all queued, and still play from the speaker (its tail held up
// past any fixed allowance), is forgotten as played: the last hand coming
// down must cut it. A hand still up keeps it: the control.
func TestANotificationKeepsItsOwnersUntilItDrains(t *testing.T) {
	runParallel(t)
	for _, lowered := range []bool{false, true} {
		t.Run(map[bool]string{false: "the hand still up", true: "the last hand lowered"}[lowered], func(t *testing.T) {
			r, _, _ := newHandsWaitingRig(t)
			r.speaker.holdDrain(audio.InputChime)
			h := testHand("h1", "ABC-12", time.Minute)
			if err := r.s.RaiseHand(h); err != nil {
				t.Fatal(err)
			}
			eventually(t, "every frame of the hand sound queued", func() bool {
				return r.speaker.written(audio.InputChime) >= chimeFrames(HandChime())
			})
			r.speaker.mu.Lock()
			gen := r.speaker.gen[audio.InputChime]
			r.speaker.mu.Unlock()
			time.Sleep(500 * time.Millisecond) // the speaker still plays it
			if lowered {
				r.s.LowerHands(h.Membership)
			}
			r.speaker.mu.Lock()
			cut := r.speaker.gen[audio.InputChime] != gen
			r.speaker.mu.Unlock()
			switch {
			case !lowered && cut:
				t.Fatal("control: a hand still up lost the sound the speaker still plays")
			case lowered && !cut:
				t.Fatal("the hand sound the speaker still played was left playing after its last hand came down")
			}
		})
	}
}

// TestASoundWaitsForTheOneStillPlaying fails if a hand raised while another
// hand's sound still plays from the speaker is counted as sounded by it, or
// gets a sound of its own begun on top of it. Its own sound plays once the
// first has played out.
func TestASoundWaitsForTheOneStillPlaying(t *testing.T) {
	runParallel(t)
	r, _, _ := newHandsWaitingRig(t)
	r.speaker.holdDrain(audio.InputChime)
	if err := r.s.RaiseHand(testHand("h1", "ABC-12", time.Minute)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "every frame of the first hand sound queued", func() bool {
		return r.speaker.written(audio.InputChime) >= chimeFrames(HandChime())
	})
	second := testHand("h2", "XYZ-9", time.Minute)
	if err := r.s.RaiseHand(second); err != nil {
		t.Fatal(err)
	}
	never(t, "a second sound begun while the first still played", 300*time.Millisecond, func() bool {
		names, _ := r.speaker.chimePlaybacks()
		return len(names) > 1
	})
	r.s.mu.Lock()
	i := slices.IndexFunc(r.s.pending, func(p *pendingAnswer) bool { return p.hand == second })
	chimed := i >= 0 && r.s.pending[i].chimed
	r.s.mu.Unlock()
	if chimed {
		t.Fatal("the second hand was counted as sounded by a sound that had finished writing before it was raised")
	}
	r.speaker.finish(audio.InputChime)
	eventually(t, "the second hand's own sound once the first played out", func() bool {
		names, _ := r.speaker.chimePlaybacks()
		return len(names) == 2 && names[1] == "hand"
	})
}

// TestAMeetingErrorSoundReadsItsMeeting fails if an error sound for a
// meeting, held up before its first frame, plays once the recorder ended
// that meeting. A live meeting's error sound plays: the control.
func TestAMeetingErrorSoundReadsItsMeeting(t *testing.T) {
	runParallel(t)
	for _, ended := range []bool{false, true} {
		t.Run(map[bool]string{false: "the meeting records on", true: "the recorder ended the meeting"}[ended], func(t *testing.T) {
			meeting, end := context.WithCancel(context.Background())
			defer end()
			r := newRigWith(t, newFakeConcierge(), func(cfg *SupervisorConfig, _ *rig) {
				cfg.Meeting = func(string) context.Context { return meeting }
			})
			release := r.speaker.holdBegins(audio.InputChime)
			r.s.mu.Lock()
			r.s.errorLocked("sess-1")
			r.s.mu.Unlock()
			time.Sleep(20 * time.Millisecond)
			if ended {
				end()
			}
			release()
			if !ended {
				eventually(t, "control: the live meeting's error sound", func() bool { return r.speaker.written(audio.InputChime) > 0 })
				return
			}
			never(t, "the error sound played after the recorder ended its meeting", 200*time.Millisecond, func() bool {
				return r.speaker.written(audio.InputChime) > 0
			})
		})
	}
}

// chimeGen is the fake speaker's generation of the chime input: a Cancel of
// that input moves it on.
func chimeGen(r *rig) int {
	r.speaker.mu.Lock()
	defer r.speaker.mu.Unlock()
	return r.speaker.gen[audio.InputChime]
}

// TestAQueuedErrorSoundEndsWithItsMeeting fails if an error sound for a
// meeting, every frame of it queued and still playing from the speaker, plays
// on once the recorder ended that meeting: its producer keeps it until it has
// played out and cuts what is still queued of it when the meeting ends. A
// live meeting's error sound plays out: the control.
func TestAQueuedErrorSoundEndsWithItsMeeting(t *testing.T) {
	runParallel(t)
	for _, ended := range []bool{false, true} {
		t.Run(map[bool]string{false: "the meeting records on", true: "the recorder ended the meeting"}[ended], func(t *testing.T) {
			meeting, end := context.WithCancel(context.Background())
			defer end()
			r := newRigWith(t, newFakeConcierge(), func(cfg *SupervisorConfig, _ *rig) {
				cfg.Meeting = func(string) context.Context { return meeting }
			})
			r.speaker.holdDrain(audio.InputChime)
			r.s.mu.Lock()
			r.s.errorLocked("sess-1")
			r.s.mu.Unlock()
			eventually(t, "every frame of the error sound queued", func() bool {
				return r.speaker.written(audio.InputChime) >= chimeFrames(ErrorChime())
			})
			gen := chimeGen(r)
			cut := func() bool { return chimeGen(r) != gen }
			if !ended {
				never(t, "control: the live meeting's error sound was cut", 300*time.Millisecond, cut)
				return
			}
			end()
			eventually(t, "the queued error sound cut once the recorder ended its meeting", cut)
		})
	}
}

// TestAnErrorSoundsCutSparesANewerSound fails if an ended meeting's error
// sound, whose playback a cut of the chime input already ended, cuts that
// input again once its producer learns the meeting ended: a sound begun after
// the first cut is a newer one, and plays on.
func TestAnErrorSoundsCutSparesANewerSound(t *testing.T) {
	runParallel(t)
	old, endOld := context.WithCancel(context.Background())
	defer endOld()
	recording, endRecording := context.WithCancel(context.Background())
	defer endRecording()
	r := newRigWith(t, newFakeConcierge(), func(cfg *SupervisorConfig, _ *rig) {
		cfg.Meeting = func(id string) context.Context {
			if id == "sess-1" {
				return old
			}
			return recording
		}
	})
	r.speaker.holdDrain(audio.InputChime)
	r.s.mu.Lock()
	r.s.errorLocked("sess-1")
	r.s.mu.Unlock()
	eventually(t, "every frame of the old meeting's error sound queued", func() bool {
		return r.speaker.written(audio.InputChime) >= chimeFrames(ErrorChime())
	})
	before := chimeGen(r)
	// Under the Supervisor's lock, so the old sound's producer learns of none
	// of it until all of it has happened: a cut ends the old sound's playback,
	// the recorder ends its meeting, and a newer sound begins.
	r.s.mu.Lock()
	r.s.cutChimeLocked(true)
	endOld()
	r.s.errorLocked("sess-2")
	r.s.mu.Unlock()
	eventually(t, "every frame of the newer sound queued", func() bool {
		return r.speaker.written(audio.InputChime) >= 2*chimeFrames(ErrorChime())
	})
	time.Sleep(300 * time.Millisecond)
	if got := chimeGen(r); got != before+1 {
		t.Fatalf("the chime input was cut %d times, want once: the old meeting's error sound cut the newer sound", got-before)
	}
}

// beginGate is the fake speaker with its first Begin of the chime input held
// until release, entered closed once it is held.
type beginGate struct {
	*fakeSpeaker
	entered, release chan struct{}
	once             sync.Once
}

func (g *beginGate) Begin(input string, owner any) Playback {
	if input == audio.InputChime {
		g.once.Do(func() {
			close(g.entered)
			<-g.release
		})
	}
	return g.fakeSpeaker.Begin(input, owner)
}

// TestAnErrorSoundBegunAfterACutEndsWithItsMeeting fails if an error sound for
// a meeting, scheduled before a stop cut the chime input but begun only after
// it, leaves frames queued once the recorder ended the meeting: the stop did
// not cut a playback that had not begun, so it must not excuse the sound from
// its meeting's end. With no stop before it, the sound is cut at the meeting's
// end: the control.
func TestAnErrorSoundBegunAfterACutEndsWithItsMeeting(t *testing.T) {
	runParallel(t)
	for _, stopFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "no stop before it begins", true: "a stop before it begins"}[stopFirst], func(t *testing.T) {
			meeting, end := context.WithCancel(context.Background())
			defer end()
			var gate *beginGate
			r := newRigWith(t, newFakeConcierge(), func(cfg *SupervisorConfig, r *rig) {
				gate = &beginGate{fakeSpeaker: r.speaker, entered: make(chan struct{}), release: make(chan struct{})}
				cfg.Speaker = gate
				cfg.Meeting = func(string) context.Context { return meeting }
			})
			var released sync.Once
			release := func() { released.Do(func() { close(gate.release) }) }
			defer release()
			r.speaker.holdDrain(audio.InputChime)
			r.s.mu.Lock()
			r.s.errorLocked("sess-1")
			r.s.mu.Unlock()
			select {
			case <-gate.entered:
			case <-time.After(3 * time.Second):
				t.Fatal("UNKNOWN: the error sound's producer never reached Begin")
			}
			if stopFirst {
				r.s.Stop("a stop before the error sound begins")
			}
			before := chimeGen(r)
			release()
			time.Sleep(300 * time.Millisecond) // the producer writes what it may
			written := r.speaker.written(audio.InputChime)
			if !stopFirst && written < chimeFrames(ErrorChime()) {
				t.Fatalf("control: the error sound queued %d frames of %d", written, chimeFrames(ErrorChime()))
			}
			end()
			time.Sleep(300 * time.Millisecond)
			if written > 0 && chimeGen(r) == before {
				t.Fatalf("%d frames of the error sound stayed queued after the recorder ended its meeting", written)
			}
		})
	}
}
