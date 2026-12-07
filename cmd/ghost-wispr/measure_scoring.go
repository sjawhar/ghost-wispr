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

// scoreTranscriptWake scores results against calls. cuts are the run's reconnects' cuts
// (transcriptReconnect.Cut), in order: each result is scored as the part of it its connection owns
// (ownedPart), so a stretch two connections heard is scored from one of them, and a call or a false
// wake is counted once whichever connection heard it. With no reconnect, cuts is empty and every
// result is scored whole.
func scoreTranscriptWake(results []timedText, cuts []float64, calls []expectedCall, position bool) wakeScore {
	detector := transcript.New([]string{"Wispr", "Ghost Wispr"})
	heard := make([]bool, len(calls))
	falseWakeUntil := -1.0
	var score wakeScore

	for _, whole := range results {
		result, owned := ownedPart(whole, cuts)
		if !owned {
			continue
		}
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

// owns reports whether the connection that heard a result of segment owns the corpus second at:
// segment s owns from the cut of the reconnect that opened it (cuts[s-1]) to the cut of the one
// that closed it (cuts[s]), the first segment from the corpus's start and the last to its end.
func owns(cuts []float64, segment int, at float64) bool {
	return (segment == 0 || segment-1 < len(cuts) && at >= cuts[segment-1]) && (segment >= len(cuts) || at < cuts[segment])
}

// ownedPart is the part of result its connection owns (owns), and whether it owns any: the whole
// result when each of its words starts in the connection's span, or when it has no words and
// starts there; else the result of the words that start there, its text written again from them.
// A replacing connection ends its results elsewhere than the dropped one did, and one of them may
// hold words from before the cut and after it, as "Ghost" before it and "Wispr, status?" after.
// The cut is where the dropped connection's last final result ended, so with no drop the next
// result would have started there: the part from the cut on is scored as that result would be.
func ownedPart(result timedText, cuts []float64) (timedText, bool) {
	if len(result.Words) == 0 {
		return result, owns(cuts, result.Segment, result.From)
	}
	var kept []timedWord
	for _, word := range result.Words {
		if owns(cuts, result.Segment, word.From) {
			kept = append(kept, word)
		}
	}
	switch len(kept) {
	case len(result.Words):
		return result, true
	case 0:
		return timedText{}, false
	}
	texts := make([]string, len(kept))
	for i, word := range kept {
		texts[i] = word.Text
	}
	result.From, result.To, result.Text, result.Words = kept[0].From, kept[len(kept)-1].To, strings.Join(texts, " "), kept
	return result, true
}

// heardOver is the text of Deepgram's final results over a call's span, joined by " | ": what it
// wrote where the call was, of each the part its connection owns (ownedPart).
func heardOver(results []timedText, cuts []float64, call expectedCall) string {
	var texts []string
	for _, whole := range results {
		if result, owned := ownedPart(whole, cuts); owned && result.Final && result.From < call.To && call.From < result.To {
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
