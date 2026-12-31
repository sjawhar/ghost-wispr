package phone

import (
	"cmp"
	"encoding/binary"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
)

// SpeakerRate is the rate the page plays at: the engines' own (both speak
// 24 kHz PCM16), so the Output resamples nothing.
const SpeakerRate = 24000

// speakerHold is the most audio the page holds unplayed, paused or not.
// Write waits while a frame more would pass it, as a device's write waits
// on a full buffer, and BufferFrames reports it: the Output keeps the
// history a flush can give back, and closes idle only once the page has
// played all but this much. A page that pauses for Sami (he talks over the
// voice) holds a Write, and with it the mixer, only until a cancellation
// comes: the Output then frees that Write itself (Interrupt).
const speakerHold = 300 * time.Millisecond

// speakerSilent is how long Write waits with no play report from the page
// before it fails the stream: the page is gone.
const speakerSilent = 5 * time.Second

// flushWait bounds Drop's wait for the page's account of what it played
// before the flush.
const flushWait = 600 * time.Millisecond

// errSpeakerClosed is Write's error after Close.
var errSpeakerClosed = errors.New("phone speaker closed")

// speakerLoudDB is the level, in dBFS, above which a window of the page's
// audio is loud (speakerLoudWindow): a word's sound, not the silence or the
// breath around it. It is the microphone's speech floor (micRule.minDB).
const speakerLoudDB = -50.0

// speakerLoudWindow is the window, in frames, that the speaker judges loud
// or not: 20 ms.
const speakerLoudWindow = SpeakerRate / 50

// speakerMarks bounds each record the speaker keeps of its play order (its
// reports, its writes, its loud windows): once one passes it, its older
// half is forgotten. Reports come every 50 ms or so: 4096 is minutes.
const speakerMarks = 4096

// speakerMark is a place in the play order (SpeakerPosition), and when the
// speaker reached it.
type speakerMark struct {
	at  time.Time
	pos int64
}

// loudWindow is the window of voiced frames being judged loud: where it
// starts in the play order, the sum of its samples' squares, and how many
// it holds.
type loudWindow struct {
	start int64
	sum   float64
	n     int
}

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
	paused   bool // the page paused its playback for Sami (Pause)
	// interrupted is set by Interrupt: a Write that would wait drops its
	// frame instead, until the Drop the interruption brings.
	interrupted bool
	// discarded is the frames Write dropped for an interruption since the
	// last Drop: the page never played them.
	discarded int64
	// order is this generation's place in the play order (Position), and
	// voicedBase the voiced frames the page played of the generations
	// before.
	order      playOrder
	voicedBase int64
	flushAck   chan int64
	now        func() time.Time
	// reports is when each of the page's play reports came, and where it
	// had played to then in the play order (Position's Played), each past
	// the one before; reportsCut is the place of the newest one forgotten
	// (-1 for none). writes is when each write was sent, and where the
	// play order's queued end was then (Position's Queued), each past the
	// one before. loud is where each loud window of the voiced frames ends
	// in the play order (speakerLoudDB), and win the window still filling.
	// They time what Sami heard (Call.audibleEnd, Call.lineAudible).
	reports    []speakerMark
	reportsCut int64
	writes     []speakerMark
	loud       []int64
	win        loudWindow
}

var (
	_ audio.PlaybackStream              = (*Speaker)(nil)
	_ audio.PlaybackDelayStream         = (*Speaker)(nil)
	_ audio.BufferedPlaybackStream      = (*Speaker)(nil)
	_ audio.InterruptiblePlaybackStream = (*Speaker)(nil)
)

// playOrder is one generation's account of its voiced frames: those sent,
// and those of the writes the page played through, with the writes it has
// not played through, so that a report of frames played says how many of
// them were voiced.
type playOrder struct {
	voicedWritten int64
	voicedPlayed  int64 // of the writes through playedTo
	playedTo      int64 // where the last write the page played through ends
	unplayed      []speakerWrite
}

// speakerWrite is one Write the page has not played through: where it ends
// in its generation, and whether it holds a sample that is not silence.
type speakerWrite struct {
	end    int64
	voiced bool
}

// add counts a write of n frames, voiced or silence, that ends at end.
func (p *playOrder) add(end, n int64, voiced bool) {
	if voiced {
		p.voicedWritten += n
	}
	p.unplayed = append(p.unplayed, speakerWrite{end: end, voiced: voiced})
}

// through reports how many voiced frames the page played when it had played
// frames of the generation, forgetting the writes it played through. A
// write is voiced or not as a whole, so one played in part counts the part.
// frames must not go back.
func (p *playOrder) through(frames int64) int64 {
	for len(p.unplayed) > 0 && p.unplayed[0].end <= frames {
		w := p.unplayed[0]
		if w.voiced {
			p.voicedPlayed += w.end - p.playedTo
		}
		p.playedTo = w.end
		p.unplayed = p.unplayed[1:]
	}
	if len(p.unplayed) > 0 && p.unplayed[0].voiced && frames > p.playedTo {
		return p.voicedPlayed + frames - p.playedTo
	}
	return p.voicedPlayed
}

