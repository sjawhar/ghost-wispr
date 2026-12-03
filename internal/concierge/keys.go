package concierge

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/sjawhar/ghost-wispr/internal/dispatch"
	"github.com/sjawhar/ghost-wispr/internal/wake/transcript"
)

// The issue keys a turn names, as the room says them. The Supervisor writes
// a key of Dispatch's projects said in a spoken form ("Linux sixteen twenty
// two") as the key (transcript.WriteKeys); these read the forms it leaves,
// so the records of the issues a turn names fill the model's context (R5
// (4)). They choose nothing: the model does.

// keyNumber is an issue number after its project: after a pause ("INFRA?
// 4592."), split by a thousands comma, a decimal point or a date's slash
// ("INFRA 4,592", "INFRA 45.92", "INFRA 10/27"), or in words ("INFRA four
// thousand five hundred and ninety two", "INFRA forty-five ninety-two"). Its
// group 1 is the number in digits, group 2 in words. A number of one digit
// is a key only of a project the turn's view holds (writtenKey).
const keyNumber = `[?.,:;!]?[\s-]+(?:(\d+(?:[.,/]\d+)+|\d+)\b|((?:(?i:zero|one|two|three|four|five|six|seven|eight|nine|ten|eleven|twelve|thirteen|fourteen|fifteen|sixteen|seventeen|eighteen|nineteen|twenty|thirty|forty|fifty|sixty|seventy|eighty|ninety|hundred|thousand)\b[\s-]*(?:(?i:and)\s+)?)+))`

// keytermKey is an issue key as Deepgram writes one whose project is a
// keyterm, so in capitals, with its number as keyNumber reads it.
var keytermKey = regexp.MustCompile(`\b([A-Z][A-Z0-9]+)` + keyNumber)

// spelledKey is an issue key whose project is said letter by letter ("A B C
// thirteen", "A. B. C. 12"), as the voice says a project that reads as no
// word. It is a key only when the letters name a project Dispatch knows
// (readSpelledKeys): "I O U twenty dollars" is speech.
var spelledKey = regexp.MustCompile(`\b([A-Z](?:\.?\s+[A-Z])+\.?)` + keyNumber)

// spelledProject is what a project said letter by letter leaves between its
// letters.
var spelledProject = strings.NewReplacer(" ", "", ".", "", "\t", "")

// keyGroups joins the groups of an issue number Deepgram wrote split.
var keyGroups = strings.NewReplacer(",", "", ".", "", "/", "")

// writtenKey is the key a match of re (keytermKey or spelledKey) reads, in
// its written form, "INFRA-4592", and the space the match took after it;
// before and after are the turn's text around the match. ok is false for a
// number of one digit unless held reports true for the key's project and the
// key is written as one ("INFRA-7") or said as a bare issue reference
// (transcript.BareIssueReference: "what about INFRA seven", not "I BET 5
// dollars"); and for one said in words that may be no number: "one", as
// often a pronoun ("the INFRA one"), or a word before "oh", the start of a
// longer number ("INFRA one oh five").
func writtenKey(re *regexp.Regexp, before, match, after string, held func(string) bool) (key, trail string, ok bool) {
	at := re.FindStringSubmatchIndex(match)
	group := func(i int) string {
		if at[2*i] < 0 {
			return ""
		}
		return match[at[2*i]:at[2*i+1]]
	}
	digits, said, numberAt := keyGroups.Replace(group(2)), group(3), at[4]
	if said != "" {
		digits, numberAt = keyDigits(said), at[6]
		if strings.HasSuffix(said, " ") {
			trail = " "
		}
	}
	project := spelledProject.Replace(group(1))
	written := match[at[3]:numberAt] == "-"
	next, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(after)), " ")
	switch {
	case digits == "":
		return "", "", false
	case len(digits) >= 2:
	case !held(project),
		!written && !transcript.BareIssueReference(before, after),
		said != "" && (strings.EqualFold(strings.TrimSpace(said), "one") || strings.Trim(next, ",.;:?!") == "oh"):
		return "", "", false
	}
	return project + "-" + digits, trail, true
}

// rewriteKeys rewrites each match of re in words with write, which gets the
// text before the match, the match and the text after it.
func rewriteKeys(re *regexp.Regexp, words string, write func(before, match, after string) string) string {
	var b strings.Builder
	last := 0
	for _, at := range re.FindAllStringIndex(words, -1) {
		b.WriteString(words[last:at[0]])
		b.WriteString(write(words[:at[0]], words[at[0]:at[1]], words[at[1]:]))
		last = at[1]
	}
	b.WriteString(words[last:])
	return b.String()
}

