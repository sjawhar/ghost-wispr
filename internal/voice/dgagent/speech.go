package dgagent

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// The agent's speech: each reply Deepgram sends, from its first audio or
// words to its AgentAudioDone, is one speech, played on the Output's voice
// input as it comes, in order. A speech is cut when the room speaks over
// it, when the loop holds the session's audio, and at Close.
//
// Every word of a reply is provisional (K1): its Said comes as Deepgram
// sends it, and one Delivered decides all of the reply's words once
// (delivery.go).

// speechFrame is the most the player writes at once: audio.MaxWriteFrame
// (20 ms) of PCM16 at OutputRate, the Output's limit.
const speechFrame = OutputRate * 2 * int(audio.MaxWriteFrame/time.Millisecond) / 1000

// speechFormat is the voice's speech as the session declares it to
// Deepgram and writes it to the Output.
var speechFormat = audio.AudioFormat{SampleRate: OutputRate, Channels: 1, Encoding: audio.EncodingPCM16}

// maxBacklog is how much of the agent's speech may wait for the speaker,
// 120 s of it: a reply longer than that is cut.
const maxBacklog = 120 * OutputRate * 2

// speechIDBase starts the ids of this voice's speeches, which the Output
// reports as their owners (K1's Speech): GPT-Live numbers its own speeches
// on the same Output from 1, and no two speeches may share an owner.
const speechIDBase = 1 << 63

var speechIDs atomic.Uint64

// speech is one reply of the agent's: its record from its first words or
// audio to its late words. Queue removal, the Playback's start, a call's
// answer and holds never replace it.
//
// Each sample Deepgram sends for it is counted as it comes (received),
// before it is queued or dropped, and has one disposition: taken by its
// Playback (written), and then settled, or lost when the Playback ended (a
// cut, a failure, the device's loss of audio, Close) before it settled; or
// never written: dropped (dropped). Held is for audio a plain hold alone kept
// from the room: written samples the plain hold's own cut took back
// (heldCut), and unwritten ones a plain hold dropped (heldOnly).
type speech struct {
	id uint64
	// dropped says its audio does not play from now on: a hold, the room's
	// cut, a failure, the backlog or Close stopped it. heldOnly says a
	// plain hold stopped it while its Playback still played, so what of it
	// was not written is held (D8). heldCut says the Output reported that
	// a plain hold's own CancelPlaybacks ended its Playback, so what of it
	// was written and did not settle is held. session.mu.
	dropped, heldOnly, heldCut bool
	// sealed says its AgentAudioDone came, or that of a reply that
	// continued it (cont): received is all of its audio. session.mu.
	sealed bool
	// cont is the reply a call's answer began while this one was under
	// way, before its AgentAudioDone and not dropped (newReplyLocked);
	// prev is the link back, on cont.
	// Deepgram sends the rest of a turn's words and audio after the call,
	// and one AgentAudioDone for the whole turn, which seals both
	// (audioDone). The audio of this reply's words may be in cont's
	// samples, so its words take the worst outcome of it and the replies
	// that continue it (chainOutcome). session.mu.
	cont, prev *speech
	// unknown says the room's cut of a reply still under way, or Close, came
	// before it was decided: it is unknown, whatever played. session.mu.
	unknown  bool
	received int           // bytes of its audio that came (session.mu)
	frags    int           // its fragments so far, which number their keys (session.mu)
	outcome  voice.Outcome // 0 until decided, then final (session.mu)
	watching int64         // the settled count a watch waits for (session.mu)
	// writing says a write of its Playback is under way: its samples may be
	// queued though written does not count them yet, so nothing decides it
	// (outcomeLocked). session.mu.
	writing bool
	pb      *audio.Playback
	ctx     context.Context // its writes; ends when it is dropped
	stop    context.CancelFunc
	writeMu sync.Mutex   // one write at a time
	written atomic.Int64 // samples its Playback took, from writes that returned (session.mu to add)
}

// speechItem is a message of the agent's audio for the player.
type speechItem struct {
	sp  *speech
	pcm []byte
}

// pausePoint names a place in the session's handoff of a reply's audio to
// the Output, or in its end, where a test may hold the session
// (session.pause).
type pausePoint int

const (
	pauseTaken    pausePoint = iota + 1 // next() took an item from the queue, before its Playback begins
	pauseBegun                          // its Playback is begun, before the item's first write
	pauseWrote                          // a write of the item returned, before the next one
	pauseSettled                        // a settle watch woke, before it decides
	pauseCutting                        // a stop judged its speeches, before it takes s.mu to Cancel
	pauseReturned                       // a write returned queued, before its samples are counted
	pauseEnding                         // the session's end cancelled its context, before it cuts its speeches at the Output (no speech: nil)
)

