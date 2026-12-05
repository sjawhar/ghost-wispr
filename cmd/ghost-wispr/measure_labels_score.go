package main

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
)

// labelsMaxConfusion is the most speaker confusion a pass allows.
const labelsMaxConfusion = .15

// noDeepgramSpeaker is a final word's speaker when Deepgram gave it none, as
// the voice reads it (voiceTranscript). It maps to no hand-labelled speaker,
// so it can pass neither the control nor the stability rule.
const noDeepgramSpeaker = -1

// handLabel is one stretch of one speaker in the hand labels, in seconds from
// the meeting's start. Control marks a stretch of that speaker alone: the
// measurement's control.
type handLabel struct {
	Speaker string  `json:"speaker"`
	From    float64 `json:"from"`
	To      float64 `json:"to"`
	Control bool    `json:"control"`
}

// labelWord is one final word with the speaker Deepgram gave it, in seconds
// from the meeting's start.
type labelWord struct {
	From    float64
	To      float64
	Speaker int
}

// labelComparison is how a speaker's labels compare across pauses, or across
// the reconnect.
type labelComparison string

const (
	labelsKept       labelComparison = "kept"
	labelsChanged    labelComparison = "changed"
	labelsUnlabelled labelComparison = "unlabelled"
	labelsUnmeasured labelComparison = "unmeasured"
)

// failed reports whether the comparison breaks the rule that a speaker keeps
// one label.
func (c labelComparison) failed() bool {
	return c == labelsChanged || c == labelsUnlabelled
}

// speakerLabels is the label Deepgram gave each turn of one hand-labelled
// speaker, in time order, before and after the reconnect: the label over most
// of the time in that turn that the speaker spoke alone, or no speaker
// (noDeepgramSpeaker) when a word with no speaker covers any part of that
// side of the turn, overlapping speech included, so neither a majority nor an
// overlap hides a missing one. A turn that crosses the reconnect has a label
// on each side of it; any other side of a turn with no final word while the
// speaker spoke alone has none.
type speakerLabels struct {
	speaker       string
	before, after []int
}

// pause compares the labels of the speaker's turns on the same side of the
// reconnect, which a pause separates: unmeasured when neither side has two.
func (s speakerLabels) pause() labelComparison {
	compared := labelsUnmeasured
	for _, side := range [2][]int{s.before, s.after} {
		if len(side) < 2 {
			continue
		}
		switch compareLabels(side) {
		case labelsUnlabelled:
			return labelsUnlabelled
		case labelsChanged:
			compared = labelsChanged
		default:
			if compared == labelsUnmeasured {
				compared = labelsKept
			}
		}
	}
	return compared
}

// reconnect compares the speaker's label on their last turn before the
// reconnect with the label on their first turn after it: unmeasured when a
// side has none.
func (s speakerLabels) reconnect() labelComparison {
	if len(s.before) == 0 || len(s.after) == 0 {
		return labelsUnmeasured
	}
	return compareLabels([]int{s.before[len(s.before)-1], s.after[0]})
}

// compareLabels compares two labels or more: unlabelled when one is no
// speaker, changed when they differ.
func compareLabels(labels []int) labelComparison {
	if slices.Contains(labels, noDeepgramSpeaker) {
		return labelsUnlabelled
	}
	for _, label := range labels[1:] {
		if label != labels[0] {
			return labelsChanged
		}
	}
	return labelsKept
}

// controlStretch is a control stretch of the hand labels, with the labels of
// the final words that overlap it.
type controlStretch struct {
	handLabel
	labels []int
}

// trusted reports whether the stretch got exactly one speaker's label.
func (c controlStretch) trusted() bool {
	return len(c.labels) == 1 && c.labels[0] != noDeepgramSpeaker
}

// labelsScore is Deepgram's score against the hand labels. speech is the
// hand-labelled speaker-time in seconds; missed, falseAlarm and confusion are
// DER's parts as shares of it.
type labelsScore struct {
	speech     float64
	missed     float64
	falseAlarm float64
	confusion  float64
	controls   []controlStretch
	speakers   []speakerLabels
}

// trusted reports whether every control stretch got exactly one speaker's
// label.
func (s *labelsScore) trusted() bool {
	for _, control := range s.controls {
		if !control.trusted() {
			return false
		}
	}
	return len(s.controls) > 0
}

