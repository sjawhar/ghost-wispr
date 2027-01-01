package phone

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"
)

// The class tests' adapter (gate_test.go) for this round's call: the
// program says each proposal in a clip of its own, from a fake Aura
// (gateSpeech), and hears Sami on a fake speech-to-text (gateListen); the
// page stamps its microphone audio and its play reports with its clock.

// gateState is a case's speech-to-text.
type gateState struct {
	listen *gateListen
}

// gateOpen builds a case's call. Its fake Aura streams gateClipLen of loud
// audio for a proposal (gateWhole), fails 400 ms into it (gateStops), or
// never opens (gateEngine). Its page reports a live audio route, with no
// latencies, as the page does at its start (Call.Route).
func gateOpen(t *testing.T, g *gateCall) {
	t.Helper()
	g.listen = &gateListen{g: g}
	speech := &gateSpeech{clip: g.clip}
	c, err := StartCall(context.Background(), &CallConfig{Voice: &fakeVoice{conv: g.conv}, Functions: g.f, Audit: g.f.cfg.Audit,
		Send: g.send, SessionID: "test", Logf: t.Logf, Speech: speech.open, Listen: g.listen.open})
	if err != nil {
		t.Fatal(err)
	}
	c.StampMic(true)
	c.Route(&routeReport{InputID: "mic", InputLabel: "Test microphone", OutputLabel: "Test speaker", Live: true})
	g.c = c
}

// gatePlayed is the page's play report, made at at on its clock, and
// audible then: the case's page reports no output latency.
func gatePlayed(s *Speaker, gen, frames int64, at float64) { s.Report(gen, frames, &at, &at) }

// gateMic sends the call a microphone frame captured at at on the page
// clock, with its stamp before its audio.
func gateMic(c *Call, at float64, pcm []byte) {
	msg := make([]byte, 8+len(pcm))
	binary.LittleEndian.PutUint64(msg, math.Float64bits(at))
	copy(msg[8:], pcm)
	c.Mic(msg)
}

// gatePresent has the proposal reach Sami as the case's clip has it: the
// program says it itself, and with gateEngine its clip never plays while
// the engine's speech says its words.
func gatePresent(t *testing.T, g *gateCall, sentence string) {
	t.Helper()
	if g.clip != gateEngine {
		return
	}
	// The program's clip never opens, and the end of its line closes the
	// page's stream. The engine's audio reaches the page through the
	// Output, which opens the stream again (StartCall); the engine's speech
	// here writes to the speaker itself, so it opens it again first.
	waitFor(t, "the program's clip to fail", func() bool { return r7cCount(g.f.cfg.Audit, "outcome_heard") > 0 })
	sp := g.c.Speaker()
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline) && !gateClosed(sp); {
		time.Sleep(10 * time.Millisecond)
	}
	sp.reopen()
	gateEngineSays(t, g, sentence, true)
}

// gateClosed reports whether the speaker's stream is closed.
func gateClosed(s *Speaker) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// gateEnd is the proposal's audible end E on the page clock, as the call
// took it when its clip was heard to its end, and whether the call placed
// it. It is not placed when the proposal dropped first: speech of Sami's
// over its clip drops it (Sol's ninth review, finding 2).
func gateEnd(t *testing.T, g *gateCall) (float64, bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if fields := r7cLast(g.f.cfg.Audit, "proposal_heard"); fields != nil {
			ok, _ := fields["end_ok"].(bool)
			end, _ := fields["end_hi"].(float64)
			return end, ok
		}
		if r7cCount(g.f.cfg.Audit, "proposal_dropped") > 0 {
			t.Logf("the proposal dropped; outcome_heard: %v", r8Events(g.f.cfg.Audit, "outcome_heard"))
			return 0, false
		}
		time.Sleep(20 * time.Millisecond)
	}
	return 0, false
}

// gateAnswer has Sami say text over [from, to] on the page clock: the
// speech-to-text gives its words, placed there, delay after the call had
// the audio through to, and the engine hears it too.
func gateAnswer(t *testing.T, g *gateCall, text string, from, to float64, delay time.Duration) {
	t.Helper()
	g.through(to)
	time.Sleep(delay)
	g.listen.say(t, text, from, to)
	g.conv.hear(text)
}

// gateSpeech is the fake Aura of a case.
type gateSpeech struct {
	clip gateClip
}

