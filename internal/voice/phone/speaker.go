package phone

import (
	"cmp"
	"context"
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
// before it fails the stream: the page is gone. It is also how long a page
// that paused for Sami may play nothing of what it holds before a prompt
// clip playing is cut (stalled).
const speakerSilent = 5 * time.Second

// speakerStall is how long a page may play nothing of what it holds, its
// reports coming or not, before a prompt clip playing is cut (stalled,
// Call.watchStall): its reports may come with a count that does not move
// (Sol's ninth review, finding 8). A page that paused for Sami has
// speakerSilent.
const speakerStall = 2 * time.Second

// speakerStuck is how long Write waits on a page that reports but plays
// nothing of what it holds, paused or not, before it fails the stream: no
// writer, such as the Aura callback of a line, waits on it for ever (Sol's
// ninth review, finding 8). It is longer than speakerStall: a line that is
// no prompt may wait out a long hold, and is heard whole once the page
// plays again.
const speakerStuck = 10 * time.Second

// flushWait bounds Drop's wait for the page's account of what it played
// before the flush.
const flushWait = 600 * time.Millisecond

// errSpeakerClosed is Write's error after Close.
var errSpeakerClosed = errors.New("phone speaker closed")

// errSpeakerStalled is Write's error when the page plays nothing of what
// it holds for speakerStuck.
var errSpeakerStalled = errors.New("the phone page stopped playing its audio")

// speakerLoudDB is the level, in dBFS, above which a window of a clip the
// program plays is loud (speakerLoudWindow, loudEnd): a word's sound, not
// the silence or the breath around it. It is the microphone's speech floor
// (micRule.minDB).
const speakerLoudDB = -50.0

// speakerLoudWindow is the window, in frames, that loudEnd judges loud or
// not: 20 ms.
const speakerLoudWindow = SpeakerRate / 50

// speakerFrame is the Output's stream frame (outputFrame, 10 ms) in frames
// at SpeakerRate: where a stream frame that ends at a place in the play
// order began, at the latest.
const speakerFrame = SpeakerRate / 100

// speakerMarks bounds each record the speaker keeps of its play order (its
// reports, its writes, its loud windows): once one passes it, its older
// half is forgotten. Reports come every 50 ms or so: 4096 is minutes.
const speakerMarks = 4096

// speakerMark is a place in the play order (SpeakerPosition), and when the
// speaker reached it; a play report's also has the page's stamp of when the
// audio there is audible, on its AudioContext clock (paged when it has
// one), the page's stamp of when it made the report (made, when madeOK),
// the generation the report was of (gen), and the flushes and closes the
// speaker had made by then (drops).
type speakerMark struct {
	at     time.Time
	pos    int64
	page   pageTime
	paged  bool
	made   pageTime
	madeOK bool
	gen    int64
	drops  int64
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
	// one before. They time what Sami heard (Call.lineAudible).
	reports    []speakerMark
	reportsCut int64
	writes     []speakerMark
	// moved is when the page last played a frame of what it holds, or
	// began to hold some (stalled). made is the newest stamp of the making
	// of a report of this generation, when madeOK: the page's clock had
	// reached it (heardThrough); a flush or a close forgets it. drops
	// counts the flushes (Drop) and the closes (Close).
	moved  time.Time
	made   pageTime
	madeOK bool
	drops  int64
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
		reportsCut: -1, moved: time.Now()}
}

func (s *Speaker) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Played takes the page's report: it has played frames of generation gen.
func (s *Speaker) Played(gen, frames int64) { s.Report(gen, frames, nil, nil) }

// PlayedAt takes the page's report: it has played frames of generation gen,
// audible at t (Report).
func (s *Speaker) PlayedAt(gen, frames int64, t *float64) { s.Report(gen, frames, t, nil) }

