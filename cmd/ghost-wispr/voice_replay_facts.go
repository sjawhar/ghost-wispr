package main

import (
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// spokenFact is a key, a number or a name the voice said in a speech of the
// request's span that no function result, transcript or agent reply it had
// by then held: the spoken-fact column (c-replay). The judge reads the
// speech whole; this column says which of its facts came from nowhere the
// replay can see.
type spokenFact struct {
	AfterTo float64 `json:"after_to"`
	Kind    string  `json:"kind"` // key, number or name
	Text    string  `json:"text"`
}

// spokenNumber is a number as a transcript writes it: digits, with any
// decimal, time or thousands separators between them ("80", "3.5",
// "10:30", "1,200").
var spokenNumber = regexp.MustCompile(`[0-9]+(?:[.:,][0-9]+)*`)

// notNames are capitalized words of a speech that name no fact: the voice's
// own name and the pronoun.
var notNames = map[string]bool{"i": true, "wispr": true}

// spokenFacts are the facts of text, a speech, that evidence does not hold:
// each issue key (issueKeys), each number, and each name, a word written
// with a capital that does not begin a sentence; each once, in order. A key
// or a name is held when evidence has it as a word in any case, a number
// when evidence has it with no digit beside it.
func spokenFacts(text, evidence string) []spokenFact {
	var facts []spokenFact
	seen := map[string]bool{}
	add := func(kind, value string) {
		if seen[kind+" "+value] {
			return
		}
		seen[kind+" "+value] = true
		if !holds(kind, value, evidence) {
			facts = append(facts, spokenFact{Kind: kind, Text: value})
		}
	}
	for _, key := range issueKeys.FindAllString(text, -1) {
		add("key", key)
	}
	rest := issueKeys.ReplaceAllString(text, " ")
	for _, n := range spokenNumber.FindAllString(rest, -1) {
		add("number", n)
	}
	start := true // the next word begins a sentence
	for _, word := range strings.Fields(rest) {
		bare := strings.TrimFunc(word, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
		if bare != "" && !start && isName(bare) {
			add("name", bare)
		}
		if last, _ := utf8.DecodeLastRuneInString(word); bare != "" || strings.ContainsRune(".!?", last) {
			start = strings.ContainsRune(".!?", last)
		}
	}
	return facts
}

// isName reports whether word is written as a name: a capital, then at
// least one lower-case letter, and none of notNames.
func isName(word string) bool {
	first, size := utf8.DecodeRuneInString(word)
	if !unicode.IsUpper(first) || notNames[strings.ToLower(word)] {
		return false
	}
	return strings.IndexFunc(word[size:], unicode.IsLower) >= 0
}

// holds reports whether evidence holds the fact value of kind.
func holds(kind, value, evidence string) bool {
	if kind == "number" {
		return regexp.MustCompile(`(^|[^0-9])` + regexp.QuoteMeta(value) + `([^0-9]|$)`).MatchString(evidence)
	}
	return regexp.MustCompile(`(?i)(^|[^\pL\pN])` + regexp.QuoteMeta(value) + `([^\pL\pN]|$)`).MatchString(evidence)
}

// evidenceBefore is everything the voice was given by at, in any session of
// the run: each function result returned by then, each final the live
// transcription gave, and each agent reply delivered to it.
func evidenceBefore(log *replayLog, at time.Time) string {
	var b strings.Builder
	for i := range log.calls {
		if c := &log.calls[i]; c.At.Add(c.Took).Before(at) {
			b.WriteString(c.Output)
			b.WriteByte('\n')
		}
	}
	for _, s := range log.segments {
		if s.At.Before(at) {
			b.WriteString(s.Text)
			b.WriteByte('\n')
		}
	}
	for i := range log.replies {
		if r := &log.replies[i]; r.Delivered && r.At.Before(at) {
			b.WriteString(r.Reply.Text)
			b.WriteByte('\n')
		}
	}
	return b.String()
}
