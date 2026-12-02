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
		if strings.TrimSpace(result.Text) == "" || !detectWake(detector, result.Text, position) {
			continue
		}
		matched := -1
		for i, call := range calls {
			if result.To > call.From && result.From < call.To {
				matched = i
				break
			}
		}
		if matched < 0 {
			if result.From < falseWakeUntil {
				continue
			}
			score.FalseWakes++
			falseWakeUntil = result.To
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

func detectWake(detector *transcript.Detector, text string, position bool) bool {
	if position {
		_, found := detector.Find(text)
		return found
	}
	for _, word := range strings.Fields(strings.ToLower(text)) {
		word = strings.Trim(word, ".,!?;:\\\"'()[]{}")
		if word == "wispr" || word == "whisper" {
			return true
		}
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
func scoreLabels(reference []labelSpan, found []speakerSpan) labelScore {
	boundaries := make([]float64, 0, 2*(len(reference)+len(found)))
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
	sort.Float64s(boundaries)
	boundaries = slices.Compact(boundaries)

	labels, speakers := uniqueLabels(found), uniqueSpeakers(reference)
	overlaps := make(map[string]map[string]float64, len(labels))
	for _, label := range labels {
		overlaps[label] = make(map[string]float64, len(speakers))
	}
	for i := 1; i < len(boundaries); i++ {
		from, to := boundaries[i-1], boundaries[i]
		if to <= from {
			continue
		}
		ref, hasRef := referenceAt(reference, from, to)
		prediction, hasPrediction := speakerAt(found, from, to)
		if hasRef && hasPrediction {
			overlaps[prediction.Label][ref.Speaker] += to - from
		}
	}
	mapping := bestLabelMapping(labels, speakers, overlaps)

	var total float64
	score := labelScore{Stable: stableLabels(reference, found), Control: trustedControl(reference, found)}
	for i := 1; i < len(boundaries); i++ {
		from, to := boundaries[i-1], boundaries[i]
		if to <= from {
			continue
		}
		duration := to - from
		ref, hasRef := referenceAt(reference, from, to)
		prediction, hasPrediction := speakerAt(found, from, to)
		switch {
		case hasRef && !hasPrediction:
			score.Missed += duration
			total += duration
		case !hasRef && hasPrediction:
			score.FalseAlarm += duration
		case hasRef && hasPrediction:
			total += duration
			if mapping[prediction.Label] != ref.Speaker {
				score.Confusion += duration
			}
		}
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

func referenceAt(spans []labelSpan, from, to float64) (labelSpan, bool) {
	for _, span := range spans {
		if span.From <= from && span.To >= to {
			return span, true
		}
	}
	return labelSpan{}, false
}

func speakerAt(spans []speakerSpan, from, to float64) (speakerSpan, bool) {
	for _, span := range spans {
		if span.From <= from && span.To >= to {
			return span, true
		}
	}
	return speakerSpan{}, false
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

func stableLabels(reference []labelSpan, found []speakerSpan) bool {
	bySpeaker := make(map[string][]labelSpan)
	for _, span := range reference {
		bySpeaker[span.Speaker] = append(bySpeaker[span.Speaker], span)
	}
	for _, spans := range bySpeaker {
		if len(spans) < 2 {
			continue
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
