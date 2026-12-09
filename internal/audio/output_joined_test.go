package audio

import (
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestASpeechNamesThePlaybacksThatJoinedIt fails if, after a speech's end,
// no join event (OnJoin) names the owner of a playback whose audio the
// speech took after the playback that started it, or one names a playback
// the stream took no audio of in another's speech: the starter itself, a
// playback begun with no audio, or one that starts a speech of its own.
// Such a joined playback has no start of its own, and without its join a
// listener could not tell it from one cut before its first frame, which has
// no events at all.
func TestASpeechNamesThePlaybacksThatJoinedIt(t *testing.T) {
	const rate = 48000
	stream := newFakeStream(rate)
	out := newTestOutput(t, OutputConfig{}, &fakeOpener{streams: []*fakeStream{stream}})
	events := make(chan SpeechEvent, 16)
	defer out.OnSpeech(func(e SpeechEvent) {
		if e.Input == InputVoice {
			events <- e
		}
	})()
	var mu sync.Mutex
	var joins []JoinEvent
	defer out.OnJoin(func(e JoinEvent) {
		mu.Lock()
		defer mu.Unlock()
		joins = append(joins, e)
	})()
	next := func(what string) SpeechEvent {
		t.Helper()
		select {
		case e := <-events:
			return e
		case <-time.After(5 * time.Second):
			t.Fatalf("no %s came", what)
		}
		return SpeechEvent{}
	}
	joined := func() []JoinEvent {
		out.FlushSpeech()
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(joins)
	}

	// A second of audio, so the speech is still under way however late
	// its start reaches the listener.
	first := out.Begin(InputVoice, "first")
	go func() { _ = first.WriteAll(testContext(t), constant(rate, time.Second, 1000), mono48k) }()
	if e := next("start of the first speech"); !e.Started || e.Owner != "first" {
		t.Fatalf("the first event is %+v, want the start of the speech of \"first\"", e)
	}
	// Begun while the speech is under way: one with no audio, and one whose
	// audio queues behind the first's and plays in the same speech.
	_ = out.Begin(InputVoice, "silent")
	second := out.Begin(InputVoice, "second")
	if err := second.WriteAll(testContext(t), constant(rate, 100*time.Millisecond, 2000), mono48k); err != nil {
		t.Fatal(err)
	}
	end := next("end of the first speech")
	if end.Started || end.Owner != "first" {
		t.Fatalf("the next event is %+v; want the end of \"first\"'s speech", end)
	}
	if got, want := joined(), []JoinEvent{{Input: InputVoice, Speech: end.Speech, Owner: "second"}}; !slices.Equal(got, want) {
		t.Errorf("the joins are %+v; want %+v, \"second\" alone", got, want)
	}

	// A playback that starts a speech of its own, the control: it joined
	// nothing, and nothing joined it.
	third := out.Begin(InputVoice, "third")
	if err := third.WriteAll(testContext(t), constant(rate, 100*time.Millisecond, 3000), mono48k); err != nil {
		t.Fatal(err)
	}
	if e := next("start of the third speech"); !e.Started || e.Owner != "third" {
		t.Fatalf("the next event is %+v, want the start of \"third\"'s speech", e)
	}
	if e := next("end of the third speech"); e.Started || e.Owner != "third" {
		t.Errorf("the next event is %+v; want the end of \"third\"'s speech", e)
	}
	if got := joined(); len(got) != 1 {
		t.Errorf("the joins are %+v; want the first speech's one alone", got)
	}
}

// joinStream is a playback stream that takes each frame in the time it
// plays, as a device does, and, at the frames that hold value (the joining
// playback's audio), refuses them (refuse) or holds the first of them until
// release closes, closing holding once it waits. taken counts the frames
// holding value it took, and refused those it refused.
type joinStream struct {
	rate    int
	value   int16
	refuse  bool
	release chan struct{} // nil: hold nothing
	holding chan struct{}
	once    sync.Once

	taken, refused atomic.Int64
}

func (s *joinStream) Write(frame []int16) error {
	if slices.Contains(frame, s.value) {
		switch {
		case s.refuse:
			s.refused.Add(1)
			return errors.New("the device refused the frame")
		case s.release != nil:
			s.once.Do(func() { close(s.holding) })
			<-s.release
		}
		s.taken.Add(1)
	}
	time.Sleep(time.Duration(len(frame)) * time.Second / time.Duration(s.rate))
	return nil
}

func (*joinStream) Drop() (int, error) { return 0, nil }
func (*joinStream) Close() error       { return nil }

// TestAJoinIsReportedOnlyOnceTheStreamTookItsAudio fails if a join event
// names a playback whose audio no frame the stream took holds: the stream
// refused the first frame that held it (a failed write), or a Cancel came
// while the stream held that frame. Such a playback played nothing, as one
// cut before its first frame; a join event for it would read, to a
// listener, as a speech the room heard. Its control, the stream taking the
// frame, reports the join.
func TestAJoinIsReportedOnlyOnceTheStreamTookItsAudio(t *testing.T) {
	const rate = 48000
	for _, c := range []struct {
		name   string
		refuse bool
		cancel bool
		joined bool
	}{
		{"the stream refuses the first frame of the joining playback", true, false, false},
		{"a Cancel comes while the stream holds that frame", false, true, false},
		{"control: the stream takes it", false, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			stream := &joinStream{rate: rate, value: 2000, refuse: c.refuse, holding: make(chan struct{})}
			if c.cancel {
				stream.release = make(chan struct{})
			}
			out := NewOutput(OutputConfig{Open: func(string) (PlaybackStream, int, error) { return stream, rate, nil }})
			t.Cleanup(func() { _ = out.Close() })
			events := make(chan SpeechEvent, 16)
			defer out.OnSpeech(func(e SpeechEvent) {
				if e.Input == InputVoice {
					events <- e
				}
			})()
			var mu sync.Mutex
			var joins []JoinEvent
			defer out.OnJoin(func(e JoinEvent) {
				mu.Lock()
				defer mu.Unlock()
				joins = append(joins, e)
			})()
			next := func(what string) SpeechEvent {
				t.Helper()
				select {
				case e := <-events:
					return e
				case <-time.After(5 * time.Second):
					t.Fatalf("no %s came", what)
				}
				return SpeechEvent{}
			}

			// Half a second, so the speech is under way when the second
			// playback's audio queues behind it.
			first := out.Begin(InputVoice, "first")
			go func() { _ = first.WriteAll(testContext(t), constant(rate, 500*time.Millisecond, 1000), mono48k) }()
			if e := next("start of the first speech"); !e.Started || e.Owner != "first" {
				t.Fatalf("the first event is %+v, want the start of the speech of \"first\"", e)
			}
			second := out.Begin(InputVoice, "second")
			go func() { _ = second.WriteAll(testContext(t), constant(rate, 100*time.Millisecond, 2000), mono48k) }()
			if c.cancel {
				select {
				case <-stream.holding:
				case <-time.After(5 * time.Second):
					t.Fatal("the stream was never given the second playback's audio")
				}
				out.Cancel(InputVoice)
				close(stream.release)
			}
			end := next("end of the first speech")
			if end.Started || end.Owner != "first" {
				t.Fatalf("the next event is %+v; want the end of \"first\"'s speech", end)
			}
			out.FlushSpeech()
			mu.Lock()
			got := slices.Clone(joins)
			mu.Unlock()
			switch {
			case c.refuse && (stream.refused.Load() == 0 || stream.taken.Load() != 0):
				t.Fatalf("the stream refused %d and took %d frames of the second playback; want it to refuse its first and take none", stream.refused.Load(), stream.taken.Load())
			case c.joined && stream.taken.Load() == 0:
				t.Fatal("the stream took no frame of the second playback")
			}
			if want := []JoinEvent{{Input: InputVoice, Speech: end.Speech, Owner: "second"}}; c.joined && !slices.Equal(got, want) {
				t.Errorf("the joins are %+v; want %+v", got, want)
			}
			if !c.joined && len(got) != 0 {
				t.Errorf("the joins are %+v; want none: the stream took no frame of \"second\"'s audio", got)
			}
		})
	}
}

