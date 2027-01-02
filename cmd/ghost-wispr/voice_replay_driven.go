package main

import (
	"context"
	"sync"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/audio"
	"github.com/sjawhar/ghost-wispr/internal/monoclock"
	"github.com/sjawhar/ghost-wispr/internal/voice"
	"github.com/sjawhar/ghost-wispr/internal/voice/tools"
)

// loggedVoice is the voice --engine names as a replay builds it (K1's
// Voice): the real voice, built as the unit builds it (newVoiceB, newVoiceC),
// whose conversations keep what it says, by its per-speech id (K1's
// Speech), in the replay's log (replayLog.said), and each conversation it
// opens (replayLog.opened). The speaker's events keep what of each speech
// played (watchSpeech). The loop reads the same value at every wake, so a
// kept session is the one it opened.
type loggedVoice struct {
	voice.Voice
	log *replayLog
}

func newLoggedVoice(v voice.Voice, log *replayLog) *loggedVoice {
	return &loggedVoice{Voice: v, log: log}
}

// Open opens the voice's conversation, and passes its events to the loop
// through the log. The loop finds the conversation's ways to speak its
// notice (voice.Sayer, voice.Instructs) as on the unit.
func (v *loggedVoice) Open(ctx context.Context, s *voice.Start) (voice.Conversation, error) {
	n := v.log.opened(s.SessionID, v.KeepsSession())
	c, err := v.Voice.Open(ctx, s)
	if err != nil {
		return nil, err
	}
	logged := &loggedConversation{Conversation: c, log: v.log, n: n, events: make(chan voice.TalkEvent, cap(c.Events()))}
	go logged.forward()
	switch inner := c.(type) {
	case voice.Sayer:
		return sayingLogged{logged, inner}, nil
	case voice.Instructs:
		return instructingLogged{logged, inner}, nil
	}
	return logged, nil
}

// sayingLogged and instructingLogged are a logged conversation with its
// voice's way to speak the loop's notice: the embedded Conversation alone
// hides it.
type (
	sayingLogged struct {
		*loggedConversation
		sayer voice.Sayer
	}
	instructingLogged struct {
		*loggedConversation
		instructs voice.Instructs
	}
)

func (c sayingLogged) Say(ctx context.Context, text string) error { return c.sayer.Say(ctx, text) }

func (c instructingLogged) Instruct(ctx context.Context, text string) error {
	return c.instructs.Instruct(ctx, text)
}

// loggedConversation is a conversation whose events pass the speech log on
// their way to the loop, each in order and none dropped: the loop reads a
// conversation's events until they end (Loop.read), its late calls after a
// close included. n is its number in the run's log. It keeps the words the
// voice said (Said) and how it delivered them (Delivered), so the report
// counts as heard only what the loop records as heard.
type loggedConversation struct {
	voice.Conversation
	log    *replayLog
	n      int
	events chan voice.TalkEvent
}

func (c *loggedConversation) Events() <-chan voice.TalkEvent { return c.events }

func (c *loggedConversation) forward() {
	defer close(c.events)
	for e := range c.Conversation.Events() {
		switch e.Kind {
		case voice.Said:
			c.log.said(e.Speech, e.Fragment, e.Text, e.At, c.n)
		case voice.Delivered:
			c.log.delivered(e.Fragments, e.Outcome, e.Speech, c.n)
		}
		c.events <- e
	}
}

// watchSpeech keeps, in log, when the speaker took each of the voice's
// speeches' first audio and when and how each ended, by its per-speech id
// (the playback's owner, K1's Speech), and which of them played inside a
// speech another owner started (audio.JoinEvent), which have no start of
// their own, with that speech's start and end, between which they played; a
// second playback of the speech's own owner is no other's. Other speech on
// the output is not the voice's, though a speech of the voice can play
// inside it. It returns what stops it.
func watchSpeech(out *audio.Output, log *replayLog) (remove func()) {
	type outputSpeech struct {
		owner      any
		start, end time.Time
		cut        bool
	}
	var mu sync.Mutex
	speeches := map[uint64]*outputSpeech{} // the voice input's speeches, by the Output's number
	unwatch := out.OnSpeech(func(e audio.SpeechEvent) {
		if e.Input != audio.InputVoice {
			return
		}
		mu.Lock()
		if e.Started {
			speeches[e.Speech] = &outputSpeech{owner: e.Owner, start: e.At}
		} else if s := speeches[e.Speech]; s != nil {
			s.end, s.cut = e.At, e.Cancelled
		}
		mu.Unlock()
		speech, ok := e.Owner.(uint64)
		switch {
		case !ok:
		case e.Started:
			log.played(speech, e.At)
		default:
			log.ended(speech, e.Cancelled, e.At)
		}
	})
	unjoin := out.OnJoin(func(e audio.JoinEvent) {
		mu.Lock()
		var in outputSpeech
		if s := speeches[e.Speech]; s != nil {
			in = *s
		}
		mu.Unlock()
		if joined, ok := e.Owner.(uint64); ok && e.Input == audio.InputVoice && e.Owner != in.owner {
			log.joinedIn(joined, in.start, in.end, in.cut)
		}
	})
	return func() { unwatch(); unjoin() }
}

// replayTiming is the loop's timing log in a replay (LoopConfig.Timing):
// each line goes to timing, the unit's, and each wake_heard line opens an
// exchange of its recorder session in log (replayLog.woke).
func replayTiming(timing func(string, string, monoclock.Stamp, ...any), log *replayLog) func(string, string, monoclock.Stamp, ...any) {
	return func(event, sessionID string, at monoclock.Stamp, kv ...any) {
		if event == "wake_heard" {
			log.woke(sessionID, at.Wall)
		}
		timing(event, sessionID, at, kv...)
	}
}

// loggedTools is the function set as the loop runs it in a replay: each
// call it runs is kept in log with its recorder session and exchange, as
// the loop gave them, and its result.
type loggedTools struct {
	voice.Tools
	log *replayLog
}

//nolint:gocritic // voice.Tools takes the call by value.
func (t loggedTools) Run(ctx context.Context, call tools.Call) tools.Result {
	op := t.log.begin()
	result := t.Tools.Run(ctx, call)
	recording := call.SessionID
	if recording == "" {
		recording = op.recording
	}
	t.log.ran(&functionCall{At: op.at, Recording: recording, Exchange: call.Exchange, Name: call.Name, Args: string(call.Args), Status: string(result.Status), Output: result.Output, Took: time.Since(op.at)})
	return result
}
