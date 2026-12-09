package main

import (
	"context"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// loggedVoice is the voice --engine names as a replay builds it (K1's
// Voice): the real voice, built as the unit builds it (newVoiceB, newVoiceC),
// whose conversations keep what it says, by its per-speech id (K1's
// Speech), in the replay's log (replayLog.said). The speaker's events keep
// what of each speech played (watchSpeech). The loop reads the same value
// at every wake, so a kept session is the one it opened.
type loggedVoice struct {
	voice.Voice
	log *replayLog
}

func newLoggedVoice(v voice.Voice, log *replayLog) *loggedVoice {
	return &loggedVoice{Voice: v, log: log}
}

// Open opens the voice's conversation, and passes its events to the loop
// through the log.
func (v *loggedVoice) Open(ctx context.Context, s *voice.Start) (voice.Conversation, error) {
	c, err := v.Voice.Open(ctx, s)
	if err != nil {
		return nil, err
	}
	logged := &loggedConversation{Conversation: c, log: v.log, events: make(chan voice.TalkEvent, cap(c.Events()))}
	go logged.forward()
	return logged, nil
}

// loggedConversation is a conversation whose events pass the speech log on
// their way to the loop, each in order and none dropped: the loop reads a
// conversation's events until they end (Loop.read), its late calls after a
// close included.
type loggedConversation struct {
	voice.Conversation
	log    *replayLog
	events chan voice.TalkEvent
}

func (c *loggedConversation) Events() <-chan voice.TalkEvent { return c.events }

func (c *loggedConversation) forward() {
	defer close(c.events)
	for e := range c.Conversation.Events() {
		if e.Kind == voice.Said {
			c.log.said(e.Speech, e.Text, e.At)
		}
		c.events <- e
	}
}

// watchSpeech keeps, in log, when the speaker took each of the voice's
// speeches' first audio and how each ended, by its per-speech id (the
// playback's owner, K1's Speech); other speech on the output, such as the
// read-back sentence, is not the voice's. It returns what stops it.
func watchSpeech(out *audio.Output, log *replayLog) (remove func()) {
	return out.OnSpeech(func(e audio.SpeechEvent) {
		speech, ok := e.Owner.(uint64)
		if e.Input != audio.InputVoice || !ok {
			return
		}
		if e.Started {
			log.played(speech, e.At)
			return
		}
		log.ended(speech, e.Cancelled)
	})
}
