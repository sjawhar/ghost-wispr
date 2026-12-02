package main

import (
	"math"
	"testing"

	api "github.com/deepgram/deepgram-go-sdk/v3/pkg/api/listen/v1/websocket/interfaces"
)

// TestMeasureWakeTranscriptCountsFalseWakesAndMisses fails if the transcript
// measurement counts a wake in the middle of a sentence while the position
// rule is on, misses a marked call, or lets the position-off control report no
// false wake.
func TestMeasureWakeTranscriptCountsFalseWakesAndMisses(t *testing.T) {
	stream := &measurementResults{}
	for _, event := range []api.MessageResponse{
		{Start: 0, Duration: 1, Channel: api.Channel{Alternatives: []api.Alternative{{Transcript: "We should whisper it after the meeting.", Words: []api.Word{{Word: "We", Start: 0, End: .1}, {Word: "whisper", Start: .2, End: .4}}}}}},
		{Start: 0, Duration: 1, Channel: api.Channel{Alternatives: []api.Alternative{{Transcript: "We should whisper it after the meeting.", Words: []api.Word{{Word: "We", Start: 0, End: .1}, {Word: "whisper", Start: .2, End: .4}}}}}},
		{Start: 2, Duration: 1, Channel: api.Channel{Alternatives: []api.Alternative{{Transcript: "Wispr, what is the status?", Words: []api.Word{{Word: "Wispr", Start: 2, End: 2.2}}}}}},
	} {
		if err := stream.Message(&event); err != nil {
			t.Fatal(err)
		}
	}
	results := stream.Text
	calls := []expectedCall{{From: 2, To: 3}, {From: 4, To: 5}}

	withPosition := scoreTranscriptWake(results, calls, true)
	if withPosition.FalseWakes != 0 || withPosition.MissedCalls != 1 {
		t.Fatalf("position-on score false_wakes=%d missed_calls=%d; want 0 and 1", withPosition.FalseWakes, withPosition.MissedCalls)
	}
	withoutPosition := scoreTranscriptWake(results, calls, false)
	if withoutPosition.FalseWakes != 1 {
		t.Fatalf("position-off false_wakes=%d; want 1 so the control proves the counter sees a false wake", withoutPosition.FalseWakes)
	}
}

func TestMeasureWakeUsesTheWakeWordsTime(t *testing.T) {
	results := []timedText{{
		From: 0, To: 12, Text: "Wispr, then a different staged call",
		Words: []timedWord{{From: 0, To: .4, Text: "Wispr"}, {From: 10, To: 11, Text: "call"}},
	}}
	score := scoreTranscriptWake(results, []expectedCall{{From: 10, To: 11}}, true)
	if score.FalseWakes != 1 || score.MissedCalls != 1 {
		t.Fatalf("false_wakes=%d missed_calls=%d; want 1 and 1", score.FalseWakes, score.MissedCalls)
	}
}

func TestMeasurementResultsUseFinalSpeakerLabels(t *testing.T) {
	speaker9, speaker0 := 9, 0
	results := &measurementResults{}
	for _, message := range []api.MessageResponse{
		{Channel: api.Channel{Alternatives: []api.Alternative{{Transcript: "Wispr", Words: []api.Word{{Word: "Wispr", Speaker: &speaker9}}}}}},
		{IsFinal: true, Channel: api.Channel{Alternatives: []api.Alternative{{Transcript: "Wispr", Words: []api.Word{{Word: "Wispr", Speaker: &speaker0}}}}}},
	} {
		if err := results.Message(&message); err != nil {
			t.Fatal(err)
		}
	}
	if len(results.Speakers) != 1 || results.Speakers[0].Label != "speaker-0" {
		t.Fatalf("speakers=%+v; want only final speaker-0", results.Speakers)
	}
}

