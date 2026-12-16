package audio

import (
	"slices"
	"sync"
	"testing"
	"time"
)

// The tests of CancelPlaybacks check, each in one place a sample can sit,
// that none of a cut playback's audio reaches the stream after the cut but
// the frame the stream was writing, and that another playback plays on.

// TestCancelPlaybacksDropsQueuedAudio fails if a cut playback's queued
// samples still play, the rest of a segment the mixer had started on (a
// partly used frame of it) included, or if the cut ends or holds back
// another playback queued on the same input. p queues 15 ms (720 samples of
// 1000) and q 20 ms of 2000 before the stream opens; the stream holds its
// first write, p's first 480 samples, so the other 240 wait in the queue.
func TestCancelPlaybacksDropsQueuedAudio(t *testing.T) {
	s, out := newCutOutput(t, map[int]*hold{1: newHold()}, nil, nil)
	ctx := testContext(t)
	p, q := out.Begin(InputVoice, "p"), out.Begin(InputVoice, "q")
	writeAll(t, p, constant(48000, 15*time.Millisecond, 1000), mono48k)
	writeAll(t, q, constant(48000, 20*time.Millisecond, 2000), mono48k)
	s.open()
	s.reach(t, s.holds[1].reached, "its first write")
	out.CancelPlaybacks(p)
	s.holds[1].release()
	if err := q.Drain(ctx); err != nil {
		t.Fatalf("the other playback's Drain = %v", err)
	}
	after := s.samplesFrom(2)
	if n := count(after, 1000); n != 0 {
		t.Errorf("%d samples of the cut playback played after the frame in flight", n)
	}
	if n := count(after, 2000); n != 960 {
		t.Errorf("%d samples of the other playback played, want its 960", n)
	}
	if err := p.Write(ctx, constant(48000, 10*time.Millisecond, 1000), mono48k); err != ErrCancelled {
		t.Errorf("a Write of the cut playback = %v, want ErrCancelled", err)
	}
	if _, _, ended := q.SpeechProgress(); ended {
		t.Error("the cut ended the other playback")
	}
}

// TestCancelPlaybacksDropsAPlaybackBetweenTwoOthers fails if cutting a
// playback queued between two others leaves a gap or plays any of it: the
// two others play back to back. q1, p and q2 queue 10 ms each, of 2000,
// 1000 and 3000, before the stream opens.
func TestCancelPlaybacksDropsAPlaybackBetweenTwoOthers(t *testing.T) {
	s, out := newCutOutput(t, nil, nil, nil)
	ctx := testContext(t)
	q1, p, q2 := out.Begin(InputVoice, "q1"), out.Begin(InputVoice, "p"), out.Begin(InputVoice, "q2")
	writeAll(t, q1, constant(48000, 10*time.Millisecond, 2000), mono48k)
	writeAll(t, p, constant(48000, 10*time.Millisecond, 1000), mono48k)
	writeAll(t, q2, constant(48000, 10*time.Millisecond, 3000), mono48k)
	out.CancelPlaybacks(p)
	s.open()
	if err := q2.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	all := s.samplesFrom(1)
	want := slices.Concat(slices.Repeat([]int16{2000}, 480), slices.Repeat([]int16{3000}, 480))
	if got := all[:min(len(all), len(want))]; !slices.Equal(got, want) {
		t.Errorf("the stream began %v…, want q1's 480 samples then q2's, back to back", got[:min(len(got), 8)])
	}
	if n := count(all, 1000); n != 0 {
		t.Errorf("%d samples of the cut playback played", n)
	}
}

