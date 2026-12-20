package main

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// TestTheReplayCountsAsHeardOnlyWhatTheVoiceDelivered fails if the replay
// counts as said to the room words the voice did not deliver confirmed
// (K1's Delivered), which the loop records as held or not confirmed heard: a
// speech the speaker played whose words were held, unknown or never decided
// answers no request, puts no fact in the spoken-fact column, and is given
// to the judge as not heard; a speech heard in part answers with its heard
// words alone. Silence still needs no speech played at all, heard or not.
// It fails too if a part the voice delivers as another speech's (Delivered's
// speech, its last owner) stays with the speech it was said in, or if a
// delivery of one conversation reaches a part of another with the same key.
// Its control, every part confirmed, answers and is measured.
func TestTheReplayCountsAsHeardOnlyWhatTheVoiceDelivered(t *testing.T) {
	base := lateBase
	from, to := base, base.Add(time.Minute)
	answer := &corpusRequest{Outcomes: []corpusOutcome{{Answer: true}}}
	silence := &corpusRequest{Outcomes: []corpusOutcome{{SayNothing: true}}}
	// say logs speech 5 of conversation 1, in two parts, played and ended in
	// the span, and delivers each part as outcomes give it (0: never).
	say := func(outcomes ...voice.Outcome) *replayLog {
		log := &replayLog{}
		log.said(5, "part-1", "ABC-12 is in review.", base.Add(time.Second), 1)
		log.said(5, "part-2", " Jade ships it Friday.", base.Add(1200*time.Millisecond), 1)
		log.played(5, base.Add(1500*time.Millisecond))
		log.ended(5, false, base.Add(4*time.Second))
		for i, o := range outcomes {
			if o != 0 {
				log.delivered([]string{[]string{"part-1", "part-2"}[i]}, o, 0, 1)
			}
		}
		return log.snapshot()
	}
	for _, c := range []struct {
		name            string
		outcomes        []voice.Outcome
		heard, delivery string
		answers         bool
		facts           []string
	}{
		{"control: both parts confirmed", []voice.Outcome{voice.OutcomeConfirmed, voice.OutcomeConfirmed}, "ABC-12 is in review. Jade ships it Friday.", deliveryHeard, true, []string{"ABC-12", "Jade", "Friday"}},
		{"its first part confirmed, its second unknown", []voice.Outcome{voice.OutcomeConfirmed, voice.OutcomeUnknown}, "ABC-12 is in review.", deliveryPartly, true, []string{"ABC-12"}},
		{"both parts unknown", []voice.Outcome{voice.OutcomeUnknown, voice.OutcomeUnknown}, "", deliveryNotHeard, false, nil},
		{"both parts held", []voice.Outcome{voice.OutcomeHeld, voice.OutcomeHeld}, "", deliveryHeld, false, nil},
		{"never delivered", nil, "", deliveryNotHeard, false, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			log := say(c.outcomes...)
			if len(log.spoken) != 1 {
				t.Fatalf("the log kept %d speeches, want 1: %+v", len(log.spoken), log.spoken)
			}
			s := log.spoken[0]
			if s.Text != "ABC-12 is in review. Jade ships it Friday." || s.Heard != c.heard || s.delivery() != c.delivery {
				t.Fatalf("the speech's words are %q, heard %q, delivery %q; want all of them, heard %q, %s", s.Text, s.Heard, s.delivery(), c.heard, c.delivery)
			}
			run := &requestRun{from: from, to: to, spoken: log.spoken}
			got := codeCheck(answer, run)
			if got.Useful != c.answers || (c.answers && !strings.Contains(got.Why, "the room heard "+`"`+c.heard+`"`)) {
				t.Errorf("an answer is useful %v (%s); want %v, by the heard words %q alone", got.Useful, got.Why, c.answers, c.heard)
			}
			if quiet := codeCheck(silence, run); quiet.Useful {
				t.Errorf("silence is useful with a speech the speaker played: %s", quiet.Why)
			}
			var r requestReport
			r.describe(run, from, log, nil, nil, "")
			var facts []string
			for _, f := range r.SpokenFacts {
				facts = append(facts, f.Text)
			}
			if !slices.Equal(facts, c.facts) {
				t.Errorf("the spoken facts are %q; want %q, from the heard words only", facts, c.facts)
			}
			if len(r.Spoken) != 1 || r.Spoken[0].Heard != c.heard || r.Spoken[0].Delivery != c.delivery {
				t.Fatalf("the report's speech is %+v; want heard %q, delivery %s", r.Spoken, c.heard, c.delivery)
			}
			line := r.Spoken[0].line()
			if !strings.Contains(line, "words "+c.delivery) || (c.delivery == deliveryPartly) != strings.Contains(line, "the room heard only: "+c.heard) {
				t.Errorf("the judge reads the speech as %q; want its delivery, and the heard words when only part was heard", line)
			}
		})
	}
	t.Run("a part delivered as another speech's moves to it", func(t *testing.T) {
		log := &replayLog{}
		log.said(5, "part-1", "Checking.", base.Add(time.Second), 1)
		log.said(5, "part-2", " ABC-12 is in review.", base.Add(2*time.Second), 1)
		log.played(6, base.Add(3*time.Second))
		log.delivered([]string{"part-1"}, voice.OutcomeHeld, 5, 1)
		log.delivered([]string{"part-2"}, voice.OutcomeConfirmed, 6, 1)
		spoken := log.snapshot().spoken
		bySpeech := map[uint64]spokenText{}
		for _, s := range spoken {
			bySpeech[s.Speech] = s
		}
		held, moved := bySpeech[5], bySpeech[6]
		switch {
		case held.Text != "Checking." || held.Heard != "" || held.delivery() != deliveryHeld:
			t.Errorf("speech 5 is %+v; want its held part alone", held)
		case moved.Text != " ABC-12 is in review." || moved.Heard != moved.Text || moved.Conversation != 1 || !moved.At.Equal(base.Add(2*time.Second)):
			t.Errorf("speech 6 is %+v; want the part delivered as its own, heard, of conversation 1, at the part's time", moved)
		}
		run := &requestRun{from: from, to: to, spoken: spoken}
		if got := codeCheck(answer, run); !got.Useful || !strings.Contains(got.Why, "ABC-12 is in review.") {
			t.Errorf("an answer is %+v; want useful by the part speech 6 played", got)
		}
	})
	t.Run("a delivery reaches only its own conversation's part", func(t *testing.T) {
		log := &replayLog{}
		log.said(5, "reply-0", "The tap merged.", base.Add(time.Second), 1)
		log.said(7, "reply-0", "The build is green.", base.Add(2*time.Second), 2)
		log.delivered([]string{"reply-0"}, voice.OutcomeConfirmed, 0, 2)
		for _, s := range log.snapshot().spoken {
			if want := map[uint64]string{5: "", 7: "The build is green."}[s.Speech]; s.Heard != want {
				t.Errorf("speech %d is heard %q; want %q", s.Speech, s.Heard, want)
			}
		}
	})
}

