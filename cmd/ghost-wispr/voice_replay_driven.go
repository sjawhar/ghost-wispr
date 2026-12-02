package main

import (
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// drivenVoice is voice B or C as a replay builds it: the real voice the
// config names, built as the unit builds it (voiceSource), whose sessions
// keep what the voice says, by its own transcript (voice.EventAgentText),
// with the speech it says it in, and when the speaker played that speech
// (replayLog.spoken). Its audio plays on no device: the exchange's output
// it writes to carries each frame to the speaker as its speech's tag
// (textTag), which the tagging speaker reads, times and plays as silence, as
// it does voice A's.
type drivenVoice struct {
	voice.Voice
	log *replayLog
}

// DrivesTurn is the voice's own (voice.TurnDriver).
func (v drivenVoice) DrivesTurn() bool {
	d, ok := v.Voice.(voice.TurnDriver)
	return ok && d.DrivesTurn()
}

// Engine names the voice as voice.engine does (voice.NamedEngine).
func (v drivenVoice) Engine() string {
	if named, ok := v.Voice.(voice.NamedEngine); ok {
		return named.Engine()
	}
	return ""
}

// drivenSession is a driving voice's session as the Supervisor uses it: it
// counts the events it queues. Voices B and C's sessions are exactly that.
type drivenSession interface {
	voice.Session
	voice.EventCounter
}

// Open opens the voice's session on x with its output tagged, and wraps the
// session to keep what it says. A session that is no longer exactly a
// drivenSession is refused: the wrap would hide from the Supervisor what it
// now reports, and the replay drift from the unit.
func (v drivenVoice) Open(ctx context.Context, x *voice.Exchange) (voice.Session, error) {
	speech := &speechLog{log: v.log, current: -1}
	tagged := *x
	tagged.Out = taggedOutput{next: x.Out, speech: speech}
	opened, err := v.Voice.Open(ctx, &tagged)
	if err != nil {
		return nil, err
	}
	session, counts := opened.(drivenSession)
	_, reports := opened.(voice.TextAudioReporter)
	_, waits := opened.(voice.SpeechWaiter)
	if !counts || reports || waits {
		_ = opened.Close()
		return nil, errors.New("voice replay: the voice's session changed what it reports; the replay's wrap of it must change with it")
	}
	s := &loggedSession{drivenSession: session, speech: speech, events: make(chan voice.Event)}
	go s.forward()
	return s, nil
}

// loggedSession is a driving voice's session whose events pass the speech
// log on their way to the Supervisor, each in order and none dropped, so the
// voice's own count of the events it queued (EventsQueued) holds for them.
type loggedSession struct {
	drivenSession
	speech *speechLog
	events chan voice.Event
}

func (s *loggedSession) Events() <-chan voice.Event { return s.events }

func (s *loggedSession) forward() {
	defer close(s.events)
	for e := range s.drivenSession.Events() {
		s.speech.heard(&e)
		s.events <- e
	}
	s.speech.closed()
}

// speechLog is one exchange's speech as a replay keeps it. Each speech the
// voice begins on its output is a text of the replay's log (speechBegin);
// the k-th speech the voice reports started (voice.EventSpeechStarted) is the
// k-th it began, however far its events lag. The words the voice reports go
// to the speech under way, or, while none is, to the next one to start:
// GPT-Live sends its words just before their audio. Words no speech followed
// are kept, never played, once the session closes.
type speechLog struct {
	log *replayLog

	mu      sync.Mutex
	begun   []int // the log's text of each speech begun, in order
	starts  int   // the speeches the voice reported started
	current int   // the log's text of the speech under way, -1 for none
	pending strings.Builder
}

// begin keeps a speech the voice began on its output, and returns its text.
func (l *speechLog) begin() int {
	i := l.log.speechBegin(time.Now())
	l.mu.Lock()
	defer l.mu.Unlock()
	l.begun = append(l.begun, i)
	return i
}

// heard follows one of the session's events.
func (l *speechLog) heard(e *voice.Event) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch e.Kind {
	case voice.EventAgentText:
		if l.current >= 0 {
			l.log.speechWords(l.current, e.Text)
		} else {
			l.pending.WriteString(e.Text)
		}
	case voice.EventSpeechStarted:
		if l.starts < len(l.begun) {
			l.current = l.begun[l.starts]
			l.starts++
			if l.pending.Len() > 0 {
				l.log.speechWords(l.current, l.pending.String())
				l.pending.Reset()
			}
		}
	case voice.EventSpeechEnded:
		if l.current >= 0 {
			l.log.speechEnded(l.current)
		}
		l.current = -1
	}
}

// closed keeps the words no speech followed, as a text never played.
func (l *speechLog) closed() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if strings.TrimSpace(l.pending.String()) != "" {
		l.log.speechWords(l.log.speechBegin(time.Now()), l.pending.String())
	}
	l.pending.Reset()
}

// taggedOutput is a driving voice's output in a replay: each speech it
// begins is a text of the speech log, and each frame written to it reaches
// the speaker as that text's tag (textTag), at the frame's length.
type taggedOutput struct {
	next   voice.Output
	speech *speechLog
}

func (o taggedOutput) Begin() voice.Playback {
	text := o.speech.begin()
	return &taggedSpeech{Playback: o.next.Begin(), text: text, log: o.speech.log}
}

// taggedSpeech is one speech of a driving voice, its audio replaced by its
// tag, and its length kept as it is written.
type taggedSpeech struct {
	voice.Playback
	text  int
	log   *replayLog
	frame []byte
}

func (p *taggedSpeech) Write(ctx context.Context, frame []byte, format audio.AudioFormat) error {
	if cap(p.frame) < len(frame) {
		p.frame = make([]byte, len(frame))
	}
	tagged, tag := p.frame[:len(frame)], uint16(textTag(p.text))
	for i := 0; i+1 < len(tagged); i += 2 {
		binary.LittleEndian.PutUint16(tagged[i:], tag)
	}
	if err := p.Playback.Write(ctx, tagged, format); err != nil {
		return err
	}
	if format.Channels > 0 && format.SampleRate > 0 {
		p.log.speechWritten(p.text, samplesDuration(len(frame)/(2*format.Channels), format.SampleRate))
	}
	return nil
}
