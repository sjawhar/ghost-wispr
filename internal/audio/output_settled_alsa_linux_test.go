//go:build linux

package audio

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// TestNothingSettlesThatTheDeviceCanStillGiveBack fails if a playback's
// Settled prefix holds a sample the device has not played, which a Drop then
// gives back unheard (Sol's review of #274 at ab91167f, ported). The real
// ALSA stream plays on a fakePCM with an 80 ms buffer, whose model of the
// room counts what it heard; the Output's history is then 8,160 samples, 170
// ms. 8,640 samples are queued and 18 frames of 480 written through the
// Output's mixFrame, wrote and settlePlayed, each write's account read from
// the stream as the mixer reads it (readAccount). The receipt is read, the
// playback cut (CancelPlaybacks), and the device's audio taken back
// (alsaStream.Drop). With 3 ms in flight past the buffer, the control, the
// room heard 4,656 samples and the history bounds the prefix to 480. With 100
// ms in flight the room heard none and the device's delay is 180 ms: nothing
// settles, before or after the cut, and the Drop gives back all 8,640. On
// the history alone 480 settled there, and stayed settled after the cut.
func TestNothingSettlesThatTheDeviceCanStillGiveBack(t *testing.T) {
	for _, tc := range []struct {
		inflight int
		want     int64
	}{
		{inflight: 144, want: 480}, // control
		{inflight: 4800, want: 0},
	} {
		t.Run(fmt.Sprintf("%d frames in flight", tc.inflight), func(t *testing.T) {
			pcm := newFakePCM(48000, 3840)
			pcm.lockstep, pcm.inflight = true, tc.inflight
			stream := streamOn(pcm)
			defer func() { _ = stream.Close() }()
			o := &Output{inputs: map[string]*outputInput{}, wake: make(chan struct{}, 1), eventWake: make(chan struct{}, 1)}
			p := o.Begin(InputVoice, "answer")
			const samples = 8640
			if err := p.WriteAll(context.Background(), holdsTone(samples, 1700), mono48k); err != nil {
				t.Fatal(err)
			}
			hist := 2*stream.BufferFrames() + 480
			o.startStream(hist, 480)
			frame, sum := make([]int16, 480), make([]float32, 480)
			for range 18 {
				o.mu.Lock()
				o.mixFrame(frame, sum, 48000, hist, time.Now())
				seq := o.mixed
				o.mu.Unlock()
				if err := stream.Write(frame); err != nil {
					t.Fatal(err)
				}
				o.wrote(seq, time.Now(), 0)
				o.settlePlayed(seq, readAccount(stream, nil, 48000))
			}
			heard := 0
			pcm.heard(func(int16, time.Time) { heard++ })
			delay, err := stream.Delay()
			if err != nil {
				t.Fatal(err)
			}
			settled, gone := p.Settled()
			if tc.inflight == 144 && heard == 0 {
				t.Fatal("control: the room heard nothing with 3 ms in flight")
			}
			if ended := o.CancelPlaybacks(p); len(ended) != 1 || ended[0] != p {
				t.Fatal("control: the cut did not end the playback")
			}
			returned, err := stream.Drop()
			if err != nil {
				t.Fatal(err)
			}
			after, goneAfter := p.Settled()
			waited := p.WaitSettled(context.Background(), settled+1)
			t.Logf("history %d, in flight %d: heard %d, delay %v, settled %d (gone %v) -> %d (gone %v) after the cut, Drop gave back %d",
				hist, tc.inflight, heard, delay, settled, gone, after, goneAfter, returned)
			if settled != tc.want || gone {
				t.Errorf("before the cut: settled %d, gone %v; want %d, false", settled, gone, tc.want)
			}
			if settled > int64(heard) {
				t.Errorf("settled %d samples while the room heard %d", settled, heard)
			}
			if after != settled || after > int64(samples-returned) {
				t.Errorf("after the cut: settled %d, though the Drop gave back %d of the %d samples unheard", after, returned, samples)
			}
			if !errors.Is(waited, ErrCancelled) {
				t.Errorf("waiting past the cut playback's prefix: %v, want ErrCancelled", waited)
			}
		})
	}
}