// pauseFunc is a test's hold of the session at a pausePoint.
type pauseFunc func(pausePoint, *speech)

// pauseAt runs the test's hold at point, if one is set.
func (s *session) pauseAt(point pausePoint, sp *speech) {
	if fn := s.pause.Load(); fn != nil {
		(*fn)(point, sp)
	}
}

// replyLocked is the reply that takes the agent's audio and words now,
// begun if none is: one that begins while the loop holds the session's
// audio is dropped, and its audio is held (heldOnly). s.mu is held.
func (s *session) replyLocked() *speech {
	if s.current == nil {
		ctx, stop := context.WithCancel(s.ctx)
		sp := &speech{
			id:      speechIDBase + speechIDs.Add(1),
			dropped: s.hold, heldOnly: s.hold,
			ctx: ctx, stop: stop,
		}
		s.current, s.last = sp, nil
		s.speeches = append(s.speeches, sp)
	}
	return s.current
}

// newReplyLocked begins a reply of its own, which takes the agent's audio
// and words from now on: a call's answer, or an injection (Say), which it
// tells that Deepgram speaks it. A reply still under way, which
// has had no AgentAudioDone, is continued by it (speech.cont): its own
// AgentAudioDone does not come, and the one that seals the new reply seals
// it too. A reply a hold, a failure or the backlog dropped plays nothing
// more and is not continued: no AgentAudioDone seals it, and the session's
// end decides it, as it does any reply cut before its AgentAudioDone
// (decision 8). s.mu is held.
func (s *session) newReplyLocked() *speech {
	prev := s.current
	s.current, s.newWords, s.newAudio = nil, false, false
	sp := s.replyLocked()
	if prev != nil && !prev.sealed && !prev.dropped {
		prev.cont, sp.prev = sp, prev
	}
	if s.injected != nil {
		s.injected <- nil
		s.injected = nil
	}
	return sp
}

// agentAudio takes one binary message of the agent's speech: it counts for
// the reply that takes the agent's audio before it is queued or dropped.
// Deepgram's messages are one PCM16 stream, which a message may end inside
// a sample of: the session takes whole samples (alignLocked), so the samples
// of a reply that begins at a message with half a sample before it, such as
// a call's answer, are whole, not shifted by a byte. A message begins its
// reply, with the hold it begins under, though it holds no whole sample yet:
// its byte is that reply's first (Sol's review of PR #270 at 814f939c).
func (s *session) agentAudio(pcm []byte) {
	s.mu.Lock()
	if s.ended || len(pcm) == 0 || !s.waitAnswerLocked() {
		s.mu.Unlock()
		return
	}
	pcm = s.alignLocked(pcm)
	if s.cut {
		// After the room spoke over a reply, its audio in flight is not
		// played: it counts for the cut reply, which is unknown.
		if s.current != nil {
			s.current.received += len(pcm)
		}
		s.mu.Unlock()
		return
	}
	var sp *speech
	if s.newAudio {
		sp = s.newReplyLocked() // a call's answer
	} else {
		sp = s.replyLocked()
	}
	if len(pcm) == 0 {
		s.mu.Unlock()
		return
	}
	sp.received += len(pcm)
	var stopped []*speech
	switch {
	case sp.dropped:
	case s.queued+len(pcm) > maxBacklog:
		s.log.Warn("the agent's speech is longer than the speaker may hold; it is cut")
		stopped = s.dropLocked(sp, false)
	default:
		s.queue = append(s.queue, speechItem{sp: sp, pcm: pcm})
		s.queued += len(pcm)
		signal(s.wake)
	}
	s.mu.Unlock()
	s.stopSpeeches(stopped, false)
}

// alignLocked returns the whole samples of pcm, the agent's next message,
// with the byte the message before left over, half a sample, before them;
// a byte left over now waits for the next message. s.mu is held.
func (s *session) alignLocked(pcm []byte) []byte {
	if s.halfSample {
		pcm = append([]byte{s.half}, pcm...)
		s.halfSample = false
	}
	if len(pcm)%2 == 1 {
		s.half, s.halfSample = pcm[len(pcm)-1], true
		pcm = pcm[:len(pcm)-1]
	}
	return pcm
}

