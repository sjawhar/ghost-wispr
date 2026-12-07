package main

import (
	"strings"

	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// timedText is one of Deepgram's results: its span, text and words, whether it was a final
// hypothesis or an interim one, and the connection that heard it (Segment, 0 for a stream's first
// and one more for each reconnect). -save writes it as JSON.
type timedText struct {
	From    float64     `json:"from"`
	To      float64     `json:"to"`
	Text    string      `json:"text"`
	Final   bool        `json:"final"`
	Segment int         `json:"segment,omitempty"`
	Words   []timedWord `json:"words"`
}

// heardResults are the results a run's score counts: each connection's that lie in its span,
// from the seam its own connection started at (seams[s-1], the first connection from the corpus's
// start) to the seam its replacement started at (seams[s], the last connection to the corpus's
// end), where a result's place is that of its words, or its start without words. A replacement
// hears the audio from its seam again, and no result splits at a seam (transcriptSeam), so every
// result counts wholly or not at all: the dropped connection's from the seam on count only as the
// replacement heard them. With no reconnect, seams is empty and every result counts.
func heardResults(results []timedText, seams []float64) []timedText {
	if len(seams) == 0 {
		return results
	}
	heard := make([]timedText, 0, len(results))
	for _, result := range results {
		first, last := result.From, result.From
		if len(result.Words) > 0 {
			first, last = result.Words[0].From, result.Words[0].From
			for _, word := range result.Words {
				first, last = min(first, word.From), max(last, word.From)
			}
		}
		s := result.Segment
		if (s == 0 || s-1 < len(seams) && first >= seams[s-1]) && (s >= len(seams) || last < seams[s]) {
			heard = append(heard, result)
		}
	}
	return heard
}

type timedWord struct {
	From float64 `json:"from"`
	To   float64 `json:"to"`
	Text string  `json:"text"`
}

type expectedCall struct {
	From float64 `json:"from"`
	To   float64 `json:"to"`
}

// wakeScore counts a run's false wakes and missed calls, and keeps each: the false wakes in the
// order Deepgram sent them, each with its wake phrase's span and the result that held it, and the
// missed calls by their index in the calls.
type wakeScore struct {
	FalseWakes  int
	MissedCalls int
	FalseWake   []falseWake
	Missed      []int
}

// falseWake is a wake outside every call: the wake phrase's span and the result it was heard in.
type falseWake struct {
	From, To float64
	Result   timedText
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
			if wakeFrom < call.To && call.From < wakeTo {
				matched = i
				break
			}
		}
		if matched >= 0 {
			heard[matched] = true
			continue
		}
		if wakeFrom < falseWakeUntil {
			continue
		}
		score.FalseWakes++
		score.FalseWake = append(score.FalseWake, falseWake{From: wakeFrom, To: wakeTo, Result: result})
		falseWakeUntil = wakeTo
	}
	for i, wasHeard := range heard {
		if !wasHeard {
			score.MissedCalls++
			score.Missed = append(score.Missed, i)
		}
	}
	return score
}

// heardOver is the text of Deepgram's final results over a call's span, joined by " | ": what it
// wrote where the call was.
func heardOver(results []timedText, call expectedCall) string {
	var texts []string
	for _, result := range results {
		if result.Final && result.From < call.To && call.From < result.To {
			texts = append(texts, result.Text)
		}
	}
	return strings.Join(texts, " | ")
}

func wakeInterval(detector *transcript.Detector, result timedText, position bool) (float64, float64, bool) {
	if len(result.Words) == 0 || strings.TrimSpace(result.Text) == "" {
		return 0, 0, false
	}
	if !position {
		for i, word := range result.Words {
			if isWakeName(word.Text) {
				return word.From, word.To, true
			}
			if normaliseWakeWord(word.Text) == "ghost" && i+1 < len(result.Words) && isWakeName(result.Words[i+1].Text) {
				return word.From, result.Words[i+1].To, true
			}
		}
		return 0, 0, false
	}

	match, found := detector.Find(result.Text)
	if !found {
		return 0, 0, false
	}
	tokens := strings.Fields(result.Text)
	start := len(tokens) - len(strings.Fields(match.Rest)) - len(strings.Fields(match.Phrase))
	if start < 0 || start >= len(result.Words) {
		return 0, 0, false
	}
	end := min(start+len(strings.Fields(match.Phrase)), len(result.Words))
	return result.Words[start].From, result.Words[end-1].To, true
}

func isWakeName(word string) bool {
	switch normaliseWakeWord(word) {
	case "wispr", "whisper", "wisper", "whispr", "wispa", "whispa", "lispr":
		return true
	default:
		return false
	}
}

func normaliseWakeWord(word string) string {
	return strings.ToLower(strings.Trim(word, ".,!?;:\\\"'()[]{}"))
}