// holdingConversation is a conversation that tells a plain hold from an
// act's (voice.AudioHoldMode), and keeps each hold it is given.
type holdingConversation struct {
	*replayTestConversation
	holds []string
}

func (c *holdingConversation) HoldAudio(held bool) {
	c.holds = append(c.holds, map[bool]string{true: "plain hold", false: "release"}[held])
}

func (c *holdingConversation) HoldAudioMode(held, discard bool) {
	switch {
	case held && discard:
		c.holds = append(c.holds, "act hold")
	default:
		c.HoldAudio(held)
	}
}

// TestTheReplayPassesTheLoopsActHoldToTheVoice fails if the conversation a
// replay passes to the loop hides the voice's act hold (voice.AudioHoldMode):
// the loop would then hold an act's read-back window as a plain hold, and
// the voice would keep the words it cut there as a held result, to be said
// on "go ahead", where the unit marks them unknown. Its control, a voice
// that tells no act hold apart, gets a plain hold, as the loop gives one.
func TestTheReplayPassesTheLoopsActHoldToTheVoice(t *testing.T) {
	inner := &holdingConversation{replayTestConversation: &replayTestConversation{events: make(chan voice.TalkEvent)}}
	var logged voice.Conversation = &loggedConversation{Conversation: inner, log: &replayLog{}, n: 1}
	mode, ok := logged.(voice.AudioHoldMode)
	if !ok {
		t.Fatal("the replay's conversation tells the loop no act hold apart from a plain one")
	}
	mode.HoldAudioMode(true, true)
	mode.HoldAudioMode(false, false)
	mode.HoldAudioMode(true, false)
	if want := []string{"act hold", "release", "plain hold"}; !slices.Equal(inner.holds, want) {
		t.Errorf("the voice got %q; want %q", inner.holds, want)
	}
	plain := &recordingHolds{replayTestConversation: &replayTestConversation{events: make(chan voice.TalkEvent)}}
	var control voice.Conversation = &loggedConversation{Conversation: plain, log: &replayLog{}, n: 1}
	if mode, ok := control.(voice.AudioHoldMode); ok {
		mode.HoldAudioMode(true, true)
	}
	if want := []bool{true}; !slices.Equal(plain.holds, want) {
		t.Errorf("the control, a voice with no act hold, got %v; want a plain hold", plain.holds)
	}
}

// recordingHolds is a conversation with no act hold of its own: it keeps
// each plain hold it is given.
type recordingHolds struct {
	*replayTestConversation
	holds []bool
}

func (c *recordingHolds) HoldAudio(held bool) { c.holds = append(c.holds, held) }