// dropLocked stops sp's audio, played or waiting, and returns it to stop
// with stopSpeeches once s.mu is released; nil when it was already dropped.
// heldOnly says a plain hold drops it. A Playback whose generation already
// ended (a failure, a Cancel not the hold's, Close) lost what of it did not
// play to that end, not to the hold: then sp is not held, whenever that
// end's settle watch wakes. s.mu is held.
func (s *session) dropLocked(sp *speech, heldOnly bool) []*speech {
	if sp.dropped {
		return nil
	}
	if heldOnly && sp.pb != nil {
		if _, gone := sp.pb.Settled(); gone {
			heldOnly = false
		}
	}
	sp.dropped, sp.heldOnly = true, heldOnly
	kept := s.queue[:0]
	for _, it := range s.queue {
		if it.sp == sp {
			s.queued -= len(it.pcm)
			continue
		}
		kept = append(kept, it)
	}
	clear(s.queue[len(kept):])
	s.queue = kept
	return []*speech{sp}
}

// dropAllLocked drops every speech of the session. s.mu is held.
func (s *session) dropAllLocked(heldOnly bool) []*speech {
	var stopped []*speech
	for _, sp := range s.speeches {
		stopped = append(stopped, s.dropLocked(sp, heldOnly)...)
	}
	return stopped
}

// stopSpeeches ends dropped speeches' writes, and cuts what of them the
// Output still holds: when any of them has audio the Output has not taken,
// it cuts the Playbacks of all of them that still run, with one
// CancelPlaybacks, which takes back what of them the device holds too.
// Another conversation's speech on the voice input plays on. With plain, a
// plain hold stopped them: a Playback is held for what of it did not settle
// (heldCut) only if the Output reports that this call ended it, which it
// reads under its lock as it ends it; one a failure, the device's loss of
// audio (ErrDeviceLost), Close, an abandoned stream or another cut ended,
// before or after the speeches were judged, is not. Then each reply is
// decided that can be.
func (s *session) stopSpeeches(stopped []*speech, plain bool) {
	if len(stopped) == 0 {
		return
	}
	for _, sp := range stopped {
		sp.stop()
	}
	cancel := false
	live := make([]*audio.Playback, 0, len(stopped))
	for _, sp := range stopped {
		s.mu.Lock()
		pb := sp.pb
		s.mu.Unlock()
		if pb == nil {
			continue
		}
		// The write under way, which the stop ended, has returned.
		sp.writeMu.Lock()
		written := sp.written.Load()
		sp.writeMu.Unlock()
		_, played, ended := pb.SpeechProgress()
		if !ended {
			live = append(live, pb)
		}
		cancel = cancel || !ended && time.Duration(written)*time.Second/OutputRate > played
	}
	s.pauseAt(pauseCutting, stopped[0])
	s.mu.Lock()
	defer s.mu.Unlock()
	if cancel {
		// Under s.mu, as GPT-Live's hold cuts: no decision reads a
		// Playback the cut ended before heldCut says whose end it was. A
		// Playback another end took between the judging and here is not in
		// ended, though it is in live.
		ended := s.out.CancelPlaybacks(live...)
		for _, sp := range stopped {
			if plain && sp.pb != nil && slices.Contains(ended, sp.pb) {
				sp.heldCut = true
			}
		}
	}
	if !s.ended {
		s.decideAllLocked()
	}
}

// cutSession cuts what the Output still holds of the session's own
// speeches: the end takes them from the session, not from the speeches
// another end dropped, whose slice it cannot reach. A speech a plain hold
// dropped (heldOnly) is left to that hold's own cut, which alone may hold
// what it takes back (heldCut); one with no Playback has nothing at the
// Output, and the session's cancel ends its writes. What the filter keeps
// is which end owns the cut, not any reply's outcome: closeLocked fixes
// every outcome before either end cuts anything.
func (s *session) cutSession() {
	s.mu.Lock()
	stopped := make([]*speech, 0, len(s.speeches))
	for _, sp := range s.speeches {
		if sp.pb != nil && !sp.heldOnly {
			stopped = append(stopped, sp)
		}
	}
	s.mu.Unlock()
	s.stopSpeeches(stopped, false)
}

// HoldAudio drops the agent's audio before the Output while hold is true:
// the speech that plays is cut, and a reply's audio still to come stays
// dropped after the hold. The first call lets the speech that waited for it
// play, or drops it.
//
// The hold keeps the agent's words, results the room has not heard: a reply
// it drops is held, once it is sealed and each of its samples has played or
// been dropped (D8, D9), if the hold alone kept them from the room: audio a
// failure, another Cancel or Close had already cut stays unknown
// (dropLocked, stopSpeeches). The words that come during it are reported,
// each with its reply's outcome.
func (s *session) HoldAudio(hold bool) {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	first := !s.ready
	s.ready, s.hold = true, hold
	var stopped []*speech
	if hold {
		stopped = s.dropAllLocked(true)
	}
	if first {
		s.workers.Add(1)
		go s.play()
	}
	s.mu.Unlock()
	s.stopSpeeches(stopped, hold)
}

