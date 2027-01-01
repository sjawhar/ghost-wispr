package dgagent

import (
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// midReplySettle is how long after a reply's last sample reached the device
// its words may stay undecided: the Output settles a frame once the stream
// wrote the history past it, a fraction of a second.
const midReplySettle = 5 * time.Second

// TestAReplyContinuedAfterAnAnswerIsDecidedWhole is the Inbox voice's call
// of 2026-12-31 (INFRA-10431): the voice said a reply's first sentence and
// began its audio, called a function in the middle of it, and after the
// answer Deepgram sent the rest of the reply's words and audio, then one
// AgentAudioDone for all of it. The page played it all, yet the reply's
// words stayed undecided until Sami's next turn made them unknown, and his
// "Yes." to the proposal in them was not taken: the AgentAudioDone sealed
// only the reply the answer began, never the one under way.
//
// It fails if the words before and after the answer are not confirmed,
// and saved, once every sample has played, with no turn of the room's, in
// either order of the continuation's words and audio, and when the reply
// had no audio before the call; or if the first sentence's Delivered does
// not name its own reply, which the page's check of an engine cut reads.
// Its controls: the room's cut while the audio plays, before the
// AgentAudioDone or after it, makes every word of the reply unknown. A cut
// after the AgentAudioDone falls in the continuation's audio, which may
// carry the first sentence's tail, so the first sentence is unknown too,
// though all of its own reply's samples played.
func TestAReplyContinuedAfterAnAnswerIsDecidedWhole(t *testing.T) {
	const before = "The document is the checklist, version three."
	const after = "Since version two, one step changed. Do you want it sent?"
	for _, c := range []struct {
		name       string
		firstAudio bool   // the reply's audio began before the call
		audioFirst bool   // after the answer, its audio before its words, as on the live call
		cut        string // the room's cut: "", "before done" or "after done"
	}{
		{"played whole, words then audio after the answer", true, false, ""},
		{"played whole, audio then words after the answer", true, true, ""},
		{"played whole, no audio before the call", false, false, ""},
		{"control: the room's cut before the AgentAudioDone", true, true, "before done"},
		{"control: the room's cut after the AgentAudioDone", true, true, "after done"},
	} {
		t.Run(c.name, func(t *testing.T) {
			o, d := openSampleOutput(t, false, function("dispatch_read"))
			l := newTalkLog(t, o)
			rv := &rvLog{l: l}
			first := samplePattern(0x1101, OutputRate*3/10)
			second := samplePattern(0x3301, OutputRate*6/10)
			o.conn.ConversationText("assistant", before)
			if c.firstAudio {
				o.conn.Audio(pcm16(first...))
				rv.waitKind(voice.SpeechStarted)
			}
			rv.answer("midreply-review")
			if c.audioFirst {
				o.conn.Audio(pcm16(second...))
				o.conn.ConversationText("assistant", after)
			} else {
				o.conn.ConversationText("assistant", after)
				o.conn.Audio(pcm16(second...))
			}
			continuing := func() bool { return countPatternSamples(d.played(), 0x3301) > 0 }
			if c.cut == "before done" {
				eventually(t, "the continuation's audio at the device", continuing)
				o.conn.UserStartedSpeaking()
			}
			o.conn.AgentAudioDone()
			if c.cut == "after done" {
				eventually(t, "the continuation's audio at the device", continuing)
				o.conn.UserStartedSpeaking()
			}
			if c.cut != "" {
				for _, words := range []string{before, after} {
					if got := l.decided(words); got != voice.OutcomeUnknown || savedHolds(o.conv, words) {
						t.Errorf("with the room's cut %s, %q is %s, saved %v; want unknown, not saved",
							c.cut, words, outcomeName(got), savedHolds(o.conv, words))
					}
				}
				return
			}
			eventually(t, "every sample at the device", func() bool {
				got := d.played()
				return countPatternSamples(got, 0x3301) == len(second) &&
					(!c.firstAudio || countPatternSamples(got, 0x1101) == len(first))
			})
			b, a := decidedWithin(l, midReplySettle, before, after)
			if b != voice.OutcomeConfirmed || a != voice.OutcomeConfirmed {
				t.Fatalf("%s after the last sample played, with no turn of the room's: %q is %s, %q is %s; want both confirmed",
					midReplySettle, before, outcomeName(b), after, outcomeName(a))
			}
			for _, words := range []string{before, after} {
				if !savedHolds(o.conv, words) {
					t.Errorf("Saved() lacks the confirmed %q: %+v", words, o.conv.Saved())
				}
			}
			if e, _ := l.fragment(before); l.speech[e.Fragment] != e.Speech || e.Speech == 0 {
				t.Errorf("%q was said on speech %d and delivered on speech %d; want its own reply named", before, e.Speech, l.speech[e.Fragment])
			}
		})
	}
}

// decidedWithin reads events until the words before and after are both
// decided, for at most wait, and returns their outcomes: 0 for words still
// undecided then.
func decidedWithin(l *talkLog, wait time.Duration, before, after string) (voice.Outcome, voice.Outcome) {
	deadline := time.After(wait)
	for l.outcomeOf(before) == 0 || l.outcomeOf(after) == 0 {
		select {
		case e, ok := <-l.o.conv.Events():
			if !ok {
				return l.outcomeOf(before), l.outcomeOf(after)
			}
			l.take(&e)
		case <-deadline:
			return l.outcomeOf(before), l.outcomeOf(after)
		}
	}
	return l.outcomeOf(before), l.outcomeOf(after)
}