// countedStream is a playback stream that holds its first write until
// release closes (closing holding once it waits), takes its frames before
// write number refuse, refusing that one and every later one, and keeps a
// copy of each frame it took. It takes each frame in the time it plays.
type countedStream struct {
	rate             int
	refuse           int
	holding, release chan struct{}

	mu     sync.Mutex
	writes int
	taken  [][]int16
}

func (s *countedStream) Write(frame []int16) error {
	s.mu.Lock()
	s.writes++
	n := s.writes
	s.mu.Unlock()
	if n == 1 {
		close(s.holding)
		<-s.release
	}
	if n >= s.refuse {
		return errors.New("the device refused the frame")
	}
	s.mu.Lock()
	s.taken = append(s.taken, slices.Clone(frame))
	s.mu.Unlock()
	time.Sleep(time.Duration(len(frame)) * time.Second / time.Duration(s.rate))
	return nil
}

func (*countedStream) Drop() (int, error) { return 0, nil }
func (*countedStream) Close() error       { return nil }

// TestAResampledJoinIsReportedOnlyOnceAFrameHoldingItsAudioIsTaken fails if
// a join event names a playback whose resampled audio no frame the stream
// took holds. At 24 kHz into a 48 kHz stream, the first playback's 479
// samples fill the stream's first two frames; the second playback's first
// sample is taken from its queue while the second frame is mixed, but the
// resampler's delay lands its audio in the third. The stream takes two
// frames and refuses the third: the second playback played nothing, and has
// no join. The instrument's check: the two frames it took are the very
// frames of the first playback alone. Its control, the stream taking the
// third frame, holding the second playback's audio, reports the join.
func TestAResampledJoinIsReportedOnlyOnceAFrameHoldingItsAudioIsTaken(t *testing.T) {
	const rate = 48000
	format := AudioFormat{SampleRate: 24000, Channels: 1, Encoding: EncodingPCM16}
	play := func(second bool, refuse int) ([][]int16, []JoinEvent) {
		t.Helper()
		stream := &countedStream{rate: rate, refuse: refuse, holding: make(chan struct{}), release: make(chan struct{})}
		out := NewOutput(OutputConfig{Open: func(string) (PlaybackStream, int, error) { return stream, rate, nil }})
		defer func() { _ = out.Close() }()
		ended := make(chan struct{}, 8)
		defer out.OnSpeech(func(e SpeechEvent) {
			if !e.Started {
				ended <- struct{}{}
			}
		})()
		var mu sync.Mutex
		var joins []JoinEvent
		defer out.OnJoin(func(e JoinEvent) {
			mu.Lock()
			defer mu.Unlock()
			joins = append(joins, e)
		})()
		first := out.Begin(InputVoice, "first")
		if err := first.WriteAll(testContext(t), constant(24000, 20*time.Millisecond, 1000)[:2*479], format); err != nil {
			t.Fatal(err)
		}
		select {
		case <-stream.holding:
		case <-time.After(5 * time.Second):
			t.Fatal("the stream was never given the first frame")
		}
		if second {
			if err := out.Begin(InputVoice, "second").WriteAll(testContext(t), constant(24000, 50*time.Millisecond, 20000), format); err != nil {
				t.Fatal(err)
			}
		}
		close(stream.release)
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			t.Fatal("the speech never ended")
		}
		out.FlushSpeech()
		mu.Lock()
		defer mu.Unlock()
		stream.mu.Lock()
		defer stream.mu.Unlock()
		return slices.Clone(stream.taken), slices.Clone(joins)
	}
	alone, _ := play(false, 3)
	taken, joins := play(true, 3)
	if len(alone) != 2 || len(taken) != 2 {
		t.Fatalf("the stream took %d frames of the first playback alone and %d with the second; want 2 each", len(alone), len(taken))
	}
	for i := range taken {
		if !slices.Equal(alone[i], taken[i]) {
			t.Fatalf("frame %d the stream took holds the second playback's audio: this arrangement cannot show the fault", i+1)
		}
	}
	if len(joins) != 0 {
		t.Errorf("the joins are %+v; want none: no frame the stream took holds the second playback's audio", joins)
	}
	taken, joins = play(true, 4)
	loud := func(v int16) bool { return v > 5000 || v < -5000 }
	if len(taken) != 3 || !slices.ContainsFunc(taken[2], loud) {
		t.Fatalf("the control's stream took %d frames; want 3, the third holding the second playback's audio", len(taken))
	}
	if !slices.ContainsFunc(joins, func(e JoinEvent) bool { return e.Owner == "second" }) {
		t.Errorf("the control's joins are %+v; want the second playback's, whose audio the third frame holds", joins)
	}
}
