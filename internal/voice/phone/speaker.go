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

// speakerHold is how much audio the page may hold unplayed. Write waits
// while it holds this much, as a device's write waits on a full buffer: a
// page that pauses (Sami talks over the voice) stops the mixer, and an idle
// close, which counts everything written as played, comes only after the
// page has played all but this much (BufferFrames).
const speakerHold = 300 * time.Millisecond

// speakerPauseAhead is how much more than speakerHold the page may hold
// while it pauses for Sami (he talks over the voice): Write goes on without
// waiting for it, so the mixer is not held in a Write and the cut that
// follows (a Drop) flushes the page at once, not when it resumes.
const speakerPauseAhead = time.Second

// speakerSilent is how long Write waits with no play report from the page
// before it fails the stream: the page is gone.
const speakerSilent = 5 * time.Second

// speakerStall is how long Write waits on a page that plays nothing before
// it sends its frame anyway, past the hold. A page paused for Sami reports
// its playback but plays nothing, and the mixer, held in that Write, takes
// no cut: an engine's own cut cancels the Output, not this Speaker, and
// the call sees it only through the engine's events. The call cuts at once
// on the one it can tell (Deepgram's report that the speech playing is
// unknown, Call.onDelivered); for any other, the mixer answers at least
// once in this time and takes the cut (a Drop) within it. Nothing is
// dropped: the page holds the frame and plays it when it resumes, and Delay
// counts it unplayed, so no sample the page did not play settles.
const speakerStall = time.Second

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
	// progressAt is when the page last played a frame, as it reported, or
	// paused, resumed or flushed, or when Write last sent past the hold for
	// a stall (speakerStall).
	progressAt time.Time
	closed     bool
	paused     bool // the page paused its playback for Sami (Pause)
	// cut is set by Cut: a Write that would wait drops its frame instead,
	// until the page has room again or a Drop comes.
	cut bool
	// discarded is the frames Write dropped for a cut since the last Drop:
	// the page never played them.
	discarded int64
	flushAck  chan int64
	now       func() time.Time
}

var (
	_ audio.PlaybackStream         = (*Speaker)(nil)
	_ audio.PlaybackDelayStream    = (*Speaker)(nil)
	_ audio.BufferedPlaybackStream = (*Speaker)(nil)
)

// NewSpeaker returns a speaker that sends with send: a binary message of
// PCM16 (text false), or a JSON control message (text true).
func NewSpeaker(send func(text bool, data []byte) error) *Speaker {
	now := time.Now()
	return &Speaker{send: send, hold: int64(speakerHold) * SpeakerRate / int64(time.Second), wake: make(chan struct{}, 1), now: time.Now, reportAt: now, progressAt: now}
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
	s.reportAt = s.now()
	if gen == s.gen && frames > s.played {
		s.played = min(frames, s.written)
		s.progressAt = s.reportAt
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

// Pause takes the page's word that it paused (on) or resumed its playback.
func (s *Speaker) Pause(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.paused != on {
		s.progressAt = s.now()
	}
	s.paused = on
	s.signal()
}

// Paused reports whether the page paused its playback for Sami (Pause).
func (s *Speaker) Paused() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.paused
}

// Cut says a cut of the speech is on its way (the call cancelled the
// Output for a barge-in, or the engine did and said so): a Write that waits
// for the page returns at once, its frame dropped, and so does each one
// after it until the page has room or the Drop comes. The Output takes the
// cut only once the mixer's Write returns, and a page paused for Sami plays
// nothing, so without Cut the flush would wait for the page to resume, or
// for speakerStall (Write). Only a cut the Output takes calls it: a frame
// it drops is counted unplayed only by the Drop that cut brings.
func (s *Speaker) Cut() {
	s.mu.Lock()
	s.cut = true
	s.mu.Unlock()
	s.signal()
}

// Write sends frame to the page, waiting while the page holds speakerHold
// unplayed, or speakerPauseAhead more while it pauses; after a Cut it drops
// the frame instead of waiting. A page that has played nothing for
// speakerStall, since this Write began waiting or since its last progress,
// is sent the frame anyway, past the hold, so the mixer takes a cut that
// came meanwhile.
func (s *Speaker) Write(frame []int16) error {
	var waiting time.Time
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return errSpeakerClosed
		}
		limit := s.hold
		if s.paused {
			limit += int64(speakerPauseAhead) * SpeakerRate / int64(time.Second)
		}
		if s.written-s.played < limit {
			s.cut = false
			break
		}
		if s.cut {
			s.discarded += int64(len(frame))
			s.mu.Unlock()
			return nil
		}
		now := s.now()
		if now.Sub(s.reportAt) > speakerSilent {
			s.mu.Unlock()
			return errors.New("the phone page stopped reporting its playback")
		}
		if waiting.IsZero() {
			waiting = now
		}
		if now.Sub(s.progressAt) >= speakerStall && now.Sub(waiting) >= speakerStall {
			// The page plays nothing (paused for Sami, with zero-progress
			// reports): the frame goes, so the mixer is not held from a cut.
			s.progressAt = now
			break
		}
		s.mu.Unlock()
		select {
		case <-s.wake:
		case <-time.After(100 * time.Millisecond):
		}
	}
	s.written += int64(len(frame))
	s.mu.Unlock()
	data := make([]byte, 2*len(frame))
	for i, v := range frame {
		binary.LittleEndian.PutUint16(data[2*i:], uint16(v))
	}
	return s.send(false, data)
}

// Delay is the audio sent that the page has not reported played: an
// account that lags the page by the network, so it says more is unplayed,
// never less.
func (s *Speaker) Delay() (time.Duration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Duration(s.written-s.played) * time.Second / SpeakerRate, nil
}

// BufferFrames is speakerHold in frames: the Output keeps that much history
// twice over, and closes idle only after writing that much silence.
func (s *Speaker) BufferFrames() int { return int(s.hold) }

type control struct {
	Type string `json:"type"`
	Gen  int64  `json:"gen"`
}

// Drop tells the page to flush what it holds, and reports how many of the
// last frames sent it did not play, by the page's answer (or, when that does
// not come within flushWait, by its last report), with those a cut dropped.
func (s *Speaker) Drop() (int, error) {
	s.mu.Lock()
	s.gen++
	gen := s.gen
	ack := make(chan int64, 1)
	s.flushAck = ack
	written, played, discarded := s.written, s.played, s.discarded
	s.written, s.played, s.discarded = 0, 0, 0
	s.cut = false
	s.paused = false // a flush ends the page's pause
	s.progressAt = s.now()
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
	return int(max(0, written-played) + discarded), nil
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
	s.written, s.played, s.discarded = 0, 0, 0
	s.paused, s.cut = false, false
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
	s.cut, s.discarded = false, 0
	s.reportAt = s.now()
	s.progressAt = s.reportAt
}

// Gen is the speaker's generation.
func (s *Speaker) Gen() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen
}
