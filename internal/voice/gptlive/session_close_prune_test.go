package gptlive

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

// TestCloseCutsASpeechAnotherOwnersCutLeftInTheHistory fails if the session
// stops listing a speech while the Output can still play its audio again,
// because another owner's cut ended the Output speech they shared: Close then
// leaves that audio, and a take-back replays it after Close returns (Sol's
// review of #285, round 7: 960 samples against the 240 of the frame in
// flight).
//
// Another owner's 10 ms (p) and then the session's speech, 100 ms loud and 2
// s at 900, share one Output speech on a 24 kHz stream. The stream holds the
// first write after it has taken all the session's audio, whose last frames
// are then in the history a take-back gives back; p's audio is far older.
// p writes 10 ms more, queued behind the session's speech, and the test cuts
// p: the cut drops that queued audio, so it ends the shared Output speech at
// once (a control checks the end is delivered), as the session's own audio
// sits in the history. The session then gets more audio, which prunes its
// list (Sol's review of #285, round 7: a pruning by the Output speech's end
// let 1,440 of the session's samples play after Close here). Then Close;
// then the stream goes on, holding its next write while the trigger's Cancel
// comes, and gives back 8 frames at its Drop: the replay may hold none of the
// session's 900s. The control cuts the session's playback directly before
// Close.
func TestCloseCutsASpeechAnotherOwnersCutLeftInTheHistory(t *testing.T) {
	runParallel(t)
	for _, direct := range []bool{false, true} {
		name := "Close after another owner's cut"
		if direct {
			name = "control: the session's playback cut directly"
		}
		t.Run(name, func(t *testing.T) {
			st := &pruneStream{gate: make(chan struct{}), held: make(chan struct{}), release: make(chan struct{}), held2: make(chan struct{}), gate2: make(chan struct{})}
			open := sync.OnceFunc(func() { close(st.gate) })
			release := sync.OnceFunc(func() { close(st.release) })
			release2 := sync.OnceFunc(func() { close(st.gate2) })
			out := audio.NewOutput(audio.OutputConfig{Open: func(string) (audio.PlaybackStream, int, error) {
				<-st.gate
				return st, SampleRate, nil
			}})
			t.Cleanup(func() { open(); release(); release2(); _ = out.Close() })
			format := audio.AudioFormat{SampleRate: SampleRate, Channels: 1, Encoding: audio.EncodingPCM16}
			other := make([]byte, 240*2)
			for i := 0; i < len(other); i += 2 {
				binary.LittleEndian.PutUint16(other[i:], 2000)
			}
			p := out.Begin(audio.InputVoice, "other owner")
			if err := p.WriteAll(context.Background(), other, format); err != nil {
				t.Fatal(err)
			}
			s, _ := openLifecycleSession(t, out, nil)
			speech := make([]byte, SampleRate*21/10*2)
			for i := 0; i < len(speech); i += 2 {
				v := uint16(900)
				if i < SampleRate/10*2 {
					v = 2000
				}
				binary.LittleEndian.PutUint16(speech[i:], v)
			}
			s.outputAudio(base64.StdEncoding.EncodeToString(speech))
			s.mu.Lock()
			list := s.playingNow()
			s.mu.Unlock()
			if len(list) != 1 {
				t.Fatalf("control: %d speeches listed, want the session's one", len(list))
			}
			sp := list[0]
			st.holdWhen = func() bool { return !sp.mayPlay() }
			open()
			reach := func(held <-chan struct{}, what string) {
				t.Helper()
				select {
				case <-held:
				case <-time.After(10 * time.Second):
					t.Fatal("control: the stream did not reach " + what)
				}
			}
			reach(st.held, "the write after the session's last frame")
			gp, _, _ := p.SpeechProgress()
			gq, _, _ := sp.playback.SpeechProgress()
			if gp == 0 || gp != gq {
				t.Fatalf("control: the other owner's audio and the session's are in Output speeches %d and %d, want one", gp, gq)
			}
			if s.outOfOutput(sp) {
				t.Fatal("control: the session counts its speech out of the Output before any cut, with its audio in the history")
			}

			ends := map[uint64]bool{}
			var endsMu sync.Mutex
			t.Cleanup(out.OnSpeech(func(e audio.SpeechEvent) {
				if !e.Started && e.Input == audio.InputVoice {
					endsMu.Lock()
					ends[e.Speech] = true
					endsMu.Unlock()
				}
			}))
			ended := func() bool {
				out.FlushSpeech()
				endsMu.Lock()
				defer endsMu.Unlock()
				return ends[gq]
			}
			if ended() {
				t.Fatal("control: the shared Output speech ended before the cut")
			}
			if err := p.WriteAll(context.Background(), other, format); err != nil {
				t.Fatal(err)
			}
			if !p.Holds() {
				t.Fatal("control: the other owner's second write is not queued")
			}
			out.CancelPlaybacks(p)
			if !ended() {
				t.Fatal("control: the cut of the other owner's queued audio did not end the Output speech it shared with the session's")
			}
			s.outputAudio(base64.StdEncoding.EncodeToString(make([]byte, 480*2)))
			s.mu.Lock()
			listed := slices.Contains(s.playingNow(), sp)
			s.mu.Unlock()
			// The control shows the replay count can pass: it does not ask
			// the list.
			if !listed && !direct {
				t.Error("the session stopped listing its speech while its audio is in the history a take-back gives back")
			}
			trigger := out.Begin("trigger", nil)
			if err := trigger.WriteAll(context.Background(), other, format); err != nil {
				t.Fatal(err)
			}
			if direct {
				out.CancelPlaybacks(sp.playback)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			before := st.frameCount()
			release()
			reach(st.held2, "the write after that")
			out.Cancel("trigger")
			release2()
			deadline := time.Now().Add(10 * time.Second)
			for !st.replayed() {
				if time.Now().After(deadline) {
					t.Fatalf("control: the stream took %d writes and no 8-frame replay", st.frameCount())
				}
				time.Sleep(time.Millisecond)
			}
			if n := st.sessionSamplesFrom(before); n != 0 {
				t.Errorf("%d samples of the session's speech played after Close", n)
			}
		})
	}
}

// pruneStream takes each write at once, keeping every frame. It holds the
// first write for which holdWhen reports true until release closes, and the
// write after it until gate2 does, and gives back 8 frames of 240 at its
// first Drop.
type pruneStream struct {
	gate, held, release, held2, gate2 chan struct{}
	holdWhen                          func() bool

	mu     sync.Mutex
	frames [][]int16
	heldAt int // the write held at held, from 1; 0 before it
	dropAt int // the writes taken before the first Drop; -1 before it
}

func (s *pruneStream) Write(frame []int16) error {
	s.mu.Lock()
	n, heldAt := len(s.frames)+1, s.heldAt
	s.mu.Unlock()
	switch {
	case heldAt == 0 && s.holdWhen():
		s.mu.Lock()
		s.heldAt = n
		s.mu.Unlock()
		close(s.held)
		<-s.release
	case heldAt != 0 && n == heldAt+1:
		close(s.held2)
		<-s.gate2
	}
	s.mu.Lock()
	s.frames = append(s.frames, append([]int16(nil), frame...))
	s.mu.Unlock()
	return nil
}

func (s *pruneStream) Drop() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dropAt > 0 {
		return 0, nil
	}
	s.dropAt = len(s.frames)
	return 8 * 240, nil
}

func (*pruneStream) Close() error { return nil }

func (s *pruneStream) frameCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.frames)
}

// replayed reports whether the stream has taken the 8 frames its first Drop
// gave back again.
func (s *pruneStream) replayed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dropAt > 0 && len(s.frames) >= s.dropAt+8
}

// sessionSamplesFrom counts the session's quiet samples, at 900, in the
// frames from the nth on (from 0).
func (s *pruneStream) sessionSamplesFrom(n int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, f := range s.frames[min(n, len(s.frames)):] {
		for _, v := range f {
			if v == 900 {
				count++
			}
		}
	}
	return count
}