// play writes the agent's speech to the Output in order, a playback for
// each speech, until the session ends. Each item holds whole samples
// (alignLocked).
func (s *session) play() {
	defer s.workers.Done()
	for {
		it, ok := s.next()
		if !ok {
			return
		}
		sp := it.sp
		s.pauseAt(pauseTaken, sp)
		s.mu.Lock()
		if sp.dropped || s.ended {
			s.mu.Unlock()
			continue
		}
		if sp.pb == nil {
			sp.pb = s.out.Begin(audio.InputVoice, sp.id)
		}
		pb := sp.pb
		s.mu.Unlock()
		s.pauseAt(pauseBegun, sp)
		sp.writeMu.Lock()
		err := s.writeSpeech(sp, pb, it.pcm)
		sp.writeMu.Unlock()
		if err != nil {
			s.playFailed(sp, err)
		}
	}
}

// next waits for the player's next message of audio; false once the
// session ends.
func (s *session) next() (speechItem, bool) {
	for {
		s.mu.Lock()
		if s.ended {
			s.mu.Unlock()
			return speechItem{}, false
		}
		if len(s.queue) > 0 {
			it := s.queue[0]
			s.queue[0] = speechItem{}
			s.queue = s.queue[1:]
			s.queued -= len(it.pcm)
			s.mu.Unlock()
			return it, true
		}
		s.mu.Unlock()
		select {
		case <-s.wake:
		case <-s.ctx.Done():
			return speechItem{}, false
		}
	}
}

// playFailed drops a speech whose write failed: what of it did not play is
// dropped. A Cancel, the session's or the loop's, ends it in silence;
// another failure is the speaker's, and an Err event.
func (s *session) playFailed(sp *speech, err error) {
	s.mu.Lock()
	stopped := s.dropLocked(sp, false)
	ended := s.ended
	if !ended {
		s.decideAllLocked()
	}
	s.mu.Unlock()
	for _, sp := range stopped {
		sp.stop()
	}
	if ended || errors.Is(err, context.Canceled) || errors.Is(err, audio.ErrCancelled) {
		return
	}
	s.log.Warn("the Output refused the voice's speech", "error", err)
	s.emit(&voice.TalkEvent{Kind: voice.Err, Err: errors.Join(errAudioOutput, err), At: time.Now()})
}

// onSpeech reports the Output's start and end of each speech of the
// session's, named by its id.
//
//nolint:gocritic // audio.Output's callback contract passes SpeechEvent by value.
func (s *session) onSpeech(e audio.SpeechEvent) {
	if e.Input != audio.InputVoice {
		return
	}
	id, ok := e.Owner.(uint64)
	if !ok {
		return
	}
	s.mu.Lock()
	mine := false
	for _, sp := range s.speeches {
		mine = mine || sp.id == id
	}
	s.mu.Unlock()
	if !mine {
		return
	}
	kind := voice.SpeechEnded
	if e.Started {
		kind = voice.SpeechStarted
	}
	s.emit(&voice.TalkEvent{Kind: kind, Speech: id, At: e.At})
}

// writeSpeech writes pcm, whole samples, to pb in frames of at most
// speechFrame, and counts in sp.written the samples each write that
// returned queued.
func (s *session) writeSpeech(sp *speech, pb *audio.Playback, pcm []byte) error {
	for len(pcm) > 0 {
		n := min(speechFrame, len(pcm))
		// The write and its count are one step to a decision: from before
		// the write until its samples are counted, the reply is writing,
		// and no decision reads a count that leaves out samples the
		// Output holds (Sol's review of PR #270 at 814f939c).
		s.mu.Lock()
		sp.writing = true
		s.mu.Unlock()
		err := pb.Write(sp.ctx, pcm[:n], speechFormat)
		if err == nil {
			s.pauseAt(pauseReturned, sp)
		}
		s.mu.Lock()
		if err == nil {
			sp.written.Add(int64(n / 2))
		}
		sp.writing = false
		if sp.sealed && sp.outcome == 0 && !s.ended {
			s.decideAllLocked() // a decision may have waited on this write
		}
		s.mu.Unlock()
		if err != nil {
			return err
		}
		pcm = pcm[n:]
		s.pauseAt(pauseWrote, sp)
	}
	return nil
}
