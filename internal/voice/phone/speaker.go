package phone

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

// SpeakerRate is the rate the page plays at: the engines' own (both speak
// 24 kHz PCM16), so the Output resamples nothing.
const SpeakerRate = 24000

// speakerHold is the most audio the page holds unplayed. Write waits while
// a frame more would pass it, as a device's write waits on a full buffer,
// and BufferFrames reports it: the Output keeps the history a flush can
// give back, and closes idle only once the page has played all but this
// much.
const speakerHold = 300 * time.Millisecond

// speakerSilent is how long Write waits while the page reports nothing
// played before it fails the stream: the page is gone, or plays no more.
// The page's own pause is shorter (MAX_PAUSE in app.js).
const speakerSilent = 5 * time.Second

// flushWait bounds Drop's wait for the page's account of what it played
// before the flush.
const flushWait = 600 * time.Millisecond

// errSpeakerClosed is Write's error after Close.
var errSpeakerClosed = errors.New("phone speaker closed")

// Speaker is a browser page's speaker as an audio.PlaybackStream: each
// Write goes to the page as one binary message of PCM16 at SpeakerRate. The
// page reports, every 50 ms or so, how many frames of the current
// generation it has played; a Drop starts a new generation, and the page
// answers with what it had played of the old one.
type Speaker struct {
	send func(text bool, data []byte) error
	hold int64

	mu       sync.Mutex
	wake     chan struct{}
	gen      int64
	written  int64 // frames sent in this generation
	played   int64 // frames the page played of this generation, as it reported
	reportAt time.Time
	closed   bool
	// interrupted is set by Interrupt: a Write that would wait drops its
	// frame instead, until the Drop the interruption brings.
	interrupted bool
	// discarded is the frames Write dropped for an interruption since the
	// last Drop: the page never played them.
	discarded int64
	flushAck  chan int64
	now       func() time.Time
}

var (
	_ audio.PlaybackStream              = (*Speaker)(nil)
	_ audio.PlaybackDelayStream         = (*Speaker)(nil)
	_ audio.BufferedPlaybackStream      = (*Speaker)(nil)
	_ audio.InterruptiblePlaybackStream = (*Speaker)(nil)
)

// NewSpeaker returns a speaker that sends with send: a binary message of
// PCM16 (text false), or a JSON control message (text true).
func NewSpeaker(send func(text bool, data []byte) error) *Speaker {
	return &Speaker{send: send, hold: int64(speakerHold) * SpeakerRate / int64(time.Second), wake: make(chan struct{}, 1), now: time.Now, reportAt: time.Now()}
}

func (s *Speaker) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Played takes the page's report: it has played frames of generation gen.
func (s *Speaker) Played(gen, frames int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := min(frames, s.written)
	if gen != s.gen || p > s.played || s.played == s.written {
		s.reportAt = s.now()
	}
	if gen == s.gen && p > s.played {
		s.played = p
	}
	s.signal()
}

// Flushed takes the page's answer to a flush: it had played frames of
// generation gen, the one before the flush's.
func (s *Speaker) Flushed(gen, frames int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reportAt = s.now()
	if s.flushAck != nil && gen == s.gen-1 {
		select {
		case s.flushAck <- frames:
		default:
		}
	}
	s.signal()
}

// Interrupt is the Output's word that a cancellation (the call's barge-in,
// an engine's cut) asks the mixer to take back what the page holds
// (audio.InterruptiblePlaybackStream): a Write that waits for the page
// returns at once, its frame dropped, and so does each one after it that
// would wait, until the Drop comes. Delay counts a dropped frame unplayed
// and the Drop gives it back. It runs under the Output's lock, and takes
// only the speaker's.
func (s *Speaker) Interrupt() {
	s.mu.Lock()
	s.interrupted = true
	s.mu.Unlock()
	s.signal()
}

// Write sends frame to the page, waiting while the page would hold more
// than speakerHold unplayed with it (a frame longer than that goes alone,
// once the page has played all else). After an Interrupt it drops the frame
// instead of waiting.
func (s *Speaker) Write(frame []int16) error {
	n := int64(len(frame))
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return errSpeakerClosed
		}
		if s.written-s.played+n <= s.hold || s.written == s.played {
			break
		}
		if s.interrupted {
			s.discarded += n
			s.mu.Unlock()
			return nil
		}
		if s.now().Sub(s.reportAt) > speakerSilent {
			s.mu.Unlock()
			return errors.New("the phone page stopped playing")
		}
		s.mu.Unlock()
		select {
		case <-s.wake:
		case <-time.After(100 * time.Millisecond):
		}
	}
	s.written += n
	s.mu.Unlock()
	data := make([]byte, 2*len(frame))
	for i, v := range frame {
		binary.LittleEndian.PutUint16(data[2*i:], uint16(v))
	}
	return s.send(false, data)
}

// Delay is the audio the Output gave that the page has not reported
// played: what was sent, by an account that lags the page by the network
// (so it says more is unplayed, never less), and the frames an
// interruption dropped, which the page never plays.
func (s *Speaker) Delay() (time.Duration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Duration(s.written-s.played+s.discarded) * time.Second / SpeakerRate, nil
}

// BufferFrames is speakerHold in frames. The Output keeps that much history
// twice over, and closes idle only after writing that much silence.
func (s *Speaker) BufferFrames() int { return int(s.hold) }

type control struct {
	Type string `json:"type"`
	Gen  int64  `json:"gen"`
}

// Drop tells the page to flush what it holds, and reports how many of the
// last frames given it did not play: by the page's answer, or, when that
// does not come within flushWait, by its last report.
func (s *Speaker) Drop() (int, error) {
	s.mu.Lock()
	s.gen++
	gen := s.gen
	ack := make(chan int64, 1)
	s.flushAck = ack
	written, played, discarded := s.written, s.played, s.discarded
	s.written, s.played, s.discarded, s.interrupted = 0, 0, 0, false
	s.mu.Unlock()
	msg, _ := json.Marshal(control{Type: "flush", Gen: gen})
	if err := s.send(true, msg); err != nil {
		return 0, err
	}
	select {
	case p := <-ack:
		played = min(max(p, played), written)
	case <-time.After(flushWait):
	}
	s.mu.Lock()
	s.flushAck = nil
	s.mu.Unlock()
	return int(written - played + discarded), nil
}

// Close flushes the page and stops the stream.
func (s *Speaker) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.gen++
	gen := s.gen
	s.written, s.played, s.discarded, s.interrupted = 0, 0, 0, false
	s.mu.Unlock()
	s.signal()
	msg, _ := json.Marshal(control{Type: "flush", Gen: gen})
	_ = s.send(true, msg)
	return nil
}

// reopen readies a closed speaker for the Output's next stream.
func (s *Speaker) reopen() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = false
	s.reportAt = s.now()
}
