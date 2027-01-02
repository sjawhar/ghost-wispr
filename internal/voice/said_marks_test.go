package voice

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// voiceWord is one fragment the voice says in a test: its key, words and
// speech, and the outcome the voice decides for it, none for words left
// undecided.
type voiceWord struct {
	key     string
	text    string
	speech  uint64
	outcome Outcome
}

// say sends words, a millisecond apart, each speech started before its first
// fragment, then the decisions of those decided.
func (m *midSpeech) say(words ...voiceWord) {
	m.t.Helper()
	for _, w := range words {
		if !m.started[w.speech] {
			m.c.send(TalkEvent{Kind: SpeechStarted, Speech: w.speech})
			if m.started == nil {
				m.started = make(map[uint64]bool)
			}
			m.started[w.speech] = true
		}
		m.said(w.speech, w.key, w.text)
		m.r.clock.Advance(time.Millisecond)
	}
	for _, w := range words {
		if w.outcome != 0 {
			m.decided(w.speech, w.outcome, w.key)
		}
	}
}

// TestTheEndCountsAMessageSaidOnlyByTheVoicesWordsAfterIt fails if the loop
// takes the wrong words as a held message's saying: it counts the voice's
// words that came after the message, heard or not confirmed, and not held
// ones, which never played; and it joins the fragments of one speech with
// nothing between them, as a fragment can end or begin inside a word, but
// not across a held fragment or into another speech. Each case ends its
// meeting each way a meeting ends, inside the case's one subtest: c-unheard
// counts this test's subtests.
func TestTheEndCountsAMessageSaidOnlyByTheVoicesWordsAfterIt(t *testing.T) {
	const speech = 903
	for _, c := range []struct {
		name           string
		before, atOnce []voiceWord // said before the message came, and at that instant
		after          []voiceWord // said after it came
		owed           int
	}{
		{name: "words the room heard", after: []voiceWord{{"a", "The bridge is ready.", speech, OutcomeConfirmed}}},
		{name: "one speech in two fragments that split a word", after: []voiceWord{
			{"a", " The bri", speech, OutcomeUnknown}, {"b", "dge is ready.", speech, 0},
		}},
		{name: "the same fragments, a held fragment between them", after: []voiceWord{
			{"a", " The bri", speech, OutcomeUnknown}, {"b", " Hold on.", speech, OutcomeHeld}, {"c", "dge is ready.", speech, 0},
		}, owed: 1},
		{name: "the same fragments in two speeches", after: []voiceWord{
			{"a", " The bri", speech, OutcomeUnknown}, {"b", "dge is ready.", speech + 1, 0},
		}, owed: 1},
		{name: "words the voice said before the message came", before: []voiceWord{{"a", "The bridge is ready.", speech, OutcomeUnknown}}, owed: 1},
		{name: "words the voice said as the message came", atOnce: []voiceWord{{"a", "The bridge is ready.", speech, OutcomeUnknown}}, owed: 1},
		{name: "words held, which never played", after: []voiceWord{{"a", "The bridge is ready.", speech, OutcomeHeld}}, owed: 1},
		{name: "other words", after: []voiceWord{{"a", "The review moved to Friday.", speech, OutcomeUnknown}}, owed: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			runParallel(t)
			for _, how := range midSpeechEnds {
				m := newMidSpeech(t)
				m.say(c.before...)
				m.r.clock.Advance(time.Second)
				m.deliver("evt-1", "agent-1", "The bridge is ready.")
				m.say(c.atOnce...)
				m.r.clock.Advance(time.Second)
				m.say(c.after...)
				owed, record := m.end(how)
				t.Logf("%s: the store owes notices to %q; the record holds %q", how, owed, record)
				if len(owed) != c.owed {
					t.Errorf("%s: the store owes %d notices, want %d", how, len(owed), c.owed)
				}
			}
		})
	}
}

// openExchange ends the exchange under way, as its quiet does, and opens the
// next with a new wake on the same conversation.
func (m *midSpeech) openExchange(n int) {
	m.t.Helper()
	m.c.barrier(m.t)
	m.r.quietPastWork()
	eventually(m.t, "the exchange under way ended", func() bool { return !m.r.exchangeOpen() })
	m.r.l.OnTranscript(m.r.result(fmt.Sprintf("Wispr, question number %d", n), true))
	eventually(m.t, "the next exchange opened", m.r.exchangeOpen)
}