// labelsVerdict is the report's last line. A control stretch without exactly
// one speaker's label makes the score untrusted: UNKNOWN. Otherwise it is
// FAIL when confusion is above 15 % or a speaker's label changes across a
// pause or the reconnect, UNKNOWN when a speaker's labels could not be
// compared across both, and PASS.
func labelsVerdict(score *labelsScore) string {
	for _, control := range score.controls {
		if control.trusted() {
			continue
		}
		got := "no final word"
		if len(control.labels) > 0 {
			got = "labels " + formatLabels(control.labels)
		}
		return fmt.Sprintf("UNKNOWN: the control stretch of %s at %.3f-%.3f s got %s, not one speaker's label, so Deepgram's score is not trusted",
			control.Speaker, control.From, control.To, got)
	}
	switch {
	case len(score.controls) == 0:
		return "UNKNOWN: no control stretch was scored, so Deepgram's score is not trusted"
	case score.speech == 0:
		return "UNKNOWN: the hand labels hold no speech"
	case score.confusion > labelsMaxConfusion:
		return "FAIL"
	}
	for _, speaker := range score.speakers {
		if speaker.pause().failed() || speaker.reconnect().failed() {
			return "FAIL"
		}
	}
	for _, speaker := range score.speakers {
		switch {
		case speaker.pause() == labelsUnmeasured:
			return fmt.Sprintf("UNKNOWN: no two turns of %s on one side of the reconnect got a label, so no pause was compared", speaker.speaker)
		case speaker.reconnect() == labelsUnmeasured:
			return fmt.Sprintf("UNKNOWN: %s has no turn with a label on each side of the reconnect", speaker.speaker)
		}
	}
	return "PASS"
}

// formatLabels prints labels as the report does: none for no speaker, and -
// for no label at all.
func formatLabels(labels []int) string {
	if len(labels) == 0 {
		return "-"
	}
	text := make([]string, len(labels))
	for i, label := range labels {
		if label == noDeepgramSpeaker {
			text[i] = "none"
			continue
		}
		text[i] = strconv.Itoa(label)
	}
	return strings.Join(text, ",")
}

// scoreLabels scores Deepgram's final words against the hand labels of a
// meeting that reconnects at reconnectAt seconds.
//
// DER's three parts are shares of the hand-labelled speaker-time: a second in
// which two people speak counts twice. Over each stretch in which no turn and
// no word starts or ends, with R hand-labelled speakers and P Deepgram labels,
// missed speech is R-P when R > P, false alarm P-R when P > R, and confusion
// the min(R, P) labels less those whose speaker (labelMapping) is one of the
// R. A word's speech runs from its start to its end, so the gap between two
// words is not Deepgram's speech.
//
// Each speaker's label on a turn (speakerLabels) is the one over most of the
// time in it that the speaker spoke alone, so another speaker's words over
// theirs never decide it.
func scoreLabels(reference []handLabel, words []labelWord, reconnectAt float64) labelsScore {
	speakers, turns := handTurns(reference)
	labels := wordLabels(words)
	events := labelsEvents(turns, labels, words, reconnectAt)

	shared := make([][]float64, len(labels))
	for l := range shared {
		shared[l] = make([]float64, len(speakers))
	}
	labelsSweep(events, len(speakers), len(labels), func(_, length float64, active, covered []int) {
		for l, count := range covered {
			if count == 0 || labels[l] == noDeepgramSpeaker {
				continue
			}
			for s, turn := range active {
				if turn >= 0 {
					shared[l][s] += length
				}
			}
		}
	})
	mapping := labelMapping(shared, len(speakers))

	type turnSide struct{ speaker, turn, side int }
	alone := make(map[turnSide][]float64)
	// unlabelled holds each turn side that a word with no speaker covers, in
	// any part of it, overlapping speech included: that side has no label.
	unlabelled := make(map[turnSide]bool)
	score := labelsScore{controls: scoreControls(reference, words)}
	labelsSweep(events, len(speakers), len(labels), func(from, length float64, active, covered []int) {
		refs, predicted, correct, sole := 0, 0, 0, -1
		for s, turn := range active {
			if turn >= 0 {
				refs++
				sole = s
			}
		}
		for l, count := range covered {
			if count == 0 {
				continue
			}
			predicted++
			if s := mapping[l]; s >= 0 && active[s] >= 0 {
				correct++
			}
		}
		score.speech += float64(refs) * length
		score.missed += float64(max(refs-predicted, 0)) * length
		score.falseAlarm += float64(max(predicted-refs, 0)) * length
		score.confusion += float64(min(refs, predicted)-correct) * length
		side := 0
		if from >= reconnectAt {
			side = 1
		}
		for l, count := range covered {
			if count > 0 && labels[l] == noDeepgramSpeaker {
				for s, turn := range active {
					if turn >= 0 {
						unlabelled[turnSide{s, turn, side}] = true
					}
				}
			}
		}
		if refs != 1 || predicted == 0 {
			return
		}
		key := turnSide{sole, active[sole], side}
		weights := alone[key]
		if weights == nil {
			weights = make([]float64, len(labels))
			alone[key] = weights
		}
		for l, count := range covered {
			if count > 0 {
				weights[l] += length
			}
		}
	})
	if score.speech > 0 {
		score.missed /= score.speech
		score.falseAlarm /= score.speech
		score.confusion /= score.speech
	}

	score.speakers = make([]speakerLabels, len(speakers))
	for s, name := range speakers {
		labelled := &score.speakers[s]
		labelled.speaker = name
		for turn := range turns[s] {
			for side, out := range [2]*[]int{&labelled.before, &labelled.after} {
				key := turnSide{s, turn, side}
				if unlabelled[key] {
					*out = append(*out, noDeepgramSpeaker)
				} else if weights := alone[key]; weights != nil {
					*out = append(*out, turnLabel(weights, labels))
				}
			}
		}
	}
	return score
}

