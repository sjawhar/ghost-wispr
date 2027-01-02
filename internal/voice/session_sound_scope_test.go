package voice

import (
	"sync"
	"testing"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
)

// TestAnOldMeetingsEndCutsNoSoundOfTheCurrentOne fails if a meeting's end
// or delete cuts the other meeting's sound, or leaves its own sound playing:
// an old meeting's end reaching the loop after the next meeting started, and
// the current meeting's end or delete while the old meeting's sound waits.
// The speaker tells the two sounds apart by sign: every sample of the old one
// is positive, every sample of the current one negative. Both sounds have
// begun and wait for the speaker to open, as with a slow device, so neither
// has played when the event comes. The control, both meetings' ends, leaves
// the speaker silent.
func TestAnOldMeetingsEndCutsNoSoundOfTheCurrentOne(t *testing.T) {
	const loud = 8000  // of the 9600 samples a sound gives the speaker at 48 kHz
	const marker = 100 // the marker sound's samples, far below loud/2
	for _, tc := range []struct {
		event        string
		old, current bool // whose sound the speaker plays
	}{
		{"the old meeting's end", false, true},
		{"the old meeting's delete", false, true},
		{"the current meeting's end", true, false},
		{"the current meeting's delete", true, false},
		{"control: both meetings' ends", false, false},
	} {
		t.Run(tc.event, func(t *testing.T) {
			r, _, _ := heldRig(t)
			dev := &signedDevice{}
			opening, release := make(chan struct{}), make(chan struct{})
			var openingOnce, releaseOnce sync.Once
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
				openingOnce.Do(func() { close(opening) })
				<-release
				return dev, 48000, nil
			}})
			t.Cleanup(func() {
				releaseOnce.Do(func() { close(release) })
				_ = out.Close()
			})
			r.l.mu.Lock()
			r.l.cfg.Output = out
			r.l.playWhenLocked(steadySound(12000), func(monoclock.Stamp) {}, nil, "sess-1")
			r.l.mu.Unlock()
			waitFor(t, opening, "the old meeting's sound opening the speaker")
			r.startSession("sess-2")
			// The sound asks whether it may play its first frame once its
			// playback has begun.
			begun := make(chan struct{})
			var begunOnce sync.Once
			r.l.mu.Lock()
			r.l.playWhenLocked(steadySound(-12000), func(monoclock.Stamp) {}, func() bool {
				begunOnce.Do(func() { close(begun) })
				return true
			}, "sess-2")
			r.l.mu.Unlock()
			waitFor(t, begun, "the current meeting's sound to begin")
			switch tc.event {
			case "the old meeting's end":
				r.l.SessionEnded("sess-1")
			case "the old meeting's delete":
				r.l.SessionsDeleted([]string{"sess-1"})
			case "the current meeting's end":
				r.l.SessionEnded("sess-2")
			case "the current meeting's delete":
				r.l.SessionsDeleted([]string{"sess-2"})
			default:
				r.l.SessionEnded("sess-1")
				r.l.SessionEnded("sess-2")
			}
			releaseOnce.Do(func() { close(release) })
			eventually(t, "the sounds to finish", func() bool {
				r.l.mu.Lock()
				defer r.l.mu.Unlock()
				return len(r.l.sounds) == 0
			})
			// A cut sound leaves the loop's sounds before its last write
			// returns. A quiet marker sound begun now is mixed with
			// whatever either sound still gives the speaker, so once the
			// speaker played the marker alone, the counts below are final.
			r.l.mu.Lock()
			r.l.playWhenLocked(steadySound(marker), func(monoclock.Stamp) {}, nil, "sess-3")
			r.l.mu.Unlock()
			eventually(t, "the marker sound to play", func() bool { return dev.exactly(marker) >= loud })
			old, current := dev.counts(loud / 2)
			if (old >= loud) != tc.old || (old == 0) == tc.old {
				t.Errorf("after %s the speaker played %d samples of the old meeting's sound, want it played %v", tc.event, old, tc.old)
			}
			if (current >= loud) != tc.current || (current == 0) == tc.current {
				t.Errorf("after %s the speaker played %d samples of the current meeting's sound, want it played %v", tc.event, current, tc.current)
			}
		})
	}
}

// steadySound is 0.2 s of one sample value, v, in ChimeFormat.
func steadySound(v int16) []byte {
	pcm := make([]byte, 2*ChimeFormat.SampleRate/5)
	for i := 0; i < len(pcm); i += 2 {
		pcm[i], pcm[i+1] = byte(uint16(v)), byte(uint16(v)>>8)
	}
	return pcm
}

// signedDevice counts the samples it plays above and below zero, so a test
// can tell a sound of positive samples from one of negative samples.
type signedDevice struct {
	pacedDevice
	mu      sync.Mutex
	samples []int16
}

func (d *signedDevice) Write(frame []int16) error {
	d.mu.Lock()
	d.samples = append(d.samples, frame...)
	d.mu.Unlock()
	return d.pacedDevice.Write(frame)
}

// counts is how many samples were above over, and how many below -over.
func (d *signedDevice) counts(over int16) (above, below int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, s := range d.samples {
		switch {
		case s > over:
			above++
		case s < -over:
			below++
		}
	}
	return above, below
}

// exactly is how many samples were v.
func (d *signedDevice) exactly(v int16) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, s := range d.samples {
		if s == v {
			n++
		}
	}
	return n
}