// TestCancelPlaybacksDropsWhatTheResamplerHolds fails if a cut playback's
// samples in the resampler's filter, or in the frames the device gives back,
// still reach the stream, or if the cut changes another playback's audio
// that shares positions with them: what the stream takes after the frame in
// flight must equal, to within cutRounding, what a run takes that
// gave back the same frames with the cut playback's samples silent and no
// cut. p queues 20 ms of 24 kHz audio at 20000, and q 30 ms at 1000 after
// it, for a 48 kHz stream. Held at its second write, the stream has the
// filter holding p's last samples and q's first, and p's tail would reach the
// third frame; held at its third, that frame, where p's tail and q's head
// share positions, is in the history the stream gives back. The stream gives
// back the frames it took, the one in flight included.
func TestCancelPlaybacksDropsWhatTheResamplerHolds(t *testing.T) {
	for _, held := range []int{2, 3} {
		where := map[int]string{2: "the overlap in the filter", 3: "the overlap in the history"}[held]
		t.Run(where, func(t *testing.T) {
			want := resamplerHoldRun(t, false, held)
			got := resamplerHoldRun(t, true, held)
			if m := maxAbs(got); m > 1500 {
				t.Errorf("after the frame in flight the stream took a sample of %d, more than the other playback's 1000 through the filter: the cut playback's tail", m)
			}
			if n := countAbove(got, 500); n < 1000 {
				t.Errorf("after the cut the stream took %d samples of the other playback above 500, want most of its 1,440", n)
			}
			if off := samplesOff(got, want, cutRounding); off != 0 {
				t.Errorf("the cut moved %d samples of the other playback by more than %d, against the run with the cut playback's samples silent", off, cutRounding)
			}
		})
	}
}

// resamplerHoldRun plays TestCancelPlaybacksDropsWhatTheResamplerHolds' audio
// with the stream holding its write held, and returns the 6 frames the stream
// takes after it: the replay of the held frames it gives back, and the next.
// With cut, p is cut while the stream holds the write; else p's samples are
// silent, and the stream gives the frames back with no cut.
func resamplerHoldRun(t *testing.T, cut bool, held int) []int16 {
	t.Helper()
	s, out := newCutOutput(t, map[int]*hold{held: newHold()}, nil, []int{held * 480})
	ctx := testContext(t)
	mono24k := AudioFormat{SampleRate: 24000, Channels: 1, Encoding: EncodingPCM16}
	p, q := out.Begin(InputVoice, "p"), out.Begin(InputVoice, "q")
	level := int16(0)
	if cut {
		level = 20000
	}
	writeAll(t, p, constant(24000, 20*time.Millisecond, level), mono24k)
	writeAll(t, q, constant(24000, 30*time.Millisecond, 1000), mono24k)
	s.open()
	s.reach(t, s.holds[held].reached, "the held write")
	if cut {
		out.CancelPlaybacks(p)
	} else {
		out.mu.Lock()
		out.dropNow = true
		out.mu.Unlock()
	}
	s.holds[held].release()
	if err := q.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	s.waitWrites(t, held+6)
	if s.dropCount() == 0 {
		t.Fatal("control: the mixer did not take back the device's audio")
	}
	return s.samplesFrom(held + 1)[:6*480]
}

// cutRounding is how far a cut may move a sample of the others' audio from a
// run with the cut playback's samples silent. Where playbacks' audio meets in
// the resampler's filter, the others' parts add in another order than the
// filter's one sum (outputInput.ownParts), and that rounding can move a PCM16
// sample by 1.
const cutRounding = 1

// changedSamples counts the samples where got differs from want, a longer
// slice's extra samples included.
func changedSamples(got, want []int16) int { return samplesOff(got, want, 0) }

// samplesOff counts the samples where got differs from want by more than by,
// a longer slice's extra samples included.
func samplesOff(got, want []int16, by int) int {
	off := max(len(got), len(want)) - min(len(got), len(want))
	for i := range min(len(got), len(want)) {
		if abs(int(got[i])-int(want[i])) > by {
			off++
		}
	}
	return off
}