// turnLabel is a turn side's label from the time each label covers in it:
// no speaker when any word in it has none, else the label over most of it.
func turnLabel(weights []float64, labels []int) int {
	for l, label := range labels {
		if label == noDeepgramSpeaker && weights[l] > 0 {
			return noDeepgramSpeaker
		}
	}
	return labels[dominantLabel(weights)]
}

// labelsSpan is a stretch of time, in seconds from the meeting's start.
type labelsSpan struct{ from, to float64 }

// handTurns is the hand-labelled speakers in name order, and each one's
// turns: their stretches in time order, joined where they touch or overlap,
// so the gap between two turns is a pause.
func handTurns(reference []handLabel) ([]string, [][]labelsSpan) {
	bySpeaker := make(map[string][]labelsSpan)
	for _, label := range reference {
		bySpeaker[label.Speaker] = append(bySpeaker[label.Speaker], labelsSpan{label.From, label.To})
	}
	speakers := slices.Sorted(maps.Keys(bySpeaker))
	turns := make([][]labelsSpan, len(speakers))
	for s, speaker := range speakers {
		spans := bySpeaker[speaker]
		slices.SortFunc(spans, func(a, b labelsSpan) int { return cmp.Compare(a.from, b.from) })
		joined := spans[:1]
		for _, span := range spans[1:] {
			if last := &joined[len(joined)-1]; span.from <= last.to {
				last.to = max(last.to, span.to)
				continue
			}
			joined = append(joined, span)
		}
		turns[s] = joined
	}
	return speakers, turns
}

// wordLabels is every speaker label the words carry, in order, with
// noDeepgramSpeaker first when a word has none.
func wordLabels(words []labelWord) []int {
	var labels []int
	for _, word := range words {
		if !slices.Contains(labels, word.Speaker) {
			labels = append(labels, word.Speaker)
		}
	}
	slices.Sort(labels)
	return labels
}

// labelsEvent is where a turn or a word starts (delta 1) or ends (delta -1).
// A turn's event names its speaker and turn, with label -1; a word's names
// its label's place in the labels, with speaker -1. The reconnect is an event
// of neither, so no stretch crosses it.
type labelsEvent struct {
	at      float64
	speaker int
	turn    int
	label   int
	delta   int
}