// NewSpeaker returns a speaker that sends with send: a binary message of
// PCM16 (text false), or a JSON control message (text true).
func NewSpeaker(send func(text bool, data []byte) error) *Speaker {
	return &Speaker{send: send, hold: int64(speakerHold) * SpeakerRate / int64(time.Second), wake: make(chan struct{}, 1), now: time.Now, reportAt: time.Now(),
		reportsCut: -1}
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
		s.order.through(s.played)
	}
	s.markReportLocked(s.reportAt, s.voicedBase+s.order.through(s.played))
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
	s.paused = on
	s.signal()
}

// Paused reports whether the page paused its playback for Sami (Pause).
func (s *Speaker) Paused() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.paused
}

// Interrupt is the Output's word that a cancellation (the call's barge-in,
// an engine's cut, any take-back) asks the mixer to take back what the page
// holds (audio.InterruptiblePlaybackStream): a Write that waits for the
// page returns at once, its frame dropped, and so does each one after it
// that would wait, until the Drop comes. Delay counts a dropped frame
// unplayed and the Drop gives it back, so nothing past speakerHold is ever
// sent and no frame the page did not play settles. It runs under the
// Output's lock, and takes only the speaker's.
func (s *Speaker) Interrupt() {
	s.mu.Lock()
	s.interrupted = true
	s.mu.Unlock()
	s.signal()
}

// Cut wakes a Write that waits for the page; it drops nothing. A cut the
// Output takes frees that Write through Interrupt, whoever made the cut.
func (s *Speaker) Cut() { s.signal() }

// Write sends frame to the page, waiting while the page would hold more
// than speakerHold unplayed with it (a frame longer than that goes alone,
// once the page has played all else). After an Interrupt it drops the frame
// instead of waiting.
func (s *Speaker) Write(frame []int16) error {
	n := int64(len(frame))
	voiced := slices.ContainsFunc(frame, func(v int16) bool { return v != 0 })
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
			return errors.New("the phone page stopped reporting its playback")
		}
		s.mu.Unlock()
		select {
		case <-s.wake:
		case <-time.After(100 * time.Millisecond):
		}
	}
	s.written += n
	s.order.add(s.written, n, voiced)
	if voiced {
		s.loudLocked(frame)
	}
	pos := s.voicedBase + s.order.voicedWritten
	s.mu.Unlock()
	data := make([]byte, 2*len(frame))
	for i, v := range frame {
		binary.LittleEndian.PutUint16(data[2*i:], uint16(v))
	}
	if err := s.send(false, data); err != nil {
		return err
	}
	s.mu.Lock()
	s.markWriteLocked(s.now(), pos)
	s.mu.Unlock()
	return nil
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

// BufferFrames is speakerHold in frames: the most the page holds unplayed,
// paused or not (Write), and so the most a Drop gives back, with the frame
// an interruption can drop. The Output keeps that much history twice over,
// and closes idle only after writing that much silence.
func (s *Speaker) BufferFrames() int { return int(s.hold) }

// SpeakerPosition is a place in the speaker's play order: the voiced
// frames (those of writes with a sample that is not silence) since the
// speaker was made, less those a flush took back unplayed, whose places the
// frames after the flush take. Silence the page plays moves neither count,
// so a speech's place moves only while its own audio plays.
type SpeakerPosition struct {
	Played int64 // the voiced frames the page reported played
	Queued int64 // and those sent to it
}

// Position is where the page is in the play order.
func (s *Speaker) Position() SpeakerPosition {
	s.mu.Lock()
	defer s.mu.Unlock()
	return SpeakerPosition{Played: s.voicedBase + s.order.through(s.played), Queued: s.voicedBase + s.order.voicedWritten}
}

type control struct {
	Type string `json:"type"`
	Gen  int64  `json:"gen"`
}

// Drop tells the page to flush what it holds, and reports how many of the
// last frames given it did not play, by the page's answer (or, when that
// does not come within flushWait, by its last report), with those an
// interruption dropped.
func (s *Speaker) Drop() (int, error) {
	s.mu.Lock()
	s.gen++
	gen := s.gen
	ack := make(chan int64, 1)
	s.flushAck = ack
	written, played, discarded := s.written, s.played, s.discarded
	s.written, s.played, s.discarded = 0, 0, 0
	old := s.order
	s.order = playOrder{}
	voiced := old.through(played)
	s.voicedBase += voiced
	s.interrupted = false
	s.paused = false // a flush ends the page's pause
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
	more := old.through(played) - voiced
	s.mu.Lock()
	s.flushAck = nil
	s.voicedBase += more
	s.markReportLocked(s.now(), s.voicedBase)
	s.dropMarksLocked()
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
	s.voicedBase += s.order.through(s.played)
	s.dropMarksLocked()
	s.order = playOrder{}
	s.written, s.played, s.discarded = 0, 0, 0
	s.paused, s.interrupted = false, false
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
	s.interrupted, s.discarded = false, 0
	s.reportAt = s.now()
}