// TestCancelPlaybacksTakesBackWhatTheDeviceHolds fails if the mixer does not
// take back the device's audio once a playback whose audio it holds is cut,
// or plays any of the cut playback's part of it again. p queues 100 ms of
// 1000 and q 90 ms of 2000 on the same input; the stream holds its 12th
// write, when it has taken all p's frames and two of q's, and gives back 8
// frames at its Drop: 6 of p's and 2 of q's, which play again, q's alone.
func TestCancelPlaybacksTakesBackWhatTheDeviceHolds(t *testing.T) {
	s, out := newCutOutput(t, map[int]*hold{12: newHold()}, nil, []int{8 * 480})
	ctx := testContext(t)
	p, q := out.Begin(InputVoice, "p"), out.Begin(InputVoice, "q")
	writeAll(t, p, constant(48000, 100*time.Millisecond, 1000), mono48k)
	writeAll(t, q, constant(48000, 90*time.Millisecond, 2000), mono48k)
	s.open()
	s.reach(t, s.holds[12].reached, "its 12th write")
	out.CancelPlaybacks(p)
	s.holds[12].release()
	if err := q.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	if s.dropCount() == 0 {
		t.Fatal("the mixer did not take back the device's audio, which held the cut playback's")
	}
	after := s.samplesFrom(13)
	if n := count(after, 1000); n != 0 {
		t.Errorf("%d samples of the cut playback played again", n)
	}
	// q's two frames given back play again, and its other seven frames.
	if n := count(after, 2000); n != 9*480 {
		t.Errorf("%d samples of the other playback played after the cut, want the 960 given back and its 3,360 after", n)
	}
}

// TestCancelPlaybacksDropsAudioWaitingForReplay fails if a cut playback's
// audio in a replay under way is written again: a Cancel of the chime took
// back 8 frames, and the stream holds the replay's first write, so the
// voice's part of the other 7 waits to be written. 100 ms of voice and of
// chime are queued before the stream opens (replayFixture); the stream
// holds its 12th write, when it has taken all the voice's frames, and gives
// back 8 frames at its first Drop.
func TestCancelPlaybacksDropsAudioWaitingForReplay(t *testing.T) {
	holds := map[int]*hold{12: newHold(), 13: newHold()}
	s, out := newCutOutput(t, holds, nil, []int{8 * 480})
	voice := replayFixture(t, s, out)
	out.Cancel(InputChime)
	holds[12].release()
	s.reach(t, holds[13].reached, "the replay's first write")
	if s.dropCount() == 0 {
		t.Fatal("control: the chime's Cancel took nothing back: write 13 is no replay")
	}
	out.CancelPlaybacks(voice)
	holds[13].release()
	s.waitWrites(t, 20)
	if n := countAbove(s.samplesFrom(14), 0); n != 0 {
		t.Errorf("the replay wrote %d samples of the cut voice again after the frame in flight", n)
	}
}

// TestCancelPlaybacksDropsAudioATakeBackGivesBack fails if a cut playback's
// audio that the device is giving back when the cut comes, before the mixer
// builds the replay, is written again. As TestCancelPlaybacksDropsAudioWaitingForReplay,
// but the stream holds its Drop, and the cut comes then.
func TestCancelPlaybacksDropsAudioATakeBackGivesBack(t *testing.T) {
	holds := map[int]*hold{12: newHold()}
	drop := newHold()
	s, out := newCutOutput(t, holds, drop, []int{8 * 480})
	voice := replayFixture(t, s, out)
	out.Cancel(InputChime)
	holds[12].release()
	s.reach(t, drop.reached, "the chime's take-back (Drop)")
	out.CancelPlaybacks(voice)
	drop.release()
	s.waitWrites(t, 20)
	if n := countAbove(s.samplesFrom(13), 0); n != 0 {
		t.Errorf("the replay wrote %d samples of the cut voice", n)
	}
}

// replayFixture queues 100 ms of voice at 1000 and 100 ms of chime before
// the stream opens, opens it, and waits until the stream holds its 12th
// write, when it has taken all the voice's frames. It returns the voice.
// The chime's audio reaches into the history the held write's frame keeps,
// so its speech cannot end before the test's Cancel of the chime, which
// takes the device's audio back, however late the mixer reaches that frame:
// with 10 ms of chime, a mixer that reached it 100 ms after the chime went
// quiet ended the speech, and the Cancel took nothing back.
func replayFixture(t *testing.T, s *cutStream, out *Output) *Playback {
	t.Helper()
	voice, chime := out.Begin(InputVoice, "voice"), out.Begin(InputChime, "chime")
	writeAll(t, voice, constant(48000, 100*time.Millisecond, 1000), mono48k)
	writeAll(t, chime, constant(48000, 100*time.Millisecond, 1000), mono48k)
	s.open()
	s.reach(t, s.holds[12].reached, "its 12th write")
	return voice
}