// labelsEvents is the meeting's events in time order.
func labelsEvents(turns [][]labelsSpan, labels []int, words []labelWord, reconnectAt float64) []labelsEvent {
	events := make([]labelsEvent, 0, 2*len(words)+1)
	for s, spans := range turns {
		for turn, span := range spans {
			events = append(events,
				labelsEvent{at: span.from, speaker: s, turn: turn, label: -1, delta: 1},
				labelsEvent{at: span.to, speaker: s, turn: turn, label: -1, delta: -1})
		}
	}
	for _, word := range words {
		if word.To <= word.From {
			continue
		}
		label, _ := slices.BinarySearch(labels, word.Speaker)
		events = append(events,
			labelsEvent{at: word.From, speaker: -1, label: label, delta: 1},
			labelsEvent{at: word.To, speaker: -1, label: label, delta: -1})
	}
	events = append(events, labelsEvent{at: reconnectAt, speaker: -1, label: -1})
	slices.SortFunc(events, func(a, b labelsEvent) int { return cmp.Compare(a.at, b.at) })
	return events
}

// labelsSweep calls each for every stretch of the meeting in which no turn
// and no word starts or ends, in time order, with its start, its length, each
// speaker's turn in it (-1 when that speaker is silent) and how many words of
// each label cover it.
func labelsSweep(events []labelsEvent, speakers, labels int, each func(from, length float64, active, covered []int)) {
	active := make([]int, speakers)
	for s := range active {
		active[s] = -1
	}
	covered := make([]int, labels)
	for i := 0; i < len(events); {
		at := events[i].at
		for ; i < len(events) && events[i].at == at; i++ {
			switch event := events[i]; {
			case event.speaker >= 0 && event.delta > 0:
				active[event.speaker] = event.turn
			case event.speaker >= 0:
				active[event.speaker] = -1
			case event.label >= 0:
				covered[event.label] += event.delta
			}
		}
		if i < len(events) {
			each(at, events[i].at-at, active, covered)
		}
	}
}

// labelMapping maps each Deepgram label to at most one hand-labelled speaker,
// and each speaker to at most one label, so that the time the labels share
// with their speakers adds up to the most it can: DER's optimal mapping.
// shared[l][s] is the time label l and speaker s are heard together, and
// mapping[l] is label l's speaker, or -1. With at most 8 speakers, a walk over
// the sets of speakers taken so far finds it exactly.
func labelMapping(shared [][]float64, speakers int) []int {
	sets := 1 << speakers
	best, next := make([]float64, sets), make([]float64, sets)
	for set := 1; set < sets; set++ {
		best[set] = math.Inf(-1)
	}
	// took[l][set] is the speaker label l took on the best way to set, or -1.
	took := make([][]int, len(shared))
	for l, together := range shared {
		took[l] = make([]int, sets)
		for set := range next {
			next[set] = math.Inf(-1)
		}
		for set, weight := range best {
			if math.IsInf(weight, -1) {
				continue
			}
			if weight > next[set] {
				next[set], took[l][set] = weight, -1
			}
			for s, overlap := range together {
				taken := set | 1<<s
				if overlap == 0 || taken == set {
					continue
				}
				if weight+overlap > next[taken] {
					next[taken], took[l][taken] = weight+overlap, s
				}
			}
		}
		best, next = next, best
	}
	set := 0
	for candidate, weight := range best {
		if weight > best[set] {
			set = candidate
		}
	}
	mapping := make([]int, len(shared))
	for l := len(shared) - 1; l >= 0; l-- {
		mapping[l] = took[l][set]
		if mapping[l] >= 0 {
			set &^= 1 << mapping[l]
		}
	}
	return mapping
}

// dominantLabel is the place of the label with the most time, the first on a
// tie, so a tie with no speaker counts as no speaker.
func dominantLabel(weights []float64) int {
	best := 0
	for l, weight := range weights {
		if weight > weights[best] {
			best = l
		}
	}
	return best
}

// scoreControls is each control stretch of the hand labels, with the labels
// of the final words that overlap it.
func scoreControls(reference []handLabel, words []labelWord) []controlStretch {
	var controls []controlStretch
	for _, label := range reference {
		if !label.Control {
			continue
		}
		control := controlStretch{handLabel: label}
		for _, word := range words {
			if min(word.To, label.To) > max(word.From, label.From) && !slices.Contains(control.labels, word.Speaker) {
				control.labels = append(control.labels, word.Speaker)
			}
		}
		slices.Sort(control.labels)
		controls = append(controls, control)
	}
	return controls
}
