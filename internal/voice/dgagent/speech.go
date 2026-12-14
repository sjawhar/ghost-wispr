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

// speech is one reply of the agent's.
type speech struct {
	id      uint64
	dropped bool // its audio does not play: held, cut, or closed (session.mu)
	ended   bool // Deepgram's AgentAudioDone ended its audio, or that of the held reply it goes on with (session.mu)
	said    bool // a Said event carried its words (session.mu)
	// uncertain says the room may not have heard its words: an act's hold
	// cut it, or it began while one lasted (HoldAudioMode). Its Said events
	// say so (voice.TalkEvent.Uncertain). session.mu.
	uncertain bool
	pb        *audio.Playback // begun with its first frame the player writes (session.mu)
	ctx       context.Context // its writes; ends when it is dropped
	stop      context.CancelFunc
	writeMu   sync.Mutex // one write at a time, and the count of what they queued
	written   int64      // samples queued to the Output (writeMu)
}

// speechItem is a message of the agent's audio for the player.
type speechItem struct {
	sp  *speech
	pcm []byte
}

// replyLocked is the reply that takes the agent's audio and words now,
// begun if none is: its audio is dropped while the loop holds the session's
// audio, and its words are uncertain while an act's hold lasts. s.mu is
// held.
func (s *session) replyLocked() *speech {
	if s.current == nil {
		ctx, stop := context.WithCancel(s.ctx)
		sp := &speech{id: speechIDBase + speechIDs.Add(1), dropped: s.hold, uncertain: s.discard, ctx: ctx, stop: stop}
		s.current, s.last = sp, nil
		s.speeches = append(s.speeches, sp)
	}
	return s.current
}

// newReplyLocked begins a reply of its own, which takes the agent's audio
// and words from now on: a reply under way keeps what of its audio it
// already has, played or dropped. With held, it goes on with the words of
// held, a reply the loop held: its audio is dropped as held's was, and its
// words are uncertain when held's were. s.mu is held.
func (s *session) newReplyLocked(held *speech) *speech {
	s.current, s.newWords, s.newAudio = nil, false, false
	sp := s.replyLocked()
	if held != nil {
		sp.dropped = sp.dropped || held.dropped
		sp.uncertain = sp.uncertain || held.uncertain
	}
	return sp
}

// agentAudio takes one binary message of the agent's speech.
func (s *session) agentAudio(pcm []byte) {
	s.mu.Lock()
	if s.ended || s.cut {
		// After the room spoke over a reply, its audio in flight is not
		// played.
		s.mu.Unlock()
		return
	}
	var sp *speech
	if s.newAudio {
		sp = s.newReplyLocked(nil) // a call's answer
	} else {
		sp = s.replyLocked()
	}
	var stopped []*speech
	switch {
	case sp.dropped:
	case s.queued+len(pcm) > maxBacklog:
		s.log.Warn("the agent's speech is longer than the speaker may hold; it is cut")
		stopped = s.dropLocked(sp)
	default:
		s.queue = append(s.queue, speechItem{sp: sp, pcm: pcm})
		s.queued += len(pcm)
		signal(s.wake)
	}
	s.mu.Unlock()
	s.stopSpeeches(stopped)
}

