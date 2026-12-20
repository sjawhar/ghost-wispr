package main

import (
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// spokenFact is a key, a number or a name the voice said in a speech of the
// request's span that no function result, transcript or agent reply its
// meeting had by then held: the spoken-fact column (c-replay). The judge
// reads the speech whole; this column says which of its facts came from
// nowhere the replay can see.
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

// sentenceWords are the words that begin a sentence and name nothing, in
// lower case: articles, pronouns, determiners, conjunctions, prepositions,
// auxiliaries and the words a spoken answer opens with. A capitalized word
// that begins a sentence is measured as a name unless it is one of them,
// or a contraction of one ("It's", "Don't").
var sentenceWords = wordSet(`a an the this that these those there here it its i me my mine we us our ours
	you your yours he him his she her hers they them their theirs who whom whose what which when where why how
	whatever whoever whichever and but or nor so yet if then because since while although though unless until
	once as at by for from in into on onto of off out over under up down to with without about above below
	after before between through during within across along around near also just only still now today
	tomorrow yesterday tonight soon later already again maybe perhaps probably actually anyway however
	otherwise meanwhile instead please yes yeah yep no nope not okay ok sure right well oh ah hmm hi hello hey
	thanks thank sorry great good fine done all any some each every both either neither none nothing nobody
	everyone everybody everything someone somebody something anyone anybody anything another other others
	most many much more less few several one let lets is are was were be been being am do does did have has
	had having can could will would shall should may might must got looks seems
	don doesn didn won isn aren wasn weren haven hasn hadn couldn wouldn shouldn`)

// wordSet is the set of the words of list.
func wordSet(list string) map[string]bool {
	set := map[string]bool{}
	for _, word := range strings.Fields(list) {
		set[word] = true
	}
	return set
}

// spokenFacts are the facts of text, a speech, that evidence does not hold:
// each issue key (issueKeys), each number, and each name, a word written
// with a capital (isName) that, beginning a sentence, is no sentenceWords;
// each once, in order. A key or a name is held when evidence has it as a
// word in any case, a number when evidence has it with no digit beside it.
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
		if bare != "" && isName(bare) && (!start || !beginsSentence(bare)) {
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

// beginsSentence reports whether word, capitalized at a sentence's start, is
// one of sentenceWords, or a contraction of one.
func beginsSentence(word string) bool {
	lower := strings.ToLower(word)
	if i := strings.IndexAny(lower, "'’"); i > 0 {
		lower = lower[:i]
	}
	return sentenceWords[lower]
}

// holds reports whether evidence holds the fact value of kind.
func holds(kind, value, evidence string) bool {
	if kind == "number" {
		return regexp.MustCompile(`(^|[^0-9])` + regexp.QuoteMeta(value) + `([^0-9]|$)`).MatchString(evidence)
	}
	return regexp.MustCompile(`(?i)(^|[^\pL\pN])` + regexp.QuoteMeta(value) + `([^\pL\pN]|$)`).MatchString(evidence)
}

// evidenceBefore is everything the voice was given by at in session, the
// recorder session whose meeting it speaks in: each function result
// returned by then of a call made in that meeting (one that reads an
// earlier meeting counts: the voice was given what it returned), each
// final the live transcription gave while that meeting played, and each
// agent reply delivered to that meeting. What another meeting's voice was
// given is no evidence: its conversation ended with its meeting.
func evidenceBefore(log *replayLog, session string, at time.Time) string {
	var b strings.Builder
	for i := range log.calls {
		if c := &log.calls[i]; c.Recording == session && c.At.Add(c.Took).Before(at) {
			b.WriteString(c.Output)
			b.WriteByte('\n')
		}
	}
	for _, s := range log.segments {
		if s.Session == session && s.At.Before(at) {
			b.WriteString(s.Text)
			b.WriteByte('\n')
		}
	}
	for i := range log.replies {
		if r := &log.replies[i]; r.Delivered && r.Reply.Session == session && r.At.Before(at) {
			b.WriteString(r.Reply.Text)
			b.WriteByte('\n')
		}
	}
	return b.String()
}