// Report takes the page's play report: it has rendered frames of
// generation gen, the raw count, which paces Write; the last of them is
// audible at at, and it made the report at now, each in seconds on its
// AudioContext clock (nil when it could not tell). at times what Sami
// heard (Call.lineAudible), on the clock that stamps his microphone audio;
// now is the page's word that its clock reached a time (heardThrough);
// when the report came times nothing.
func (s *Speaker) Report(gen, frames int64, at, now *float64) {
	var page, made pageTime
	paged, madeOK := false, false
	if at != nil {
		page, paged = pageAt(*at)
	}
	if now != nil {
		made, madeOK = pageAt(*now)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reportAt = s.now()
	if p := min(frames, s.written); gen == s.gen && p > s.played {
		s.played = p
		s.order.through(s.played)
		s.moved = s.reportAt
	}
	// Only a report of this generation shows the clock of the stream that
	// plays now: one of another came before a flush or close the page had
	// not taken yet (Sol's tenth review, finding 3).
	if madeOK && gen == s.gen && (!s.madeOK || made > s.made) {
		s.made, s.madeOK = made, true
	}
	s.markReportLocked(&speakerMark{at: s.reportAt, pos: s.voicedBase + s.order.through(s.played), page: page, paged: paged,
		made: made, madeOK: madeOK, gen: gen, drops: s.drops})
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
// instead of waiting. A page that plays nothing of what it holds for
// speakerStuck fails the Write, its reports coming or not, so no writer,
// such as the Aura callback of a line, waits on it for ever (Sol's ninth
// review, finding 8).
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
		if s.now().Sub(s.moved) > speakerStuck {
			s.mu.Unlock()
			return errSpeakerStalled
		}
		s.mu.Unlock()
		select {
		case <-s.wake:
		case <-time.After(100 * time.Millisecond):
		}
	}
	if s.written == s.played {
		// The page held nothing: a stall counts from now.
		s.moved = s.now()
	}
	s.written += n
	s.order.add(s.written, n, voiced)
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
	s.drops++
	s.made, s.madeOK = 0, false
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
	// The flush's answer has no stamp: it places nothing on the page's
	// clock.
	s.markReportLocked(&speakerMark{at: s.now(), pos: s.voicedBase, gen: s.gen, drops: s.drops})
	s.dropMarksLocked()
	s.mu.Unlock()
	return int(max(0, written-played) + discarded), nil
}

// Close flushes the page and stops the stream. It counts as a flush
// (drops): what the page held of the stream is gone, and the reports of
// the next stream's generation are no receipt of it (heardThrough).
func (s *Speaker) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.gen++
	s.drops++
	s.made, s.madeOK = 0, false
	gen := s.gen
	s.voicedBase += s.order.through(s.played)
	s.dropMarksLocked()
	s.order = playOrder{}
	s.written, s.played, s.discarded = 0, 0, 0
	s.paused, s.interrupted = false, false
	s.moved = s.now()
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
	s.moved = s.reportAt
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