// TestCancelPlaybacksSilencesAShortPlaybackBetweenTwoOthers fails if a cut
// playback shorter than one stream position, between two others in the
// positions its sample reaches, plays again when the device's audio is
// taken back, or if the cut changes the others: the replay must equal, to
// within cutRounding, the replay of a run that took the same audio back
// with p's sample silent and no cut (Sol's review of #285, round 7: 32
// samples of the others went silent). q1 queues 10 ms at 96 kHz of 1000, p
// one sample of 30000, and q2 10 ms of 2000, for a 48 kHz stream; the stream
// holds its 4th write, when it has taken all three, and gives back 4 frames
// at its Drop.
func TestCancelPlaybacksSilencesAShortPlaybackBetweenTwoOthers(t *testing.T) {
	want := shortPlaybackReplay(t, false)
	got := shortPlaybackReplay(t, true)
	if m := maxAbs(got); m > 3000 {
		t.Errorf("the replay wrote a sample of %d: the cut playback's spike, mixed with the others'", m)
	}
	if off := samplesOff(got, want, cutRounding); off != 0 {
		t.Errorf("the cut moved %d samples of the other playbacks in the replay by more than %d, against the replay with the cut playback's sample silent", off, cutRounding)
	}
}

// shortPlaybackReplay plays TestCancelPlaybacksSilencesAShortPlaybackBetweenTwoOthers'
// audio and returns the 4 frames the stream replays: with cut, after a cut
// of p; else with p's sample silent, after a take-back with no cut, whose
// replay must equal what the stream took the first time.
func shortPlaybackReplay(t *testing.T, cut bool) []int16 {
	t.Helper()
	s, out := newCutOutput(t, map[int]*hold{4: newHold()}, nil, []int{4 * 480})
	mono96k := AudioFormat{SampleRate: 96000, Channels: 1, Encoding: EncodingPCM16}
	q1, p, q2 := out.Begin(InputVoice, "q1"), out.Begin(InputVoice, "p"), out.Begin(InputVoice, "q2")
	spike := int16(0)
	if cut {
		spike = 30000
	}
	writeAll(t, q1, constant(96000, 10*time.Millisecond, 1000), mono96k)
	writeAll(t, p, pcm16Bytes([]int16{spike}), mono96k)
	writeAll(t, q2, constant(96000, 10*time.Millisecond, 2000), mono96k)
	s.open()
	s.reach(t, s.holds[4].reached, "its 4th write")
	original := s.samplesFrom(1)
	if m := maxAbs(original); cut && m < 3000 {
		t.Fatalf("control: the stream's loudest sample before the cut is %d; want the short playback's spike", m)
	}
	if cut {
		out.CancelPlaybacks(p)
	} else {
		out.mu.Lock()
		out.dropNow = true
		out.mu.Unlock()
	}
	s.holds[4].release()
	s.waitWrites(t, 4+4)
	if s.dropCount() == 0 {
		t.Fatal("control: the mixer did not take back the device's audio")
	}
	replay := s.samplesFrom(5)[:4*480]
	if !cut && !slices.Equal(replay, original[:4*480]) {
		t.Fatal("control: a take-back with no cut changed what the stream replays")
	}
	return replay
}

// TestCancelPlaybacksKeepsAPlaybackBetweenTwoWritesOfTheCutOne fails if a
// cut takes back another playback's audio that lies between two writes of
// the cut one (Sol's review of #285, round 7: all 480 of q's samples went
// silent), or replays any of the cut one's. p queues 10 ms of 1000, q 10 ms
// of 2000, p 10 ms more, and r 10 ms of 3000; the stream holds its 4th
// write, when it has taken all four, and gives back 4 frames at its Drop.
func TestCancelPlaybacksKeepsAPlaybackBetweenTwoWritesOfTheCutOne(t *testing.T) {
	s, out := newCutOutput(t, map[int]*hold{4: newHold()}, nil, []int{4 * 480})
	p, q, r := out.Begin(InputVoice, "p"), out.Begin(InputVoice, "q"), out.Begin(InputVoice, "r")
	writeAll(t, p, constant(48000, 10*time.Millisecond, 1000), mono48k)
	writeAll(t, q, constant(48000, 10*time.Millisecond, 2000), mono48k)
	writeAll(t, p, constant(48000, 10*time.Millisecond, 1000), mono48k)
	writeAll(t, r, constant(48000, 10*time.Millisecond, 3000), mono48k)
	s.open()
	s.reach(t, s.holds[4].reached, "its 4th write")
	if n := count(s.samplesFrom(1), 2000); n != 480 {
		t.Fatalf("control: the stream took %d of q's samples before the cut, want 480", n)
	}
	out.CancelPlaybacks(p)
	s.holds[4].release()
	s.waitWrites(t, 4+4)
	replay := s.samplesFrom(5)[:4*480]
	if n := count(replay, 2000); n != 480 {
		t.Errorf("the replay holds %d of q's 480 samples, which lie between p's two writes", n)
	}
	if n := count(replay, 3000); n != 480 {
		t.Errorf("the replay holds %d of r's 480 samples", n)
	}
	if n := count(replay, 1000); n != 0 {
		t.Errorf("the replay holds %d of the cut playback's samples", n)
	}
}

