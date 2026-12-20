package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sjawhar/ghost-wispr/internal/voice"
)

// TestEachRequestReportsItsCallsHeldAnswersAndSpokenFacts fails if a
// request's report leaves out a function call of its meeting in its span,
// or holds another meeting's; if its first audio is not its first speech's
// start; if it does not list an answer whose words came in exchange 1 and
// whose audio played only in exchange 2, with its wait, and one never
// played; if it lists as held an answer that played in its own exchange; or
// if its spoken-fact column does not hold exactly the facts nothing the
// voice was given held: here "Friday", while ABC-12 and 80 are in a
// function's result and Maria in the transcript.
func TestEachRequestReportsItsCallsHeldAnswersAndSpokenFacts(t *testing.T) {
	base := lateBase
	log := &replayLog{
		exchanges: []exchangeEntry{{Recording: "S1", N: 1, At: base}, {Recording: "S1", N: 2, At: base.Add(30 * time.Second)}},
		calls: []functionCall{
			{At: base.Add(2 * time.Second), Recording: "S1", Exchange: 1, Name: "read", Args: `{"ref":"ABC-12"}`, Status: "ok", Output: `{"key":"ABC-12","status":"in review","pull_request":80}`, Took: 300 * time.Millisecond},
			{At: base.Add(2 * time.Second), Recording: "S2", Exchange: 1, Name: "wispr_state", Status: "ok", Output: `{"capture":"recording"}`},
		},
		segments: []heardSegment{{At: base.Add(time.Second), Session: "S1", Speaker: 1, Text: "Wispr, when does ABC-12 ship? Maria asked."}},
		spoken: []spokenText{
			heardSpeech(&spokenText{At: base.Add(3 * time.Second), Recording: "S1", Speech: 1, Text: "ABC-12 is in review in PR 80; Maria will ship it on Friday.", Played: base.Add(3100 * time.Millisecond), Ended: true}),
			heardSpeech(&spokenText{At: base.Add(12 * time.Second), Recording: "S1", Speech: 2, Text: "The build is green.", Played: base.Add(31 * time.Second), Ended: true}),
			delivered(&spokenText{At: base.Add(13 * time.Second), Recording: "S1", Speech: 3, Text: "The tap is merged."}, voice.OutcomeHeld),
		},
	}
	run := &requestRun{from: base, to: base.Add(40 * time.Second), spoken: ofRecording(log.spoken, "S1", func(s *spokenText) string { return s.Recording })}
	var r requestReport
	r.describe(run, base.Add(time.Second), log, nil, nil, "S1")

	if len(r.Calls) != 1 || r.Calls[0] != (callReport{AfterTo: 1, Exchange: 1, Name: "read", Args: `{"ref":"ABC-12"}`, Status: "ok", Output: log.calls[0].Output, TookMS: 300}) {
		t.Errorf("the request's calls are %+v; want the read of ABC-12 in exchange 1 alone", r.Calls)
	}
	if r.FirstAudio == nil || *r.FirstAudio != 2.1 {
		t.Errorf("the first audio is %v; want 2.1 s after the request's to", r.FirstAudio)
	}
	var held []string
	for _, h := range r.Held {
		wait := "never"
		if h.WaitS != nil {
			wait = fmt.Sprint(*h.WaitS)
		}
		held = append(held, fmt.Sprintf("%s said in %d, played in %d after %s (%s)", h.Text, h.SaidIn, h.PlayedIn, wait, h.State))
	}
	if want := []string{"The build is green. said in 1, played in 2 after 19 (played)", "The tap is merged. said in 1, played in 0 after never (never played)"}; !slices.Equal(held, want) {
		t.Errorf("the answers held past their exchange are %q; want %q", held, want)
	}
	if want := []spokenFact{{AfterTo: 2.1, Kind: "name", Text: "Friday"}}; !slices.Equal(r.SpokenFacts, want) {
		t.Errorf("the spoken facts are %+v; want %+v", r.SpokenFacts, want)
	}

	var text strings.Builder
	r.print(&text)
	for _, want := range []string{
		"function calls:\n    +1.00 s exchange 1 read {\"ref\":\"ABC-12\"}: ok (300 ms)",
		"first audio: +2.10 s",
		"said in exchange 1, played in exchange 2, 19.00 s after its words: \"The build is green.\"",
		"said in exchange 1, never played: \"The tap is merged.\"",
		"+2.10 s name \"Friday\"",
	} {
		if !strings.Contains(text.String(), want) {
			t.Errorf("the text report does not hold %q:\n%s", want, text.String())
		}
	}
}

