package storage

import (
	"strings"
	"unicode"
)

// The one matcher that decides whether the voice said a held result: the
// loop's clear of a result the room heard (internal/voice, endHeardResults)
// and the end's notice of a message the voice never said
// (queueUnheardNotices) both ask it.

// HoldsContent reports whether said holds more than half of held's words,
// or any word when held has none: no words can hold most of none.
func HoldsContent(said, held map[string]bool) bool {
	if len(held) == 0 {
		return len(said) > 0
	}
	matched := 0
	for w := range held {
		if said[w] {
			matched++
		}
	}
	return 2*matched > len(held)
}

// ContentWords are the words of text that carry its content: in lower case,
// split at whatever is no letter or digit, each digit spelled as a word of
// its own ("4592" is four, five, nine and two, as the voice writes a key it
// says), and none of the words any sentence has (fillerWords).
func ContentWords(text string) map[string]bool {
	words := make(map[string]bool)
	var word strings.Builder
	flush := func() {
		if w := word.String(); w != "" && !fillerWords[w] {
			words[w] = true
		}
		word.Reset()
	}
	for _, r := range strings.ToLower(text) {
		switch {
		case r >= '0' && r <= '9':
			flush()
			words[digitWords[r-'0']] = true
		case unicode.IsLetter(r):
			word.WriteRune(r)
		default:
			flush()
		}
	}
	flush()
	return words
}

var digitWords = [...]string{"zero", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine"}

// fillerWords are words a sentence has whatever it says.
var fillerWords = map[string]bool{
	"a": true, "an": true, "the": true, "and": true, "or": true, "but": true, "so": true, "of": true,
	"to": true, "in": true, "on": true, "at": true, "by": true, "for": true, "with": true, "from": true,
	"as": true, "is": true, "are": true, "was": true, "were": true, "be": true, "been": true, "it": true,
	"its": true, "s": true, "this": true, "that": true, "i": true, "you": true, "we": true, "they": true,
	"he": true, "she": true, "there": true, "has": true, "have": true, "had": true, "will": true, "now": true,
}