// TestCancelPlaybacksEndsItsSpeechCancelled fails if the speech a cut
// playback's audio played in does not end cancelled, or a later playback of
// another owner on the input does not start a speech of its own. p queues 50
// ms; the stream holds its second write; the cut comes, then q queues 30 ms.
func TestCancelPlaybacksEndsItsSpeechCancelled(t *testing.T) {
	s, out := newCutOutput(t, map[int]*hold{2: newHold()}, nil, nil)
	ctx := testContext(t)
	events := make(chan SpeechEvent, 16)
	t.Cleanup(out.OnSpeech(func(e SpeechEvent) { events <- e }))
	p := out.Begin(InputVoice, "p")
	writeAll(t, p, constant(48000, 50*time.Millisecond, 1000), mono48k)
	s.open()
	s.reach(t, s.holds[2].reached, "its second write")
	out.CancelPlaybacks(p)
	q := out.Begin(InputVoice, "q")
	writeAll(t, q, constant(48000, 30*time.Millisecond, 2000), mono48k)
	s.holds[2].release()
	if err := q.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	var ended *SpeechEvent
	deadline := time.After(10 * time.Second)
	for {
		select {
		case e := <-events:
			switch {
			case !e.Started && e.Owner == "p":
				ended = &e
			case e.Started && e.Owner == "q":
				if ended == nil {
					t.Fatal("q's speech started before p's ended")
				}
				if !ended.Cancelled {
					t.Errorf("p's speech ended %+v, want cancelled", *ended)
				}
				return
			}
		case <-deadline:
			t.Fatalf("no speech of q started after p's (p's end: %+v)", ended)
		}
	}
}