// Gen is the speaker's generation.
func (s *Speaker) Gen() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen
}

// trimMarks forgets the older half of marks once they pass speakerMarks,
// and reports the place of the newest mark forgotten (-1 when none was).
func trimMarks(marks []speakerMark) ([]speakerMark, int64) {
	if len(marks) <= speakerMarks {
		return marks, -1
	}
	cut := len(marks) - speakerMarks/2
	last := marks[cut-1].pos
	return append(marks[:0], marks[cut:]...), last
}

// markReportLocked records that a play report came at at, with the page
// played to pos in the play order: only a report past the one before
// counts. s.mu is held.
func (s *Speaker) markReportLocked(at time.Time, pos int64) {
	last := int64(0)
	if n := len(s.reports); n > 0 {
		last = s.reports[n-1].pos
	}
	if pos <= last {
		return
	}
	var cut int64
	s.reports, cut = trimMarks(append(s.reports, speakerMark{at: at, pos: pos}))
	if cut >= 0 {
		s.reportsCut = cut
	}
}

// markWriteLocked records that a write was sent at at, with the play
// order's queued end at pos: only a write past the one before counts, and
// none a flush took back since. s.mu is held.
func (s *Speaker) markWriteLocked(at time.Time, pos int64) {
	last := int64(0)
	if n := len(s.writes); n > 0 {
		last = s.writes[n-1].pos
	}
	if pos <= last || pos > s.voicedBase+s.order.voicedWritten {
		return
	}
	s.writes, _ = trimMarks(append(s.writes, speakerMark{at: at, pos: pos}))
}

// loudLocked judges frame, a voiced write, whose frames follow the voiced
// frames before it in the play order, in windows of speakerLoudWindow, and
// records the end of each loud one. s.mu is held.
func (s *Speaker) loudLocked(frame []int16) {
	for _, v := range frame {
		s.win.sum += float64(v) * float64(v)
		s.win.n++
		if s.win.n < speakerLoudWindow {
			continue
		}
		end := s.win.start + speakerLoudWindow
		if levelDB(s.win.sum, s.win.n) > speakerLoudDB {
			s.loud = append(s.loud, end)
			if len(s.loud) > speakerMarks {
				s.loud = append(s.loud[:0], s.loud[len(s.loud)-speakerMarks/2:]...)
			}
		}
		s.win = loudWindow{start: end}
	}
}

// dropMarksLocked forgets the writes and the loud windows a flush took
// back, whose places in the play order the frames after it take. A loud
// window the flush cut in two counts as loud to the place the page played
// to, as does the window still filling when it is loud: later than its
// loud audio, never earlier. s.mu is held.
func (s *Speaker) dropMarksLocked() {
	base := s.voicedBase
	for n := len(s.writes); n > 0 && s.writes[n-1].pos > base; n-- {
		s.writes = s.writes[:n-1]
	}
	cut := false
	for n := len(s.loud); n > 0 && s.loud[n-1] > base; n-- {
		cut = cut || s.loud[n-1]-speakerLoudWindow < base
		s.loud = s.loud[:n-1]
	}
	if w := s.win; w.n > 0 && w.start < base && levelDB(w.sum, w.n) > speakerLoudDB {
		cut = true
	}
	if cut {
		s.loud = append(s.loud, base)
	}
	s.win = loudWindow{start: base}
}

// lastLoud is where, in the play order, the last loud audio at or before
// end ends: the end of the last loud window that begins before end, or end
// itself when that window holds it; false when there is none. The window
// still filling counts by the frames it holds.
func (s *Speaker) lastLoud(end int64) (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.win; w.n > 0 && w.start < end && levelDB(w.sum, w.n) > speakerLoudDB {
		return min(w.start+int64(w.n), end), true
	}
	i, _ := slices.BinarySearch(s.loud, end+speakerLoudWindow)
	if i == 0 {
		return 0, false
	}
	return min(s.loud[i-1], end), true
}

// audibleAt is when the page's first play report at or past pos in the play
// order came: when Sami could hear the audio there; false when no report
// reached it yet, or the record of it is forgotten.
func (s *Speaker) audibleAt(pos int64) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if pos <= s.reportsCut {
		return time.Time{}, false
	}
	i, _ := slices.BinarySearchFunc(s.reports, pos, func(m speakerMark, p int64) int { return cmp.Compare(m.pos, p) })
	if i == len(s.reports) {
		return time.Time{}, false
	}
	return s.reports[i].at, true
}

// queuedAt is where the play order's queued end was at at: that of the last
// write sent by then; false when none is recorded.
func (s *Speaker) queuedAt(at time.Time) (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i, _ := slices.BinarySearchFunc(s.writes, at, func(m speakerMark, t time.Time) int {
		if m.at.After(t) {
			return 1
		}
		return -1
	})
	if i == 0 {
		return 0, false
	}
	return s.writes[i-1].pos, true
}