func TestMeasureLabelsDetectsReconnectLabelChangeAndOverlap(t *testing.T) {
	reference := []labelSpan{
		{Speaker: "A", From: 0, To: 1, Control: true},
		{Speaker: "A", From: 2, To: 6},
		{Speaker: "B", From: 6, To: 7},
		{Speaker: "C", From: 7, To: 8},
		{Speaker: "D", From: 8, To: 10},
	}
	found := []speakerSpan{
		{Label: "x", From: 0, To: 5}, {Label: "z", From: 5, To: 6},
		{Label: "b", From: 6, To: 7}, {Label: "c", From: 7, To: 8}, {Label: "d", From: 8, To: 10},
	}
	if got := scoreLabels(reference, found, 5); got.Stable || got.Verdict != "FAIL" {
		t.Fatalf("reconnect label change = %+v; want unstable FAIL", got)
	}

	overlapReference := []labelSpan{
		{Speaker: "A", From: 0, To: 1, Control: true},
		{Speaker: "B", From: 1, To: 2}, {Speaker: "C", From: 1, To: 2},
		{Speaker: "D", From: 2, To: 4},
	}
	overlapFound := []speakerSpan{{Label: "a", From: 0, To: 1}, {Label: "b", From: 1, To: 2}, {Label: "d", From: 1, To: 4}}
	if got := scoreLabels(overlapReference, overlapFound, 0); math.Abs(got.Confusion-.2) > .0001 {
		t.Fatalf("overlap confusion %.3f; want .2", got.Confusion)
	}
}

func TestMeasureWakePositionOffUsesTheProductionSpellings(t *testing.T) {
	result := timedText{Text: "Whispr, status?", Words: []timedWord{{From: 0, To: .3, Text: "Whispr,"}}}
	if got := scoreTranscriptWake([]timedText{result}, nil, false); got.FalseWakes != 1 {
		t.Fatalf("position-off false_wakes=%d; want 1 for an accepted production spelling", got.FalseWakes)
	}
}

func TestMeasureLabelsCountsUnequalSpeakers(t *testing.T) {
	reference := []labelSpan{{Speaker: "A", From: 0, To: 1, Control: true}, {Speaker: "B", From: 0, To: 1}}
	found := []speakerSpan{{Label: "a", From: 0, To: 1}}
	got := scoreLabels(reference, found, 0)
	if math.Abs(got.Missed-.5) > .0001 || got.Confusion != 0 {
		t.Fatalf("missed=%g confusion=%g; want .5 and 0", got.Missed, got.Confusion)
	}
}

// TestMeasureTranscriptRequiresCalls fails if an empty call file can produce a
// wake-accuracy verdict with no staged calls to measure.
func TestMeasureTranscriptRequiresCalls(t *testing.T) {
	if _, err := validateCalls(nil); err == nil {
		t.Fatal("an empty calls file was accepted")
	}
}

// TestMeasureLabelsScoresAgainstHandLabels fails if the label measurement
// passes 20% speaker confusion, accepts a speaker whose label changes after a
// pause and reconnect, or rejects stable labels with 10% confusion.
func TestMeasureLabelsScoresAgainstHandLabels(t *testing.T) {
	stableReference := []labelSpan{
		{Speaker: "A", From: 0, To: 3, Control: true},
		{Speaker: "A", From: 4, To: 5},
		{Speaker: "B", From: 5, To: 11},
	}
	for _, tc := range []struct {
		name          string
		found         []speakerSpan
		want          string
		wantConfusion float64
	}{
		{
			name:          "20 percent confusion fails",
			found:         []speakerSpan{{Label: "x", From: 0, To: 5}, {Label: "y", From: 5, To: 9}, {Label: "x", From: 9, To: 11}},
			want:          "FAIL",
			wantConfusion: .20,
		},
		{
			name:          "stable labels with 10 percent confusion pass",
			found:         []speakerSpan{{Label: "x", From: 0, To: 5}, {Label: "y", From: 5, To: 10}, {Label: "x", From: 10, To: 11}},
			want:          "PASS",
			wantConfusion: .10,
		},
		{
			name:          "a changed label across the reconnect fails",
			found:         []speakerSpan{{Label: "x", From: 0, To: 3}, {Label: "z", From: 4, To: 5}, {Label: "y", From: 5, To: 11}},
			want:          "FAIL",
			wantConfusion: .10,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := scoreLabels(stableReference, tc.found, 0)
			if got.Verdict != tc.want {
				t.Fatalf("verdict %s (confusion %.1f%% stable=%t); want %s", got.Verdict, 100*got.Confusion, got.Stable, tc.want)
			}
			if math.Abs(got.Confusion-tc.wantConfusion) > .0001 {
				t.Fatalf("confusion %.3f; want %.3f", got.Confusion, tc.wantConfusion)
			}
		})
	}
}
