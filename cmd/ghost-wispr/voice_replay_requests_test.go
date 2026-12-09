package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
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
			{At: base.Add(3 * time.Second), Recording: "S1", Speech: 1, Text: "ABC-12 is in review in PR 80; Maria will ship it on Friday.", Played: base.Add(3100 * time.Millisecond), Ended: true},
			{At: base.Add(12 * time.Second), Recording: "S1", Speech: 2, Text: "The build is green.", Played: base.Add(31 * time.Second), Ended: true},
			{At: base.Add(13 * time.Second), Recording: "S1", Speech: 3, Text: "The tap is merged."},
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