func (s *gateSpeech) open(context.Context) (SpeechConn, error) {
	if s.clip == gateEngine {
		return nil, errors.New("the speech socket is down")
	}
	return &gateTalk{clip: s.clip}, nil
}

// gateTalk is one socket of the fake Aura: each text is gateClipLen of a
// loud 200 Hz tone, 100 ms a message.
type gateTalk struct {
	clip gateClip
}

func (s *gateTalk) Speak(ctx context.Context, _ string, emit func([]byte) error) error {
	n := int(gateClipLen.Seconds() * SpeakerRate)
	if s.clip == gateStops {
		n = 2 * SpeakerRate / 5
	}
	chunk := SpeakerRate / 10
	for k := 0; k < n; k += chunk {
		if err := ctx.Err(); err != nil {
			return err
		}
		pcm := make([]byte, 2*chunk)
		for i := range chunk {
			v := int16(4634 * math.Sin(2*math.Pi*200*float64(k+i)/SpeakerRate))
			binary.LittleEndian.PutUint16(pcm[2*i:], uint16(v))
		}
		if err := emit(pcm); err != nil {
			return err
		}
	}
	if s.clip == gateStops {
		return errors.New("the speech socket failed")
	}
	return nil
}

func (*gateTalk) Close() error { return nil }

// gateListen is the fake speech-to-text of a case: each stream notes the
// microphone frame it began with, so that a word said at a page time is
// given at its place in the stream's audio.
type gateListen struct {
	g       *gateCall
	mu      sync.Mutex
	streams []*gateStream
}

func (l *gateListen) open(context.Context) (ListenStream, error) {
	s := &gateStream{g: l.g, first: -1, results: make(chan ListenResult, 256)}
	l.mu.Lock()
	l.streams = append(l.streams, s)
	l.mu.Unlock()
	return s, nil
}

// say gives text's words, evenly over [from, to] on the page clock, as one
// utterance of the newest stream.
func (l *gateListen) say(t *testing.T, text string, from, to float64) {
	t.Helper()
	l.mu.Lock()
	var s *gateStream
	if n := len(l.streams); n > 0 {
		s = l.streams[n-1]
	}
	l.mu.Unlock()
	if s == nil {
		t.Fatal("no speech-to-text stream is open")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.first < 0 || s.closed {
		t.Fatal("the speech-to-text stream has no audio, or it closed")
	}
	base := float64(s.first) * micFrame / MicRate
	words := strings.Fields(text)
	step := (to - from) / float64(len(words))
	r := ListenResult{End: true}
	for i, w := range words {
		r.Words = append(r.Words, ListenWord{Text: w, Start: from - base + float64(i)*step, End: from - base + float64(i+1)*step})
	}
	s.results <- r
}

// taken reports whether the listener took every result given to the
// newest stream. With the microphone held, no coverage report comes after
// the words given, so the listener took them once none is left.
func (l *gateListen) taken() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := len(l.streams)
	return n > 0 && len(l.streams[n-1].results) == 0
}

// gateStream is one stream of the fake speech-to-text.
type gateStream struct {
	g       *gateCall
	mu      sync.Mutex
	first   int64 // the microphone frame it began with, or -1
	closed  bool
	results chan ListenResult
}

func (s *gateStream) Send([]byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errListenClosed
	}
	if s.first < 0 {
		s.first = s.g.sending.Load()
	}
	// As Deepgram's interim results do, the stream says how far its results
	// cover its audio as each frame comes, with no words for silence: the
	// program judges an utterance only once the stream covered the audio
	// after it (Call.listenStream; Sol's eleventh review, finding 6). Send
	// never blocks, so a report the listener is behind on is dropped; the
	// next frame's report covers it.
	covered := float64(s.g.sending.Load()-s.first+1) * micFrame / MicRate
	msg := fmt.Sprintf(`{"type":"Results","is_final":false,"start":0,"duration":%.3f,"channel":{"alternatives":[{"words":[]}]}}`, covered)
	if r, ok := parseListen([]byte(msg)); ok {
		select {
		case s.results <- r:
		default:
		}
	}
	return nil
}

func (s *gateStream) Results() <-chan ListenResult { return s.results }

func (s *gateStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		close(s.results)
	}
	return nil
}
