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
		{Start: 0, Duration: 1, Channel: api.Channel{Alternatives: []api.Alternative{{Transcript: "We should whisper it after the meeting."}}}},
		{Start: 0, Duration: 1, Channel: api.Channel{Alternatives: []api.Alternative{{Transcript: "We should whisper it after the meeting."}}}},
		{Start: 2, Duration: 1, Channel: api.Channel{Alternatives: []api.Alternative{{Transcript: "Wispr, what is the status?"}}}},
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
			got := scoreLabels(stableReference, tc.found)
			if got.Verdict != tc.want {
				t.Fatalf("verdict %s (confusion %.1f%% stable=%t); want %s", got.Verdict, 100*got.Confusion, got.Stable, tc.want)
			}
			if math.Abs(got.Confusion-tc.wantConfusion) > .0001 {
				t.Fatalf("confusion %.3f; want %.3f", got.Confusion, tc.wantConfusion)
			}
		})
	}
}