// dropLocked stops sp's audio, played or waiting, and returns it to stop
// with stopSpeeches once s.mu is released; nil when it was already dropped.
// s.mu is held.
func (s *session) dropLocked(sp *speech) []*speech {
	if sp.dropped {
		return nil
	}
	sp.dropped = true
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
func (s *session) dropAllLocked() []*speech {
	var stopped []*speech
	for _, sp := range s.speeches {
		stopped = append(stopped, s.dropLocked(sp)...)
	}
	return stopped
}

// stopSpeeches ends dropped speeches' writes, and cuts what of them the
// Output still holds; it reports, for each, whether audio of it was cut
// before it played. Each is judged before the Cancel, which cuts every
// speech of the voice input at once. Speeches the Output has all taken are
// left alone: another conversation's speech may play on the voice input
// now.
func (s *session) stopSpeeches(stopped []*speech) []bool {
	for _, sp := range stopped {
		sp.stop()
	}
	cut := make([]bool, len(stopped))
	cancel := false
	for i, sp := range stopped {
		s.mu.Lock()
		pb := sp.pb
		s.mu.Unlock()
		if pb == nil {
			continue
		}
		sp.writeMu.Lock()
		written := sp.written
		sp.writeMu.Unlock()
		_, played, ended := pb.SpeechProgress()
		cut[i] = !ended && time.Duration(written)*time.Second/OutputRate > played
		cancel = cancel || cut[i]
	}
	if cancel {
		s.out.Cancel(audio.InputVoice)
	}
	return cut
}

// HoldAudio is HoldAudioMode for a hold that keeps the agent's words: the
// hold outside an exchange, whose words are results the room has not heard.
func (s *session) HoldAudio(hold bool) { s.HoldAudioMode(hold, false) }

// HoldAudioMode drops the agent's audio before the Output while hold is
// true: the speech that plays is cut. The words of a reply under way that
// come once the hold began are a reply of their own (newWords), which the
// room has not heard; its audio still to come stays dropped. The first call
// lets the speech that waited for it play, or drops it.
//
// With discard, the hold of an act's read-back and cancel window
// (voice.AudioHoldMode), the agent's words are dropped as well: none is
// reported or saved while it lasts, as GPT-Live drops its own. A reply its
// start cuts is reported uncertain (voice.SpeechUncertain), whether or not
// its words have come, and its words leave Saved: one whose audio waits for
// the speaker or plays; the reply that takes the agent's audio, before its
// AgentAudioDone, the rest of whose audio may still come, though the speaker
// played all it had; and one whose words were reported with none of its
// audio begun. Its words that come after are uncertain too, and not saved
// (said). A reply all of whose audio played before the hold stays heard. A
// reply begun while it lasts, or going on with one it cut, has uncertain
// words: they are reported uncertain and not saved.
func (s *session) HoldAudioMode(hold, discard bool) {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	first := !s.ready
	entering := hold && discard && !s.discard
	s.ready, s.hold, s.discard = true, hold, hold && discard
	var stopped []*speech
	var unheard []bool // whether the hold drops audio of stopped[i] that waits or may still come, or its words came with none of its audio
	if hold {
		taking := s.current // the reply the agent's next audio goes to (agentAudio)
		if s.newAudio {
			taking = nil
		}
		for _, sp := range s.speeches {
			if sp.dropped {
				continue
			}
			waiting := entering && slices.ContainsFunc(s.queue, func(it speechItem) bool { return it.sp == sp }) // only an act's hold reads unheard
			stopped = append(stopped, s.dropLocked(sp)...)
			unheard = append(unheard, waiting || sp == taking || (sp.said && sp.pb == nil))
		}
		if s.current != nil {
			s.newWords = true
		}
		if taking != nil {
			taking.uncertain = taking.uncertain || entering
		}
	}
	if first {
		s.workers.Add(1)
		go s.play()
	}
	s.mu.Unlock()
	cut := s.stopSpeeches(stopped)
	if !entering {
		return
	}
	var uncertain []uint64
	s.mu.Lock()
	for i, sp := range stopped {
		if cut[i] || unheard[i] {
			sp.uncertain = true
			s.forgetLocked(sp)
			uncertain = append(uncertain, sp.id)
		}
	}
	s.mu.Unlock()
	for _, id := range uncertain {
		s.emit(&voice.TalkEvent{Kind: voice.SpeechUncertain, Speech: id, At: time.Now()})
	}
}

// play writes the agent's speech to the Output in order, a playback for
// each speech, until the session ends.
func (s *session) play() {
	defer s.workers.Done()
	frame := make([]byte, 0, speechFrame)
	var last *speech
	for {
		it, ok := s.next()
		if !ok {
			return
		}
		sp := it.sp
		if sp != last {
			frame, last = frame[:0], sp // half a sample of the last speech is dropped
		}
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
		sp.writeMu.Lock()
		err := writeSpeech(sp.ctx, pb, &frame, it.pcm, &sp.written)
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

// playFailed drops a speech whose write failed. A Cancel, the session's or
// the loop's, ends it in silence; another failure is the speaker's, and an
// Err event.
func (s *session) playFailed(sp *speech, err error) {
	s.mu.Lock()
	stopped := s.dropLocked(sp)
	ended := s.ended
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

// writeSpeech writes pcm to pb in frames of at most speechFrame, the whole
// samples at once, and counts the samples it queued in written. A trailing
// odd byte, half a sample, waits in frame for the next message.
func writeSpeech(ctx context.Context, pb *audio.Playback, frame *[]byte, pcm []byte, written *int64) error {
	for len(pcm) > 0 {
		n := min(speechFrame-len(*frame), len(pcm))
		*frame = append(*frame, pcm[:n]...)
		pcm = pcm[n:]
		if len(*frame) == speechFrame {
			if err := pb.Write(ctx, *frame, speechFormat); err != nil {
				return err
			}
			*written += int64(len(*frame) / 2)
			*frame = (*frame)[:0]
		}
	}
	whole := len(*frame) &^ 1
	if whole == 0 {
		return nil
	}
	if err := pb.Write(ctx, (*frame)[:whole], speechFormat); err != nil {
		return err
	}
	*written += int64(whole / 2)
	odd := len(*frame) - whole
	copy(*frame, (*frame)[whole:])
	*frame = (*frame)[:odd]
	return nil
}