// TestCancelPlaybacksReportsOnlyThePlaybacksItEnded fails if CancelPlaybacks
// reports a playback it did not end: one an earlier cut ended, one a Cancel
// of its input ended, or one Begin made after the Output closed. A caller
// tells its own cut from another's by it, as Output.Cancel's report does on
// #270's branch. The running playbacks, on two inputs, are reported, so the
// check sees a report at all.
func TestCancelPlaybacksReportsOnlyThePlaybacksItEnded(t *testing.T) {
	o := NewOutput(OutputConfig{Open: func(string) (PlaybackStream, int, error) { return nil, 0, ErrOutputClosed }})
	t.Cleanup(func() { _ = o.Close() })
	first, second := o.Begin(InputVoice, 1), o.Begin(InputVoice, 2)
	chime := o.Begin(InputChime, 3)
	if got := o.CancelPlaybacks(first, chime); !slices.Equal(got, []*Playback{first, chime}) {
		t.Fatalf("the first cut reports %v, want the two playbacks it cut", got)
	}
	if got := o.CancelPlaybacks(first, second); !slices.Equal(got, []*Playback{second}) {
		t.Fatalf("a second cut reports %v, want only the playback the first left running", got)
	}
	third := o.Begin(InputVoice, 4)
	o.Cancel(InputVoice)
	if got := o.CancelPlaybacks(third); len(got) != 0 {
		t.Fatalf("a cut of a playback a Cancel of its input ended reports %v, want none", got)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	closed := o.Begin(InputVoice, 5)
	if got := o.CancelPlaybacks(closed); len(got) != 0 {
		t.Fatalf("a cut after Close reports %v, want none: Close ended it", got)
	}
}

// newCutOutput makes an Output whose stream, a cutStream at 48 kHz, opens
// once its open is called, holds the writes in holds and the first Drop at
// drop, and gives back giveBack[i] samples at its i-th Drop.
func newCutOutput(t *testing.T, holds map[int]*hold, drop *hold, giveBack []int) (*cutStream, *Output) {
	t.Helper()
	s := &cutStream{gate: make(chan struct{}), holds: holds, dropHold: drop, giveBack: giveBack, wrote: make(chan struct{}, 1)}
	s.open = sync.OnceFunc(func() { close(s.gate) })
	out := NewOutput(OutputConfig{Open: func(string) (PlaybackStream, int, error) {
		<-s.gate
		return s, 48000, nil
	}})
	t.Cleanup(func() {
		s.open()
		for _, h := range holds {
			h.release()
		}
		if drop != nil {
			drop.release()
		}
		_ = out.Close()
	})
	return s, out
}

// cutStream is a speaker stream that takes each write at once and keeps
// every frame. It holds the writes numbered in holds, from 1, until their
// release, and its first Drop at dropHold, and gives back giveBack[i]
// samples at its i-th Drop.
type cutStream struct {
	gate     chan struct{}
	open     func()
	holds    map[int]*hold
	dropHold *hold
	giveBack []int
	wrote    chan struct{}

	mu     sync.Mutex
	frames [][]int16
	drops  int
}

// hold is where a cutStream waits: reached closes when it gets there.
type hold struct {
	reached, released chan struct{}
	release           func()
}

func newHold() *hold {
	h := &hold{reached: make(chan struct{}), released: make(chan struct{})}
	h.release = sync.OnceFunc(func() { close(h.released) })
	return h
}

func (s *cutStream) Write(frame []int16) error {
	s.mu.Lock()
	s.frames = append(s.frames, slices.Clone(frame))
	h := s.holds[len(s.frames)]
	s.mu.Unlock()
	if h != nil {
		close(h.reached)
		<-h.released
	}
	select {
	case s.wrote <- struct{}{}:
	default:
	}
	return nil
}

func (s *cutStream) Drop() (int, error) {
	s.mu.Lock()
	i := s.drops
	s.drops++
	back := 0
	if i < len(s.giveBack) {
		back = s.giveBack[i]
	}
	h := s.dropHold
	s.mu.Unlock()
	if i == 0 && h != nil {
		close(h.reached)
		<-h.released
	}
	return back, nil
}

func (*cutStream) Close() error { return nil }

func (s *cutStream) dropCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.drops
}

// samplesFrom is every sample of the writes from the nth on (from 1).
func (s *cutStream) samplesFrom(n int) []int16 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var all []int16
	for _, f := range s.frames[min(n-1, len(s.frames)):] {
		all = append(all, f...)
	}
	return all
}

// waitWrites fails the test unless the stream takes n writes within ten
// seconds.
func (s *cutStream) waitWrites(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		s.mu.Lock()
		got := len(s.frames)
		s.mu.Unlock()
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("control: the stream took %d writes, want %d", got, n)
		}
		time.Sleep(time.Millisecond)
	}
}

// reach fails the test unless held closes within ten seconds.
func (*cutStream) reach(t *testing.T, held <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-held:
	case <-time.After(10 * time.Second):
		t.Fatalf("control: the mixer did not reach %s", what)
	}
}

func writeAll(t *testing.T, p *Playback, pcm []byte, format AudioFormat) {
	t.Helper()
	if err := p.WriteAll(testContext(t), pcm, format); err != nil {
		t.Fatal(err)
	}
}

func count(samples []int16, v int16) int {
	n := 0
	for _, s := range samples {
		if s == v {
			n++
		}
	}
	return n
}

func countAbove(samples []int16, level int) int {
	n := 0
	for _, s := range samples {
		if abs(int(s)) > level {
			n++
		}
	}
	return n
}

func maxAbs(samples []int16) int {
	m := 0
	for _, s := range samples {
		m = max(m, abs(int(s)))
	}
	return m
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