// TestALossNoReplayGivesBackSettlesNothing fails if audio the device lost,
// which the replay could not give back, settles on a later account, or if
// the playback that lost it runs on (Sol's review of #274 at 5334ea3c,
// ported). As in TestNothingSettlesThatTheDeviceCanStillGiveBack, 8,640
// samples are queued and 18 frames written on a fakePCM with an 80 ms buffer;
// then the PCM is suspended and cannot resume, so the 19th write's recovery
// discards what the device held, and the Output replays at most its history,
// 8,160 samples (replay). With 3 ms in flight, the control, 4,464 samples are
// given back, all replayed: 480 samples settle before the recovery and 960
// after, and the cut ends the running playback. With 100 ms in flight 9,120
// samples are given back, more than the history: the first 960 never play.
// Nothing settles, before or after the recovery or the cut, the playback has
// ended with ErrDeviceLost, and its waiter returns that error. On the
// account alone 960 settled there, the 19th frame less the 17 the history
// and the device's delay hold back.
func TestALossNoReplayGivesBackSettlesNothing(t *testing.T) {
	for _, tc := range []struct {
		inflight, lost int
		before, after  int64
		lostAudio      bool
	}{
		{inflight: 144, lost: 4464, before: 480, after: 960}, // control
		{inflight: 4800, lost: 9120, lostAudio: true},
	} {
		t.Run(fmt.Sprintf("%d frames in flight", tc.inflight), func(t *testing.T) {
			pcm := newFakePCM(48000, 3840)
			pcm.lockstep, pcm.inflight = true, tc.inflight
			stream := streamOn(pcm)
			defer func() { _ = stream.Close() }()
			o := &Output{inputs: map[string]*outputInput{}, wake: make(chan struct{}, 1), eventWake: make(chan struct{}, 1)}
			p := o.Begin(InputVoice, "answer")
			if err := p.WriteAll(context.Background(), holdsTone(8640, 1700), mono48k); err != nil {
				t.Fatal(err)
			}
			hist := 2*stream.BufferFrames() + 480
			o.startStream(hist, 480)
			frame, sum := make([]int16, 480), make([]float32, 480)
			mix := func() uint64 {
				o.mu.Lock()
				defer o.mu.Unlock()
				o.mixFrame(frame, sum, 48000, hist, time.Now())
				return o.mixed
			}
			for range 18 {
				seq := mix()
				if err := stream.Write(frame); err != nil {
					t.Fatal(err)
				}
				o.wrote(seq, time.Now(), 0)
				o.settlePlayed(seq, readAccount(stream, nil, 48000))
			}
			if before, _ := p.Settled(); before != tc.before {
				t.Fatalf("control: %d samples settled before the recovery, want %d", before, tc.before)
			}
			pcm.suspend()
			seq := mix()
			if err := stream.Write(frame); err != nil {
				t.Fatal(err)
			}
			lost := stream.takeAgain()
			if lost != tc.lost {
				t.Fatalf("control: the recovery gave back %d frames, want %d", lost, tc.lost)
			}
			if _, err := o.replay(stream, make([]int16, hist), sum, 480, lost, stream.takeAgain); err != nil {
				t.Fatal(err)
			}
			o.wrote(seq, time.Now(), 0)
			o.settlePlayed(seq, readAccount(stream, nil, 48000))
			heard := 0
			pcm.heard(func(int16, time.Time) { heard++ })
			settled, gone := p.Settled()
			ended := o.CancelPlaybacks(p)
			after, _ := p.Settled()
			waited := p.WaitSettled(context.Background(), settled+1)
			t.Logf("in flight %d: gave back %d, history %d, heard %d, settled %d (gone %v) after the recovery, %d after the cut, the cut ended %d, waiting past it: %v",
				tc.inflight, lost, hist, heard, settled, gone, after, len(ended), waited)
			if settled != tc.after || after != tc.after {
				t.Errorf("settled %d after the recovery and %d after the cut, want %d", settled, after, tc.after)
			}
			if settled > int64(heard) {
				t.Errorf("settled %d samples while the room heard %d", settled, heard)
			}
			switch {
			case tc.lostAudio && (!gone || len(ended) != 0 || !errors.Is(waited, ErrDeviceLost)):
				t.Errorf("after the loss: gone %v, the cut ended %d, waiting returned %v; want gone, no cut, ErrDeviceLost", gone, len(ended), waited)
			case !tc.lostAudio && (gone || len(ended) != 1 || !errors.Is(waited, ErrCancelled)):
				t.Errorf("control: gone %v before the cut, the cut ended %d, waiting returned %v; want running, one, ErrCancelled", gone, len(ended), waited)
			}
			// A playback begun after the loss lost nothing: it plays and
			// settles on, its frames after the barrier.
			q := o.Begin(InputVoice, "next")
			if err := q.WriteAll(context.Background(), holdsTone(4800, 1700), mono48k); err != nil {
				t.Fatal(err)
			}
			for range 30 {
				seq := mix()
				if err := stream.Write(frame); err != nil {
					t.Fatal(err)
				}
				o.wrote(seq, time.Now(), 0)
				o.settlePlayed(seq, readAccount(stream, nil, 48000))
			}
			if n, gone := q.Settled(); n != 4800 || gone {
				t.Errorf("a playback begun after the recovery: settled %d, gone %v; want 4800, false", n, gone)
			}
		})
	}
}