// TestTheEndCountsAMessageSaidOnlyByTheWordsOfOneExchange fails if the loop
// counts a held message said by the words of separate answers: exchanges that
// each hold too few of its content words, together more than half. Such a
// message owes its notice. The controls are each answer alone, which owes
// the notice, and the same answers as speeches of one exchange, or one other
// exchange that says the message, which owe none.
func TestTheEndCountsAMessageSaidOnlyByTheWordsOfOneExchange(t *testing.T) {
	const bridge, ticket = "The bridge is ready.", "Ticket 12 is closed."
	type answer struct {
		exchange int // 1 is the exchange the message came in
		text     string
	}
	for _, c := range []struct {
		name    string
		message string
		answers []answer
		owed    int
	}{
		{"control: the first answer alone", bridge, []answer{{1, "The bridge to the office."}}, 1},
		{"control: the second answer alone", bridge, []answer{{2, "The room is ready."}}, 1},
		{"two answers, in two exchanges", bridge, []answer{{1, "The bridge to the office."}, {2, "The room is ready."}}, 1},
		{"a number and a word, over three answers in three exchanges", ticket, []answer{
			{1, "One more thing about the budget."}, {2, "Two people asked about the launch."}, {3, "The office is closed on Friday."},
		}, 1},
		{"control: two answers, as two speeches of one exchange", bridge, []answer{{1, "The bridge to the office."}, {1, "The room is ready."}}, 0},
		{"control: three answers, as three speeches of one exchange", ticket, []answer{
			{1, "One more thing about the budget."}, {1, "Two people asked about the launch."}, {1, "The office is closed on Friday."},
		}, 0},
		{"control: an answer of another exchange says the message", bridge, []answer{
			{1, "The bridge on Main Street is closed today."}, {2, "Agent one says the bridge is ready."},
		}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			runParallel(t)
			m := newMidSpeech(t)
			m.deliver("evt-1", "agent-1", c.message)
			m.r.clock.Advance(time.Second)
			exchange := 1
			for i, a := range c.answers {
				for exchange < a.exchange {
					exchange++
					m.openExchange(exchange)
				}
				speech := uint64(910 + i)
				m.say(voiceWord{fmt.Sprintf("answer-%d", i), a.text, speech, OutcomeUnknown})
				m.c.send(TalkEvent{Kind: SpeechEnded, Speech: speech})
			}
			owed, record := m.end("end with the gate open")
			t.Logf("the store owes notices to %q; the record holds %q", owed, record)
			if len(owed) != c.owed {
				t.Errorf("the store owes %d notices, want %d", len(owed), c.owed)
			}
		})
	}
}

// TestATimeTheEndCannotReadGivesNoFalseNotice fails if the loop tells an
// agent that nobody heard its held message when the voice said it, but the
// message's stored time cannot be read: such a message is compared with every
// word the voice said in each exchange of the meeting, with no time bound,
// and the loop logs it. Words held, which never played, still do not count.
// The controls are a message never said, and one said only by held words,
// which each owe one notice.
func TestATimeTheEndCannotReadGivesNoFalseNotice(t *testing.T) {
	const speech = 904
	for _, c := range []struct {
		name          string
		before, after []voiceWord
		owed          int
		logs          bool // words that count were said, so the loop compared the message with them
	}{
		{"control: never said", nil, []voiceWord{{"a", "The review moved to Friday.", speech, OutcomeUnknown}}, 1, true},
		{"said after it came", nil, []voiceWord{{"a", "The bridge is ready.", speech, 0}}, 0, true},
		{"said by words before its stored time", []voiceWord{{"a", "The bridge is ready.", speech, OutcomeUnknown}}, nil, 0, true},
		{"control: said only by held words", nil, []voiceWord{{"a", "The bridge is ready.", speech, OutcomeHeld}}, 1, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			runParallel(t)
			m := newMidSpeech(t)
			m.say(c.before...)
			m.r.clock.Advance(time.Second)
			m.deliver("evt-1", "agent-1", "The bridge is ready.")
			item, _, err := m.store.VoiceReplyByEvent("evt-1")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := m.store.DB().Exec(`UPDATE voice_record SET at = 'not a time' WHERE id = ?`, item.ID); err != nil {
				t.Fatal(err)
			}
			m.r.clock.Advance(time.Second)
			m.say(c.after...)
			m.c.barrier(t)
			// The record cannot be read whole with this row (VoiceItems), so
			// the end is the hook and the clearing write alone.
			m.r.l.BeforeSessionEnd("sess-1")
			if err := m.store.EndSession("sess-1", loopBase.Add(time.Hour), "", ""); err != nil {
				t.Fatal(err)
			}
			owed := owedNotices(t, m.store)
			if len(owed) != c.owed {
				t.Errorf("the store owes notices %+v, want %d", owed, c.owed)
			}
			logged := slices.ContainsFunc(m.r.logsNow(), func(line string) bool { return strings.Contains(line, "cannot be read") })
			if logged != c.logs {
				t.Errorf("the loop logged a line for the message whose time cannot be read: %v, want %v: %q", logged, c.logs, m.r.logsNow())
			}
		})
	}
}