// TestASentenceInitialNameIsMeasured fails if the spoken-fact column drops
// a name because it begins a sentence, as "Maria" in "Maria owns the tap.",
// or reports as a name a word any sentence can begin with ("The", "Sure",
// "It's"). Its control, the same name inside a sentence, is measured too,
// and a name the evidence holds is not reported.
func TestASentenceInitialNameIsMeasured(t *testing.T) {
	for _, c := range []struct {
		text, evidence string
		want           []string
	}{
		{"Maria owns the tap.", "", []string{"name Maria"}},
		{"Sure. Maria merged it. It's in review; it ships Friday.", "", []string{"name Maria", "name Friday"}},
		{"The build is green. Yes, Kowalski says so!", "", []string{"name Kowalski"}},
		{"control: The owner is Maria.", "", []string{"name Maria"}},
		{"Maria owns the tap.", "Maria filed it.", nil},
	} {
		var got []string
		for _, f := range spokenFacts(strings.TrimPrefix(c.text, "control: "), c.evidence) {
			got = append(got, f.Kind+" "+f.Text)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("the facts of %q with evidence %q are %q; want %q", c.text, c.evidence, got, c.want)
		}
	}
}

// TestTheSpokenFactsReadOnlyTheirMeetingsEvidence fails if what another
// recorder session's voice was given, its transcript, its function results
// or its replies, counts as evidence for a speech of this meeting: that
// meeting's conversation ended with it, so a fact this meeting's voice
// repeats from it came from nowhere this voice was given. Its controls: the
// same evidence in this meeting, and a function result of this meeting that
// reads the earlier one (past_meetings), hold the facts.
func TestTheSpokenFactsReadOnlyTheirMeetingsEvidence(t *testing.T) {
	base := lateBase
	speech := heardSpeech(&spokenText{At: base.Add(10 * time.Second), Played: base.Add(11 * time.Second), Recording: "S2", Speech: 1, Text: "The owner is Maria; ABC-12 ships Friday in PR 80.", Ended: true})
	facts := "Maria owns ABC-12; PR 80 ships Friday."
	for _, c := range []struct {
		name string
		log  *replayLog
		want int
	}{
		{"the other meeting's transcript", &replayLog{segments: []heardSegment{{At: base, Session: "S1", Text: facts}}}, 4},
		{"the other meeting's function result", &replayLog{calls: []functionCall{{At: base, Recording: "S1", Name: "dispatch_read", Status: "ok", Output: facts}}}, 4},
		{"a reply to the other meeting", &replayLog{replies: []replyEntry{{Reply: corpusReply{Session: "S1", From: "agent-7", Text: facts}, At: base, Delivered: true, Held: true}}}, 4},
		{"control: this meeting's transcript", &replayLog{segments: []heardSegment{{At: base, Session: "S2", Text: facts}}}, 0},
		{"control: this meeting's read of the earlier one", &replayLog{calls: []functionCall{{At: base, Recording: "S2", Name: "past_meetings", Status: "ok", Output: facts}}}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.log.spoken = []spokenText{speech}
			run := &requestRun{from: base, to: base.Add(time.Minute), spoken: c.log.spoken}
			var r requestReport
			r.describe(run, base, c.log, nil, nil, "S2")
			if len(r.SpokenFacts) != c.want {
				t.Errorf("the spoken facts are %+v; want %d", r.SpokenFacts, c.want)
			}
		})
	}
}
