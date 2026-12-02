package main

import (
	"slices"
	"sort"
	"strings"

	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// timedText is one transcript result in seconds from the start of a measured
// audio stream. Both interim and final results are measured because either can
// open the exchange in the recorder.
type timedText struct {
	From  float64
	To    float64
	Text  string
	Words []timedWord
}

type timedWord struct {
	From float64
	To   float64
	Text string
}

// expectedCall is a hand-marked call to Wispr in a measurement audio stream.
type expectedCall struct {
	From float64 `json:"from"`
	To   float64 `json:"to"`
}

type wakeScore struct {
	FalseWakes  int
	MissedCalls int
}

func scoreTranscriptWake(results []timedText, calls []expectedCall, position bool) wakeScore {
	detector := transcript.New([]string{"Wispr", "Ghost Wispr"})
	heard := make([]bool, len(calls))
	falseWakeUntil := -1.0
	var score wakeScore
	for _, result := range results {
		wakeFrom, wakeTo, found := wakeInterval(detector, result, position)
		if !found {
			continue
		}
		matched := -1
		for i, call := range calls {
			if wakeTo > call.From && wakeFrom < call.To {
				matched = i
				break
			}
		}
		if matched < 0 {
			if wakeFrom < falseWakeUntil {
				continue
			}
			score.FalseWakes++
			falseWakeUntil = wakeTo
			continue
		}
		heard[matched] = true
	}
	for _, wasHeard := range heard {
		if !wasHeard {
			score.MissedCalls++
		}
	}
	return score
}

func wakeInterval(detector *transcript.Detector, result timedText, position bool) (float64, float64, bool) {
	if strings.TrimSpace(result.Text) == "" || len(result.Words) == 0 || !detectWake(detector, result.Text, position) {
		return 0, 0, false
	}
	for _, word := range result.Words {
		if isWakeSpelling(word.Text) {
			return word.From, word.To, true
		}
	}
	return 0, 0, false
}

func detectWake(detector *transcript.Detector, text string, position bool) bool {
	if position {
		_, found := detector.Find(text)
		return found
	}
	for _, word := range strings.Fields(text) {
		if isWakeSpelling(word) {
			return true
		}
	}
	return false
}

func isWakeSpelling(word string) bool {
	switch strings.ToLower(strings.Trim(word, ".,!?;:\\\"'()[]{}")) {
	case "wispr", "whisper", "wisper", "whispr", "wispa", "whispa", "lispr":
		return true
	}
	return false
}

// labelSpan is a hand-labelled stretch of one known speaker. A repeated
// speaker after silence is intentionally a separate span so stability can be
// checked across the pause.
type labelSpan struct {
	Speaker string  `json:"speaker"`
	From    float64 `json:"from"`
	To      float64 `json:"to"`
	Control bool    `json:"control"`
}

// speakerSpan is one Deepgram speaker label over a word or a joined run of
// adjacent words.
type speakerSpan struct {
	Label string
	From  float64
	To    float64
}

type labelScore struct {
	Missed     float64
	FalseAlarm float64
	Confusion  float64
	Stable     bool
	Control    bool
	Verdict    string
}

// scoreLabels calculates DER's missed-speech, false-alarm and speaker-
// confusion parts as fractions of hand-labelled speech time. It maps each
// Deepgram label to one hand speaker to minimise confusion, then requires a
// hand speaker to keep that label across each gap in their turns.
func scoreLabels(reference []labelSpan, found []speakerSpan, reconnectAt float64) labelScore {
	boundaries := make([]float64, 0, 2*(len(reference)+len(found))+1)
	for _, span := range reference {
		if span.To > span.From {
			boundaries = append(boundaries, span.From, span.To)
		}
	}
	for _, span := range found {
		if span.To > span.From {
			boundaries = append(boundaries, span.From, span.To)
		}
	}
	if reconnectAt > 0 {
		boundaries = append(boundaries, reconnectAt)
	}
	sort.Float64s(boundaries)
	boundaries = slices.Compact(boundaries)

	labels, speakers := uniqueLabels(found), uniqueSpeakers(reference)
	overlaps := make(map[string]map[string]float64, len(labels))
	for _, label := range labels {
		overlaps[label] = make(map[string]float64, len(speakers))
	}
	for i := 1; i < len(boundaries); i++ {
		from, to := boundaries[i-1], boundaries[i]
		for _, ref := range activeReference(reference, from, to) {
			for _, label := range activeLabels(found, from, to) {
				overlaps[label][ref.Speaker] += to - from
			}
		}
	}
	mapping := bestLabelMapping(labels, speakers, overlaps)

	var total float64
	score := labelScore{Stable: stableLabels(reference, found, reconnectAt), Control: trustedControl(reference, found)}
	for i := 1; i < len(boundaries); i++ {
		from, to := boundaries[i-1], boundaries[i]
		duration := to - from
		if duration <= 0 {
			continue
		}
		refs := activeReference(reference, from, to)
		predictions := activeLabels(found, from, to)
		if len(refs) == 0 {
			score.FalseAlarm += float64(len(predictions)) * duration
			continue
		}
		total += float64(len(refs)) * duration
		correct := 0
		for _, label := range predictions {
			if slices.ContainsFunc(refs, func(ref labelSpan) bool { return mapping[label] == ref.Speaker }) {
				correct++
			}
		}
		missing := max(0, len(refs)-len(predictions))
		extra := max(0, len(predictions)-len(refs))
		score.Missed += float64(missing) * duration
		score.FalseAlarm += float64(extra) * duration
		score.Confusion += float64(min(len(refs), len(predictions))-correct) * duration
	}
	if total > 0 {
		score.Missed /= total
		score.FalseAlarm /= total
		score.Confusion /= total
	}
	score.Verdict = "PASS"
	if total == 0 || score.Confusion > .15 || !score.Stable || !score.Control {
		score.Verdict = "FAIL"
	}
	return score
}

func activeReference(spans []labelSpan, from, to float64) []labelSpan {
	out := make([]labelSpan, 0, len(spans))
	for _, span := range spans {
		if span.From <= from && span.To >= to {
			out = append(out, span)
		}
	}
	return out
}

func activeLabels(spans []speakerSpan, from, to float64) []string {
	seen := make(map[string]bool, len(spans))
	var out []string
	for _, span := range spans {
		if span.From <= from && span.To >= to && !seen[span.Label] {
			seen[span.Label] = true
			out = append(out, span.Label)
		}
	}
	return out
}

func uniqueLabels(spans []speakerSpan) []string {
	seen := make(map[string]bool, len(spans))
	var labels []string
	for _, span := range spans {
		if span.Label != "" && !seen[span.Label] {
			seen[span.Label] = true
			labels = append(labels, span.Label)
		}
	}
	sort.Strings(labels)
	return labels
}

func uniqueSpeakers(spans []labelSpan) []string {
	seen := make(map[string]bool, len(spans))
	var speakers []string
	for _, span := range spans {
		if span.Speaker != "" && !seen[span.Speaker] {
			seen[span.Speaker] = true
			speakers = append(speakers, span.Speaker)
		}
	}
	sort.Strings(speakers)
	return speakers
}

func bestLabelMapping(labels, speakers []string, overlaps map[string]map[string]float64) map[string]string {
	bestWeight := -1.0
	best := make(map[string]string, len(labels))
	var visit func(int, float64, map[string]bool, map[string]string)
	visit = func(at int, weight float64, used map[string]bool, current map[string]string) {
		if at == len(labels) {
			if weight > bestWeight {
				bestWeight = weight
				best = mapsClone(current)
			}
			return
		}
		visit(at+1, weight, used, current)
		label := labels[at]
		for _, speaker := range speakers {
			if used[speaker] {
				continue
			}
			used[speaker], current[label] = true, speaker
			visit(at+1, weight+overlaps[label][speaker], used, current)
			delete(current, label)
			delete(used, speaker)
		}
	}
	visit(0, 0, make(map[string]bool, len(speakers)), make(map[string]string, len(labels)))
	return best
}

func mapsClone(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func stableLabels(reference []labelSpan, found []speakerSpan, reconnectAt float64) bool {
	bySpeaker := make(map[string][]labelSpan)
	for _, span := range reference {
		parts := []labelSpan{span}
		if reconnectAt > span.From && reconnectAt < span.To {
			parts = []labelSpan{
				{Speaker: span.Speaker, From: span.From, To: reconnectAt, Control: span.Control},
				{Speaker: span.Speaker, From: reconnectAt, To: span.To, Control: span.Control},
			}
		}
		bySpeaker[span.Speaker] = append(bySpeaker[span.Speaker], parts...)
	}
	for _, spans := range bySpeaker {
		if reconnectAt > 0 {
			before, after := false, false
			for _, span := range spans {
				before = before || span.From < reconnectAt
				after = after || span.To > reconnectAt
			}
			if !before || !after {
				return false
			}
		}
		label := ""
		for _, span := range spans {
			candidate, ok := dominantLabel(span, found)
			if !ok {
				return false
			}
			if label == "" {
				label = candidate
			} else if candidate != label {
				return false
			}
		}
	}
	return true
}

// trustedControl verifies every hand-labelled stretch marked control. A label
// change in that stretch makes the vendor's score untrusted even when it is
// too short to breach the aggregate confusion threshold.
func trustedControl(reference []labelSpan, found []speakerSpan) bool {
	seen := false
	for _, span := range reference {
		if !span.Control {
			continue
		}
		seen = true
		labels := make(map[string]bool)
		for _, result := range found {
			if minFloat(span.To, result.To) > maxFloat(span.From, result.From) {
				labels[result.Label] = true
			}
		}
		if len(labels) != 1 {
			return false
		}
	}
	return seen
}

func dominantLabel(reference labelSpan, found []speakerSpan) (string, bool) {
	weights := make(map[string]float64)
	for _, span := range found {
		from := maxFloat(reference.From, span.From)
		to := minFloat(reference.To, span.To)
		if to > from {
			weights[span.Label] += to - from
		}
	}
	label := ""
	var most float64
	for candidate, weight := range weights {
		if weight > most || (weight == most && candidate < label) {
			label, most = candidate, weight
		}
	}
	return label, label != ""
}

func minFloat(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}