// markReportLocked records m, a play report: the page played to m.pos in
// the play order. Only a report past the one before counts. s.mu is held.
func (s *Speaker) markReportLocked(m *speakerMark) {
	last := int64(0)
	if n := len(s.reports); n > 0 {
		last = s.reports[n-1].pos
	}
	if m.pos <= last {
		return
	}
	var cut int64
	s.reports, cut = trimMarks(append(s.reports, *m))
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

// dropMarksLocked forgets the writes a flush took back, whose places in
// the play order the frames after it take. s.mu is held.
func (s *Speaker) dropMarksLocked() {
	base := s.voicedBase
	for n := len(s.writes); n > 0 && s.writes[n-1].pos > base; n-- {
		s.writes = s.writes[:n-1]
	}
}

// audibleAt bounds, on the page's clock, when the audio at pos in the play
// order was audible, where pos is the end of a stream frame (outputFrame,
// 10 ms) that holds it: hi is the stamp of the page's first play report at
// or past pos, and lo that of its last report at or before the frame's
// start, so the audio was audible in (lo, hi]. It is not ok when no report
// reached pos yet, the record of either report is forgotten, or either
// report has no stamp.
func (s *Speaker) audibleAt(pos int64) pageEnd {
	s.mu.Lock()
	defer s.mu.Unlock()
	start := pos - speakerFrame
	if start <= s.reportsCut {
		return pageEnd{}
	}
	i, _ := slices.BinarySearchFunc(s.reports, pos, func(m speakerMark, p int64) int { return cmp.Compare(m.pos, p) })
	if i == len(s.reports) || !s.reports[i].paged {
		return pageEnd{}
	}
	j, found := slices.BinarySearchFunc(s.reports, start, func(m speakerMark, p int64) int { return cmp.Compare(m.pos, p) })
	if found {
		j++
	}
	// reports[j-1] is the last at or before start.
	if j == 0 || !s.reports[j-1].paged {
		return pageEnd{}
	}
	return pageEnd{lo: s.reports[j-1].page, hi: s.reports[i].page, ok: true}
}

// audibleFrom is when, on the page's clock, the stream frame that ends at
// pos in the play order was audible: from lo, its start, to hi, its end.
// Both come from the page's first play report at or past pos, less the
// frames it counts past them, which the page rendered together. Unlike
// audibleAt it needs no report before the frame: the play order counts
// only frames with sound, so the last report before the first frame of a
// clip that follows silence is that of the sound before the silence,
// seconds earlier, or none in a call with no sound before it
// (Call.lineStartOf). It is not ok when no report reached pos yet, the
// record of it is forgotten, it has no stamp, or it counts more than a
// tenth of a second past the frame's start: the page may have paused
// between.
func (s *Speaker) audibleFrom(pos int64) pageEnd {
	s.mu.Lock()
	defer s.mu.Unlock()
	i, ok, err := s.reportAtOrPastLocked(pos)
	if err != nil || !ok {
		return pageEnd{}
	}
	r := s.reports[i]
	start := pos - speakerFrame
	if !r.paged || r.pos-start > SpeakerRate/10 {
		return pageEnd{}
	}
	at := func(p int64) pageTime { return r.page.add(-time.Duration(r.pos-p) * time.Second / SpeakerRate) }
	return pageEnd{lo: at(start), hi: at(pos), ok: true}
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

// stalled is how long the page has played nothing of the audio it holds,
// and whether that passed Write's own bound: speakerStall, or speakerSilent
// while the page paused for Sami. A page that holds nothing has not
// stalled.
func (s *Speaker) stalled() (time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.written <= s.played {
		return 0, false
	}
	d := s.now().Sub(s.moved)
	most := speakerStall
	if s.paused {
		most = speakerSilent
	}
	return d, d > most
}

// reportAtOrPastLocked is the index of the page's first recorded play
// report at or past pos in the play order, and false when none came yet or
// its record may be forgotten (err says which). s.mu is held.
func (s *Speaker) reportAtOrPastLocked(pos int64) (int, bool, error) {
	if pos <= s.reportsCut {
		return 0, false, errors.New("the record of the page's report of it is forgotten")
	}
	i, _ := slices.BinarySearchFunc(s.reports, pos, func(m speakerMark, p int64) int { return cmp.Compare(m.pos, p) })
	return i, i < len(s.reports), nil
}

// heardThrough waits until a report of the page's shows its clock at or
// past the time the audio at pos in the play order is audible, with more
// added, and returns that time (Sol's ninth review, finding 3). The page's
// report that it rendered pos is no receipt: rendered audio waits in the
// output's buffer for the output latency, and a hang-up then loses it. The
// first report at or past pos gives the audible time (its stamp, at); it
// fails when that report has none. Only a report of the same generation
// as that one shows the clock after it (Sol's tenth review, finding 3: an
// idle close started a new generation, whose report then passed as the
// receipt), so the stream must not close while a line waits for its
// receipt (Call.playLine holds it open). It fails when ctx ends (the call
// ended or the line was cut), on a flush or a close since that first
// report (drops), when the generation changed, and when the clock is not
// shown past the time within bound of when it should be: each is checked
// before a success is taken.
func (s *Speaker) heardThrough(ctx context.Context, pos int64, more, bound time.Duration) (pageTime, error) {
	deadline := time.Now().Add(bound)
	var audible pageTime
	var drops, gen int64
	placed := false
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		s.mu.Lock()
		if err := ctx.Err(); err != nil {
			s.mu.Unlock()
			return 0, context.Cause(ctx)
		}
		if !placed {
			i, ok, err := s.reportAtOrPastLocked(pos)
			if err != nil {
				s.mu.Unlock()
				return 0, err
			}
			if ok {
				r := s.reports[i]
				if !r.paged {
					s.mu.Unlock()
					return 0, errors.New("the page's report of it gave no audible time")
				}
				audible, drops, gen, placed = r.page.add(more), r.drops, r.gen, true
				wait := audible.sub(r.page)
				if s.madeOK {
					wait = max(0, audible.sub(s.made))
				}
				deadline = time.Now().Add(bound + wait)
			}
		}
		if placed {
			if s.drops != drops {
				s.mu.Unlock()
				return 0, errors.New("the page flushed its audio, or its stream closed, before it was audible")
			}
			if s.gen != gen {
				s.mu.Unlock()
				return 0, errors.New("the page's stream started a new generation before it was audible")
			}
			if s.madeOK && s.made >= audible {
				s.mu.Unlock()
				return audible, nil
			}
		}
		s.mu.Unlock()
		if time.Now().After(deadline) {
			return 0, errors.New("no report of the page's showed its clock past the time in time")
		}
		select {
		case <-ctx.Done():
			return 0, context.Cause(ctx)
		case <-tick.C:
		}
	}
}

// renderedAt is when, on the page's clock, the page rendered the audio at
// pos in the play order: its first report at or past pos, which stamps
// when it was made (Report's now), less the frames rendered between. It is
// not ok when no such report with that stamp is recorded, or that report
// came more than a tenth of a second of frames past pos: the page may have
// paused between. It times the clip an echo is found of (echoRefOf), as
// the audible time would add the latencies the echo measures.
func (s *Speaker) renderedAt(pos int64) (pageTime, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i, ok, err := s.reportAtOrPastLocked(pos)
	if err != nil || !ok {
		return 0, false
	}
	r := s.reports[i]
	if !r.madeOK || r.pos-pos > SpeakerRate/10 {
		return 0, false
	}
	return r.made.add(-time.Duration(r.pos-pos) * time.Second / SpeakerRate), true
}
