package main

import (
	"strings"

	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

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
		falseWakeUntil = wakeTo
	}
	for _, wasHeard := range heard {
		if !wasHeard {
			score.MissedCalls++
		}
	}
	return score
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