// spokenKeys rewrites each key keytermKey reads to its written form,
// "INFRA-4592", so the rest of the turn reads as before. A number of one
// digit is a key only when the view holds its project and the turn names it
// as a bare issue reference ("what about INFRA seven" is INFRA-7); else it
// stays as said. The zero view holds none.
func (v projectsView) spokenKeys(words string) string {
	return rewriteKeys(keytermKey, words, func(before, match, after string) string {
		if key, trail, ok := writtenKey(keytermKey, before, match, after, v.holds); ok {
			return key + trail
		}
		return match
	})
}

// readSpelledKeys rewrites each key of words whose project is said letter by
// letter (spelledKey) to its written form, "ABC-13", when the view holds the
// project; other letters stay as said, also while the view cannot tell its
// projects.
func (v projectsView) readSpelledKeys(words string) string {
	return rewriteKeys(spelledKey, words, func(before, match, after string) string {
		key, trail, ok := writtenKey(spelledKey, before, match, after, v.holds)
		if !ok {
			return match
		}
		if project, _, _ := strings.Cut(key, "-"); v.holds(project) {
			return key + trail
		}
		return match
	})
}

// keyDigits is an issue number said in words, in digits: a number with a
// scale is its value ("four thousand five hundred and ninety two" is 4592);
// one without is its groups in order ("forty-five ninety-two" and "four five
// nine two" are 4592).
func keyDigits(said string) string {
	words := strings.FieldsFunc(strings.ToLower(said), func(r rune) bool { return r == ' ' || r == '-' })
	if slices.Contains(words, "hundred") || slices.Contains(words, "thousand") {
		total, current := 0, 0
		for _, word := range words {
			switch word {
			case "and":
			case "hundred":
				current = max(current, 1) * 100
			case "thousand":
				total, current = total+max(current, 1)*1000, 0
			default:
				current += numberUnits[word]
			}
		}
		return strconv.Itoa(total + current)
	}
	var digits strings.Builder
	for i := 0; i < len(words); i++ {
		value, ok := numberUnits[words[i]]
		if !ok {
			continue // "and"
		}
		if value >= 20 && i+1 < len(words) {
			if unit, ok := numberUnits[words[i+1]]; ok && unit > 0 && unit < 10 {
				value += unit
				i++
			}
		}
		digits.WriteString(strconv.Itoa(value))
	}
	return digits.String()
}

// anyDigitsKey is spokenKey with a number of any length, "INFRA-7" and
// "infra 7" too. Group 3 is a decimal or thousands part after the number
// ("6.8", "7,500"): a number so written is no key of one digit.
var anyDigitsKey = regexp.MustCompile(`\b([A-Za-z][A-Za-z0-9]*)[- ](\d+(?:/\d+)+|\d+)((?:[.,]\d+)*)\b`)

// oneDigitKey reports whether m, a match of anyDigitsKey in text, is a key
// of one digit the view reads: its number one digit with no decimal or
// thousands part, its project held, and the key written as one ("INFRA-7")
// or said as a bare issue reference (transcript.BareIssueReference): "what
// about infra 7", not "the infra 3 times".
func (v projectsView) oneDigitKey(text string, m []int) bool {
	if len(keyGroups.Replace(text[m[4]:m[5]])) != 1 || m[6] != m[7] || !v.holds(text[m[2]:m[3]]) {
		return false
	}
	return text[m[3]] == '-' || transcript.BareIssueReference(text[:m[0]], text[m[1]:])
}

// issueKeys is the issue keys words name as the turn's view reads them, in
// order, upper-cased: every key of two digits or more ("ABC-12", "infra
// 4592", "INFRA forty-five ninety-two"), and a key of one digit the view
// reads (oneDigitKey: "INFRA-7", "what about infra 7", "what about INFRA
// seven"). A number of one digit after any other word is speech ("the last 7
// days", "room 2 is free"), as is one with a decimal or thousands part
// ("Linux 6.8", "infra 7,500") and one inside other speech ("I bet 5").
func (v projectsView) issueKeys(words string) []string {
	var keys []string
	text := v.spokenKeys(words)
	for _, m := range anyDigitsKey.FindAllStringSubmatchIndex(text, -1) {
		number := keyGroups.Replace(text[m[4]:m[5]])
		if len(number) < 2 && !v.oneDigitKey(text, m) {
			continue
		}
		if key, err := dispatch.NormalizeIssueKey(text[m[2]:m[3]] + "-" + number); err == nil {
			keys = append(keys, key)
		}
	}
	return keys
}
