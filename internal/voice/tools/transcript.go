package tools

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sjawhar/ghost-wispr/internal/storage"
	"github.com/sjawhar/ghost-wispr/internal/transcribe"
)

const (
	defaultTranscriptWindow = 10 * time.Minute
	maxTranscriptOutput     = 8000
	maxPastMeetings         = 8
)

func registerTranscriptHandlers(set *Set, cfg *Config) {
	if cfg.Store == nil {
		return
	}
	set.handlers["transcript"] = handler{
		function: Function{
			Name:        "transcript",
			Description: "Read this meeting's recent transcript with speaker labels.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"from":{"type":"string"},"to":{"type":"string"},"query":{"type":"string"}},"additionalProperties":false}`),
		},
		run: func(ctx context.Context, call *Call) Result { return transcript(ctx, cfg, call) },
	}
	set.handlers["past_meetings"] = handler{
		function: Function{
			Name:        "past_meetings",
			Description: "Search summaries and titles of ended meetings on this Wispr.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"additionalProperties":false}`),
		},
		run: func(ctx context.Context, call *Call) Result { return pastMeetings(ctx, cfg, call) },
	}
}

func transcript(_ context.Context, cfg *Config, call *Call) Result {
	var args struct {
		From  string `json:"from"`
		To    string `json:"to"`
		Query string `json:"query"`
	}
	if err := decodeArgs(call, &args); err != nil {
		return refusedResult("transcript arguments must be an object")
	}
	if cfg.Store == nil {
		return errorResult(errors.New("meeting record is unavailable"))
	}
	now := time.Now()
	if cfg.Clock != nil {
		now = cfg.Clock()
	}
	to, err := transcriptTime(now, args.To, now)
	if err != nil {
		return refusedResult(err.Error())
	}
	defaultFrom := now.Add(-defaultTranscriptWindow)
	if args.From == "" && args.To != "" {
		defaultFrom = to.Add(-defaultTranscriptWindow)
	}
	from, err := transcriptTime(now, args.From, defaultFrom)
	if err != nil {
		return refusedResult(err.Error())
	}
	if from.After(to) {
		return refusedResult("transcript from must not be after to")
	}
	segments, err := cfg.Store.SegmentsBetween(call.SessionID, from, to)
	if err != nil {
		return resultFromError("the transcript read", err)
	}
	lines := transcriptLines(segments, args.Query)
	return transcriptResult(lines)
}

func transcriptTime(now time.Time, value string, defaultValue time.Time) (time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return defaultValue, nil
	}
	if at, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return at, nil
	}
	minutes, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(minutes) || math.IsInf(minutes, 0) || minutes < 0 {
		return time.Time{}, errors.New("a transcript time is RFC 3339 or a non-negative number of minutes before now")
	}
	return now.Add(-time.Duration(minutes * float64(time.Minute))), nil
}

func transcriptLines(segments []transcribe.Segment, query string) []string {
	words := strings.Fields(strings.ToLower(query))
	lines := make([]string, 0, len(segments))
	for i := range segments {
		segment := &segments[i]
		if len(words) > 0 && !containsTranscriptWord(strings.ToLower(segment.Text), words) {
			continue
		}
		lines = append(lines, segment.SpeakerLine())
	}
	return lines
}

func containsTranscriptWord(text string, words []string) bool {
	for _, word := range words {
		if strings.Contains(text, word) {
			return true
		}
	}
	return false
}

func transcriptResult(lines []string) Result {
	type output struct {
		Text      string `json:"text"`
		Truncated bool   `json:"truncated,omitempty"`
	}
	encode := func(lines []string, truncated bool) string {
		encoded, _ := json.Marshal(output{Text: strings.Join(lines, "\n"), Truncated: truncated})
		return string(encoded)
	}
	if encoded := encode(lines, false); len(encoded) <= maxTranscriptOutput {
		return Result{Status: StatusOK, Output: encoded}
	}
	var kept []string
	for i := len(lines) - 1; i >= 0; i-- {
		candidate := lines[i:]
		if len(encode(candidate, true)) > maxTranscriptOutput {
			break
		}
		kept = candidate
	}
	if len(kept) == 0 && len(lines) > 0 {
		kept = []string{trimTranscriptLine(lines[len(lines)-1], encode)}
	}
	return Result{Status: StatusOK, Output: encode(kept, true)}
}

func trimTranscriptLine(line string, encode func([]string, bool) string) string {
	label, text, _ := strings.Cut(line, ": ")
	prefix := label + ": … "
	// Search the JSON-encoded size, including escaping and the retained label.
	// Align each candidate forward so the newest suffix always stays intact.
	start := sort.Search(len(text)+1, func(start int) bool {
		for start < len(text) && !utf8.RuneStart(text[start]) {
			start++
		}
		return len(encode([]string{prefix + text[start:]}, true)) <= maxTranscriptOutput
	})
	for start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	return prefix + text[start:]
}

func pastMeetings(_ context.Context, cfg *Config, call *Call) Result {
	var args struct {
		Query string `json:"query"`
	}
	if err := decodeArgs(call, &args); err != nil {
		return refusedResult("past_meetings arguments must be an object")
	}
	if cfg.Store == nil {
		return errorResult(errors.New("meeting record is unavailable"))
	}
	meetings, err := cfg.Store.PastMeetings(args.Query, maxPastMeetings)
	if err != nil {
		return resultFromError("the past meetings read", err)
	}
	return jsonResult(struct {
		Meetings []storage.PastMeeting `json:"meetings"`
	}{Meetings: meetings})
}
