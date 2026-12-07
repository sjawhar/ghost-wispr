package main

import (
	"math"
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
// (transcriptReconnect.Cut), in order: each result's wake is found in its whole text, and counts
// when its connection owns where the wake starts (owns). A new connection starts at the cut, so it
// hears nothing its predecessor heard. Deepgram's interim results can run past the final that
// follows them, so the dropped connection's can cross the cut, and their wakes are found in context
// too ("LINUX, Whisper. Go ahead." as a wake at "Whisper", "Whisper isn't" as none). A wake in one
// that starts past the cut counts unless a later connection heard the same wake again: a wake
// within that result's span whose nearest wake name in the result is the wake's own (sameWake), as
// Deepgram revises words' times between connections. Without its context before the cut ("Hey," in
// "Hey, Whisper. Sorry."), the new connection may not hear it as a wake at all, and a wake it hears
// at another wake name of the result ("Wispr," in "Hey, Whisper. Sorry. Wispr, status?") is another
// address. So a call or a false wake is counted once whichever connection heard it. With no
// reconnect, cuts is empty and every wake counts.
func scoreTranscriptWake(results []timedText, cuts []float64, calls []expectedCall, position bool) wakeScore {
	detector := transcript.New([]string{"Wispr", "Ghost Wispr"})
	heard := make([]bool, len(calls))
	falseWakeUntil := -1.0
	var score wakeScore

	type wake struct {
		from, to float64
		found    bool
	}
	wakes := make([]wake, len(results))
	for i, result := range results {
		wakes[i].from, wakes[i].to, wakes[i].found = wakeInterval(detector, result, position)
	}
	counts := func(i int) bool {
		w, result := wakes[i], results[i]
		if !w.found || owns(cuts, result.Segment, w.from) {
			return w.found
		}
		if result.Segment >= len(cuts) || w.from < cuts[result.Segment] {
			return false // before its connection's span: audio heard again, which a connection at the cut never hears
		}
		for j, later := range results { // past its connection's cut: counted unless a later connection heard it again
			if later.Segment > result.Segment && wakes[j].found && owns(cuts, later.Segment, wakes[j].from) &&
				wakes[j].from < result.To && result.From < wakes[j].to && sameWake(result, w.from, wakes[j].from) {
				return false
			}
		}
		return true
	}

	for r, result := range results {
		if !counts(r) {
			continue
		}
		wakeFrom, wakeTo := wakes[r].from, wakes[r].to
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

// sameWake reports whether wakes starting at a and b are one wake of result: the wake name in
// result's words nearest each is the same one. A wake name's start is its own, or that of "Ghost"
// before it. With no wake name in result's words, each is the same.
func sameWake(result timedText, a, b float64) bool {
	nearest := func(at float64) int {
		best, bestDistance := -1, math.Inf(1)
		for i, word := range result.Words {
			if !isWakeName(word.Text) {
				continue
			}
			start := word.From
			if i > 0 && normaliseWakeWord(result.Words[i-1].Text) == "ghost" {
				start = result.Words[i-1].From
			}
			if distance := math.Abs(start - at); distance < bestDistance {
				best, bestDistance = i, distance
			}
		}
		return best
	}
	return nearest(a) == nearest(b)
}

// heardOver is the text of Deepgram's final results over a call's span, joined by " | ": what it
// wrote where the call was, of the connection that owns where each result starts (owns).
func heardOver(results []timedText, cuts []float64, call expectedCall) string {
	var texts []string
	for _, result := range results {
		if owns(cuts, result.Segment, result.From) && result.Final && result.From < call.To && call.From < result.To {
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
